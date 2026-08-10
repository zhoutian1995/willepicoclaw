//go:build p1f_minimal

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"github.com/sipeed/picoclaw/internal/p1fws"
)

func TestCompletionEndpoint(t *testing.T) {
	tests := map[string]string{
		"https://api.example/v1":                  "https://api.example/v1/chat/completions",
		"https://api.example/v1/":                 "https://api.example/v1/chat/completions",
		"https://api.example/v1/chat/completions": "https://api.example/v1/chat/completions",
	}
	for input, expected := range tests {
		if actual := completionEndpoint(input); actual != expected {
			t.Fatalf("completionEndpoint(%q)=%q, want %q", input, actual, expected)
		}
	}
}

func TestClassifyRuntimeSource(t *testing.T) {
	source, release := classifyRuntimeSource(
		"/run/robot/state/runtime/volatile/picoclaw/76837433-1b3cde48/picoclaw-p1f",
		"/run/robot/state",
	)
	if source != "nfs-state-volatile" || release != "76837433-1b3cde48" {
		t.Fatalf("source=%q release=%q", source, release)
	}
	source, release = classifyRuntimeSource("/mnt/mtd/p1f/bin/picoclaw-p1f", "/run/robot/state")
	if source != "appfs-local" || release != "" {
		t.Fatalf("appfs source=%q release=%q", source, release)
	}
}

func TestRenderRuntimeEnvironment(t *testing.T) {
	value := renderRuntimeEnvironment(runtimeEnvironmentFacts{
		Product: "P1F", Board: "SigmaStar SSC306 camera development board",
		DeviceID: "f41c26ea332b", OS: "linux", Architecture: "armv7",
		KernelRelease: "4.9.84", GoVersion: "go1.25.12", UptimeSeconds: 123,
		MemoryTotalKiB: 37088, CurrentUTC: "2026-08-03T11:30:00Z",
		RuntimeSource: "nfs-state-volatile", ReleaseID: "test-release",
		StateFilesystem: "nfs", ModelMode: "openai_compatible", ModelName: "test-model",
		Interfaces: []runtimeInterfaceFact{
			{Name: "ethsta0", State: "up"},
			{Name: "wlan0", State: "up", Addresses: []string{"192.168.110.43"}},
		},
	})
	for _, expected := range []string{
		"P1F", "f41c26ea332b", "linux/armv7", "nfs-state-volatile", "test-release",
		"wlan0=up", "192.168.110.43", "test-model", "模型不在板端本地运行",
		"只能选择固定语义动作", "不是外部知识库内容",
	} {
		if !strings.Contains(value, expected) {
			t.Fatalf("runtime environment omitted %q: %s", expected, value)
		}
	}
	if len(value) > maxRuntimeContextBytes || !utf8.ValidString(value) {
		t.Fatalf("invalid runtime context size=%d", len(value))
	}
}

func TestModelSystemPromptIncludesRuntimeEnvironmentWithoutSecrets(t *testing.T) {
	t.Setenv("P1F_DEVICE_ID", "f41c26ea332b")
	t.Setenv("P1F_DEVICE_STATE_DIR", "/run/robot/state")
	cfg := &config{}
	cfg.Model.Mode = modelModeOpenAICompatible
	cfg.Model.Name = "test-model"
	cfg.Model.APIKey = secret("file-env://P1F_DEVICE_STATE_DIR/secrets/model_api_key")
	service := &service{cfg: cfg, model: &openAIClient{systemPrompt: "base prompt"}}
	value := service.modelSystemPrompt()
	for _, expected := range []string{
		"base prompt", "板端实时运行环境", "f41c26ea332b", "test-model",
		"P1F_ACTION:<action>", "camera-inspect-bounded", "不能生成或猜测 MI 参数",
	} {
		if !strings.Contains(value, expected) {
			t.Fatalf("system prompt omitted %q", expected)
		}
	}
	if strings.Contains(value, "model_api_key") || strings.Contains(value, "file-env://") {
		t.Fatalf("system prompt exposed a secret reference: %s", value)
	}
}

func TestSemanticActionDirectiveIsStrictAndAllowlisted(t *testing.T) {
	action, directive, err := parseActionDirective("  P1F_ACTION:camera-status\n")
	if err != nil || !directive || action != "camera-status" {
		t.Fatalf("action=%q directive=%v err=%v", action, directive, err)
	}
	if action, directive, err = parseActionDirective("普通回答"); err != nil || directive || action != "" {
		t.Fatalf("normal reply action=%q directive=%v err=%v", action, directive, err)
	}
	for _, value := range []string{
		"P1F_ACTION:",
		"P1F_ACTION:camera-status extra",
		"P1F_ACTION:camera_status",
		"P1F_ACTION:dance",
		"P1F_ACTION:camera-status\nextra",
	} {
		if _, directive, err := parseActionDirective(value); !directive || err == nil {
			t.Fatalf("invalid directive %q was accepted: directive=%v err=%v",
				value, directive, err)
		}
	}
}

func TestSemanticActionProgressHidesOnlyDirectiveCandidates(t *testing.T) {
	for _, value := range []string{"", "P", "P1F_ACTION:", "  P1F_ACTION:camera-status"} {
		if !suppressActionDirectiveProgress(value) {
			t.Fatalf("directive progress %q was exposed", value)
		}
	}
	for _, value := range []string{"你好", "P1F 设备在线", "P1F_ACTION is not a directive"} {
		if suppressActionDirectiveProgress(value) {
			t.Fatalf("normal progress %q was suppressed", value)
		}
	}
}

func TestHardwareActionRequestIDIsDeterministicAndMessageBound(t *testing.T) {
	first := hardwareActionRequestID("message-1")
	if first != hardwareActionRequestID("message-1") || first == hardwareActionRequestID("message-2") {
		t.Fatalf("unexpected request IDs: %q", first)
	}
	if len(first) > 64 || !strings.HasPrefix(first, "p1f-action-") {
		t.Fatalf("invalid request ID %q", first)
	}
}

type fakeHardwareActionClient struct {
	messageID string
	action    string
	result    hardwareActionResult
	err       error
	calls     int
}

func (f *fakeHardwareActionClient) DoAction(
	_ context.Context, messageID, action string,
) (hardwareActionResult, error) {
	f.calls++
	f.messageID = messageID
	f.action = action
	result := f.result
	if result.RequestID == "" {
		result.RequestID = hardwareActionRequestID(messageID)
	}
	if result.Action == "" {
		result.Action = action
	}
	return result, f.err
}

func TestResolveModelReplyExecutesOnlyBoundSemanticAction(t *testing.T) {
	fake := &fakeHardwareActionClient{result: hardwareActionResult{
		OK: true, Service: "p1f-hwsvc", ActionProtocolVersion: 1,
		RequestID: "ignored-by-fake", Action: "camera-inspect-bounded",
		Status: "completed", Reason: "ok", Generation: 3,
		CameraState: "cold", CameraConfigured: true,
		Frames: 16, Width: 640, Height: 352,
	}}
	svc := &service{hwsvc: fake}
	if got := svc.resolveModelReply(context.Background(), "message-1", "普通回答"); got != "普通回答" {
		t.Fatalf("normal reply changed: %q", got)
	}
	if fake.calls != 0 {
		t.Fatal("normal reply touched hardware")
	}
	got := svc.resolveModelReply(
		context.Background(), "message-1", "P1F_ACTION:camera-inspect-bounded")
	if !strings.Contains(got, "640×352") || !strings.Contains(got, "16 帧") {
		t.Fatalf("unexpected action result text: %q", got)
	}
	if fake.calls != 1 || fake.messageID != "message-1" || fake.action != "camera-inspect-bounded" {
		t.Fatalf("fake call=%d message=%q action=%q", fake.calls, fake.messageID, fake.action)
	}
	got = svc.resolveModelReply(context.Background(), "message-2", "P1F_ACTION:dance")
	if !strings.Contains(got, "无效") || fake.calls != 1 {
		t.Fatalf("invalid directive result=%q calls=%d", got, fake.calls)
	}
}

func TestUnixHardwareActionClientRetriesOneStaleGeneration(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "hwsvc.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	requestID := hardwareActionRequestID("message-1")
	serverErr := make(chan error, 1)
	go func() {
		defer close(serverErr)
		for attempt := 0; attempt < 2; attempt++ {
			connection, err := listener.Accept()
			if err != nil {
				serverErr <- err
				return
			}
			line, err := bufio.NewReader(connection).ReadString('\n')
			if err != nil {
				connection.Close()
				serverErr <- err
				return
			}
			expectedGeneration := attempt * 7
			expected := fmt.Sprintf("action.v1|%s|", requestID)
			if !strings.HasPrefix(line, expected) ||
				!strings.Contains(line, fmt.Sprintf("|%d|camera-status\n", expectedGeneration)) {
				connection.Close()
				serverErr <- fmt.Errorf("unexpected request %q", line)
				return
			}
			status, reason, ok := "rejected", "stale-generation", false
			if attempt == 1 {
				status, reason, ok = "completed", "ok", true
			}
			_, err = fmt.Fprintf(connection,
				`{"ok":%t,"service":"p1f-hwsvc","action_protocol_version":1,`+
					`"request_id":"%s","action":"camera-status","status":"%s",`+
					`"reason":"%s","generation":7,"camera_state":"cold",`+
					`"camera_ready":false,"camera_configured":true}`+"\n",
				ok, requestID, status, reason)
			connection.Close()
			if err != nil {
				serverErr <- err
				return
			}
		}
	}()
	client := newUnixHardwareActionClient(socketPath, 2*time.Second)
	result, err := client.DoAction(context.Background(), "message-1", "camera-status")
	if err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.Status != "completed" || result.Generation != 7 || client.generation != 7 {
		t.Fatalf("result=%+v generation=%d", result, client.generation)
	}
	for err := range serverErr {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnixHardwareActionClientCancellationClosesConnection(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "hwsvc.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	requestSeen := make(chan struct{})
	releaseWrite := make(chan struct{})
	writeResult := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			writeResult <- acceptErr
			return
		}
		defer connection.Close()
		if _, readErr := bufio.NewReader(connection).ReadString('\n'); readErr != nil {
			writeResult <- readErr
			return
		}
		close(requestSeen)
		<-releaseWrite
		_, writeErr := io.WriteString(connection,
			`{"ok":true,"service":"p1f-hwsvc","action_protocol_version":1,`+
				`"request_id":"unused","action":"camera-status","status":"completed",`+
				`"reason":"ok","generation":0}`)
		writeResult <- writeErr
	}()
	client := newUnixHardwareActionClient(socketPath, 5*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, callErr := client.DoAction(ctx, "cancel-connection", "camera-status")
		result <- callErr
	}()
	select {
	case <-requestSeen:
	case <-time.After(time.Second):
		t.Fatal("hardware request was not observed")
	}
	cancel()
	select {
	case callErr := <-result:
		if callErr == nil {
			t.Fatal("canceled hardware request unexpectedly succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("canceled hardware request did not unblock")
	}
	close(releaseWrite)
	select {
	case writeErr := <-writeResult:
		if writeErr == nil {
			t.Fatal("server write unexpectedly succeeded after client cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("server did not observe the closed connection")
	}
}

type fakeShutdownHardwareClient struct {
	fakeHardwareActionClient
	stopCalls int
	stopErr   error
}

func (f *fakeShutdownHardwareClient) StopAll(context.Context) error {
	f.stopCalls++
	return f.stopErr
}

func TestStopHardwareForShutdownIsBoundedAndIssuedOnce(t *testing.T) {
	fake := &fakeShutdownHardwareClient{}
	svc := &service{hwsvc: fake}
	if err := stopHardwareForShutdown(svc, time.Second); err != nil {
		t.Fatal(err)
	}
	if fake.stopCalls != 1 {
		t.Fatalf("stop-all calls=%d", fake.stopCalls)
	}
	fake.stopErr = errors.New("hwsvc unavailable")
	if err := stopHardwareForShutdown(svc, time.Second); err == nil || fake.stopCalls != 2 {
		t.Fatalf("stop-all error=%v calls=%d", err, fake.stopCalls)
	}
}

func TestHardwareActionResultBindingIsFailClosed(t *testing.T) {
	valid := hardwareActionResult{
		OK: true, Service: "p1f-hwsvc", ActionProtocolVersion: 1,
		RequestID: "request", Action: "camera-status", Status: "completed", Reason: "ok",
	}
	if err := validHardwareActionResult(valid, "request", "camera-status"); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*hardwareActionResult){
		"service": func(value *hardwareActionResult) { value.Service = "other" },
		"version": func(value *hardwareActionResult) { value.ActionProtocolVersion = 2 },
		"request": func(value *hardwareActionResult) { value.RequestID = "other" },
		"action":  func(value *hardwareActionResult) { value.Action = "stop-all" },
		"status":  func(value *hardwareActionResult) { value.Status = "unknown" },
		"ok":      func(value *hardwareActionResult) { value.OK = false },
		"reason":  func(value *hardwareActionResult) { value.Reason = "failed" },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := valid
			mutate(&candidate)
			if err := validHardwareActionResult(candidate, "request", "camera-status"); err == nil {
				t.Fatalf("mutation %s was accepted: %+v", name, candidate)
			}
		})
	}
}

func TestNormalizeHardwareConfigDefaultsAndRejectsUnsafeValues(t *testing.T) {
	cfg := &config{}
	if err := normalizeHardwareConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Hardware.SocketPath != defaultHWServiceSocket ||
		cfg.Hardware.ActionTimeoutMillis != defaultActionTimeoutMS {
		t.Fatalf("hardware defaults=%+v", cfg.Hardware)
	}
	for _, candidate := range []config{
		{Hardware: struct {
			SocketPath          string `json:"socket_path"`
			ActionTimeoutMillis int    `json:"action_timeout_millis"`
		}{SocketPath: "relative.sock", ActionTimeoutMillis: 1000}},
		{Hardware: struct {
			SocketPath          string `json:"socket_path"`
			ActionTimeoutMillis int    `json:"action_timeout_millis"`
		}{SocketPath: defaultHWServiceSocket, ActionTimeoutMillis: 999}},
	} {
		value := candidate
		if err := normalizeHardwareConfig(&value); err == nil {
			t.Fatalf("unsafe hardware config was accepted: %+v", value.Hardware)
		}
	}
}

func TestSessionStoreKeepsEightRounds(t *testing.T) {
	store := newSessionStore(8)
	for i := 0; i < 10; i++ {
		if _, ok := store.begin("chat", "", "user"); !ok {
			t.Fatal("session begin failed")
		}
		store.finish("chat", "user", "assistant", true)
	}
	messages, ok := store.begin("chat", "system", "latest")
	if !ok {
		t.Fatal("session begin failed")
	}
	defer store.finish("chat", "", "", false)
	if len(messages) != 18 {
		t.Fatalf("got %d messages, want 18", len(messages))
	}
	if messages[0].Role != "system" || messages[len(messages)-1].Content != "latest" {
		t.Fatalf("unexpected context ordering: %#v", messages)
	}
}

func TestSessionStoreBoundsHistoriesAndPreservesInUse(t *testing.T) {
	store := newSessionStoreWithLimit(8, 4)
	for i := 0; i < 4; i++ {
		key := fmt.Sprintf("session-%d", i)
		if _, ok := store.begin(key, "", "user"); !ok {
			t.Fatalf("begin %s failed", key)
		}
		store.finish(key, "user", "assistant", true)
	}
	if _, ok := store.begin("session-0", "", "active"); !ok {
		t.Fatal("pin session-0 failed")
	}
	if _, ok := store.begin("session-4", "", "new"); !ok {
		t.Fatal("new session was not admitted")
	}
	store.finish("session-4", "new", "assistant", true)
	if len(store.sessions) != 4 {
		t.Fatalf("session count = %d, want 4", len(store.sessions))
	}
	if store.sessions["session-0"] == nil {
		t.Fatal("in-use session was evicted")
	}
	if store.sessions["session-1"] != nil {
		t.Fatal("least-recently-used idle session was not evicted")
	}
	store.finish("session-0", "", "", false)
}

func TestSessionStoreRejectsWhenEveryHistoryIsInUse(t *testing.T) {
	store := newSessionStoreWithLimit(8, 2)
	if _, ok := store.begin("a", "", "a"); !ok {
		t.Fatal("begin a failed")
	}
	if _, ok := store.begin("b", "", "b"); !ok {
		t.Fatal("begin b failed")
	}
	if _, ok := store.begin("c", "", "c"); ok {
		t.Fatal("session c was admitted while all histories were in use")
	}
	store.finish("a", "", "", false)
	store.finish("b", "", "", false)
	if len(store.sessions) != 0 {
		t.Fatalf("empty failed sessions were retained: %d", len(store.sessions))
	}
}

func TestSessionStoreStaysBoundedAcrossManyKeys(t *testing.T) {
	store := newSessionStore(8)
	for i := 0; i < 1000; i++ {
		key := fmt.Sprintf("session-%d", i)
		if _, ok := store.begin(key, "", "user"); !ok {
			t.Fatalf("begin %s failed", key)
		}
		store.finish(key, "user", "assistant", true)
	}
	if len(store.sessions) != maxSessionHistories {
		t.Fatalf("session count = %d, want %d", len(store.sessions), maxSessionHistories)
	}
}

func TestSessionStoreBoundsStoredText(t *testing.T) {
	store := newSessionStoreWithLimit(8, 1)
	if _, ok := store.begin("chat", "", "user"); !ok {
		t.Fatal("session begin failed")
	}
	store.finish("chat", strings.Repeat("界", maxStoredTextBytes), strings.Repeat("a", maxStoredTextBytes+1), true)
	history := store.sessions["chat"].messages
	for _, message := range history {
		if len(message.Content) > maxStoredTextBytes || !utf8.ValidString(message.Content) {
			t.Fatalf("stored message is not bounded valid UTF-8: %d", len(message.Content))
		}
	}
}

func TestSessionStoreEnforcesGlobalHistoryByteBudget(t *testing.T) {
	store := newSessionStoreWithLimits(8, maxSessionHistories, maxHistoryTextBytes)
	text := strings.Repeat("x", maxStoredTextBytes)
	for session := 0; session < 3; session++ {
		key := fmt.Sprintf("session-%d", session)
		for round := 0; round < 8; round++ {
			if _, ok := store.begin(key, "", text); !ok {
				t.Fatalf("begin %s round %d failed", key, round)
			}
			store.finish(key, text, text, true)
			if store.usedHistoryBytes > maxHistoryTextBytes {
				t.Fatalf("history bytes = %d, limit = %d", store.usedHistoryBytes, maxHistoryTextBytes)
			}
		}
	}

	if store.sessions["session-0"] != nil {
		t.Fatal("least-recently-used history was not evicted for the byte budget")
	}
	for _, key := range []string{"session-1", "session-2"} {
		history := store.sessions[key]
		if history == nil || len(history.messages) != 16 {
			t.Fatalf("%s history = %#v", key, history)
		}
	}
	if store.usedHistoryBytes != maxHistoryTextBytes {
		t.Fatalf("history bytes = %d, want exact budget %d", store.usedHistoryBytes, maxHistoryTextBytes)
	}
	accounted := 0
	for _, history := range store.sessions {
		accounted += chatMessagesTextBytes(history.messages)
		if history.textBytes != chatMessagesTextBytes(history.messages) {
			t.Fatalf("history accounting mismatch: stored=%d actual=%d",
				history.textBytes, chatMessagesTextBytes(history.messages))
		}
	}
	if accounted != store.usedHistoryBytes {
		t.Fatalf("global history accounting mismatch: stored=%d actual=%d", store.usedHistoryBytes, accounted)
	}
}

func TestSessionStoreDoesNotOvercommitPinnedHistory(t *testing.T) {
	budget := 2 * maxStoredTextBytes
	store := newSessionStoreWithLimits(8, 4, budget)
	text := strings.Repeat("x", maxStoredTextBytes)
	if _, ok := store.begin("pinned", "", text); !ok {
		t.Fatal("initial begin failed")
	}
	store.finish("pinned", text, text, true)
	if _, ok := store.begin("pinned", "", text); !ok {
		t.Fatal("pin begin failed")
	}
	if _, ok := store.begin("new", "", text); !ok {
		t.Fatal("new begin failed")
	}
	store.finish("new", text, text, true)
	if store.sessions["new"] != nil {
		t.Fatal("uncommitted empty history was retained")
	}
	if store.usedHistoryBytes != budget {
		t.Fatalf("history bytes = %d, want %d", store.usedHistoryBytes, budget)
	}
	store.finish("pinned", "", "", false)
	if store.usedHistoryBytes != budget {
		t.Fatalf("release changed persisted byte accounting: %d", store.usedHistoryBytes)
	}
}

func TestOpenAIClientRetries429(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer server.Close()
	client := &openAIClient{
		endpoint: server.URL, apiKey: "test", model: "test", maxTokens: 32,
		httpClient: &http.Client{Timeout: 5 * time.Second},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := client.complete(ctx, []chatMessage{{Role: "user", Content: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	if result != "ok" || attempts != 3 {
		t.Fatalf("result=%q attempts=%d", result, attempts)
	}
}

func TestOpenAIClientRetriesNonJSONServerError(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("temporarily unavailable"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer server.Close()
	client := &openAIClient{
		endpoint: server.URL, apiKey: "test", model: "test", maxTokens: 32,
		httpClient: &http.Client{Timeout: 5 * time.Second},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := client.complete(ctx, []chatMessage{{Role: "user", Content: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	if result != "ok" || attempts != 3 {
		t.Fatalf("result=%q attempts=%d", result, attempts)
	}
}

func TestOpenAIClientTransportBackoffHonorsContext(t *testing.T) {
	attempts := 0
	client := &openAIClient{
		endpoint: "https://example.invalid/v1/chat/completions",
		apiKey:   "test", model: "test", maxTokens: 32,
		httpClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			return nil, errors.New("network unavailable")
		})},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := client.complete(ctx, []chatMessage{{Role: "user", Content: "hello"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("complete error = %v, want context deadline", err)
	}
	if attempts != 1 {
		t.Fatalf("transport attempts = %d, want 1 before canceled backoff", attempts)
	}
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("canceled model backoff took %v", elapsed)
	}
}

func TestOpenAIClientIncludesZeroTemperature(t *testing.T) {
	temperature := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			temperature <- "decode error: " + err.Error()
		} else {
			temperature <- string(request["temperature"])
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer server.Close()
	client := &openAIClient{
		endpoint: server.URL, apiKey: "test", model: "test", temperature: 0,
		httpClient: server.Client(),
	}
	if _, err := client.complete(context.Background(), []chatMessage{{Role: "user", Content: "hello"}}); err != nil {
		t.Fatal(err)
	}
	if got := <-temperature; got != "0" {
		t.Fatalf("serialized temperature = %q, want 0", got)
	}
}

func TestOpenAIClientRejectsOversizedResponseAndReply(t *testing.T) {
	tests := []struct {
		name string
		body string
		want error
	}{
		{
			name: "HTTP response body",
			body: strings.Repeat("x", maxModelResponseBytes+1),
			want: errModelResponseTooLarge,
		},
		{
			name: "final reply text",
			body: fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q}}]}`,
				strings.Repeat("x", maxFinalTextBytes+1)),
			want: errModelReplyTooLarge,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			client := &openAIClient{
				endpoint: server.URL, apiKey: "test", model: "test", httpClient: server.Client(),
			}
			_, err := client.complete(context.Background(), []chatMessage{{Role: "user", Content: "hello"}})
			if !errors.Is(err, test.want) {
				t.Fatalf("complete error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestOpenAIClientStreamsSSEAndReportsProgress(t *testing.T) {
	var sawStream bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		sawStream = string(request["stream"]) == "true" &&
			r.Header.Get("Accept") == "text/event-stream"
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("test server does not support flushing")
		}
		for _, content := range []string{"流", "式", "回复"} {
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", content)
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer server.Close()
	client := &openAIClient{
		endpoint: server.URL, apiKey: "test", model: "test", stream: true,
		httpClient: server.Client(),
	}
	var progress []string
	reply, err := client.completeWithProgress(
		context.Background(), []chatMessage{{Role: "user", Content: "hello"}},
		func(content string) { progress = append(progress, content) },
	)
	if err != nil {
		t.Fatal(err)
	}
	if !sawStream {
		t.Fatal("stream request fields were not sent")
	}
	if reply != "流式回复" {
		t.Fatalf("stream reply = %q", reply)
	}
	want := []string{"流", "流式", "流式回复"}
	if fmt.Sprint(progress) != fmt.Sprint(want) {
		t.Fatalf("stream progress = %#v, want %#v", progress, want)
	}
}

func TestOpenAIClientStreamingFallsBackToJSONResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w,
			`{"choices":[{"message":{"role":"assistant","content":"fallback reply"}}]}`)
	}))
	defer server.Close()
	client := &openAIClient{
		endpoint: server.URL, apiKey: "test", model: "test", stream: true,
		httpClient: server.Client(),
	}
	var progress []string
	reply, err := client.completeWithProgress(
		context.Background(), []chatMessage{{Role: "user", Content: "hello"}},
		func(content string) { progress = append(progress, content) },
	)
	if err != nil {
		t.Fatal(err)
	}
	if reply != "fallback reply" || len(progress) != 1 || progress[0] != reply {
		t.Fatalf("reply=%q progress=%#v", reply, progress)
	}
}

func TestOpenAIClientDoesNotRetryAfterPartialStreamFailure(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {invalid}\n\n")
	}))
	defer server.Close()
	client := &openAIClient{
		endpoint: server.URL, apiKey: "test", model: "test", stream: true,
		httpClient: server.Client(),
	}
	_, err := client.completeWithProgress(
		context.Background(), []chatMessage{{Role: "user", Content: "hello"}}, func(string) {},
	)
	if err == nil {
		t.Fatal("partial malformed stream was accepted")
	}
	if attempts.Load() != 1 {
		t.Fatalf("partial stream attempts = %d, want 1", attempts.Load())
	}
}

func TestStripMentions(t *testing.T) {
	result := stripMentions("@_user_1 你好", []mentionEvent{{Key: "@_user_1"}})
	if result != "你好" {
		t.Fatalf("got %q", result)
	}
	result = stripMentions("@_user_1 你好 @_user_1", []mentionEvent{{Key: "@_user_1"}})
	if result != "你好 @_user_1" {
		t.Fatalf("literal mention token was over-removed: %q", result)
	}
}

func TestRouteFeishuMessage(t *testing.T) {
	mention := func(key, openID string) mentionEvent {
		result := mentionEvent{Key: key}
		result.ID.OpenID = openID
		return result
	}
	textContent := func(text string) string {
		data, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	event := func(chatType, messageType, content string, mentions []mentionEvent) feishuEvent {
		var result feishuEvent
		result.Event.Sender.SenderID.OpenID = "sender-open-id"
		result.Event.Message.MessageID = "message-id"
		result.Event.Message.ChatID = "chat-id"
		result.Event.Message.ChatType = chatType
		result.Event.Message.MessageType = messageType
		result.Event.Message.Content = content
		result.Event.Message.Mentions = mentions
		return result
	}

	tests := []struct {
		name        string
		event       feishuEvent
		want        bool
		wantText    string
		wantSession string
	}{
		{
			name:  "private text",
			event: event("p2p", "text", textContent("你好"), nil),
			want:  true, wantText: "你好", wantSession: "p2p:sender-open-id",
		},
		{
			name: "group mentions current bot",
			event: event("group", "text", textContent("@_user_1 处理一下"),
				[]mentionEvent{mention("@_user_1", "bot-open-id")}),
			want: true, wantText: "处理一下", wantSession: "group:chat-id",
		},
		{
			name: "group mentions another user",
			event: event("group", "text", textContent("@_user_1 处理一下"),
				[]mentionEvent{mention("@_user_1", "other-open-id")}),
		},
		{
			name:  "ordinary group message",
			event: event("group", "text", textContent("处理一下"), nil),
		},
		{
			name:  "non-text message",
			event: event("p2p", "image", `{"image_key":"img"}`, nil),
		},
		{
			name:  "empty text message",
			event: event("p2p", "text", textContent("   "), nil),
		},
		{
			name:  "oversized text message",
			event: event("p2p", "text", textContent(strings.Repeat("x", maxIncomingTextBytes+1)), nil),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := routeFeishuMessage(test.event, "bot-open-id")
			if ok != test.want {
				t.Fatalf("route result = %v, want %v", ok, test.want)
			}
			if !ok {
				return
			}
			if got.text != test.wantText || got.sessionKey != test.wantSession ||
				got.chatID != "chat-id" || got.messageID != "message-id" {
				t.Fatalf("routed message = %#v", got)
			}
		})
	}
}

func secureSecretTestDirectory(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	directory, err := os.MkdirTemp(home, ".p1f-secret-test-*")
	if err != nil {
		t.Fatal(err)
	}
	directory, err = filepath.Abs(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Errorf("remove secure secret test directory: %v", err)
		}
	})
	return directory
}

func writeSecretTestFile(t *testing.T, directory, relative, value string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(directory, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func validServiceConfig(t *testing.T) *config {
	t.Helper()
	directory := secureSecretTestDirectory(t)
	appSecret := writeSecretTestFile(t, directory, "app-secret", "app-value\n", 0o600)
	apiKey := writeSecretTestFile(t, directory, "api-key", "api-value\n", 0o400)
	cfg := &config{}
	cfg.Feishu.AppID = "app-id"
	cfg.Feishu.AppSecret = secret("file://" + appSecret)
	cfg.Model.Mode = modelModeOpenAICompatible
	cfg.Model.APIBase = "https://model.invalid/v1"
	cfg.Model.APIKey = secret("file://" + apiKey)
	cfg.Model.Name = "test"
	cfg.Model.TimeoutSecs = 1
	cfg.Runtime.MaxContextRounds = 8
	cfg.Runtime.StateDir = t.TempDir()
	return cfg
}

func TestLoadConfigModelModes(t *testing.T) {
	writeConfig := func(t *testing.T, model map[string]any) string {
		t.Helper()
		value := map[string]any{
			"feishu": map[string]any{
				"app_id": "app-id", "app_secret": "file:///tmp/p1f-app-secret",
			},
			"model": model,
		}
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	legacy, err := loadConfig(writeConfig(t, map[string]any{
		"api_base":             "https://model.invalid/v1",
		"api_key":              "file:///tmp/p1f-model-key",
		"name":                 "test",
		"stream":               true,
		"stream_update_millis": 10,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Model.Mode != modelModeOpenAICompatible {
		t.Fatalf("legacy model mode = %q", legacy.Model.Mode)
	}
	if !legacy.Model.Stream || legacy.Model.StreamUpdateMillis != 500 {
		t.Fatalf("stream settings = enabled:%v interval:%d",
			legacy.Model.Stream, legacy.Model.StreamUpdateMillis)
	}
	if legacy.Feishu.ThinkingText != "👀 已读，正在思考…" ||
		legacy.Feishu.ReactionEmoji != "THUMBSUP" {
		t.Fatalf("Feishu UX defaults = %q / %q",
			legacy.Feishu.ThinkingText, legacy.Feishu.ReactionEmoji)
	}

	disabled, err := loadConfig(writeConfig(t, map[string]any{"mode": modelModeDisabled}))
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Model.Mode != modelModeDisabled {
		t.Fatalf("disabled model mode = %q", disabled.Model.Mode)
	}

	if _, err := loadConfig(writeConfig(t, map[string]any{"mode": "unknown"})); err == nil ||
		!strings.Contains(err.Error(), "unsupported model mode") {
		t.Fatalf("unsupported model mode error = %v", err)
	}
	if _, err := loadConfig(writeConfig(t, map[string]any{"mode": modelModeOpenAICompatible})); err == nil ||
		!strings.Contains(err.Error(), "model api_base, name and api_key are required") {
		t.Fatalf("incomplete compatible mode error = %v", err)
	}
}

func TestNewServiceDisabledDoesNotLoadModelSecrets(t *testing.T) {
	cfg := validServiceConfig(t)
	cfg.Model.Mode = modelModeDisabled
	cfg.Model.APIBase = ""
	cfg.Model.Name = ""
	cfg.Model.APIKey = "file:///path-that-must-not-be-opened"
	cfg.Model.CustomHeaders = map[string]secret{
		"X-Must-Not-Load": "file:///another-path-that-must-not-be-opened",
	}
	svc, err := newService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if svc.model != nil {
		t.Fatal("disabled service initialized a model client")
	}
}

func TestDisabledReplyFor(t *testing.T) {
	if got := disabledReplyFor(" /ping \n"); got != disabledPingReply {
		t.Fatalf("ping reply = %q", got)
	}
	if got := disabledReplyFor("hello"); got != disabledModelReply {
		t.Fatalf("disabled reply = %q", got)
	}
}

func TestSecretRejectsPlainTextAndEnvironmentWithoutDisclosure(t *testing.T) {
	const sensitiveValue = "do-not-disclose-this-secret"
	t.Setenv("P1F_TEST_ENV_SECRET", sensitiveValue)
	for _, reference := range []secret{secret(sensitiveValue), secret("env://P1F_TEST_ENV_SECRET")} {
		_, err := reference.load()
		if err == nil {
			t.Fatalf("secret reference %q was accepted", reference)
		}
		if strings.Contains(err.Error(), sensitiveValue) {
			t.Fatalf("error disclosed secret value: %v", err)
		}
	}
	if value, err := secret("").load(); err != nil || value != "" {
		t.Fatalf("empty optional secret = %q, %v", value, err)
	}
}

func TestSecretLoadsSecureFileReferences(t *testing.T) {
	directory := secureSecretTestDirectory(t)
	direct := writeSecretTestFile(t, directory, "direct", "direct-value\n", 0o600)
	writeSecretTestFile(t, directory, "nested/value", "relative-value\r\n", 0o400)
	t.Setenv("P1F_TEST_SECRET_DIR", directory)

	tests := map[string]struct {
		reference secret
		want      string
	}{
		"file":     {reference: secret("file://" + direct), want: "direct-value"},
		"file-env": {reference: secret("file-env://P1F_TEST_SECRET_DIR/nested/value"), want: "relative-value"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := test.reference.load()
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("secret value = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSecretRejectsUnsafeFilesystemObjects(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		directory := secureSecretTestDirectory(t)
		target := writeSecretTestFile(t, directory, "target", "value", 0o600)
		link := filepath.Join(directory, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := secret("file://" + link).load(); err == nil {
			t.Fatal("symlink secret was accepted")
		}
	})

	t.Run("hardlink", func(t *testing.T) {
		directory := secureSecretTestDirectory(t)
		path := writeSecretTestFile(t, directory, "secret", "value", 0o600)
		if err := os.Link(path, filepath.Join(directory, "second-link")); err != nil {
			t.Fatal(err)
		}
		if _, err := secret("file://" + path).load(); err == nil {
			t.Fatal("multiply linked secret was accepted")
		}
	})

	t.Run("fifo", func(t *testing.T) {
		directory := secureSecretTestDirectory(t)
		path := filepath.Join(directory, "fifo")
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := secret("file://" + path).load(); err == nil {
			t.Fatal("FIFO secret was accepted")
		}
	})

	t.Run("broad file permissions", func(t *testing.T) {
		directory := secureSecretTestDirectory(t)
		path := writeSecretTestFile(t, directory, "secret", "value", 0o640)
		if _, err := secret("file://" + path).load(); err == nil {
			t.Fatal("broad secret file permissions were accepted")
		}
	})

	t.Run("writable parent", func(t *testing.T) {
		directory := secureSecretTestDirectory(t)
		parent := filepath.Join(directory, "writable")
		if err := os.Mkdir(parent, 0o770); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, 0o770); err != nil {
			t.Fatal(err)
		}
		path := writeSecretTestFile(t, parent, "secret", "value", 0o600)
		if _, err := secret("file://" + path).load(); err == nil {
			t.Fatal("secret below group-writable parent was accepted")
		}
	})
}

func TestSecretRejectsWrongOwnerWhenSupported(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing file ownership requires root")
	}
	directory := secureSecretTestDirectory(t)
	path := writeSecretTestFile(t, directory, "secret", "value", 0o600)
	wrongUID := 1
	if wrongUID == os.Geteuid() {
		wrongUID++
	}
	if err := os.Chown(path, wrongUID, -1); err != nil {
		t.Skipf("changing file ownership is unavailable: %v", err)
	}
	if _, err := secret("file://" + path).load(); err == nil {
		t.Fatal("secret owned by another user was accepted")
	}
}

func TestFileEnvSecretRejectsUnsafeExpandedPaths(t *testing.T) {
	directory := secureSecretTestDirectory(t)
	writeSecretTestFile(t, directory, "secret", "value", 0o600)

	t.Setenv("P1F_EMPTY_SECRET_DIR", "")
	t.Setenv("P1F_RELATIVE_SECRET_DIR", "relative/path")
	t.Setenv("P1F_NONCANONICAL_SECRET_DIR", directory+"/../"+filepath.Base(directory))
	t.Setenv("P1F_VALID_SECRET_DIR", directory)
	tests := map[string]secret{
		"empty environment":      secret("file-env://P1F_EMPTY_SECRET_DIR/secret"),
		"relative environment":   secret("file-env://P1F_RELATIVE_SECRET_DIR/secret"),
		"unclean environment":    secret("file-env://P1F_NONCANONICAL_SECRET_DIR/secret"),
		"parent traversal":       secret("file-env://P1F_VALID_SECRET_DIR/../secret"),
		"dot path component":     secret("file-env://P1F_VALID_SECRET_DIR/./secret"),
		"absolute relative path": secret("file-env://P1F_VALID_SECRET_DIR//secret"),
	}
	for name, reference := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := reference.load(); err == nil {
				t.Fatalf("unsafe file-env reference %q was accepted", reference)
			}
		})
	}

	realParent := filepath.Join(directory, "real-parent")
	if err := os.Mkdir(realParent, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSecretTestFile(t, realParent, "value", "secret", 0o600)
	if err := os.Symlink(realParent, filepath.Join(directory, "linked-parent")); err != nil {
		t.Fatal(err)
	}
	if _, err := secret("file-env://P1F_VALID_SECRET_DIR/linked-parent/value").load(); err == nil {
		t.Fatal("file-env secret below a symlink parent was accepted")
	}
}

func TestFileEnvSecretTrustedBaseNFSOwnershipAndPermissions(t *testing.T) {
	upper := t.TempDir()
	if err := os.Chmod(upper, 0o775); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(upper, "device-state")
	secrets := filepath.Join(base, "secrets")
	if err := os.Mkdir(base, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	path := writeSecretTestFile(t, secrets, "value", "nfs-owned-value\n", 0o600)
	t.Setenv("P1F_NFS_DEVICE_STATE", base)
	if value, err := secret("file-env://P1F_NFS_DEVICE_STATE/secrets/value").load(); err != nil || value != "nfs-owned-value" {
		t.Fatalf("trusted NFS layout value=%q err=%v", value, err)
	}

	owner := uint32(os.Geteuid()) + 1
	stat := syscall.Stat_t{Mode: syscall.S_IFREG | 0o600, Nlink: 1, Uid: owner, Size: 1}
	if err := validateSecretStatOwner(&stat, owner); err != nil {
		t.Fatalf("matching non-euid trusted owner was rejected: %v", err)
	}
	if err := validateSecretStat(&stat); err == nil {
		t.Fatal("ordinary file:// euid policy was unexpectedly relaxed")
	}

	if os.Geteuid() != 0 {
		return
	}
	nfsUID := 1
	if nfsUID == os.Geteuid() {
		nfsUID++
	}
	for _, item := range []string{base, secrets, path} {
		if err := os.Chown(item, nfsUID, -1); err != nil {
			t.Skipf("changing NFS fixture ownership is unavailable: %v", err)
		}
	}
	if value, err := secret("file-env://P1F_NFS_DEVICE_STATE/secrets/value").load(); err != nil || value != "nfs-owned-value" {
		t.Fatalf("same non-euid owner chain value=%q err=%v", value, err)
	}
	if err := os.Chown(path, nfsUID+1, -1); err != nil {
		t.Skipf("changing file ownership is unavailable: %v", err)
	}
	if _, err := secret("file-env://P1F_NFS_DEVICE_STATE/secrets/value").load(); err == nil {
		t.Fatal("file-env owner mismatch was accepted")
	}
}

func TestFileEnvSecretRejectsSymlinkAndBaseOpenRace(t *testing.T) {
	base := secureSecretTestDirectory(t)
	secrets := filepath.Join(base, "secrets")
	if err := os.Mkdir(secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	target := writeSecretTestFile(t, secrets, "target", "value", 0o600)
	if err := os.Symlink(target, filepath.Join(secrets, "link")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("P1F_RACE_DEVICE_STATE", base)
	if _, err := secret("file-env://P1F_RACE_DEVICE_STATE/secrets/link").load(); err == nil {
		t.Fatal("file-env final symlink was accepted")
	}

	path, err := resolveFileEnvSecretPath("P1F_RACE_DEVICE_STATE/secrets/target")
	if err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(base, "secrets-original")
	replacement := filepath.Join(base, "replacement")
	if err := os.Mkdir(replacement, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSecretTestFile(t, replacement, "target", "replacement", 0o600)
	var hookErr error
	_, err = readFileEnvSecretAfterBaseOpen(path, func() {
		if renameErr := os.Rename(secrets, original); renameErr != nil {
			hookErr = renameErr
			return
		}
		hookErr = os.Symlink(replacement, secrets)
	})
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	if err == nil {
		t.Fatal("file-env component replacement after base open was accepted")
	}
}

func TestSecretRejectsReplacementBetweenLstatAndOpen(t *testing.T) {
	directory := secureSecretTestDirectory(t)
	path := writeSecretTestFile(t, directory, "secret", "original", 0o600)
	replacement := writeSecretTestFile(t, directory, "replacement", "replacement", 0o600)
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	if _, err := readSecretFileAfterLstat(path, before); err == nil {
		t.Fatal("secret replacement between lstat and open was accepted")
	}
}

func TestSecretRejectsOversizeAndControlCharacters(t *testing.T) {
	t.Run("oversize", func(t *testing.T) {
		directory := secureSecretTestDirectory(t)
		path := writeSecretTestFile(t, directory, "secret", strings.Repeat("x", maxSecretFileBytes+1), 0o600)
		if _, err := secret("file://" + path).load(); err == nil {
			t.Fatal("oversized secret was accepted")
		}
	})

	values := map[string]string{
		"NUL":               "visible\x00hidden",
		"tab":               "visible\thidden",
		"interior newline":  "visible\nhidden",
		"multiple newlines": "visible\n\n",
	}
	for name, value := range values {
		t.Run(name, func(t *testing.T) {
			directory := secureSecretTestDirectory(t)
			path := writeSecretTestFile(t, directory, "secret", value, 0o600)
			_, err := secret("file://" + path).load()
			if err == nil {
				t.Fatal("secret containing control characters was accepted")
			}
			if strings.Contains(err.Error(), "visible") || strings.Contains(err.Error(), "hidden") {
				t.Fatalf("error disclosed secret content: %v", err)
			}
		})
	}
}

func TestNewServiceRejectsEmptyRequiredSecretFile(t *testing.T) {
	directory := secureSecretTestDirectory(t)
	empty := writeSecretTestFile(t, directory, "empty-secret", "", 0o600)
	base := func(t *testing.T) *config {
		return validServiceConfig(t)
	}
	t.Run("app secret", func(t *testing.T) {
		cfg := base(t)
		cfg.Feishu.AppSecret = secret("file://" + empty)
		if _, err := newService(cfg); err == nil || !strings.Contains(err.Error(), "app secret resolved") {
			t.Fatalf("newService error = %v", err)
		}
	})
	t.Run("model api key", func(t *testing.T) {
		cfg := base(t)
		cfg.Model.APIKey = secret("file://" + empty)
		if _, err := newService(cfg); err == nil || !strings.Contains(err.Error(), "api key resolved") {
			t.Fatalf("newService error = %v", err)
		}
	})
}

func TestNewServiceRejectsEnvironmentRequiredSecrets(t *testing.T) {
	const sensitiveValue = "do-not-disclose-required-secret"
	t.Setenv("P1F_TEST_REQUIRED_SECRET", sensitiveValue)
	for _, field := range []string{"app secret", "model api key"} {
		t.Run(field, func(t *testing.T) {
			cfg := validServiceConfig(t)
			if field == "app secret" {
				cfg.Feishu.AppSecret = secret("env://P1F_TEST_REQUIRED_SECRET")
			} else {
				cfg.Model.APIKey = secret("env://P1F_TEST_REQUIRED_SECRET")
			}
			_, err := newService(cfg)
			if err == nil {
				t.Fatalf("environment-backed %s was accepted", field)
			}
			if strings.Contains(err.Error(), sensitiveValue) {
				t.Fatalf("error disclosed %s: %v", field, err)
			}
		})
	}
}

func TestNewServiceResolvesCustomHeaderSecretFiles(t *testing.T) {
	directory := secureSecretTestDirectory(t)
	filePath := writeSecretTestFile(t, directory, "direct-header", "file-value\n", 0o600)
	writeSecretTestFile(t, directory, "headers/relative-header", "file-env-value\n", 0o400)
	t.Setenv("P1F_TEST_HEADER_DIR", directory)

	cfg := validServiceConfig(t)
	cfg.Model.CustomHeaders = map[string]secret{
		"X-File":     secret("file://" + filePath),
		"X-File-Env": secret("file-env://P1F_TEST_HEADER_DIR/headers/relative-header"),
	}

	svc, err := newService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"X-File": "file-value", "X-File-Env": "file-env-value"}
	if len(svc.model.customHeaders) != len(want) {
		t.Fatalf("custom header count = %d", len(svc.model.customHeaders))
	}
	for key, value := range want {
		if got := svc.model.customHeaders[key]; got != value {
			t.Fatalf("custom header %q = %q, want %q", key, got, value)
		}
	}
}

func TestNewServiceRejectsInlineCustomHeadersWithoutDisclosure(t *testing.T) {
	const sensitiveValue = "do-not-disclose-this-custom-header"
	t.Setenv("P1F_TEST_HEADER_SECRET", sensitiveValue)
	for name, reference := range map[string]secret{
		"plain text":  secret(sensitiveValue),
		"environment": secret("env://P1F_TEST_HEADER_SECRET"),
	} {
		t.Run(name, func(t *testing.T) {
			cfg := validServiceConfig(t)
			cfg.Model.CustomHeaders = map[string]secret{"Authorization-Extra": reference}
			_, err := newService(cfg)
			if err == nil {
				t.Fatal("inline custom header was accepted")
			}
			if strings.Contains(err.Error(), sensitiveValue) {
				t.Fatalf("error disclosed custom header value: %v", err)
			}
		})
	}
}

func TestNewServiceRejectsResolvedCustomHeaderTotalWithoutDisclosure(t *testing.T) {
	const sensitiveValue = "resolved-header-secret-value"
	directory := secureSecretTestDirectory(t)
	first := writeSecretTestFile(t, directory, "headers/first", strings.Repeat(sensitiveValue, 1800), 0o600)
	second := writeSecretTestFile(t, directory, "headers/second", strings.Repeat(sensitiveValue, 1800), 0o600)
	cfg := validServiceConfig(t)
	cfg.Model.CustomHeaders = map[string]secret{
		"X-First":  secret("file://" + first),
		"X-Second": secret("file://" + second),
	}
	_, err := newService(cfg)
	if err == nil || !strings.Contains(err.Error(), "resolved bytes") {
		t.Fatalf("resolved custom header total error = %v", err)
	}
	if strings.Contains(err.Error(), sensitiveValue) {
		t.Fatalf("error disclosed resolved custom header value: %v", err)
	}
}

func TestRouteFeishuMessageDecodesMentionOpenID(t *testing.T) {
	payload := []byte(`{
  "event": {
    "sender": {"sender_id": {"open_id": "sender-open-id"}},
    "message": {
      "message_id": "message-id",
      "message_type": "text",
      "chat_type": "group",
      "chat_id": "chat-id",
      "content": "{\"text\":\"@_user_1 ping\"}",
      "mentions": [{"key": "@_user_1", "id": {"open_id": "bot-open-id"}}]
    }
  }
}`)
	var event feishuEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		t.Fatal(err)
	}
	message, ok := routeFeishuMessage(event, "bot-open-id")
	if !ok {
		t.Fatal("group mention was not routed")
	}
	if message.text != "ping" || message.sessionKey != "group:chat-id" || message.messageID != "message-id" {
		t.Fatalf("routed message = %#v", message)
	}
}

func privateTextPayload(messageID string) []byte {
	return privateTextPayloadWithText(messageID, "hello")
}

func privateTextPayloadWithText(messageID, text string) []byte {
	content, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		panic(err)
	}
	payload, err := json.Marshal(map[string]any{
		"header": map[string]any{"event_type": "im.message.receive_v1"},
		"event": map[string]any{
			"sender": map[string]any{"sender_id": map[string]any{"open_id": "sender"}},
			"message": map[string]any{
				"message_id": messageID, "message_type": "text", "chat_type": "p2p",
				"chat_id": "chat", "content": string(content),
			},
		},
	})
	if err != nil {
		panic(err)
	}
	return payload
}

func newTestOutbox(t *testing.T) *diskOutbox {
	t.Helper()
	outbox, err := newDiskOutbox(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return outbox
}

func testRoutedMessage(messageID, text string) routedMessage {
	return routedMessage{
		messageID: messageID, chatID: "chat", sessionKey: "p2p:sender", text: text,
	}
}

func TestDiskOutboxPersistsAtomicallyAndRejectsChangedDuplicate(t *testing.T) {
	outbox := newTestOutbox(t)
	message := testRoutedMessage("message-id", "hello")
	entry, duplicate, err := outbox.persistReceived(message)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate || entry.State != outboxReceived || string(entry.Text) != "hello" {
		t.Fatalf("persisted entry = %#v duplicate=%v", entry, duplicate)
	}
	entries, err := os.ReadDir(outbox.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != outboxFileName(message.messageID) {
		t.Fatalf("outbox directory entries = %#v", entries)
	}
	info, err := os.Stat(filepath.Join(outbox.dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || stat.Nlink != 1 {
		t.Fatalf("unsafe persisted file: mode=%v stat=%#v", info.Mode(), stat)
	}
	if _, duplicate, err := outbox.persistReceived(message); err != nil || !duplicate {
		t.Fatalf("identical duplicate = duplicate:%v error:%v", duplicate, err)
	}
	changed := message
	changed.text = "changed"
	if _, _, err := outbox.persistReceived(changed); err == nil {
		t.Fatal("changed duplicate content was accepted")
	}
}

func TestDiskOutboxEnforcesItemAndByteLimits(t *testing.T) {
	if maxOutboxEntries != 16 || maxOutboxBytes != 192*1024 || maxOutboxEntryBytes != 64*1024 ||
		maxDeliveredEntries != 64 || maxDeliveredBytes != 32*1024 ||
		maxPersistentOutboxBytes != 128*1024 || maxPeakOutboxBytes != 192*1024 {
		t.Fatalf("production limits changed: active_entries=%d active_bytes=%d entry=%d delivered_entries=%d delivered_bytes=%d persistent=%d peak=%d",
			maxOutboxEntries, maxOutboxBytes, maxOutboxEntryBytes,
			maxDeliveredEntries, maxDeliveredBytes, maxPersistentOutboxBytes, maxPeakOutboxBytes)
	}
	t.Run("item count", func(t *testing.T) {
		outbox, err := newDiskOutboxWithLimits(
			t.TempDir(), 1, 2*maxOutboxEntryBytes, maxOutboxEntryBytes,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := outbox.persistReceived(testRoutedMessage("one", "x")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := outbox.persistReceived(testRoutedMessage("two", "x")); !errors.Is(err, errOutboxFull) {
			t.Fatalf("second entry error = %v, want outbox full", err)
		}
	})
	t.Run("total bytes", func(t *testing.T) {
		now := time.Now()
		entry := outboxEntry{
			Version: outboxVersion, State: outboxReceived, Order: 1,
			MessageID: "one", ChatID: "chat", SessionKey: "p2p:sender", Text: []byte("x"),
			RequestReceivedAt: now.UnixNano(), RequestExpiresAt: now.Add(activeRequestTTL).UnixNano(),
		}
		data, err := marshalOutboxEntry(entry, maxOutboxEntryBytes)
		if err != nil {
			t.Fatal(err)
		}
		charge, err := outboxEntryCharge(entry, int64(len(data)), maxOutboxEntryBytes)
		if err != nil {
			t.Fatal(err)
		}
		limit := maxOutboxEntryBytes + charge + 1
		outbox, err := newDiskOutboxWithLimits(t.TempDir(), 10, limit, maxOutboxEntryBytes)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := outbox.persistReceived(testRoutedMessage("one", "x")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := outbox.persistReceived(testRoutedMessage("two", "x")); !errors.Is(err, errOutboxFull) {
			t.Fatalf("byte overflow error = %v, want outbox full", err)
		}
		count, size := outbox.stats()
		if count != 1 || size > limit {
			t.Fatalf("outbox stats after rejection = count:%d bytes:%d limit:%d", count, size, limit)
		}
	})
	t.Run("combined persistent bytes", func(t *testing.T) {
		stateDir := t.TempDir()
		outbox, err := newDiskOutboxWithStorageLimits(
			stateDir, 4, 2*maxOutboxEntryBytes, maxOutboxEntryBytes,
			4, 4*maxDeliveredTombstoneBytes, 2*maxOutboxEntryBytes,
			time.Hour, time.Now,
		)
		if err != nil {
			t.Fatal(err)
		}
		message := testRoutedMessage("delivered-first", "hello")
		if _, _, err := outbox.persistReceived(message); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.markAnswered(message.messageID, "reply", false); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.markDelivered(message.messageID, messageUUID(message.messageID)); err != nil {
			t.Fatal(err)
		}
		deliveredSize := outbox.records[message.messageID].size
		outbox.maxPersistentBytes = deliveredSize
		if _, _, err := outbox.persistReceived(testRoutedMessage("active-overflow", "hello")); !errors.Is(err, errOutboxStorageFull) {
			t.Fatalf("combined overflow error = %v, want persistent storage full", err)
		}
		if count, size := outbox.stats(); count != 0 || size != 0 {
			t.Fatalf("rejected active entry changed stats: count=%d bytes=%d", count, size)
		}
		if count, size := outbox.deliveredStats(); count != 1 || size != deliveredSize {
			t.Fatalf("rejected active entry changed tombstone stats: count=%d bytes=%d", count, size)
		}
		if _, err := newDiskOutboxWithStorageLimits(
			stateDir, 4, 2*maxOutboxEntryBytes, maxOutboxEntryBytes,
			4, 4*maxDeliveredTombstoneBytes, deliveredSize-1,
			time.Hour, time.Now,
		); !errors.Is(err, errOutboxStorageFull) {
			t.Fatalf("recovery overflow error = %v, want persistent storage full", err)
		}
	})
}

func TestSetupLoggingUsesStderrWithoutPersistentLog(t *testing.T) {
	stateDir := t.TempDir()
	previous := log.Writer()
	closeLog, err := setupLogging(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer log.SetOutput(previous)
	if log.Writer() != os.Stderr {
		t.Fatalf("runtime log writer = %T, want stderr", log.Writer())
	}
	closeLog()
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("ordinary logging created persistent state files: %#v", entries)
	}
}

func TestDiskOutboxRejectsUnsafeFiles(t *testing.T) {
	validMessage := testRoutedMessage("message-id", "hello")
	tests := []struct {
		name  string
		setup func(*testing.T, string, *diskOutbox)
	}{
		{
			name: "unknown JSON field",
			setup: func(t *testing.T, _ string, outbox *diskOutbox) {
				path := filepath.Join(outbox.dir, outboxFileName("unknown-json"))
				data := []byte(`{"version":1,"state":"received","order":1,"message_id":"unknown-json","chat_id":"chat","session_key":"p2p:sender","text":"eA==","unknown":true}`)
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unknown file",
			setup: func(t *testing.T, _ string, outbox *diskOutbox) {
				if err := os.WriteFile(filepath.Join(outbox.dir, "unknown.json"), []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symbolic link",
			setup: func(t *testing.T, stateDir string, outbox *diskOutbox) {
				target := filepath.Join(stateDir, "target")
				if err := os.WriteFile(target, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(outbox.dir, outboxFileName("symlink"))); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "wide permissions",
			setup: func(t *testing.T, _ string, outbox *diskOutbox) {
				if _, _, err := outbox.persistReceived(validMessage); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Join(outbox.dir, outboxFileName(validMessage.messageID)), 0644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "multiple hard links",
			setup: func(t *testing.T, _ string, outbox *diskOutbox) {
				if _, _, err := outbox.persistReceived(validMessage); err != nil {
					t.Fatal(err)
				}
				source := filepath.Join(outbox.dir, outboxFileName(validMessage.messageID))
				if err := os.Link(source, filepath.Join(outbox.dir, outboxFileName("hard-link"))); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "oversized file",
			setup: func(t *testing.T, _ string, outbox *diskOutbox) {
				path := filepath.Join(outbox.dir, outboxFileName("oversized"))
				if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, maxOutboxEntryBytes+1), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stateDir := t.TempDir()
			outbox, err := newDiskOutbox(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			test.setup(t, stateDir, outbox)
			if _, err := newDiskOutbox(stateDir); err == nil {
				t.Fatal("unsafe outbox contents were accepted")
			}
		})
	}
}

func TestDiskOutboxCleansSafeStaleTempFile(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	tempName := ".tmp-" + strings.TrimSuffix(outboxFileName("stale"), ".json") + "-partial"
	if err := os.WriteFile(filepath.Join(outbox.dir, tempName), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := newDiskOutbox(stateDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(outbox.dir, tempName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale temp still exists: %v", err)
	}
}

func TestDiskOutboxReceivedReservationFitsMaximumAnswer(t *testing.T) {
	outbox := newTestOutbox(t)
	if _, _, err := outbox.persistReceived(testRoutedMessage("max-answer", strings.Repeat("u", maxIncomingTextBytes))); err != nil {
		t.Fatal(err)
	}
	answer := strings.Repeat("a", maxFinalTextBytes)
	entry, err := outbox.markAnswered("max-answer", answer, true)
	if err != nil {
		t.Fatal(err)
	}
	if entry.State != outboxAnswered || len(entry.Answer) != maxFinalTextBytes {
		t.Fatalf("maximum answered entry = %#v", entry)
	}
	_, size := outbox.stats()
	if size > maxOutboxBytes-maxOutboxEntryBytes {
		t.Fatalf("committed outbox size = %d", size)
	}
}

func TestDeliveredTombstoneTTLRecoveryAndNoBody(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Unix(1_000, 0)
	clock := func() time.Time { return now }
	newStore := func() *diskOutbox {
		outbox, err := newDiskOutboxWithAllLimits(
			stateDir, 4, 2*maxOutboxEntryBytes, maxOutboxEntryBytes,
			4, 4*maxDeliveredTombstoneBytes, time.Second, clock,
		)
		if err != nil {
			t.Fatal(err)
		}
		return outbox
	}
	outbox := newStore()
	message := testRoutedMessage("ttl-message", "private request body")
	if _, _, err := outbox.persistReceived(message); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.markAnswered(message.messageID, "private model reply", true); err != nil {
		t.Fatal(err)
	}
	if created, err := outbox.markDelivered(message.messageID, messageUUID(message.messageID)); err != nil || !created {
		t.Fatalf("mark delivered: created=%v err=%v", created, err)
	}
	data, err := os.ReadFile(filepath.Join(outbox.dir, outboxFileName(message.messageID)))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"private request body", "private model reply", "p2p:sender", `"chat_id"`} {
		if bytes.Contains(data, []byte(forbidden)) {
			t.Fatalf("delivered tombstone persisted forbidden content %q: %s", forbidden, data)
		}
	}
	entry, found, err := outbox.delivered(message.messageID)
	if err != nil || !found {
		t.Fatalf("load delivered tombstone: found=%v entry=%#v err=%v", found, entry, err)
	}
	if entry.ReplyUUID != messageUUID(message.messageID) || entry.ACKStatus != p1fws.ACKPending {
		t.Fatalf("delivered binding = %#v", entry)
	}

	now = now.Add(time.Second)
	reopened := newStore()
	if _, found, err := reopened.delivered(message.messageID); err != nil || found {
		t.Fatalf("expired delivered tombstone: found=%v err=%v", found, err)
	}
	if count, size := reopened.deliveredStats(); count != 0 || size != 0 {
		t.Fatalf("expired tombstone stats = count:%d bytes:%d", count, size)
	}
	if _, err := os.Lstat(filepath.Join(reopened.dir, outboxFileName(message.messageID))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired tombstone file still exists: %v", err)
	}
}

func TestDeliveredTombstoneCapacityBoundaryAndCorruption(t *testing.T) {
	t.Run("entry capacity", func(t *testing.T) {
		outbox, err := newDiskOutboxWithAllLimits(
			t.TempDir(), 4, 2*maxOutboxEntryBytes, maxOutboxEntryBytes,
			1, 2*maxDeliveredTombstoneBytes, time.Hour, time.Now,
		)
		if err != nil {
			t.Fatal(err)
		}
		if err := outbox.reserveDeliveredCapacity(); err != nil {
			t.Fatal(err)
		}
		message := testRoutedMessage("capacity-one", "hello")
		if _, _, err := outbox.persistReceived(message); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.markAnswered(message.messageID, "reply", false); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.markDelivered(message.messageID, messageUUID(message.messageID)); err != nil {
			t.Fatal(err)
		}
		if err := outbox.reserveDeliveredCapacity(); !errors.Is(err, errDeliveredFull) {
			t.Fatalf("capacity error = %v", err)
		}
	})

	t.Run("tombstone replacement uses projected bytes", func(t *testing.T) {
		outbox, err := newDiskOutboxWithAllLimits(
			t.TempDir(), 4, 2*maxOutboxEntryBytes, maxOutboxEntryBytes,
			4, 4*maxDeliveredTombstoneBytes, time.Hour, time.Now,
		)
		if err != nil {
			t.Fatal(err)
		}
		message := testRoutedMessage("capacity-replacement", "hello")
		if _, _, err := outbox.persistReceived(message); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.markAnswered(message.messageID, "reply", false); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.markDelivered(message.messageID, messageUUID(message.messageID)); err != nil {
			t.Fatal(err)
		}
		outbox.maxDeliveredBytes = outbox.records[message.messageID].size
		found, err := outbox.markACK(message.messageID, messageUUID(message.messageID), p1fws.ACKFailed)
		if err != nil || !found {
			t.Fatalf("replace tombstone at byte limit: found=%v err=%v", found, err)
		}
	})

	t.Run("corrupt recovered state", func(t *testing.T) {
		stateDir := t.TempDir()
		outbox, err := newDiskOutbox(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		message := testRoutedMessage("corrupt-tombstone", "hello")
		if _, _, err := outbox.persistReceived(message); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.markAnswered(message.messageID, "reply", false); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.markDelivered(message.messageID, messageUUID(message.messageID)); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(outbox.dir, outboxFileName(message.messageID))
		if err := os.WriteFile(path, []byte(`{"version":1,"state":"delivered"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := newDiskOutbox(stateDir); err == nil {
			t.Fatal("corrupt delivered tombstone was accepted")
		}
	})
}

func newOutboxTestService(
	t *testing.T,
	outbox *diskOutbox,
	modelTransport, feishuTransport http.RoundTripper,
) *service {
	t.Helper()
	if modelTransport == nil {
		modelTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(
					`{"choices":[{"message":{"role":"assistant","content":"model reply"}}]}`)),
			}, nil
		})
	}
	if feishuTransport == nil {
		feishuTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
			}, nil
		})
	}
	cfg := &config{}
	cfg.Model.TimeoutSecs = 1
	return &service{
		cfg: cfg, ctx: context.Background(), botOpenID: "bot",
		model: &openAIClient{
			endpoint: "https://model.invalid/chat/completions", model: "test",
			httpClient: &http.Client{Transport: modelTransport},
		},
		sessions: newSessionStore(8), executor: newSessionExecutor(), deduper: newMessageDeduper(),
		outbox: outbox, http: &http.Client{Transport: feishuTransport},
		token: "tenant-token", tokenTill: time.Now().Add(time.Hour),
	}
}

func shutdownOutboxService(t *testing.T, svc *service) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := svc.executor.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestDisabledModeUsesDurableReplyWithoutModelOrHistory(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{name: "ping", text: "/ping", want: disabledPingReply},
		{name: "status", text: "hello", want: disabledModelReply},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			previousLog := log.Writer()
			var runtimeLog bytes.Buffer
			log.SetOutput(&runtimeLog)
			defer log.SetOutput(previousLog)
			outbox := newTestOutbox(t)
			var modelCalls atomic.Int32
			modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				modelCalls.Add(1)
				return nil, errors.New("disabled mode must not call the model")
			})
			sentText := make(chan string, 1)
			feishuTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var body map[string]string
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					return nil, err
				}
				var content map[string]string
				if err := json.Unmarshal([]byte(body["content"]), &content); err != nil {
					return nil, err
				}
				sentText <- content["text"]
				return &http.Response{
					StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
					Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
				}, nil
			})
			svc := newOutboxTestService(t, outbox, modelTransport, feishuTransport)
			svc.cfg.Model.Mode = modelModeDisabled
			svc.model = nil

			binding, err := svc.handlePayloadDelivery(
				context.Background(), privateTextPayloadWithText("disabled-"+test.name, test.text),
			)
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(3 * time.Second)
			var entry outboxEntry
			for {
				var found bool
				entry, found, err = outbox.delivered(binding.MessageID)
				if err != nil {
					t.Fatal(err)
				}
				if found {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("disabled reply was not durably delivered")
				}
				time.Sleep(time.Millisecond)
			}
			shutdownOutboxService(t, svc)
			select {
			case got := <-sentText:
				if got != test.want {
					t.Fatalf("sent reply = %q, want %q", got, test.want)
				}
			default:
				t.Fatal("disabled reply was not sent")
			}
			if entry.PersistHistory {
				t.Fatal("disabled reply requested history persistence")
			}
			if modelCalls.Load() != 0 {
				t.Fatalf("disabled model calls = %d", modelCalls.Load())
			}
			svc.sessions.mu.Lock()
			sessionCount := len(svc.sessions.sessions)
			svc.sessions.mu.Unlock()
			if sessionCount != 0 {
				t.Fatalf("disabled session history count = %d", sessionCount)
			}
			if strings.Contains(runtimeLog.String(), test.text) {
				t.Fatalf("disabled runtime log leaked incoming message body: %q", runtimeLog.String())
			}
		})
	}
}

func TestStreamingOutboxShowsReceivedCardAndPatchesFinalReply(t *testing.T) {
	outbox := newTestOutbox(t)
	modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Request:    req,
			Body: io.NopCloser(strings.NewReader(
				"data: {\"choices\":[{\"delta\":{\"content\":\"stream \"}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{\"content\":\"reply\"}}]}\n\n" +
					"data: [DONE]\n\n")),
		}, nil
	})
	var reactionCalls, cardCreates, textCreates atomic.Int32
	var patchMu sync.Mutex
	var patchedCards []string
	feishuTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		response := `{"code":0}`
		switch {
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/reactions"):
			reactionCalls.Add(1)
			response = `{"code":0,"data":{"reaction_id":"reaction-1"}}`
		case req.Method == http.MethodPost && req.URL.Path == "/open-apis/im/v1/messages":
			var body map[string]string
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			if body["msg_type"] == "interactive" {
				cardCreates.Add(1)
				response = `{"code":0,"data":{"message_id":"placeholder-message"}}`
			} else {
				textCreates.Add(1)
			}
		case req.Method == http.MethodPatch && strings.HasSuffix(req.URL.Path, "/placeholder-message"):
			var body map[string]string
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			patchMu.Lock()
			patchedCards = append(patchedCards, body["content"])
			patchMu.Unlock()
		default:
			return nil, fmt.Errorf("unexpected Feishu request: %s %s", req.Method, req.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(response)),
		}, nil
	})
	svc := newOutboxTestService(t, outbox, modelTransport, feishuTransport)
	svc.model.stream = true
	svc.cfg.Model.Stream = true
	svc.cfg.Model.StreamUpdateMillis = 500
	svc.cfg.Feishu.ThinkingText = "👀 已读，正在思考…"
	svc.cfg.Feishu.ReactionEmoji = "THUMBSUP"

	binding, err := svc.handlePayloadDelivery(
		context.Background(), privateTextPayloadWithText("stream-ui", "hello"),
	)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, found, loadErr := outbox.delivered(binding.MessageID)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("streaming reply was not durably delivered")
		}
		time.Sleep(time.Millisecond)
	}
	shutdownOutboxService(t, svc)
	if reactionCalls.Load() != 1 || cardCreates.Load() != 1 || textCreates.Load() != 0 {
		t.Fatalf("reaction=%d cards=%d texts=%d", reactionCalls.Load(), cardCreates.Load(), textCreates.Load())
	}
	patchMu.Lock()
	defer patchMu.Unlock()
	if len(patchedCards) < 2 {
		t.Fatalf("patched cards = %d, want progress and final updates", len(patchedCards))
	}
	if !strings.Contains(patchedCards[0], "stream") ||
		!strings.Contains(patchedCards[len(patchedCards)-1], "stream reply") ||
		strings.Contains(patchedCards[len(patchedCards)-1], "▌") {
		t.Fatalf("unexpected patched cards: %#v", patchedCards)
	}
}

func TestStreamUXFallsBackToTextWhenThinkingCardIsUnavailable(t *testing.T) {
	var reactionCalls, cardCalls, textCalls atomic.Int32
	cfg := &config{}
	cfg.Model.TimeoutSecs = 1
	cfg.Model.StreamUpdateMillis = 500
	cfg.Feishu.ThinkingText = "正在思考"
	cfg.Feishu.ReactionEmoji = "THUMBSUP"
	svc := &service{
		cfg: cfg, ctx: context.Background(), token: "tenant-token",
		tokenTill: time.Now().Add(time.Hour),
		http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			status := http.StatusOK
			body := `{"code":0}`
			switch {
			case strings.HasSuffix(req.URL.Path, "/reactions"):
				reactionCalls.Add(1)
			case req.Method == http.MethodPost && req.URL.Path == "/open-apis/im/v1/messages":
				var request map[string]string
				if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
					return nil, err
				}
				if request["msg_type"] == "interactive" {
					cardCalls.Add(1)
					status = http.StatusBadRequest
					body = `{"code":230001,"msg":"card unavailable"}`
				} else {
					textCalls.Add(1)
				}
			default:
				return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL.String())
			}
			return &http.Response{
				StatusCode: status, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
	}
	ux := svc.beginStreamUX(context.Background(), "chat-id", "message-id")
	if ux.placeholderID != "" {
		t.Fatalf("unexpected placeholder ID %q", ux.placeholderID)
	}
	if err := ux.finish(context.Background(), "chat-id", "message-id", "final reply"); err != nil {
		t.Fatal(err)
	}
	if reactionCalls.Load() != 1 || cardCalls.Load() != 1 || textCalls.Load() != 1 {
		t.Fatalf("reaction=%d card=%d text=%d", reactionCalls.Load(), cardCalls.Load(), textCalls.Load())
	}
}

func TestACKFailureRestartRedeliveryUsesDeliveredTombstone(t *testing.T) {
	stateDir := t.TempDir()
	firstOutbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var modelCalls atomic.Int32
	var sendCalls atomic.Int32
	modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		modelCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(
				`{"choices":[{"message":{"role":"assistant","content":"durable reply"}}]}`)),
		}, nil
	})
	feishuTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sendCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
		}, nil
	})
	first := newOutboxTestService(t, firstOutbox, modelTransport, feishuTransport)
	binding, err := first.handlePayloadDelivery(context.Background(), privateTextPayload("restart-redelivery"))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.observeACK(binding, p1fws.ACKPending); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, found, loadErr := firstOutbox.delivered(binding.MessageID)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reply was not converted to a delivered tombstone")
		}
		time.Sleep(time.Millisecond)
	}
	if err := first.observeACK(binding, p1fws.ACKFailed); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, first)
	entry, found, err := firstOutbox.delivered(binding.MessageID)
	if err != nil || !found || entry.ACKStatus != p1fws.ACKFailed {
		t.Fatalf("failed ACK tombstone: found=%v entry=%#v err=%v", found, entry, err)
	}

	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	second := newOutboxTestService(t, reopened,
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			modelCalls.Add(1)
			return nil, errors.New("model must not run for delivered redelivery")
		}),
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			sendCalls.Add(1)
			return nil, errors.New("reply must not be sent again")
		}),
	)
	replayedBinding, err := second.handlePayloadDelivery(
		context.Background(), privateTextPayload("restart-redelivery"),
	)
	if err != nil || replayedBinding != binding {
		t.Fatalf("restart redelivery binding=%#v err=%v", replayedBinding, err)
	}
	if err := second.observeACK(replayedBinding, p1fws.ACKPending); err != nil {
		t.Fatal(err)
	}
	if err := second.observeACK(replayedBinding, p1fws.ACKSucceeded); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, second)
	if modelCalls.Load() != 1 || sendCalls.Load() != 1 {
		t.Fatalf("restart redelivery model=%d send=%d", modelCalls.Load(), sendCalls.Load())
	}
	second.sessions.mu.Lock()
	secondSessionCount := len(second.sessions.sessions)
	secondHistoryBytes := second.sessions.usedHistoryBytes
	second.sessions.mu.Unlock()
	if secondSessionCount != 0 || secondHistoryBytes != 0 {
		t.Fatalf("restart redelivery polluted history: sessions=%d bytes=%d",
			secondSessionCount, secondHistoryBytes)
	}
	entry, found, err = reopened.delivered(binding.MessageID)
	if err != nil || !found || entry.ACKStatus != p1fws.ACKSucceeded {
		t.Fatalf("successful replay ACK tombstone: found=%v entry=%#v err=%v", found, entry, err)
	}
}

func TestHandlePayloadACKsOnlyAfterReceivedPersistence(t *testing.T) {
	outbox := newTestOutbox(t)
	svc := newOutboxTestService(t, outbox, nil, nil)
	root, cancel := context.WithCancel(context.Background())
	svc.ctx = root
	block := make(chan struct{})
	started := make(chan struct{}, maxConcurrentAnswers)
	for index := 0; index < maxConcurrentAnswers; index++ {
		if !svc.executor.submit(fmt.Sprintf("block-%d", index), func() {
			started <- struct{}{}
			<-block
		}) {
			t.Fatalf("blocking task %d was rejected", index)
		}
	}
	for range maxConcurrentAnswers {
		<-started
	}
	if err := svc.handlePayload(context.Background(), privateTextPayload("persist-before-ack")); err != nil {
		t.Fatal(err)
	}
	entry, err := outbox.load("persist-before-ack")
	if err != nil {
		t.Fatal(err)
	}
	if entry.State != outboxReceived || string(entry.Text) != "hello" {
		t.Fatalf("persisted entry before ACK = %#v", entry)
	}
	cancel()
	close(block)
	shutdownOutboxService(t, svc)
	entry, err = outbox.load("persist-before-ack")
	if err != nil || (entry.State != outboxReceived && entry.State != outboxAnswered) {
		t.Fatalf("unfinished persisted entry = %#v, %v", entry, err)
	}
}

func TestHandlePayloadConcurrentDuplicateIsIdempotent(t *testing.T) {
	var modelCalls atomic.Int32
	var sendCalls atomic.Int32
	modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		modelCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(
				`{"choices":[{"message":{"role":"assistant","content":"reply"}}]}`)),
		}, nil
	})
	feishuTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sendCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
		}, nil
	})
	outbox := newTestOutbox(t)
	svc := newOutboxTestService(t, outbox, modelTransport, feishuTransport)
	payload := privateTextPayload("concurrent-duplicate")
	start := make(chan struct{})
	errorsSeen := make(chan error, 8)
	for range 8 {
		go func() {
			<-start
			errorsSeen <- svc.handlePayload(context.Background(), payload)
		}()
	}
	close(start)
	for range 8 {
		if err := <-errorsSeen; err != nil {
			t.Fatal(err)
		}
	}
	shutdownOutboxService(t, svc)
	if modelCalls.Load() != 1 || sendCalls.Load() != 1 {
		t.Fatalf("model calls=%d send calls=%d", modelCalls.Load(), sendCalls.Load())
	}
	if count, size := outbox.stats(); count != 0 || size != 0 {
		t.Fatalf("delivered duplicate left outbox count=%d bytes=%d", count, size)
	}
}

func TestOutboxModelActionUsesHWServiceAndPersistsOnlyBoundResult(t *testing.T) {
	modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(
				`{"choices":[{"message":{"role":"assistant","content":"P1F_ACTION:camera-inspect-bounded"}}]}`)),
		}, nil
	})
	var sentText string
	feishuTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body map[string]string
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		var content map[string]string
		if err := json.Unmarshal([]byte(body["content"]), &content); err != nil {
			return nil, err
		}
		sentText = content["text"]
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
		}, nil
	})
	outbox := newTestOutbox(t)
	svc := newOutboxTestService(t, outbox, modelTransport, feishuTransport)
	svc.cfg.Hardware.ActionTimeoutMillis = 1000
	fake := &fakeHardwareActionClient{result: hardwareActionResult{
		OK: true, Service: "p1f-hwsvc", ActionProtocolVersion: 1,
		Action: "camera-inspect-bounded", Status: "completed", Reason: "ok",
		Generation: 1, CameraState: "cold", CameraConfigured: true,
		Frames: 16, Width: 640, Height: 352,
	}}
	svc.hwsvc = fake
	if err := svc.handlePayload(context.Background(), privateTextPayload("semantic-action")); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, svc)
	if fake.calls != 1 || fake.messageID != "semantic-action" ||
		fake.action != "camera-inspect-bounded" {
		t.Fatalf("hardware calls=%d message=%q action=%q",
			fake.calls, fake.messageID, fake.action)
	}
	if !strings.Contains(sentText, "640×352") || strings.Contains(sentText, actionDirectivePrefix) {
		t.Fatalf("sent text=%q", sentText)
	}
	if count, size := outbox.stats(); count != 0 || size != 0 {
		t.Fatalf("delivered action left outbox count=%d bytes=%d", count, size)
	}
	history := svc.sessions.sessions["p2p:sender"]
	if history == nil || len(history.messages) != 2 ||
		strings.Contains(history.messages[1].Content, actionDirectivePrefix) ||
		history.messages[1].Content != sentText {
		t.Fatalf("action history=%#v sent=%q", history, sentText)
	}
}

func TestDurableCompanionActionTransitionsSurviveRestart(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	message := testRoutedMessage("durable-action", "look")
	entry, _, err := outbox.persistReceived(message)
	if err != nil || companionStateForEntry(entry) != companionInterpreting {
		t.Fatalf("received state=%q err=%v", companionStateForEntry(entry), err)
	}
	entry, err = outbox.markActionIntent(message.messageID, "camera-status")
	if err != nil || companionStateForEntry(entry) != companionActing {
		t.Fatalf("intent state=%q err=%v", companionStateForEntry(entry), err)
	}
	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	entry, err = reopened.load(message.messageID)
	if err != nil || companionStateForEntry(entry) != companionActing ||
		entry.Action.RequestID != hardwareActionRequestID(message.messageID) {
		t.Fatalf("reopened intent=%+v state=%q err=%v", entry.Action, companionStateForEntry(entry), err)
	}
	result := hardwareActionResult{
		OK: true, Service: "p1f-hwsvc", ActionProtocolVersion: actionProtocolVersion,
		RequestID: entry.Action.RequestID, Action: entry.Action.Action,
		Status: "completed", Reason: "ok", Generation: 4, CameraState: "cold",
		CameraConfigured: true,
	}
	entry, err = reopened.markActionResult(message.messageID, result)
	if err != nil || companionStateForEntry(entry) != companionResponding {
		t.Fatalf("result state=%q err=%v", companionStateForEntry(entry), err)
	}
	reopenedAgain, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	entry, err = reopenedAgain.load(message.messageID)
	if err != nil || entry.Action == nil || entry.Action.Result == nil || *entry.Action.Result != result {
		t.Fatalf("reopened result=%+v err=%v", entry.Action, err)
	}
	entry, err = reopenedAgain.markAnswered(message.messageID, renderHardwareActionResult(result), true)
	if err != nil || companionStateForEntry(entry) != companionResponding {
		t.Fatalf("answered state=%q err=%v", companionStateForEntry(entry), err)
	}
}

func TestRecoverDurableActionIntentSkipsModelAndExecutesOnce(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	message := testRoutedMessage("recover-action-intent", "inspect")
	if _, _, err := outbox.persistReceived(message); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.markActionIntent(message.messageID, "camera-inspect-bounded"); err != nil {
		t.Fatal(err)
	}
	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var modelCalls atomic.Int32
	modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		modelCalls.Add(1)
		return nil, errors.New("model must not be called for durable action recovery")
	})
	svc := newOutboxTestService(t, reopened, modelTransport, nil)
	fake := &fakeHardwareActionClient{result: hardwareActionResult{
		OK: true, Service: "p1f-hwsvc", ActionProtocolVersion: actionProtocolVersion,
		Status: "completed", Reason: "ok", Generation: 2, CameraState: "cold",
		CameraConfigured: true, Frames: 16, Width: 640, Height: 352,
	}}
	svc.hwsvc = fake
	if err := svc.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, svc)
	if modelCalls.Load() != 0 || fake.calls != 1 || fake.messageID != message.messageID {
		t.Fatalf("model calls=%d hardware calls=%d message=%q",
			modelCalls.Load(), fake.calls, fake.messageID)
	}
	if count, _ := reopened.stats(); count != 0 {
		t.Fatalf("recovered action left %d active outbox entries", count)
	}
}

func TestExpiredReceivedOutboxRestartDoesNotReplayModelOrSend(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	outbox, err := newDiskOutboxWithAllLimits(
		stateDir, maxOutboxEntries, maxOutboxBytes, maxOutboxEntryBytes,
		maxDeliveredEntries, maxDeliveredBytes, deliveredTombstoneTTL, clock,
	)
	if err != nil {
		t.Fatal(err)
	}
	message := testRoutedMessage("expired-received", "do something")
	if _, _, err := outbox.persistReceived(message); err != nil {
		t.Fatal(err)
	}
	now = now.Add(activeRequestTTL + time.Second)
	reopened, err := newDiskOutboxWithAllLimits(
		stateDir, maxOutboxEntries, maxOutboxBytes, maxOutboxEntryBytes,
		maxDeliveredEntries, maxDeliveredBytes, deliveredTombstoneTTL, clock,
	)
	if err != nil {
		t.Fatal(err)
	}
	var modelCalls atomic.Int32
	var sendCalls atomic.Int32
	svc := newOutboxTestService(t, reopened,
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			modelCalls.Add(1)
			return nil, errors.New("expired request must not call the model")
		}),
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sendCalls.Add(1)
			return nil, errors.New("expired request must not send a stale reply")
		}),
	)
	if err := svc.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, svc)
	if modelCalls.Load() != 0 || sendCalls.Load() != 0 {
		t.Fatalf("expired recovery model=%d send=%d", modelCalls.Load(), sendCalls.Load())
	}
	if count, _ := reopened.stats(); count != 0 {
		t.Fatalf("expired recovery left %d active entries", count)
	}
	if count, _ := reopened.deliveredStats(); count != 1 {
		t.Fatalf("expired recovery tombstones=%d, want 1", count)
	}
	if _, found, err := reopened.delivered(message.messageID); err != nil || !found {
		t.Fatalf("expired delivered tombstone found=%v err=%v", found, err)
	}
}

func TestExpiredDurableActionIntentNeverCallsHardware(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Unix(1_800_000_100, 0)
	clock := func() time.Time { return now }
	outbox, err := newDiskOutboxWithAllLimits(
		stateDir, maxOutboxEntries, maxOutboxBytes, maxOutboxEntryBytes,
		maxDeliveredEntries, maxDeliveredBytes, deliveredTombstoneTTL, clock,
	)
	if err != nil {
		t.Fatal(err)
	}
	message := testRoutedMessage("expired-action-intent", "move")
	if _, _, err := outbox.persistReceived(message); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.markActionIntent(message.messageID, "look-left-small"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(activeRequestTTL + time.Second)
	svc := newOutboxTestService(t, outbox, nil,
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, errors.New("expired action must not send a stale reply")
		}),
	)
	fake := &fakeHardwareActionClient{err: errors.New("expired action must not execute")}
	svc.hwsvc = fake
	if err := svc.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, svc)
	if fake.calls != 0 {
		t.Fatalf("expired action hardware calls=%d, want 0", fake.calls)
	}
	if count, _ := outbox.stats(); count != 0 {
		t.Fatalf("expired action left %d active entries", count)
	}
}

func TestLegacyReceivedOutboxWithoutLifetimeExpiresOnRestart(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Unix(1_800_000_200, 0)
	clock := func() time.Time { return now }
	outbox, err := newDiskOutboxWithAllLimits(
		stateDir, maxOutboxEntries, maxOutboxBytes, maxOutboxEntryBytes,
		maxDeliveredEntries, maxDeliveredBytes, deliveredTombstoneTTL, clock,
	)
	if err != nil {
		t.Fatal(err)
	}
	message := testRoutedMessage("legacy-no-lifetime", "legacy")
	legacy := outboxEntry{
		Version: outboxVersion, State: outboxReceived, Order: 1,
		MessageID: message.messageID, ReplyUUID: messageUUID(message.messageID),
		ACKStatus: p1fws.ACKPending, ChatID: message.chatID,
		SessionKey: message.sessionKey, Text: []byte(message.text),
	}
	outbox.mu.Lock()
	err = outbox.writeEntryLocked(legacy)
	outbox.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := newDiskOutboxWithAllLimits(
		stateDir, maxOutboxEntries, maxOutboxBytes, maxOutboxEntryBytes,
		maxDeliveredEntries, maxDeliveredBytes, deliveredTombstoneTTL, clock,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.pendingMessageIDs()) != 0 {
		t.Fatalf("legacy request remained pending: %v", reopened.pendingMessageIDs())
	}
	if _, found, err := reopened.delivered(message.messageID); err != nil || !found {
		t.Fatalf("legacy tombstone found=%v err=%v", found, err)
	}
}

func TestUncertainActionIsDurableAndNeverAutomaticallyRetried(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	message := testRoutedMessage("uncertain-action", "move")
	if _, _, err := outbox.persistReceived(message); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.markActionIntent(message.messageID, "look-left-small"); err != nil {
		t.Fatal(err)
	}
	failingSend := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"code":1,"msg":"retry later"}`)),
		}, nil
	})
	first := newOutboxTestService(t, outbox, nil, failingSend)
	firstHW := &fakeHardwareActionClient{err: errors.New("connection lost after request write")}
	first.hwsvc = firstHW
	if err := first.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, first)
	entry, err := outbox.load(message.messageID)
	if err != nil || entry.State != outboxAnswered || entry.Action == nil ||
		entry.Action.State != durableActionUncertain || entry.PersistHistory {
		t.Fatalf("uncertain entry=%+v err=%v", entry, err)
	}
	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	second := newOutboxTestService(t, reopened, nil, nil)
	secondHW := &fakeHardwareActionClient{err: errors.New("must not be called")}
	second.hwsvc = secondHW
	if err := second.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, second)
	if firstHW.calls != 1 || secondHW.calls != 0 {
		t.Fatalf("hardware calls first=%d second=%d", firstHW.calls, secondHW.calls)
	}
}

func TestPausedDurableActionIsSuppressedAndNeverReplayedAfterResume(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	message := testRoutedMessage("paused-durable-action", "move")
	if _, _, err := outbox.persistReceived(message); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.markActionIntent(message.messageID, "look-left-small"); err != nil {
		t.Fatal(err)
	}
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("visitor", 1, 1_000_000),
		result: hardwareActionResult{
			OK: true, Service: "p1f-hwsvc",
			ActionProtocolVersion: actionProtocolVersion,
			Status:                "completed",
			Reason:                "ok",
		},
	}
	companion, err := newCompanionRuntime(
		t.TempDir(), behaviorTestDeviceID, hardware,
		time.Second, 5*time.Minute, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := companion.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	failingSend := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"code":1,"msg":"retry later"}`)),
		}, nil
	})
	first := newOutboxTestService(t, outbox, nil, failingSend)
	first.hwsvc = hardware
	first.companion = companion
	if err := first.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, first)
	entry, err := outbox.load(message.messageID)
	if err != nil || entry.State != outboxAnswered || entry.Action == nil ||
		entry.Action.State != durableActionSuppressed || entry.PersistHistory {
		t.Fatalf("suppressed entry=%+v err=%v", entry, err)
	}
	if hardware.actionCalls != 0 {
		t.Fatalf("paused durable intent reached hardware %d times", hardware.actionCalls)
	}
	if err := companion.SetPaused(false); err != nil {
		t.Fatal(err)
	}
	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	second := newOutboxTestService(t, reopened, nil, nil)
	second.hwsvc = hardware
	second.companion = companion
	if err := second.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, second)
	if hardware.actionCalls != 0 {
		t.Fatalf("resume replayed suppressed action %d times", hardware.actionCalls)
	}
	if count, _ := reopened.stats(); count != 0 {
		t.Fatalf("suppressed action left %d active outbox entries", count)
	}
}

func TestRecoverReceivedOutboxMessage(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := outbox.persistReceived(testRoutedMessage("recover-received", "hello")); err != nil {
		t.Fatal(err)
	}
	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var modelCalls atomic.Int32
	var sendCalls atomic.Int32
	svc := newOutboxTestService(t, reopened,
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			modelCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(
					`{"choices":[{"message":{"role":"assistant","content":"recovered reply"}}]}`)),
			}, nil
		}),
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sendCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
			}, nil
		}),
	)
	if err := svc.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, svc)
	if modelCalls.Load() != 1 || sendCalls.Load() != 1 {
		t.Fatalf("recovery model calls=%d send calls=%d", modelCalls.Load(), sendCalls.Load())
	}
	if count, _ := reopened.stats(); count != 0 {
		t.Fatalf("delivered recovery left %d outbox entries", count)
	}
}

func TestRecoverAnsweredSkipsModelAndCommitsHistoryAfterSend(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := outbox.persistReceived(testRoutedMessage("recover-answered", "hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.markAnswered("recover-answered", "stored reply", true); err != nil {
		t.Fatal(err)
	}
	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var modelCalls atomic.Int32
	var sentText string
	svc := newOutboxTestService(t, reopened,
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			modelCalls.Add(1)
			return nil, errors.New("model must not be called for answered entries")
		}),
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			var body map[string]string
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			var content map[string]string
			if err := json.Unmarshal([]byte(body["content"]), &content); err != nil {
				return nil, err
			}
			sentText = content["text"]
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
			}, nil
		}),
	)
	if err := svc.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, svc)
	if modelCalls.Load() != 0 || sentText != "stored reply" {
		t.Fatalf("model calls=%d sent text=%q", modelCalls.Load(), sentText)
	}
	history := svc.sessions.sessions["p2p:sender"]
	if history == nil || len(history.messages) != 2 || history.messages[1].Content != "stored reply" {
		t.Fatalf("recovered history = %#v", history)
	}
}

func TestSendFailureLeavesAnsweredAndRecoveryDoesNotRecallModel(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := outbox.persistReceived(testRoutedMessage("send-failure", "hello")); err != nil {
		t.Fatal(err)
	}
	var modelCalls atomic.Int32
	modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		modelCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(
				`{"choices":[{"message":{"role":"assistant","content":"durable reply"}}]}`)),
		}, nil
	})
	first := newOutboxTestService(t, outbox, modelTransport,
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(`{"code":1,"msg":"rejected"}`)),
			}, nil
		}),
	)
	if err := first.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, first)
	entry, err := outbox.load("send-failure")
	if err != nil {
		t.Fatal(err)
	}
	if entry.State != outboxAnswered || string(entry.Answer) != "durable reply" || !entry.PersistHistory {
		t.Fatalf("entry after send failure = %#v", entry)
	}
	if history := first.sessions.sessions["p2p:sender"]; history != nil {
		t.Fatalf("send failure committed history: %#v", history.messages)
	}

	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var sends atomic.Int32
	second := newOutboxTestService(t, reopened, modelTransport,
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sends.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
			}, nil
		}),
	)
	if err := second.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, second)
	if modelCalls.Load() != 1 || sends.Load() != 1 {
		t.Fatalf("model calls=%d recovery sends=%d", modelCalls.Load(), sends.Load())
	}
	if count, _ := reopened.stats(); count != 0 {
		t.Fatalf("successful retry left %d outbox entries", count)
	}
}

func TestCanceledModelLeavesReceivedForRecovery(t *testing.T) {
	outbox := newTestOutbox(t)
	if _, _, err := outbox.persistReceived(testRoutedMessage("canceled-model", "hello")); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var modelCalls atomic.Int32
	var sendCalls atomic.Int32
	modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		modelCalls.Add(1)
		close(started)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	svc := newOutboxTestService(t, outbox, modelTransport,
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			sendCalls.Add(1)
			return nil, errors.New("send must not run after model cancellation")
		}),
	)
	root, cancel := context.WithCancel(context.Background())
	svc.ctx = root
	if err := svc.recoverOutbox(root); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("model request did not start")
	}
	cancel()
	shutdownOutboxService(t, svc)
	entry, err := outbox.load("canceled-model")
	if err != nil {
		t.Fatal(err)
	}
	if entry.State != outboxReceived || modelCalls.Load() != 1 || sendCalls.Load() != 0 {
		t.Fatalf("canceled state=%q model=%d send=%d", entry.State, modelCalls.Load(), sendCalls.Load())
	}
}

func TestRecoverOutboxPreservesSameSessionOrder(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []routedMessage{
		testRoutedMessage("ordered-1", "first"),
		testRoutedMessage("ordered-2", "second"),
	} {
		if _, _, err := outbox.persistReceived(message); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	observed := make(chan string, 2)
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var request completionRequest
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			return nil, err
		}
		userText := request.Messages[len(request.Messages)-1].Content
		observed <- userText
		if calls.Add(1) == 1 {
			<-releaseFirst
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(
				`{"choices":[{"message":{"role":"assistant","content":"reply"}}]}`)),
		}, nil
	})
	svc := newOutboxTestService(t, reopened, modelTransport, nil)
	if err := svc.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := receiveString(t, observed); got != "first" {
		t.Fatalf("first recovered text = %q", got)
	}
	select {
	case got := <-observed:
		t.Fatalf("second message ran before first completed: %q", got)
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseFirst)
	if got := receiveString(t, observed); got != "second" {
		t.Fatalf("second recovered text = %q", got)
	}
	shutdownOutboxService(t, svc)
	if calls.Load() != 2 {
		t.Fatalf("model call count = %d", calls.Load())
	}
}

func TestHandlePayloadRejectsQueueFullAndAllowsRetry(t *testing.T) {
	executor := newSessionExecutor()
	executor.stopped = true
	deduper := newMessageDeduper()
	svc := &service{botOpenID: "bot", executor: executor, deduper: deduper, outbox: newTestOutbox(t)}
	if err := svc.handlePayload(context.Background(), privateTextPayload("queue-full")); err == nil {
		t.Fatal("queue-full event was ACKed as successful")
	}
	if got := deduper.begin("queue-full"); got != dedupeAccepted {
		t.Fatalf("rejected event remained in dedupe state: %v", got)
	}
}

func TestHandlePayloadReturnsErrorWhenOutboxIsFull(t *testing.T) {
	outbox, err := newDiskOutboxWithLimits(
		t.TempDir(), 1, 2*maxOutboxEntryBytes, maxOutboxEntryBytes,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := outbox.persistReceived(testRoutedMessage("already-full", "x")); err != nil {
		t.Fatal(err)
	}
	svc := &service{
		botOpenID: "bot", executor: newSessionExecutor(), deduper: newMessageDeduper(), outbox: outbox,
	}
	err = svc.handlePayload(context.Background(), privateTextPayload("new-message"))
	if !errors.Is(err, errOutboxFull) {
		t.Fatalf("full outbox handler error = %v", err)
	}
	if got := svc.deduper.begin("new-message"); got != dedupeAccepted {
		t.Fatalf("full outbox polluted dedupe state: %v", got)
	}
}

func TestHandlePayloadACKsDuplicateWithoutRequeue(t *testing.T) {
	executor := newSessionExecutor()
	executor.stopped = true
	deduper := newMessageDeduper()
	if got := deduper.begin("duplicate"); got != dedupeAccepted {
		t.Fatal(got)
	}
	svc := &service{botOpenID: "bot", executor: executor, deduper: deduper, outbox: newTestOutbox(t)}
	if err := svc.handlePayload(context.Background(), privateTextPayload("duplicate")); err != nil {
		t.Fatal(err)
	}
}

func TestHandlePayloadRejectsMissingMessageID(t *testing.T) {
	svc := &service{botOpenID: "bot", executor: newSessionExecutor(), deduper: newMessageDeduper()}
	if err := svc.handlePayload(context.Background(), privateTextPayload("")); err == nil {
		t.Fatal("missing message_id was accepted")
	}
}

func TestSessionExecutorSerializesSameSessionFIFO(t *testing.T) {
	executor := newSessionExecutor()
	started := make(chan int, 2)
	done := make(chan int, 2)
	releaseFirst := make(chan struct{})

	if !executor.submit("same", func() {
		started <- 1
		<-releaseFirst
		done <- 1
	}) {
		t.Fatal("first task was rejected")
	}
	if !executor.submit("same", func() {
		started <- 2
		done <- 2
	}) {
		t.Fatal("second task was rejected")
	}

	if got := receiveInt(t, started); got != 1 {
		t.Fatalf("first task started = %d", got)
	}
	select {
	case got := <-started:
		t.Fatalf("second task started before first completed: %d", got)
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseFirst)
	if got := receiveInt(t, done); got != 1 {
		t.Fatalf("first task completed = %d", got)
	}
	if got := receiveInt(t, started); got != 2 {
		t.Fatalf("second task started = %d", got)
	}
	if got := receiveInt(t, done); got != 2 {
		t.Fatalf("second task completed = %d", got)
	}
}

func TestSessionExecutorAllowsDifferentSessionsConcurrent(t *testing.T) {
	executor := newSessionExecutor()
	started := make(chan string, 2)
	done := make(chan string, 2)
	release := make(chan struct{})

	for _, key := range []string{"one", "two"} {
		key := key
		if !executor.submit(key, func() {
			started <- key
			<-release
			done <- key
		}) {
			t.Fatalf("session %s task was rejected", key)
		}
	}

	seen := map[string]bool{}
	for range 2 {
		select {
		case key := <-started:
			seen[key] = true
		case <-time.After(2 * time.Second):
			t.Fatal("different sessions did not start concurrently")
		}
	}
	if !seen["one"] || !seen["two"] {
		t.Fatalf("started sessions = %#v", seen)
	}
	close(release)
	for range 2 {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("session task did not complete")
		}
	}
}

func TestSessionExecutorPreparesBeforeAnswerToken(t *testing.T) {
	executor := newSessionExecutor()
	block := make(chan struct{})
	started := make(chan struct{}, maxConcurrentAnswers)
	for i := 0; i < maxConcurrentAnswers; i++ {
		key := fmt.Sprintf("blocking-%d", i)
		if !executor.submit(key, func() {
			started <- struct{}{}
			<-block
		}) {
			t.Fatalf("submit %s failed", key)
		}
	}
	for i := 0; i < maxConcurrentAnswers; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("blocking task did not start")
		}
	}
	prepared := make(chan struct{})
	if !executor.submitPrepared("waiting", func() { close(prepared) }, func() {}) {
		t.Fatal("prepared task submit failed")
	}
	select {
	case <-prepared:
	case <-time.After(time.Second):
		t.Fatal("task did not prepare before waiting for an answer token")
	}
	close(block)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := executor.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSessionExecutorBoundsPendingWork(t *testing.T) {
	executor := newSessionExecutor()
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{}, maxPendingTasksPerSession+1)
	if !executor.submit("busy", func() {
		close(started)
		<-release
		done <- struct{}{}
	}) {
		t.Fatal("running task was rejected")
	}
	<-started
	for range maxPendingTasksPerSession {
		if !executor.submit("busy", func() { done <- struct{}{} }) {
			t.Fatal("queue rejected a task before reaching the limit")
		}
	}
	if executor.submit("busy", func() { t.Error("overflow task ran") }) {
		t.Fatal("queue accepted work beyond its limit")
	}
	close(release)
	for range maxPendingTasksPerSession + 1 {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("bounded queue did not drain")
		}
	}
}

func TestSessionExecutorGlobalTextBudgetReleasesAfterCancellation(t *testing.T) {
	executor := newSessionExecutorWithBudget(maxPendingTaskTextBytes)
	ctx, cancel := context.WithCancel(context.Background())
	text := strings.Repeat("x", maxIncomingTextBytes)
	taskCount := maxPendingTaskTextBytes / len(text)
	if taskCount > maxActiveSessions || maxPendingTaskTextBytes%len(text) != 0 {
		t.Fatalf("invalid test budget: tasks=%d active=%d", taskCount, maxActiveSessions)
	}
	started := make(chan struct{}, taskCount)
	for index := 0; index < taskCount; index++ {
		key := fmt.Sprintf("budget-%d", index)
		if !executor.submitPreparedText(key, text, nil, func(taskText string) {
			started <- struct{}{}
			<-ctx.Done()
			runtime.KeepAlive(taskText)
		}) {
			t.Fatalf("task %d was rejected before the global text budget", index)
		}
	}
	if got := executor.pendingTaskTextBytes(); got != maxPendingTaskTextBytes {
		t.Fatalf("pending task text bytes = %d, want %d", got, maxPendingTaskTextBytes)
	}
	if executor.submitPreparedText("budget-0", text, nil, func(string) {}) {
		t.Fatal("executor accepted text beyond the global byte budget")
	}
	for range maxConcurrentAnswers {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("expected concurrent task did not start")
		}
	}
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutdownCancel()
	if err := executor.shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	if got := executor.pendingTaskTextBytes(); got != 0 {
		t.Fatalf("pending task text bytes after cancellation = %d", got)
	}
}

func TestSessionExecutorContinuesAfterPanic(t *testing.T) {
	executor := newSessionExecutor()
	done := make(chan struct{})
	if !executor.submit("panic", func() { panic("injected") }) {
		t.Fatal("panic task was rejected")
	}
	if !executor.submit("panic", func() { close(done) }) {
		t.Fatal("follow-up task was rejected")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session remained stuck after panic")
	}
}

func TestSessionExecutorBoundsActiveSessionsAndConcurrency(t *testing.T) {
	executor := newSessionExecutor()
	started := make(chan struct{}, maxActiveSessions)
	release := make(chan struct{})
	for index := range maxActiveSessions {
		key := fmt.Sprintf("session-%d", index)
		if !executor.submit(key, func() {
			started <- struct{}{}
			<-release
		}) {
			t.Fatalf("session %d was rejected before the active-session limit", index)
		}
	}
	if executor.submit("overflow", func() {}) {
		t.Fatal("executor accepted work beyond the active-session limit")
	}
	for range maxConcurrentAnswers {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("expected concurrent task did not start")
		}
	}
	select {
	case <-started:
		t.Fatal("executor exceeded the concurrent-answer limit")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := executor.shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if executor.submit("after-shutdown", func() {}) {
		t.Fatal("executor accepted work after shutdown")
	}
}

const sigtermReadyMarker = "P1F_TEST_READY"

func TestProcessSIGTERMStopsReceivingAndExits(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process SIGTERM semantics are verified on Linux")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSIGTERMHelperProcess$", "-test.v")
	cmd.Env = append(os.Environ(), "P1F_SIGTERM_HELPER=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	ready := make(chan error, 1)
	scanDone := make(chan error, 1)
	var stdoutLog bytes.Buffer
	var stdoutMu sync.Mutex
	stdoutText := func() string {
		stdoutMu.Lock()
		defer stdoutMu.Unlock()
		return stdoutLog.String()
	}
	go func() {
		scanner := bufio.NewScanner(stdout)
		found := false
		for scanner.Scan() {
			line := scanner.Text()
			stdoutMu.Lock()
			stdoutLog.WriteString(line)
			stdoutLog.WriteByte('\n')
			stdoutMu.Unlock()
			if line == sigtermReadyMarker && !found {
				found = true
				ready <- nil
			}
		}
		if !found {
			ready <- errors.New("helper exited before its signal handler was ready")
		}
		scanDone <- scanner.Err()
	}()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	killAndWait := func(reason string) {
		_ = cmd.Process.Kill()
		select {
		case <-waitCh:
		case <-time.After(2 * time.Second):
		}
		t.Fatalf("%s\nstdout:\n%s\nstderr:\n%s", reason, stdoutText(), stderr.String())
	}

	select {
	case err := <-ready:
		if err != nil {
			killAndWait(err.Error())
		}
	case err := <-waitCh:
		t.Fatalf("helper exited before ready: %v\nstdout:\n%s\nstderr:\n%s", err, stdoutText(), stderr.String())
	case <-time.After(5 * time.Second):
		killAndWait("helper did not become ready")
	}

	started := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		killAndWait(fmt.Sprintf("send SIGTERM: %v", err))
	}
	select {
	case err := <-waitCh:
		if err != nil {
			t.Fatalf("helper failed after SIGTERM: %v\nstdout:\n%s\nstderr:\n%s", err, stdoutText(), stderr.String())
		}
	case <-time.After(5 * time.Second):
		killAndWait("helper did not exit within five seconds of SIGTERM")
	}
	if elapsed := time.Since(started); elapsed >= 5*time.Second {
		t.Fatalf("SIGTERM shutdown took %v", elapsed)
	}
	if err := <-scanDone; err != nil {
		t.Fatalf("read helper stdout: %v", err)
	}
}

func TestSIGTERMHelperProcess(t *testing.T) {
	if os.Getenv("P1F_SIGTERM_HELPER") != "1" {
		t.Skip("helper process only")
	}
	svc := &service{executor: newSessionExecutor()}
	inFlightStarted := make(chan struct{})
	inFlightDone := make(chan struct{})
	fetchBot := func(context.Context) error { return nil }
	receive := func(ctx context.Context) error {
		if !svc.executor.submit("in-flight", func() {
			close(inFlightStarted)
			<-ctx.Done()
			close(inFlightDone)
		}) {
			return errors.New("in-flight task was rejected")
		}
		<-inFlightStarted
		fmt.Println(sigtermReadyMarker)
		<-ctx.Done()
		if err := svc.handlePayload(ctx, nil); !errors.Is(err, context.Canceled) {
			return fmt.Errorf("post-SIGTERM payload error = %v, want context canceled", err)
		}
		if svc.executor.submit("post-SIGTERM", func() {}) {
			return errors.New("executor accepted work after SIGTERM cancellation")
		}
		return ctx.Err()
	}
	if err := runService(context.Background(), svc, fetchBot, receive, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inFlightDone:
	default:
		t.Fatal("in-flight task was not drained before process exit")
	}
}

func TestRunServiceRejectsUnexpectedReceiveExit(t *testing.T) {
	svc := &service{executor: newSessionExecutor()}
	err := runService(
		context.Background(), svc,
		func(context.Context) error { return nil },
		func(context.Context) error { return nil },
		time.Second,
	)
	if err == nil || !strings.Contains(err.Error(), "unexpectedly without an error") {
		t.Fatalf("runService error = %v", err)
	}
}

func TestRunServiceReturnsExecutorShutdownTimeout(t *testing.T) {
	svc := &service{executor: newSessionExecutor()}
	started := make(chan struct{})
	release := make(chan struct{})
	err := runService(
		context.Background(), svc,
		func(context.Context) error { return nil },
		func(context.Context) error {
			if !svc.executor.submit("blocked", func() {
				close(started)
				<-release
			}) {
				return errors.New("blocked task was rejected")
			}
			<-started
			return nil
		},
		10*time.Millisecond,
	)
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("runService error = %v, want shutdown deadline", err)
	}
}

func TestRunServiceRecoversOutboxBeforeReceiving(t *testing.T) {
	outbox := newTestOutbox(t)
	if _, _, err := outbox.persistReceived(testRoutedMessage("startup-recovery", "hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.markAnswered("startup-recovery", "stored reply", false); err != nil {
		t.Fatal(err)
	}
	sent := make(chan struct{})
	svc := newOutboxTestService(t, outbox,
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, errors.New("answered startup recovery called the model")
		}),
		roundTripFunc(func(req *http.Request) (*http.Response, error) {
			close(sent)
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
			}, nil
		}),
	)
	parent, cancel := context.WithCancel(context.Background())
	err := runService(
		parent, svc,
		func(context.Context) error { return nil },
		func(ctx context.Context) error {
			select {
			case <-sent:
				cancel()
			case <-time.After(2 * time.Second):
				return errors.New("startup outbox message was not recovered")
			}
			<-ctx.Done()
			return ctx.Err()
		},
		2*time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if count, _ := outbox.stats(); count != 0 {
		t.Fatalf("startup recovery left %d outbox entries", count)
	}
}

func TestMessageDeduperBoundsAndExpiresEntries(t *testing.T) {
	now := time.Unix(100, 0)
	deduper := newMessageDeduper()
	deduper.now = func() time.Time { return now }
	if got := deduper.begin("one"); got != dedupeAccepted {
		t.Fatalf("first decision = %v", got)
	}
	if got := deduper.begin("one"); got != dedupeDuplicate {
		t.Fatalf("duplicate decision = %v", got)
	}
	deduper.complete("one")
	for index := 1; index < messageDedupeMaxEntries; index++ {
		if got := deduper.begin(fmt.Sprintf("id-%d", index)); got != dedupeAccepted {
			t.Fatalf("fill decision %d = %v", index, got)
		}
	}
	if got := deduper.begin("evicts-completed"); got != dedupeAccepted {
		t.Fatalf("completed entry was not evicted: %v", got)
	}
	if got := deduper.begin("all-in-progress-full"); got != dedupeFull {
		t.Fatalf("full decision = %v", got)
	}
	now = now.Add(messageDedupeTTL + time.Second)
	if got := deduper.begin("after-expiry"); got != dedupeAccepted {
		t.Fatalf("expired entries were not removed: %v", got)
	}
	deduper.abort("after-expiry")
	if got := deduper.begin("after-expiry"); got != dedupeAccepted {
		t.Fatalf("aborted entry remained present: %v", got)
	}
}

func TestMessageUUIDIsStable(t *testing.T) {
	first := messageUUID("message-id")
	if first != messageUUID("message-id") {
		t.Fatal("message UUID is not stable")
	}
	if first == messageUUID("other-message-id") {
		t.Fatal("different message IDs produced the same UUID")
	}
}

func receiveInt(t *testing.T, values <-chan int) int {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task")
		return 0
	}
}

func TestNTPUnixTime(t *testing.T) {
	packet := make([]byte, 48)
	binary.BigEndian.PutUint32(packet[40:44], ntpEpochOffset+1767225600)
	got, err := ntpUnixTime(packet)
	if err != nil {
		t.Fatal(err)
	}
	if got.Unix() != 1767225600 {
		t.Fatalf("got %d", got.Unix())
	}
}

func TestLoadConfigResolvesRuntimeEnvironmentPaths(t *testing.T) {
	t.Setenv("P1F_RUNTIME_DIR", "/tmp/p1f-state")
	t.Setenv("P1F_CA_BUNDLE", "/tmp/p1f-ca.pem")

	path := filepath.Join(t.TempDir(), "config.json")
	data := []byte(`{
  "feishu": {"app_id":"test","app_secret":"file-env://P1F_DEVICE_STATE_DIR/secrets/feishu_app_secret"},
  "model": {"api_base":"https://example.invalid/v1","api_key":"file-env://P1F_DEVICE_STATE_DIR/secrets/model_api_key","name":"test"},
  "runtime": {"state_dir":"env://P1F_RUNTIME_DIR","ca_bundle":"env://P1F_CA_BUNDLE"}
}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.StateDir != "/tmp/p1f-state" {
		t.Fatalf("state_dir = %q", cfg.Runtime.StateDir)
	}
	if cfg.Runtime.CABundle != "/tmp/p1f-ca.pem" {
		t.Fatalf("ca_bundle = %q", cfg.Runtime.CABundle)
	}
}

func TestLoadConfigBoundsModelResources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data := []byte(`{
  "feishu": {"app_id":"test","app_secret":"secret"},
  "model": {"api_base":"https://example.invalid/v1","api_key":"key","name":"test","timeout_secs":999,"max_tokens":99999}
}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.TimeoutSecs != 300 || cfg.Model.MaxTokens != 4096 {
		t.Fatalf("timeout=%d max_tokens=%d", cfg.Model.TimeoutSecs, cfg.Model.MaxTokens)
	}
}

func TestLoadConfigRejectsOversizedStructuredInputs(t *testing.T) {
	writeConfig := func(t *testing.T, model map[string]any) string {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"feishu": map[string]any{"app_id": "test", "app_secret": "file:///secret"},
			"model":  model,
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	baseModel := func() map[string]any {
		return map[string]any{
			"api_base": "https://example.invalid/v1", "api_key": "file:///key", "name": "test",
		}
	}

	t.Run("config file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, maxConfigFileBytes+1), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "configuration file exceeds") {
			t.Fatalf("oversized config error = %v", err)
		}
	})

	t.Run("system prompt", func(t *testing.T) {
		model := baseModel()
		model["system_prompt"] = strings.Repeat("s", maxSystemPromptBytes+1)
		if _, err := loadConfig(writeConfig(t, model)); err == nil || !strings.Contains(err.Error(), "system_prompt") {
			t.Fatalf("oversized system prompt error = %v", err)
		}
	})

	t.Run("custom header count", func(t *testing.T) {
		model := baseModel()
		headers := make(map[string]string, maxCustomHeaders+1)
		for index := 0; index <= maxCustomHeaders; index++ {
			headers[fmt.Sprintf("X-Test-%d", index)] = "file:///header"
		}
		model["custom_headers"] = headers
		if _, err := loadConfig(writeConfig(t, model)); err == nil || !strings.Contains(err.Error(), "entries") {
			t.Fatalf("custom header count error = %v", err)
		}
	})

	t.Run("custom header bytes", func(t *testing.T) {
		model := baseModel()
		model["custom_headers"] = map[string]string{
			"X-Large": strings.Repeat("x", maxCustomHeaderSpecBytes),
		}
		if _, err := loadConfig(writeConfig(t, model)); err == nil || !strings.Contains(err.Error(), "total bytes") {
			t.Fatalf("custom header bytes error = %v", err)
		}
	})
}

func TestSecretLoadsFileRelativeToEnvironmentDirectory(t *testing.T) {
	directory := secureSecretTestDirectory(t)
	writeSecretTestFile(t, directory, "secrets/value", "private-value\n", 0o600)
	t.Setenv("P1F_DEVICE_STATE_DIR", directory)

	value, err := secret("file-env://P1F_DEVICE_STATE_DIR/secrets/value").load()
	if err != nil {
		t.Fatal(err)
	}
	if value != "private-value" {
		t.Fatalf("secret value = %q", value)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSendTextRejectsOversizedFinalText(t *testing.T) {
	svc := &service{}
	err := svc.sendText(context.Background(), "chat-id", strings.Repeat("x", maxFinalTextBytes+1), "message-id")
	if !errors.Is(err, errFinalTextTooLarge) {
		t.Fatalf("sendText error = %v, want %v", err, errFinalTextTooLarge)
	}
}

func TestSendTextRetriesNonJSONRateLimitAndServerErrors(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			attempts := 0
			cfg := &config{}
			svc := &service{
				cfg: cfg, token: "tenant-token", tokenTill: time.Now().Add(time.Hour),
				http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					attempts++
					body := `{"code":0}`
					responseStatus := http.StatusOK
					if attempts < 3 {
						body = "upstream is temporarily unavailable"
						responseStatus = status
					}
					return &http.Response{
						StatusCode: responseStatus, Header: make(http.Header), Request: req,
						Body: io.NopCloser(strings.NewReader(body)),
					}, nil
				})},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := svc.sendText(ctx, "chat-id", "reply", "message-id"); err != nil {
				t.Fatal(err)
			}
			if attempts != 3 {
				t.Fatalf("attempts = %d, want 3", attempts)
			}
		})
	}
}

func TestSendTextTransportBackoffHonorsContext(t *testing.T) {
	attempts := 0
	svc := &service{
		cfg: &config{}, token: "tenant-token", tokenTill: time.Now().Add(time.Hour),
		http: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			return nil, errors.New("network unavailable")
		})},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := svc.sendText(ctx, "chat-id", "reply", "message-id")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sendText error = %v, want context deadline", err)
	}
	if attempts != 1 {
		t.Fatalf("transport attempts = %d, want 1 before canceled backoff", attempts)
	}
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("canceled Feishu send backoff took %v", elapsed)
	}
}

func TestDoFeishuJSONTransportBackoffHonorsContext(t *testing.T) {
	attempts := 0
	svc := &service{
		cfg: &config{}, token: "tenant-token", tokenTill: time.Now().Add(time.Hour),
		http: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			return nil, errors.New("network unavailable")
		})},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := svc.doFeishuJSON(ctx, http.MethodPost, "https://example.invalid/feishu", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("doFeishuJSON error = %v, want context deadline", err)
	}
	if attempts != 1 {
		t.Fatalf("transport attempts = %d, want 1 before canceled backoff", attempts)
	}
	if elapsed := time.Since(started); elapsed >= time.Second {
		t.Fatalf("canceled Feishu JSON backoff took %v", elapsed)
	}
}

func TestAnswerPersistsReplyOnlyAfterFeishuSendSucceeds(t *testing.T) {
	sessions := newSessionStore(8)
	observedUncommitted := false
	cfg := &config{}
	cfg.Model.TimeoutSecs = 1
	modelClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(
				`{"choices":[{"message":{"role":"assistant","content":"model reply"}}]}`)),
		}, nil
	})}
	feishuClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sessions.mu.Lock()
		history := sessions.sessions["session-id"]
		observedUncommitted = history != nil && len(history.messages) == 0 && history.inUse == 1
		sessions.mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
		}, nil
	})}
	svc := &service{
		cfg: cfg, ctx: context.Background(),
		model: &openAIClient{
			endpoint: "https://model.invalid/chat/completions", model: "test", httpClient: modelClient,
		},
		sessions: sessions, http: feishuClient,
		token: "tenant-token", tokenTill: time.Now().Add(time.Hour),
	}

	svc.answer("chat-id", "session-id", "user message", "message-id")
	if !observedUncommitted {
		t.Fatal("assistant reply was committed before Feishu send completed")
	}
	history := sessions.sessions["session-id"]
	if history == nil || len(history.messages) != 2 {
		t.Fatalf("persisted history = %#v", history)
	}
	if history.messages[0].Role != "user" || history.messages[0].Content != "user message" ||
		history.messages[1].Role != "assistant" || history.messages[1].Content != "model reply" {
		t.Fatalf("persisted messages = %#v", history.messages)
	}
}

func TestAnswerDoesNotPersistWhenModelOrFeishuFails(t *testing.T) {
	tests := []struct {
		name        string
		modelStatus int
		modelBody   string
		sendStatus  int
		sendBody    string
	}{
		{
			name: "model failure", modelStatus: http.StatusBadRequest,
			modelBody:  `{"error":{"message":"bad request"}}`,
			sendStatus: http.StatusOK, sendBody: `{"code":0}`,
		},
		{
			name: "Feishu failure", modelStatus: http.StatusOK,
			modelBody:  `{"choices":[{"message":{"role":"assistant","content":"model reply"}}]}`,
			sendStatus: http.StatusBadRequest, sendBody: `{"code":1,"msg":"rejected"}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := &config{}
			cfg.Model.TimeoutSecs = 1
			sessions := newSessionStore(8)
			svc := &service{
				cfg: cfg, ctx: context.Background(), sessions: sessions,
				model: &openAIClient{
					endpoint: "https://model.invalid/chat/completions", model: "test",
					httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: test.modelStatus, Header: make(http.Header), Request: req,
							Body: io.NopCloser(strings.NewReader(test.modelBody)),
						}, nil
					})},
				},
				http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: test.sendStatus, Header: make(http.Header), Request: req,
						Body: io.NopCloser(strings.NewReader(test.sendBody)),
					}, nil
				})},
				token: "tenant-token", tokenTill: time.Now().Add(time.Hour),
			}
			svc.answer("chat-id", "session-id", "user message", "message-id")
			if history := sessions.sessions["session-id"]; history != nil {
				t.Fatalf("failed exchange polluted history: %#v", history.messages)
			}
			if sessions.usedHistoryBytes != 0 {
				t.Fatalf("failed exchange retained %d history bytes", sessions.usedHistoryBytes)
			}
		})
	}
}

func TestFetchBotOpenID(t *testing.T) {
	cfg := &config{}
	cfg.Feishu.AppID = "app-id"
	var requests atomic.Int32
	svc := &service{
		cfg:       cfg,
		appSecret: "app-secret",
		http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			body := ""
			switch req.URL.Path {
			case "/open-apis/auth/v3/tenant_access_token/internal":
				body = `{"code":0,"tenant_access_token":"tenant-token","expire":3600}`
			case "/open-apis/bot/v3/info":
				if req.Header.Get("Authorization") != "Bearer tenant-token" {
					return nil, fmt.Errorf("authorization = %q", req.Header.Get("Authorization"))
				}
				body = `{"code":0,"bot":{"open_id":"bot-open-id"}}`
			default:
				return nil, fmt.Errorf("unexpected path %s", req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})},
	}

	if err := svc.fetchBotOpenID(context.Background()); err != nil {
		t.Fatal(err)
	}
	if svc.botOpenID != "bot-open-id" {
		t.Fatalf("bot open_id = %q", svc.botOpenID)
	}
	if requests.Load() != 2 {
		t.Fatalf("request count = %d", requests.Load())
	}
}

func TestAnswerUsesFreshContextForFallbackReply(t *testing.T) {
	cfg := &config{}
	cfg.Feishu.AppID = "app-id"
	cfg.Model.TimeoutSecs = 1
	var sent atomic.Bool
	var sentUUID string
	modelClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	feishuClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(
					`{"code":0,"tenant_access_token":"tenant-token","expire":3600}`)),
			}, nil
		case "/open-apis/im/v1/messages":
			if err := req.Context().Err(); err != nil {
				return nil, fmt.Errorf("send context already canceled: %w", err)
			}
			var body map[string]string
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			var content map[string]string
			if err := json.Unmarshal([]byte(body["content"]), &content); err != nil {
				return nil, err
			}
			if content["text"] != "模型暂时不可用，请稍后再试。" {
				return nil, fmt.Errorf("fallback text = %q", content["text"])
			}
			sentUUID = body["uuid"]
			sent.Store(true)
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
				Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
			}, nil
		default:
			return nil, fmt.Errorf("unexpected path %s", req.URL.Path)
		}
	})}
	svc := &service{
		cfg: cfg, ctx: context.Background(), appSecret: "app-secret",
		model: &openAIClient{
			endpoint: "https://model.invalid/chat/completions", model: "test",
			httpClient: modelClient,
		},
		sessions: newSessionStore(8), http: feishuClient,
	}
	svc.answer("chat-id", "session-id", "hello", "message-id")
	if !sent.Load() {
		t.Fatal("fallback reply was not sent")
	}
	if sentUUID != messageUUID("message-id") {
		t.Fatalf("send UUID = %q", sentUUID)
	}
}

func TestP1FWSBootstrapFragmentsACKAndReconnect(t *testing.T) {
	var bootstrapCount atomic.Int32
	var connectionCount atomic.Int32
	serverErrors := make(chan error, 4)
	ackCodes := make(chan int, 2)
	payloads := make(chan string, 2)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/callback/ws/endpoint":
			bootstrapCount.Add(1)
			endpoint := "wss" + strings.TrimPrefix(server.URL, "https") + "/ws?service_id=42"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"URL":          endpoint,
					"ClientConfig": map[string]int{"PingInterval": 60},
				},
			})
		case "/ws":
			conn, err := upgrader.Upgrade(w, req, nil)
			if err != nil {
				serverErrors <- err
				return
			}
			defer conn.Close()
			connection := connectionCount.Add(1)
			if connection == 1 {
				if err := writeEventFrame(conn, "message-1", 2, 1, []byte("mented")); err != nil {
					serverErrors <- err
					return
				}
				if err := writeEventFrame(conn, "message-1", 2, 0, []byte("frag")); err != nil {
					serverErrors <- err
					return
				}
			} else {
				if err := writeEventFrame(conn, "message-2", 1, 0, []byte("reconnected")); err != nil {
					serverErrors <- err
					return
				}
			}
			code, err := readACK(conn)
			if err != nil {
				serverErrors <- err
				return
			}
			ackCodes <- code
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()

	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	client := p1fws.New("app-id", "app-secret", server.URL,
		&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
		func(_ context.Context, payload []byte) error {
			value := string(payload)
			payloads <- value
			if value == "fragmented" {
				return errors.New("force negative ACK")
			}
			return nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(ctx) }()

	if got := receiveString(t, payloads); got != "fragmented" {
		t.Fatalf("first payload = %q", got)
	}
	if got := receiveInt(t, ackCodes); got != http.StatusInternalServerError {
		t.Fatalf("first ACK code = %d", got)
	}
	if got := receiveString(t, payloads); got != "reconnected" {
		t.Fatalf("second payload = %q", got)
	}
	if got := receiveInt(t, ackCodes); got != http.StatusOK {
		t.Fatalf("second ACK code = %d", got)
	}
	if bootstrapCount.Load() < 2 || connectionCount.Load() < 2 {
		t.Fatalf("bootstrap=%d connections=%d", bootstrapCount.Load(), connectionCount.Load())
	}
	select {
	case err := <-serverErrors:
		t.Fatal(err)
	default:
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("websocket client did not stop after cancellation")
	}
}

func writeEventFrame(conn *websocket.Conn, messageID string, sum, seq int, payload []byte) error {
	frame := p1fws.Frame{
		SeqID: 1, LogID: 1, Service: 42, Method: 1,
		Headers: []p1fws.Header{
			{Key: "type", Value: "event"},
			{Key: "message_id", Value: messageID},
			{Key: "sum", Value: fmt.Sprint(sum)},
			{Key: "seq", Value: fmt.Sprint(seq)},
		},
		Payload: payload,
	}
	data, err := frame.Marshal()
	if err != nil {
		return err
	}
	return conn.WriteMessage(websocket.BinaryMessage, data)
}

func readACK(conn *websocket.Conn) (int, error) {
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return 0, err
	}
	messageType, data, err := conn.ReadMessage()
	if err != nil {
		return 0, err
	}
	if messageType != websocket.BinaryMessage {
		return 0, fmt.Errorf("ACK message type = %d", messageType)
	}
	var frame p1fws.Frame
	if err := frame.Unmarshal(data); err != nil {
		return 0, err
	}
	foundBizRT := false
	for _, header := range frame.Headers {
		if header.Key == "biz_rt" {
			foundBizRT = true
			break
		}
	}
	if !foundBizRT {
		return 0, errors.New("ACK is missing biz_rt header")
	}
	var response struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(frame.Payload, &response); err != nil {
		return 0, err
	}
	return response.Code, nil
}

func receiveString(t *testing.T, values <-chan string) string {
	t.Helper()
	select {
	case value := <-values:
		return value
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for value")
		return ""
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestPersonFollowBoundedIsInternalOnly(t *testing.T) {
	if !allowedHardwareAction("person-follow-bounded") {
		t.Fatal("internal person follow action is not allowlisted")
	}
	if allowedSemanticAction("person-follow-bounded") {
		t.Fatal("person follow action became model-selectable")
	}
	if _, directive, err := parseActionDirective(
		"P1F_ACTION:person-follow-bounded",
	); !directive || err == nil {
		t.Fatalf("model directive directive=%v err=%v", directive, err)
	}
}
