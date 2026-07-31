package p1fws

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

func TestStartStopsOnPermanentBootstrapErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{name: "HTTP 401", status: http.StatusUnauthorized, body: `{"code":401,"msg":"unauthorized"}`, want: "HTTP=401"},
		{name: "HTTP 403", status: http.StatusForbidden, body: `{"code":403,"msg":"forbidden"}`, want: "HTTP=403"},
		{name: "invalid AppSecret", status: http.StatusOK, body: `{"code":1000040001,"msg":"invalid AppSecret"}`, want: "invalid AppSecret"},
		{name: "malformed success", status: http.StatusOK, body: "{", want: "decode bootstrap response"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var requests int32
			var waits int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&requests, 1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()

			client := newTestClient(server.URL, nil)
			client.wait = func(context.Context, time.Duration) error {
				atomic.AddInt32(&waits, 1)
				return nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := client.Start(ctx)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Start error = %v, want %q", err, test.want)
			}
			if got := atomic.LoadInt32(&requests); got != 1 {
				t.Fatalf("bootstrap requests = %d, want 1", got)
			}
			if got := atomic.LoadInt32(&waits); got != 0 {
				t.Fatalf("reconnect waits = %d, want 0", got)
			}
		})
	}
}

func TestStartRetriesTransientBootstrapErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "HTTP 408", status: http.StatusRequestTimeout, body: `{"msg":"timeout"}`},
		{name: "HTTP 429", status: http.StatusTooManyRequests, body: `{"msg":"rate limited"}`},
		{name: "HTTP 500", status: http.StatusInternalServerError, body: `{"msg":"busy"}`},
		{name: "business busy", status: http.StatusOK, body: `{"code":1,"msg":"system busy"}`},
		{name: "business internal", status: http.StatusOK, body: `{"code":1000040343,"msg":"internal"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var requests int32
			var waits int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				request := atomic.AddInt32(&requests, 1)
				w.Header().Set("Content-Type", "application/json")
				if request == 1 {
					w.WriteHeader(test.status)
					_, _ = io.WriteString(w, test.body)
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"code":403,"msg":"stop"}`)
			}))
			defer server.Close()

			client := newTestClient(server.URL, nil)
			client.wait = func(context.Context, time.Duration) error {
				atomic.AddInt32(&waits, 1)
				return nil
			}
			err := client.Start(context.Background())
			if err == nil || !strings.Contains(err.Error(), "HTTP=403") {
				t.Fatalf("Start error = %v, want terminal HTTP 403", err)
			}
			if got := atomic.LoadInt32(&requests); got != 2 {
				t.Fatalf("bootstrap requests = %d, want 2", got)
			}
			if got := atomic.LoadInt32(&waits); got != 1 {
				t.Fatalf("reconnect waits = %d, want 1", got)
			}
		})
	}
}

func TestStartRetriesTransientBootstrapNetworkError(t *testing.T) {
	var requests int32
	var waits int32
	client := newTestClient("http://bootstrap.invalid", nil)
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if atomic.AddInt32(&requests, 1) == 1 {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		}
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"code":403,"msg":"stop"}`)),
			Request:    req,
		}, nil
	})
	client.wait = func(context.Context, time.Duration) error {
		atomic.AddInt32(&waits, 1)
		return nil
	}
	err := client.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP=403") {
		t.Fatalf("Start error = %v, want terminal HTTP 403", err)
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Fatalf("bootstrap requests = %d, want 2", got)
	}
	if got := atomic.LoadInt32(&waits); got != 1 {
		t.Fatalf("reconnect waits = %d, want 1", got)
	}
}

func TestStartRecoversAfterDNSNotFound(t *testing.T) {
	upgrader := websocket.Upgrader{}
	connected := make(chan struct{}, 1)
	server := newWebSocketTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		connected <- struct{}{}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer server.Close()

	client := newTestClient(server.URL, nil)
	baseTransport := client.http.Transport
	var requests int32
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if atomic.AddInt32(&requests, 1) == 1 {
			return nil, &net.DNSError{Err: "no such host", Name: "open.feishu.cn", IsNotFound: true}
		}
		return baseTransport.RoundTrip(req)
	})
	client.wait = immediateWait
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(ctx) }()

	select {
	case <-connected:
	case <-time.After(time.Second):
		t.Fatal("client did not recover after DNS no-record response")
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Fatalf("bootstrap requests = %d, want 2", got)
	}
	cancel()
	assertContextCanceled(t, done)
}

func TestServerReconnectPolicyIsBounded(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	policy := normalizeServerReconnectPolicy(&endpointClientConfig{
		ReconnectCount:    intPointer(-1),
		ReconnectInterval: intPointer(maxInt),
		ReconnectNonce:    intPointer(maxInt),
	})
	if policy.maxAttempts != unlimitedReconnects {
		t.Fatalf("negative server reconnect count set max attempts to %d", policy.maxAttempts)
	}
	if policy.interval != maxReconnectDelay || policy.nonce != maxReconnectDelay {
		t.Fatalf("unbounded server delays: interval=%v nonce=%v", policy.interval, policy.nonce)
	}
	if got := policy.delay(time.Second, true, func(time.Duration) time.Duration { return maxReconnectDelay }); got != maxReconnectDelay {
		t.Fatalf("bounded delay = %v, want %v", got, maxReconnectDelay)
	}

	policy = normalizeServerReconnectPolicy(&endpointClientConfig{
		ReconnectCount:    intPointer(3),
		ReconnectInterval: intPointer(7),
		ReconnectNonce:    intPointer(11),
	})
	if policy.maxAttempts != 3 || policy.interval != 7*time.Second || policy.nonce != 11*time.Second {
		t.Fatalf("server policy not adopted: %#v", policy)
	}
	if got := policy.delay(time.Second, true, func(max time.Duration) time.Duration { return max }); got != 18*time.Second {
		t.Fatalf("advised delay = %v, want 18s", got)
	}
	policy = normalizeServerReconnectPolicy(&endpointClientConfig{ReconnectCount: intPointer(0)})
	if policy.maxAttempts != 0 {
		t.Fatalf("zero reconnect count = %d, want no retries", policy.maxAttempts)
	}
}

func TestBootstrapPingOnlyKeepsDefaultReconnectPolicy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != endpointPath {
			http.NotFound(w, req)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 0,
			"data": map[string]interface{}{
				"URL":          "ws://127.0.0.1/ws?service_id=42",
				"ClientConfig": map[string]int{"PingInterval": 60},
			},
		})
	}))
	defer server.Close()

	client := newTestClient(server.URL, nil)
	_, pingInterval, err := client.bootstrap(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pingInterval != 60*time.Second {
		t.Fatalf("ping interval = %v, want 60s", pingInterval)
	}
	policy := client.currentReconnectPolicy()
	if policy.maxAttempts != unlimitedReconnects || policy.interval != 0 || policy.nonce != 0 {
		t.Fatalf("ping-only bootstrap changed reconnect defaults: %#v", policy)
	}
}

func TestStartHonorsServerReconnectCountAndDelay(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var server *httptest.Server
	var connections int32
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case endpointPath:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"URL": strings.Replace(server.URL, "http://", "ws://", 1) + "/ws?service_id=42",
					"ClientConfig": map[string]int{
						"ReconnectCount":    1,
						"ReconnectInterval": 3,
						"ReconnectNonce":    2,
						"PingInterval":      120,
					},
				},
			})
		case "/ws":
			conn, err := upgrader.Upgrade(w, req, nil)
			if err != nil {
				t.Errorf("upgrade: %v", err)
				return
			}
			atomic.AddInt32(&connections, 1)
			_ = conn.Close()
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()

	client := newTestClient(server.URL, nil)
	client.pingIntervalOverride = time.Hour
	client.reconnectNonce = func(max time.Duration) time.Duration {
		if max != 2*time.Second {
			t.Fatalf("nonce max = %v, want 2s", max)
		}
		return max
	}
	var delays []time.Duration
	client.wait = func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	}
	err := client.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "retry limit 1 reached") {
		t.Fatalf("Start error = %v, want bounded retry failure", err)
	}
	if got := atomic.LoadInt32(&connections); got != 2 {
		t.Fatalf("websocket connections = %d, want 2", got)
	}
	if len(delays) != 1 || delays[0] != 5*time.Second {
		t.Fatalf("reconnect delays = %v, want [5s]", delays)
	}
}

func TestInfiniteReconnectsContinueUntilCancellation(t *testing.T) {
	client := newTestClient("http://bootstrap.invalid", nil)
	client.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "open.feishu.cn", IsNotFound: true}
	})
	ctx, cancel := context.WithCancel(context.Background())
	var waits int32
	client.wait = func(ctx context.Context, _ time.Duration) error {
		if atomic.AddInt32(&waits, 1) > maxReconnectAttempts {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	err := client.Start(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Start error = %v, want context cancellation", err)
	}
	if got := atomic.LoadInt32(&waits); got != maxReconnectAttempts+1 {
		t.Fatalf("reconnect waits = %d, want %d", got, maxReconnectAttempts+1)
	}
}

func TestHandshakeDisconnectRetriesButPermanentAuthStops(t *testing.T) {
	var server *httptest.Server
	var handshakes int32
	var waits int32
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case endpointPath:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"URL": strings.Replace(server.URL, "http://", "ws://", 1) + "/ws?service_id=42",
					"ClientConfig": map[string]int{
						"ReconnectCount": -1,
						"PingInterval":   120,
					},
				},
			})
		case "/ws":
			if atomic.AddInt32(&handshakes, 1) == 1 {
				hijacker, ok := w.(http.Hijacker)
				if !ok {
					t.Error("response writer does not support hijacking")
					return
				}
				conn, _, err := hijacker.Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				_ = conn.Close()
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()

	client := newTestClient(server.URL, nil)
	client.wait = func(context.Context, time.Duration) error {
		atomic.AddInt32(&waits, 1)
		return nil
	}
	err := client.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("Start error = %v, want terminal websocket HTTP 401", err)
	}
	if got := atomic.LoadInt32(&handshakes); got != 2 {
		t.Fatalf("handshakes = %d, want 2", got)
	}
	if got := atomic.LoadInt32(&waits); got != 1 {
		t.Fatalf("reconnect waits = %d, want 1", got)
	}
}

func TestFragmentRetransmitReplaysHandlerFailureACK(t *testing.T) {
	upgrader := websocket.Upgrader{}
	serverResult := make(chan error, 1)
	server := newWebSocketTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			serverResult <- err
			return
		}
		defer conn.Close()
		if err := writeEventFrame(conn, "retry-500", 2, 0, []byte("hello ")); err != nil {
			serverResult <- err
			return
		}
		if err := writeEventFrame(conn, "retry-500", 2, 1, []byte("world")); err != nil {
			serverResult <- err
			return
		}
		firstACK, firstResponse, err := readEventACK(conn)
		if err != nil {
			serverResult <- err
			return
		}
		if firstResponse.StatusCode != http.StatusInternalServerError {
			serverResult <- fmt.Errorf("first ACK code = %d", firstResponse.StatusCode)
			return
		}
		if err := writeEventFrame(conn, "retry-500", 2, 0, []byte("hello ")); err != nil {
			serverResult <- err
			return
		}
		secondACK, secondResponse, err := readEventACK(conn)
		if err != nil {
			serverResult <- err
			return
		}
		if secondResponse.StatusCode != http.StatusInternalServerError {
			serverResult <- fmt.Errorf("replayed ACK code = %d", secondResponse.StatusCode)
			return
		}
		if !bytes.Equal(firstACK, secondACK) {
			serverResult <- errors.New("replayed ACK differs from original ACK")
			return
		}
		serverResult <- nil
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer server.Close()

	var handled int32
	client := newTestClient(server.URL, func(_ context.Context, payload []byte) error {
		atomic.AddInt32(&handled, 1)
		if string(payload) != "hello world" {
			return fmt.Errorf("payload = %q", payload)
		}
		return errors.New("handler failed")
	})
	client.pingIntervalOverride = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.run(ctx)
		done <- err
	}()

	select {
	case err := <-serverResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not receive replayed ACK")
	}
	if got := atomic.LoadInt32(&handled); got != 1 {
		t.Fatalf("handler calls = %d, want 1", got)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("run error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("run did not stop after cancellation")
	}
}

func TestCompletedACKCacheAndTimersRemainBounded(t *testing.T) {
	scheduler := newExpiryTestScheduler(time.Unix(100, 0))
	client := newTestClient("http://unused", nil)
	client.now = scheduler.nowTime
	client.scheduleExpiry = scheduler.schedule
	client.fragmentTTL = time.Minute
	for i := 0; i < maxRecentMessageIDs+32; i++ {
		messageID := fmt.Sprintf("ack-%d", i)
		payload, err := client.combine(messageID, "1", "0", []byte("event"))
		if err != nil || string(payload) != "event" {
			t.Fatalf("combine %s: payload=%q err=%v", messageID, payload, err)
		}
		client.storeCompletedACK(messageID, []byte("ack"), Delivery{})
	}
	client.chunksMu.Lock()
	completed := len(client.completed)
	client.chunksMu.Unlock()
	if completed != maxRecentMessageIDs {
		t.Fatalf("completed ACKs = %d, want %d", completed, maxRecentMessageIDs)
	}
	if got := scheduler.activeCount(); got != maxRecentMessageIDs {
		t.Fatalf("active ACK timers = %d, want %d", got, maxRecentMessageIDs)
	}
	client.resetFragments()
	if got := scheduler.activeCount(); got != 0 {
		t.Fatalf("active ACK timers after reset = %d", got)
	}
}

func TestRunTimesOutWithoutPong(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := newWebSocketTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer server.Close()

	client := newTestClient(server.URL, nil)
	client.pingIntervalOverride = 30 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	_, err := client.run(ctx)
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("run error = %v, want read timeout", err)
	}
	if elapsed := time.Since(started); elapsed >= 500*time.Millisecond {
		t.Fatalf("half-open detection took %v", elapsed)
	}
}

func TestOfficialSDKPingFrameGolden(t *testing.T) {
	expected, err := hex.DecodeString("08001000182a20002a0c0a0474797065120470696e6732003a004a00")
	if err != nil {
		t.Fatal(err)
	}
	official, err := larkws.NewPingFrame(42).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	local, err := (&Frame{
		Service: 42,
		Method:  0,
		Headers: []Header{{Key: "type", Value: "ping"}},
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(official, expected) {
		t.Fatalf("official SDK ping = %x, want golden %x", official, expected)
	}
	if !bytes.Equal(local, expected) {
		t.Fatalf("P1F ping = %x, want official golden %x", local, expected)
	}
	var decoded Frame
	if err := decoded.Unmarshal(expected); err != nil {
		t.Fatal(err)
	}
	if decoded.Service != 42 || decoded.Method != 0 || headers(decoded.Headers).get("type") != "ping" {
		t.Fatalf("decoded golden frame = %#v", decoded)
	}
}

func TestPongClientConfigUpdatesRuntimePolicyAndPing(t *testing.T) {
	clientConn, _, cleanup := websocketPair(t)
	defer cleanup()
	client := newTestClient("http://unused", nil)
	pingSchedule := newPingSchedule(defaultPingInterval)
	data := marshalControlFrame(t, "pong", []byte(`{
		"ReconnectCount": -1,
		"ReconnectInterval": 7,
		"ReconnectNonce": 3,
		"PingInterval": 5
	}`))
	if err := client.handleFrame(context.Background(), clientConn, pingSchedule, data); err != nil {
		t.Fatal(err)
	}
	policy := client.currentReconnectPolicy()
	if policy.maxAttempts != unlimitedReconnects || policy.interval != 7*time.Second || policy.nonce != 3*time.Second {
		t.Fatalf("dynamic reconnect policy = %#v", policy)
	}
	if got := pingSchedule.current(); got != 5*time.Second {
		t.Fatalf("dynamic ping interval = %v, want 5s", got)
	}
	if got := client.currentPingInterval(); got != 5*time.Second {
		t.Fatalf("stored ping interval = %v, want 5s", got)
	}
}

func TestPongPingOnlyKeepsCurrentReconnectPolicy(t *testing.T) {
	clientConn, _, cleanup := websocketPair(t)
	defer cleanup()
	client := newTestClient("http://unused", nil)
	client.applyServerConfig(&endpointClientConfig{
		ReconnectCount:    intPointer(3),
		ReconnectInterval: intPointer(7),
		ReconnectNonce:    intPointer(2),
		PingInterval:      intPointer(60),
	})
	wantPolicy := client.currentReconnectPolicy()
	pingSchedule := newPingSchedule(60 * time.Second)
	data := marshalControlFrame(t, "pong", []byte(`{"PingInterval":5}`))
	if err := client.handleFrame(context.Background(), clientConn, pingSchedule, data); err != nil {
		t.Fatal(err)
	}
	if got := client.currentReconnectPolicy(); got != wantPolicy {
		t.Fatalf("ping-only pong changed reconnect policy: got %#v want %#v", got, wantPolicy)
	}
	if got := pingSchedule.current(); got != 5*time.Second {
		t.Fatalf("dynamic ping interval = %v, want 5s", got)
	}
}

func TestPongReconnectCountPresenceGolden(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    int
	}{
		{name: "explicit zero", payload: `{"ReconnectCount":0}`, want: 0},
		{name: "explicit unlimited", payload: `{"ReconnectCount":-1}`, want: unlimitedReconnects},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clientConn, _, cleanup := websocketPair(t)
			defer cleanup()
			client := newTestClient("http://unused", nil)
			client.applyServerConfig(&endpointClientConfig{
				ReconnectCount:    intPointer(3),
				ReconnectInterval: intPointer(7),
				ReconnectNonce:    intPointer(2),
				PingInterval:      intPointer(60),
			})
			pingSchedule := newPingSchedule(60 * time.Second)
			data := marshalControlFrame(t, "pong", []byte(test.payload))
			if err := client.handleFrame(context.Background(), clientConn, pingSchedule, data); err != nil {
				t.Fatal(err)
			}
			policy := client.currentReconnectPolicy()
			if policy.maxAttempts != test.want || policy.interval != 7*time.Second || policy.nonce != 2*time.Second {
				t.Fatalf("reconnect count golden policy = %#v", policy)
			}
			if got := pingSchedule.current(); got != 60*time.Second {
				t.Fatalf("reconnect-only pong changed ping interval: %v", got)
			}
		})
	}
}

func TestPongClientConfigIsStrictAndAtomic(t *testing.T) {
	clientConn, _, cleanup := websocketPair(t)
	defer cleanup()
	client := newTestClient("http://unused", nil)
	client.applyServerConfig(&endpointClientConfig{
		ReconnectCount:    intPointer(3),
		ReconnectInterval: intPointer(7),
		ReconnectNonce:    intPointer(2),
		PingInterval:      intPointer(60),
	})
	pingSchedule := newPingSchedule(60 * time.Second)
	wantPolicy := client.currentReconnectPolicy()
	tests := []struct {
		name    string
		payload string
	}{
		{name: "unknown field", payload: `{"ReconnectCount":3,"Extra":1}`},
		{name: "case mismatch", payload: `{"pinginterval":5}`},
		{name: "duplicate field", payload: `{"PingInterval":5,"PingInterval":6}`},
		{name: "trailing value", payload: `{"ReconnectCount":3} {}`},
		{name: "fractional interval", payload: `{"PingInterval":1.5}`},
		{name: "null", payload: `null`},
		{name: "integer overflow", payload: `{"ReconnectInterval":999999999999999999999999}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data := marshalControlFrame(t, "pong", []byte(test.payload))
			if err := client.handleFrame(context.Background(), clientConn, pingSchedule, data); err == nil {
				t.Fatal("invalid pong config was accepted")
			}
			if got := client.currentReconnectPolicy(); got != wantPolicy {
				t.Fatalf("policy changed after invalid pong: got %#v want %#v", got, wantPolicy)
			}
			if got := pingSchedule.current(); got != 60*time.Second {
				t.Fatalf("ping interval changed after invalid pong: %v", got)
			}
		})
	}
}

func TestMaliciousPongClientConfigIsBounded(t *testing.T) {
	clientConn, _, cleanup := websocketPair(t)
	defer cleanup()
	client := newTestClient("http://unused", nil)
	pingSchedule := newPingSchedule(defaultPingInterval)
	maxInt := int(^uint(0) >> 1)
	data := marshalControlFrame(t, "pong", []byte(fmt.Sprintf(
		`{"ReconnectCount":%d,"ReconnectInterval":%d,"ReconnectNonce":%d,"PingInterval":%d}`,
		maxInt, maxInt, maxInt, maxInt,
	)))
	if err := client.handleFrame(context.Background(), clientConn, pingSchedule, data); err != nil {
		t.Fatal(err)
	}
	policy := client.currentReconnectPolicy()
	if policy.maxAttempts != maxReconnectAttempts || policy.interval != maxReconnectDelay || policy.nonce != maxReconnectDelay {
		t.Fatalf("maximum malicious policy was not clamped: %#v", policy)
	}
	if got := pingSchedule.current(); got != maxServerPingInterval {
		t.Fatalf("maximum malicious ping interval = %v", got)
	}

	data = marshalControlFrame(t, "pong", []byte(`{
		"ReconnectCount": -999,
		"ReconnectInterval": 0,
		"ReconnectNonce": -999,
		"PingInterval": 0
	}`))
	if err := client.handleFrame(context.Background(), clientConn, pingSchedule, data); err != nil {
		t.Fatal(err)
	}
	policy = client.currentReconnectPolicy()
	if policy.maxAttempts != unlimitedReconnects || policy.interval != minReconnectInterval || policy.nonce != 0 {
		t.Fatalf("minimum malicious policy was not clamped: %#v", policy)
	}
	if got := pingSchedule.current(); got != defaultPingInterval {
		t.Fatalf("zero ping interval = %v, want default %v", got, defaultPingInterval)
	}
}

func TestApplicationPongRenewsReadDeadline(t *testing.T) {
	upgrader := websocket.Upgrader{}
	serverErrors := make(chan error, 1)
	ackReceived := make(chan struct{}, 1)
	server := newWebSocketTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			serverErrors <- err
			return
		}
		defer conn.Close()
		_, data, err := conn.ReadMessage()
		if err != nil {
			serverErrors <- err
			return
		}
		var ping Frame
		if err := ping.Unmarshal(data); err != nil {
			serverErrors <- err
			return
		}
		if ping.Method != 0 || headers(ping.Headers).get("type") != "ping" {
			serverErrors <- fmt.Errorf("unexpected ping frame: method=%d type=%q", ping.Method, headers(ping.Headers).get("type"))
			return
		}
		if err := writeControlFrame(conn, "pong"); err != nil {
			serverErrors <- err
			return
		}
		time.Sleep(75 * time.Millisecond)
		if err := writeEventFrame(conn, "renewed", 1, 0, []byte("ok")); err != nil {
			serverErrors <- err
			return
		}
		for {
			messageType, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if messageType != websocket.BinaryMessage {
				continue
			}
			var frame Frame
			if err := frame.Unmarshal(data); err != nil {
				serverErrors <- err
				return
			}
			if frame.Method == 1 {
				select {
				case ackReceived <- struct{}{}:
				default:
				}
			}
		}
	})
	defer server.Close()

	payloads := make(chan string, 1)
	client := newTestClient(server.URL, func(_ context.Context, payload []byte) error {
		payloads <- string(payload)
		return nil
	})
	client.pingIntervalOverride = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := client.run(ctx)
		done <- err
	}()

	select {
	case payload := <-payloads:
		if payload != "ok" {
			t.Fatalf("payload = %q", payload)
		}
	case err := <-serverErrors:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("event did not arrive after pong deadline renewal")
	}
	select {
	case <-ackReceived:
	case err := <-serverErrors:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("server did not receive event ACK")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("run error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("run did not stop after cancellation")
	}
}

func TestPingWriteErrorReconnects(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var connections int32
	secondConnection := make(chan struct{}, 1)
	server := newWebSocketTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		if atomic.AddInt32(&connections, 1) == 2 {
			secondConnection <- struct{}{}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer server.Close()

	client := newTestClient(server.URL, nil)
	client.pingIntervalOverride = 10 * time.Millisecond
	client.wait = immediateWait
	var writes int32
	client.writeHook = func(conn *websocket.Conn, messageType int, data []byte) error {
		if atomic.AddInt32(&writes, 1) == 1 {
			return errors.New("forced ping write failure")
		}
		return conn.WriteMessage(messageType, data)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(ctx) }()

	select {
	case <-secondConnection:
	case <-time.After(time.Second):
		t.Fatalf("connections = %d, ping write failure did not reconnect", atomic.LoadInt32(&connections))
	}
	cancel()
	assertContextCanceled(t, done)
}

func TestCloseDoesNotWaitForBlockedWrite(t *testing.T) {
	clientConn, serverConn, cleanup := websocketPair(t)
	defer cleanup()

	client := newTestClient("http://unused", nil)
	client.setConn(clientConn)
	entered := make(chan struct{})
	release := make(chan struct{})
	client.writeHook = func(*websocket.Conn, int, []byte) error {
		close(entered)
		<-release
		return errors.New("released")
	}
	writeDone := make(chan error, 1)
	go func() { writeDone <- client.write(clientConn, websocket.BinaryMessage, []byte("blocked")) }()
	<-entered

	closeDone := make(chan struct{})
	go func() {
		client.closeConn(clientConn)
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("close waited for the blocked write")
	}
	close(release)
	<-writeDone
	_ = serverConn.Close()
}

func TestCombineRejectsInvalidHeaders(t *testing.T) {
	tests := []struct {
		name      string
		messageID string
		sum       string
		seq       string
		payload   []byte
	}{
		{name: "missing message id", sum: "1", seq: "0"},
		{name: "long message id", messageID: strings.Repeat("x", maxMessageIDBytes+1), sum: "1", seq: "0"},
		{name: "missing sum", messageID: "m"},
		{name: "nonnumeric sum", messageID: "m", sum: "many", seq: "0"},
		{name: "zero sum", messageID: "m", sum: "0", seq: "0"},
		{name: "oversized sum", messageID: "m", sum: strconvInt(maxFragments + 1), seq: "0"},
		{name: "missing seq", messageID: "m", sum: "1"},
		{name: "negative seq", messageID: "m", sum: "2", seq: "-1"},
		{name: "seq equals sum", messageID: "m", sum: "2", seq: "2"},
		{name: "single message bad seq", messageID: "m", sum: "1", seq: "1"},
		{name: "oversized frame", messageID: "m", sum: "1", seq: "0", payload: make([]byte, maxWebSocketFrameBytes+1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := newTestClient("http://unused", nil)
			if _, err := client.combine(test.messageID, test.sum, test.seq, test.payload); err == nil {
				t.Fatal("combine succeeded, want validation error")
			}
			client.chunksMu.Lock()
			chunkCount := len(client.chunks)
			client.chunksMu.Unlock()
			if chunkCount != 0 {
				t.Fatalf("invalid frame allocated %d partial messages", chunkCount)
			}
		})
	}
}

func TestCombineRejectsOversizedTotal(t *testing.T) {
	client := newTestClient("http://unused", nil)
	piece := make([]byte, 400<<10)
	if payload, err := client.combine("large", "3", "0", piece); err != nil || payload != nil {
		t.Fatalf("first fragment: payload=%v err=%v", payload, err)
	}
	if payload, err := client.combine("large", "3", "1", piece); err != nil || payload != nil {
		t.Fatalf("second fragment: payload=%v err=%v", payload, err)
	}
	if _, err := client.combine("large", "3", "2", piece); err == nil {
		t.Fatal("oversized total message was accepted")
	}
	client.chunksMu.Lock()
	_, retained := client.chunks["large"]
	client.chunksMu.Unlock()
	if retained {
		t.Fatal("oversized partial message was retained")
	}
}

func TestCombineExpiresIncompleteMessage(t *testing.T) {
	now := time.Unix(100, 0)
	client := newTestClient("http://unused", nil)
	client.now = func() time.Time { return now }
	client.scheduleExpiry = nil
	if payload, err := client.combine("missing", "2", "0", []byte("old")); err != nil || payload != nil {
		t.Fatalf("first fragment: payload=%q err=%v", payload, err)
	}
	now = now.Add(defaultFragmentTTL + time.Nanosecond)
	if payload, err := client.combine("missing", "2", "1", []byte("new")); err != nil || payload != nil {
		t.Fatalf("post-TTL fragment: payload=%q err=%v", payload, err)
	}
	client.chunksMu.Lock()
	partial := client.chunks["missing"]
	client.chunksMu.Unlock()
	if partial == nil || partial.received[0] || !partial.received[1] || partial.count != 1 {
		t.Fatalf("expired fragments were reused: %#v", partial)
	}
}

func TestFragmentTimerExpiresIncompleteMessageWhileIdle(t *testing.T) {
	scheduler := newExpiryTestScheduler(time.Unix(100, 0))
	client := newTestClient("http://unused", nil)
	client.now = scheduler.nowTime
	client.scheduleExpiry = scheduler.schedule
	client.fragmentTTL = time.Second
	if payload, err := client.combine("idle", "2", "0", []byte("old")); err != nil || payload != nil {
		t.Fatalf("first fragment: payload=%q err=%v", payload, err)
	}
	scheduler.advance(time.Second - time.Nanosecond)
	client.chunksMu.Lock()
	_, retainedBeforeTTL := client.chunks["idle"]
	client.chunksMu.Unlock()
	if !retainedBeforeTTL {
		t.Fatal("idle fragment expired before its TTL")
	}
	scheduler.advance(time.Nanosecond)
	client.chunksMu.Lock()
	_, retainedAfterTTL := client.chunks["idle"]
	client.chunksMu.Unlock()
	if retainedAfterTTL {
		t.Fatal("idle fragment was not actively expired")
	}
}

func TestFragmentTimerCannotDeleteSameIDAfterReset(t *testing.T) {
	scheduler := newExpiryTestScheduler(time.Unix(100, 0))
	client := newTestClient("http://unused", nil)
	client.now = scheduler.nowTime
	client.scheduleExpiry = scheduler.schedule
	client.fragmentTTL = time.Second
	if _, err := client.combine("reused", "2", "0", []byte("old")); err != nil {
		t.Fatal(err)
	}
	client.resetFragments()
	client.fragmentTTL = 10 * time.Second
	if _, err := client.combine("reused", "2", "0", []byte("new")); err != nil {
		t.Fatal(err)
	}
	scheduler.advance(time.Second)
	client.chunksMu.Lock()
	partial := client.chunks["reused"]
	client.chunksMu.Unlock()
	if partial == nil || string(partial.parts[0]) != "new" {
		t.Fatalf("stale timer deleted the new fragment: %#v", partial)
	}
}

func TestCompletedMessageTimerExpiresWhileIdle(t *testing.T) {
	scheduler := newExpiryTestScheduler(time.Unix(100, 0))
	client := newTestClient("http://unused", nil)
	client.now = scheduler.nowTime
	client.scheduleExpiry = scheduler.schedule
	client.fragmentTTL = time.Second
	if _, err := client.combine("done", "2", "0", []byte("a")); err != nil {
		t.Fatal(err)
	}
	if payload, err := client.combine("done", "2", "1", []byte("b")); err != nil || string(payload) != "ab" {
		t.Fatalf("completed payload=%q err=%v", payload, err)
	}
	scheduler.advance(time.Second)
	client.chunksMu.Lock()
	_, retained := client.completed["done"]
	client.chunksMu.Unlock()
	if retained {
		t.Fatal("completed message ID was not actively expired")
	}
}

func TestFragmentTimersReleaseAllActiveSlotsWhileIdle(t *testing.T) {
	scheduler := newExpiryTestScheduler(time.Unix(100, 0))
	client := newTestClient("http://unused", nil)
	client.now = scheduler.nowTime
	client.scheduleExpiry = scheduler.schedule
	client.fragmentTTL = time.Second
	for i := 0; i < maxActiveMessages; i++ {
		if _, err := client.combine(fmt.Sprintf("active-%d", i), "2", "0", []byte("part")); err != nil {
			t.Fatalf("create active fragment %d: %v", i, err)
		}
	}
	if _, err := client.combine("blocked", "2", "0", []byte("part")); err == nil {
		t.Fatal("active fragment limit was not enforced")
	}
	scheduler.advance(time.Second)
	if payload, err := client.combine("admitted", "2", "0", []byte("part")); err != nil || payload != nil {
		t.Fatalf("post-expiry fragment: payload=%q err=%v", payload, err)
	}
}

func TestLaterFragmentDoesNotExtendFirstFragmentTTL(t *testing.T) {
	scheduler := newExpiryTestScheduler(time.Unix(100, 0))
	client := newTestClient("http://unused", nil)
	client.now = scheduler.nowTime
	client.scheduleExpiry = scheduler.schedule
	client.fragmentTTL = time.Second
	if _, err := client.combine("fixed-deadline", "3", "0", []byte("a")); err != nil {
		t.Fatal(err)
	}
	scheduler.advance(750 * time.Millisecond)
	if _, err := client.combine("fixed-deadline", "3", "1", []byte("b")); err != nil {
		t.Fatal(err)
	}
	scheduler.advance(250 * time.Millisecond)
	client.chunksMu.Lock()
	_, retained := client.chunks["fixed-deadline"]
	client.chunksMu.Unlock()
	if retained {
		t.Fatal("later fragment extended the first-fragment TTL")
	}
}

func TestFragmentTimersRemainBoundedAndResetStopsAll(t *testing.T) {
	scheduler := newExpiryTestScheduler(time.Unix(100, 0))
	client := newTestClient("http://unused", nil)
	client.now = scheduler.nowTime
	client.scheduleExpiry = scheduler.schedule
	client.fragmentTTL = time.Minute
	for i := 0; i < maxRecentMessageIDs+32; i++ {
		messageID := fmt.Sprintf("complete-%d", i)
		if _, err := client.combine(messageID, "2", "0", []byte("a")); err != nil {
			t.Fatal(err)
		}
		if payload, err := client.combine(messageID, "2", "1", []byte("b")); err != nil || string(payload) != "ab" {
			t.Fatalf("complete %s: payload=%q err=%v", messageID, payload, err)
		}
	}
	if got := scheduler.activeCount(); got != maxRecentMessageIDs {
		t.Fatalf("active timers = %d, want bounded completed set %d", got, maxRecentMessageIDs)
	}
	client.resetFragments()
	if got := scheduler.activeCount(); got != 0 {
		t.Fatalf("active timers after reset = %d", got)
	}
}

func TestCombineIgnoresLateDuplicateFragments(t *testing.T) {
	client := newTestClient("http://unused", nil)
	if payload, err := client.combine("duplicate", "2", "0", []byte("a")); err != nil || payload != nil {
		t.Fatalf("first fragment: payload=%q err=%v", payload, err)
	}
	payload, err := client.combine("duplicate", "2", "1", []byte("b"))
	if err != nil || string(payload) != "ab" {
		t.Fatalf("combined payload=%q err=%v", payload, err)
	}
	for seq, part := range []string{"a", "b"} {
		payload, err := client.combine("duplicate", "2", strconvInt(seq), []byte(part))
		if err != nil || payload != nil {
			t.Fatalf("late duplicate seq=%d payload=%q err=%v", seq, payload, err)
		}
	}
	client.chunksMu.Lock()
	chunkCount := len(client.chunks)
	client.chunksMu.Unlock()
	if chunkCount != 0 {
		t.Fatalf("late duplicates created %d partial messages", chunkCount)
	}
}

func TestCombineEnforcesActiveMessageLimit(t *testing.T) {
	client := newTestClient("http://unused", nil)
	for i := 0; i < maxActiveMessages; i++ {
		messageID := fmt.Sprintf("active-%d", i)
		if payload, err := client.combine(messageID, "2", "0", []byte("part")); err != nil || payload != nil {
			t.Fatalf("message %d: payload=%q err=%v", i, payload, err)
		}
	}
	if _, err := client.combine("one-too-many", "2", "0", []byte("part")); err == nil {
		t.Fatal("active message limit was not enforced")
	}
	client.chunksMu.Lock()
	chunkCount := len(client.chunks)
	client.chunksMu.Unlock()
	if chunkCount != maxActiveMessages {
		t.Fatalf("active messages = %d", chunkCount)
	}
}

func TestReconnectClearsIncompleteFragments(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var connections int32
	secondConnection := make(chan struct{}, 1)
	server := newWebSocketTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		if atomic.AddInt32(&connections, 1) == 1 {
			if err := writeEventFrame(conn, "partial", 2, 0, []byte("old")); err != nil {
				t.Errorf("write fragment: %v", err)
			}
			return
		}
		secondConnection <- struct{}{}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer server.Close()

	client := newTestClient(server.URL, nil)
	client.pingIntervalOverride = time.Hour
	client.wait = immediateWait
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(ctx) }()
	select {
	case <-secondConnection:
	case <-time.After(time.Second):
		t.Fatal("client did not reconnect")
	}
	client.chunksMu.Lock()
	chunkCount := len(client.chunks)
	client.chunksMu.Unlock()
	if chunkCount != 0 {
		t.Fatalf("reconnect retained %d incomplete messages", chunkCount)
	}
	cancel()
	assertContextCanceled(t, done)
}

func TestACKWriteFailureReconnects(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var connections int32
	secondConnection := make(chan struct{}, 1)
	server := newWebSocketTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		connection := atomic.AddInt32(&connections, 1)
		if connection == 1 {
			if err := writeEventFrame(conn, "ack-failure", 1, 0, []byte("event")); err != nil {
				t.Errorf("write event: %v", err)
				return
			}
		} else if connection == 2 {
			secondConnection <- struct{}{}
		}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer server.Close()

	var handled int32
	var statusMu sync.Mutex
	var statuses []ACKStatus
	client := NewWithDelivery("app-id", "app-secret", server.URL, nil,
		func(context.Context, []byte) (Delivery, error) {
			atomic.AddInt32(&handled, 1)
			return Delivery{MessageID: "business-message", ReplyUUID: "stable-reply"}, nil
		}, func(_ Delivery, status ACKStatus) error {
			statusMu.Lock()
			statuses = append(statuses, status)
			statusMu.Unlock()
			return nil
		})
	client.jitter = func(delay time.Duration) time.Duration { return delay }
	client.pingIntervalOverride = time.Hour
	client.wait = immediateWait
	var failed int32
	client.writeHook = func(conn *websocket.Conn, messageType int, data []byte) error {
		var frame Frame
		if err := frame.Unmarshal(data); err == nil && frame.Method == 1 &&
			atomic.CompareAndSwapInt32(&failed, 0, 1) {
			return errors.New("forced ACK write failure")
		}
		return conn.WriteMessage(messageType, data)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(ctx) }()
	select {
	case <-secondConnection:
	case <-time.After(time.Second):
		t.Fatalf("connections = %d, ACK failure did not reconnect", atomic.LoadInt32(&connections))
	}
	if atomic.LoadInt32(&handled) != 1 || atomic.LoadInt32(&failed) != 1 {
		t.Fatalf("handled=%d failed ACKs=%d", atomic.LoadInt32(&handled), atomic.LoadInt32(&failed))
	}
	statusMu.Lock()
	gotStatuses := append([]ACKStatus(nil), statuses...)
	statusMu.Unlock()
	if len(gotStatuses) != 2 || gotStatuses[0] != ACKPending || gotStatuses[1] != ACKFailed {
		t.Fatalf("ACK statuses = %#v", gotStatuses)
	}
	cancel()
	assertContextCanceled(t, done)
}

func TestReconnectWatcherLifecycle(t *testing.T) {
	const reconnects = 20
	upgrader := websocket.Upgrader{}
	var connections int32
	finalConnection := make(chan struct{}, 1)
	server := newWebSocketTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		connection := atomic.AddInt32(&connections, 1)
		if connection <= reconnects {
			return
		}
		finalConnection <- struct{}{}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer server.Close()

	client := newTestClient(server.URL, nil)
	client.pingIntervalOverride = time.Hour
	client.wait = immediateWait
	var mu sync.Mutex
	active := 0
	maximum := 0
	starts := 0
	stops := 0
	client.watcherHook = func(delta int) {
		mu.Lock()
		defer mu.Unlock()
		active += delta
		if delta > 0 {
			starts++
			if active > maximum {
				maximum = active
			}
		} else {
			stops++
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Start(ctx) }()
	select {
	case <-finalConnection:
	case <-time.After(2 * time.Second):
		t.Fatalf("connections = %d", atomic.LoadInt32(&connections))
	}
	waitFor(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return starts == reconnects+1 && active == 1
	})
	cancel()
	assertContextCanceled(t, done)
	mu.Lock()
	defer mu.Unlock()
	if active != 0 || starts != stops || maximum > 1 {
		t.Fatalf("watchers active=%d starts=%d stops=%d maximum=%d", active, starts, stops, maximum)
	}
}

func TestReconnectBackoffResetAndCap(t *testing.T) {
	identity := func(delay time.Duration) time.Duration { return delay }
	backoff := reconnectBackoff{}
	want := []time.Duration{
		time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	for i, expected := range want {
		if got := backoff.next(0, identity); got != expected {
			t.Fatalf("delay %d = %v, want %v", i, got, expected)
		}
	}
	if got := backoff.next(stableConnectionPeriod, identity); got != initialReconnectDelay {
		t.Fatalf("stable reset delay = %v", got)
	}
	if got := backoff.next(0, identity); got != 2*time.Second {
		t.Fatalf("post-reset delay = %v", got)
	}
	if got := backoff.next(0, func(time.Duration) time.Duration { return time.Hour }); got != maxReconnectDelay {
		t.Fatalf("jittered cap = %v", got)
	}
}

func TestNormalizeServerPingInterval(t *testing.T) {
	tests := []struct {
		input time.Duration
		want  time.Duration
	}{
		{input: 0, want: defaultPingInterval},
		{input: time.Millisecond, want: minServerPingInterval},
		{input: 60 * time.Second, want: 60 * time.Second},
		{input: time.Hour, want: maxServerPingInterval},
	}
	for _, test := range tests {
		if got := normalizeServerPingInterval(test.input); got != test.want {
			t.Fatalf("normalize(%v) = %v, want %v", test.input, got, test.want)
		}
	}
	if got := pingIntervalFromSeconds(int(^uint(0) >> 1)); got != maxServerPingInterval {
		t.Fatalf("max integer ping interval = %v", got)
	}
}

func TestReadLimitRejectsOversizedFrame(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := newWebSocketTestServer(t, func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.BinaryMessage, make([]byte, maxWebSocketFrameBytes+1))
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	defer server.Close()

	client := newTestClient(server.URL, nil)
	client.pingIntervalOverride = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := client.run(ctx)
	if err == nil || !strings.Contains(err.Error(), "read limit") {
		t.Fatalf("run error = %v, want websocket read limit error", err)
	}
}

func newTestClient(domain string, handler EventHandler) *Client {
	client := New("app-id", "app-secret", domain, &tls.Config{MinVersion: tls.VersionTLS12}, handler)
	client.jitter = func(delay time.Duration) time.Duration { return delay }
	return client
}

func newWebSocketTestServer(t *testing.T, wsHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case endpointPath:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": map[string]interface{}{
					"URL":          strings.Replace(server.URL, "http://", "ws://", 1) + "/ws?service_id=42",
					"ClientConfig": map[string]int{"ReconnectCount": -1, "PingInterval": 120},
				},
			})
		case "/ws":
			wsHandler(w, req)
		default:
			http.NotFound(w, req)
		}
	}))
	return server
}

func websocketPair(t *testing.T) (*websocket.Conn, *websocket.Conn, func()) {
	t.Helper()
	serverConnCh := make(chan *websocket.Conn, 1)
	release := make(chan struct{})
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		serverConnCh <- conn
		<-release
		_ = conn.Close()
	}))
	clientConn, _, err := websocket.DefaultDialer.Dial(strings.Replace(server.URL, "http://", "ws://", 1), nil)
	if err != nil {
		close(release)
		server.Close()
		t.Fatal(err)
	}
	serverConn := <-serverConnCh
	cleanup := func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
		close(release)
		server.Close()
	}
	return clientConn, serverConn, cleanup
}

func marshalControlFrame(t *testing.T, frameType string, payload []byte) []byte {
	t.Helper()
	h := headers{}
	h.add("type", frameType)
	data, err := (&Frame{Method: 0, Service: 42, Headers: h, Payload: payload}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeControlFrame(conn *websocket.Conn, frameType string) error {
	h := headers{}
	h.add("type", frameType)
	frame := Frame{Method: 0, Service: 42, Headers: h}
	data, err := frame.Marshal()
	if err != nil {
		return err
	}
	return conn.WriteMessage(websocket.BinaryMessage, data)
}

func writeEventFrame(conn *websocket.Conn, messageID string, sum, seq int, payload []byte) error {
	frame := Frame{
		SeqID: 1, LogID: 1, Service: 42, Method: 1,
		Headers: []Header{
			{Key: "type", Value: "event"},
			{Key: "message_id", Value: messageID},
			{Key: "sum", Value: strconvInt(sum)},
			{Key: "seq", Value: strconvInt(seq)},
		},
		Payload: payload,
	}
	data, err := frame.Marshal()
	if err != nil {
		return err
	}
	return conn.WriteMessage(websocket.BinaryMessage, data)
}

func strconvInt(value int) string {
	return fmt.Sprint(value)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func readEventACK(conn *websocket.Conn) ([]byte, response, error) {
	messageType, data, err := conn.ReadMessage()
	if err != nil {
		return nil, response{}, err
	}
	if messageType != websocket.BinaryMessage {
		return nil, response{}, fmt.Errorf("ACK message type = %d", messageType)
	}
	var frame Frame
	if err := frame.Unmarshal(data); err != nil {
		return nil, response{}, err
	}
	var ack response
	if err := json.Unmarshal(frame.Payload, &ack); err != nil {
		return nil, response{}, err
	}
	return data, ack, nil
}

func immediateWait(ctx context.Context, _ time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

func assertContextCanceled(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("client did not stop after cancellation")
	}
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition was not met before timeout")
}

type expiryTestTimer struct {
	scheduler *expiryTestScheduler
	at        time.Time
	callback  func()
	fired     bool
	stopped   bool
}

type expiryTestScheduler struct {
	mu     sync.Mutex
	now    time.Time
	timers []*expiryTestTimer
}

func newExpiryTestScheduler(now time.Time) *expiryTestScheduler {
	return &expiryTestScheduler{now: now}
}

func (s *expiryTestScheduler) nowTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}

func (s *expiryTestScheduler) schedule(delay time.Duration, callback func()) expiryTimer {
	s.mu.Lock()
	timer := &expiryTestTimer{scheduler: s, at: s.now.Add(delay), callback: callback}
	s.timers = append(s.timers, timer)
	s.mu.Unlock()
	return timer
}

func (s *expiryTestScheduler) advance(delay time.Duration) {
	s.mu.Lock()
	s.now = s.now.Add(delay)
	var callbacks []func()
	for _, timer := range s.timers {
		if !timer.fired && !timer.stopped && !timer.at.After(s.now) {
			timer.fired = true
			callbacks = append(callbacks, timer.callback)
			timer.callback = nil
		}
	}
	s.mu.Unlock()
	for _, callback := range callbacks {
		callback()
	}
}

func (s *expiryTestScheduler) activeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	active := 0
	for _, timer := range s.timers {
		if !timer.fired && !timer.stopped {
			active++
		}
	}
	return active
}

func (t *expiryTestTimer) Stop() bool {
	t.scheduler.mu.Lock()
	defer t.scheduler.mu.Unlock()
	if t.fired || t.stopped {
		return false
	}
	t.stopped = true
	t.callback = nil
	return true
}
