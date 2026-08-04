//go:build p1f_minimal

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var validDeviceStatusResponses = map[string]string{
	"network.status": `{"ok":true,"service":"p1f-hwsvc","protocol_version":1,` +
		`"interface":"wlan0","transport":"wifi","default_route":true,` +
		`"present":true,"wired_present":true,"wifi_present":true,"carrier":1,` +
		`"operstate":"up","address":"02:00:00:00:00:02"}`,
	"vision.status": `{"ok":true,"service":"p1f-hwsvc","protocol_version":1,` +
		`"configured":true,"ready":false,"state":"cold","generation":9,` +
		`"backend":"mi-c13","sensor":"sc5336p","pad":0,"fps":15,` +
		`"width":640,"height":352,"pixel_format":"NV12","probe_frames":16}`,
	"motor.status": `{"ok":true,"service":"p1f-hwsvc","protocol_version":1,` +
		`"configured":false,"ready":false,"state":"identity-unknown",` +
		`"generation":0,"owner_active":false,"direction_mapping":"unverified",` +
		`"physical_calibration":"required","motion_allowed":false}`,
	"audio.status": `{"ok":true,"service":"p1f-hwsvc","protocol_version":1,` +
		`"configured":false,"ready":false,"state":"unconfigured",` +
		`"generation":0,"owner_active":false,"sample_rate":0,"channels":0,` +
		`"bits_per_sample":0,"safe_volume_percent":0,` +
		`"capture_configured":false,"playback_allowed":false}`,
}

type deviceStatusServerResult struct {
	commands []string
	err      error
}

func startDeviceStatusServer(
	t *testing.T, responses map[string]string,
) (string, <-chan deviceStatusServerResult, func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hwsvc.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan deviceStatusServerResult, 1)
	go func() {
		commands := make([]string, 0, len(deviceStatusCommands))
		for range deviceStatusCommands {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				result <- deviceStatusServerResult{commands: commands, err: acceptErr}
				return
			}
			line, readErr := bufio.NewReader(connection).ReadString('\n')
			if readErr != nil {
				connection.Close()
				result <- deviceStatusServerResult{commands: commands, err: readErr}
				return
			}
			command := strings.TrimSuffix(line, "\n")
			commands = append(commands, command)
			response, ok := responses[command]
			if !ok {
				connection.Close()
				result <- deviceStatusServerResult{
					commands: commands, err: fmt.Errorf("unexpected command %q", command),
				}
				return
			}
			_, writeErr := io.WriteString(connection, response+"\n")
			connection.Close()
			if writeErr != nil {
				result <- deviceStatusServerResult{commands: commands, err: writeErr}
				return
			}
		}
		result <- deviceStatusServerResult{commands: commands}
	}()
	return path, result, func() { _ = listener.Close() }
}

func copyStatusResponses() map[string]string {
	result := make(map[string]string, len(validDeviceStatusResponses))
	for command, response := range validDeviceStatusResponses {
		result[command] = response
	}
	return result
}

func TestDeviceStatusUsesOnlyFourLiteralReadOnlyCommands(t *testing.T) {
	path, serverResult, cleanup := startDeviceStatusServer(t, copyStatusResponses())
	defer cleanup()
	client := newUnixHardwareActionClient(path, 2*time.Second)
	result, err := client.DoAction(context.Background(), "device-status-message", "device-status")
	if err != nil {
		t.Fatal(err)
	}
	server := <-serverResult
	if server.err != nil {
		t.Fatal(server.err)
	}
	expected := []string{"network.status", "vision.status", "motor.status", "audio.status"}
	if fmt.Sprint(server.commands) != fmt.Sprint(expected) {
		t.Fatalf("commands=%q want=%q", server.commands, expected)
	}
	if result.RequestID != hardwareActionRequestID("device-status-message") ||
		result.Action != "device-status" || result.Status != "completed" ||
		result.DeviceStatus == nil {
		t.Fatalf("result=%+v", result)
	}
	if err := validateDeviceStatusSummary(*result.DeviceStatus); err != nil {
		t.Fatal(err)
	}
	rendered := renderHardwareActionResult(result)
	for _, phrase := range []string{
		"P1F 当前状态", "Wi-Fi（wlan0）在线", "摄像头：已配置",
		"方向未验证", "麦克风采集未启用", "喇叭播放禁止",
	} {
		if !strings.Contains(rendered, phrase) {
			t.Fatalf("rendered status lacks %q: %s", phrase, rendered)
		}
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var restored hardwareActionResult
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if err := validHardwareActionResult(
		restored, hardwareActionRequestID("device-status-message"), "device-status",
	); err != nil {
		t.Fatalf("durable result rejected: %v", err)
	}
}

func TestDeviceStatusPreservesMalformedComponentAsUnavailable(t *testing.T) {
	responses := copyStatusResponses()
	responses["vision.status"] = `{"ok":true,"ok":false}`
	path, serverResult, cleanup := startDeviceStatusServer(t, responses)
	defer cleanup()
	client := newUnixHardwareActionClient(path, 2*time.Second)
	result, err := client.DoAction(context.Background(), "partial-status", "device-status")
	if err != nil {
		t.Fatal(err)
	}
	server := <-serverResult
	if server.err != nil {
		t.Fatal(server.err)
	}
	if result.DeviceStatus == nil || result.DeviceStatus.Camera.Available ||
		result.DeviceStatus.Camera.Failure != statusFailureInvalidResponse {
		t.Fatalf("camera summary=%+v", result.DeviceStatus)
	}
	if !result.DeviceStatus.Network.Available || !result.DeviceStatus.Motor.Available ||
		!result.DeviceStatus.Audio.Available {
		t.Fatalf("unrelated components were lost: %+v", result.DeviceStatus)
	}
	rendered := renderHardwareActionResult(result)
	if !strings.Contains(rendered, "摄像头：状态暂时不可读取") ||
		!strings.Contains(rendered, "网络：Wi-Fi") ||
		!strings.Contains(rendered, "电机：身份尚未进入已配置状态") {
		t.Fatalf("partial rendering=%q", rendered)
	}
}

func TestDeviceStatusUnavailableSocketReturnsBoundedFailClosedSummary(t *testing.T) {
	client := newUnixHardwareActionClient(
		filepath.Join(t.TempDir(), "missing-hwsvc.sock"), 250*time.Millisecond,
	)
	started := time.Now()
	result, err := client.DoAction(context.Background(), "missing-status", "device-status")
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("unavailable socket took %s", elapsed)
	}
	if result.DeviceStatus == nil {
		t.Fatal("device status is missing")
	}
	summary := result.DeviceStatus
	if summary.Network.Available || summary.Camera.Available || summary.Motor.Available ||
		summary.Audio.Available || summary.Network.Failure != statusFailureUnavailable ||
		summary.Camera.Failure != statusFailureUnavailable ||
		summary.Motor.Failure != statusFailureUnavailable ||
		summary.Audio.Failure != statusFailureUnavailable {
		t.Fatalf("unavailable summary=%+v", summary)
	}
	if err := validHardwareActionResult(
		result, hardwareActionRequestID("missing-status"), "device-status",
	); err != nil {
		t.Fatalf("durable unavailable summary rejected: %v", err)
	}
}

func TestDeviceStatusSlowComponentDoesNotStarveLaterComponents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hwsvc.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	serverResult := make(chan deviceStatusServerResult, 1)
	go func() {
		commands := make([]string, 0, len(deviceStatusCommands))
		for index := range deviceStatusCommands {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				serverResult <- deviceStatusServerResult{commands: commands, err: acceptErr}
				return
			}
			line, readErr := bufio.NewReader(connection).ReadString('\n')
			if readErr != nil {
				connection.Close()
				serverResult <- deviceStatusServerResult{commands: commands, err: readErr}
				return
			}
			command := strings.TrimSuffix(line, "\n")
			commands = append(commands, command)
			if index == 0 {
				time.Sleep(240 * time.Millisecond)
				connection.Close()
				continue
			}
			response, ok := validDeviceStatusResponses[command]
			if !ok {
				connection.Close()
				serverResult <- deviceStatusServerResult{
					commands: commands, err: fmt.Errorf("unexpected command %q", command),
				}
				return
			}
			_, writeErr := io.WriteString(connection, response+"\n")
			connection.Close()
			if writeErr != nil {
				serverResult <- deviceStatusServerResult{commands: commands, err: writeErr}
				return
			}
		}
		serverResult <- deviceStatusServerResult{commands: commands}
	}()

	client := newUnixHardwareActionClient(path, 800*time.Millisecond)
	result, err := client.DoAction(context.Background(), "slow-status", "device-status")
	if err != nil {
		t.Fatal(err)
	}
	server := <-serverResult
	if server.err != nil {
		t.Fatal(server.err)
	}
	expected := []string{"network.status", "vision.status", "motor.status", "audio.status"}
	if fmt.Sprint(server.commands) != fmt.Sprint(expected) {
		t.Fatalf("commands=%q want=%q", server.commands, expected)
	}
	if result.DeviceStatus == nil || result.DeviceStatus.Network.Available ||
		result.DeviceStatus.Network.Failure != statusFailureUnavailable ||
		!result.DeviceStatus.Camera.Available || !result.DeviceStatus.Motor.Available ||
		!result.DeviceStatus.Audio.Available {
		t.Fatalf("partial timeout summary=%+v", result.DeviceStatus)
	}
}

func TestRecoverDurableDeviceStatusResultDoesNotReadHardwareAgain(t *testing.T) {
	stateDir := t.TempDir()
	outbox, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	message := testRoutedMessage("durable-device-status-result", "status")
	if _, _, err := outbox.persistReceived(message); err != nil {
		t.Fatal(err)
	}
	entry, err := outbox.markActionIntent(message.messageID, "device-status")
	if err != nil {
		t.Fatal(err)
	}
	result := hardwareActionResult{
		OK: true, Service: "p1f-hwsvc", ActionProtocolVersion: actionProtocolVersion,
		RequestID: entry.Action.RequestID, Action: "device-status",
		Status: "completed", Reason: "ok", DeviceStatus: worstCaseDeviceStatusSummary(),
	}
	if _, err := outbox.markActionResult(message.messageID, result); err != nil {
		t.Fatal(err)
	}
	reopened, err := newDiskOutbox(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	var modelCalls atomic.Int32
	modelTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		modelCalls.Add(1)
		return nil, errors.New("model must not run for a durable device-status result")
	})
	var sendCalls atomic.Int32
	feishuTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		sendCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
			Body: io.NopCloser(strings.NewReader(`{"code":0}`)),
		}, nil
	})
	svc := newOutboxTestService(t, reopened, modelTransport, feishuTransport)
	fake := &fakeHardwareActionClient{err: errors.New("hardware must not be read again")}
	svc.hwsvc = fake
	if err := svc.recoverOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	shutdownOutboxService(t, svc)
	if modelCalls.Load() != 0 || fake.calls != 0 || sendCalls.Load() != 1 {
		t.Fatalf("model calls=%d hardware calls=%d send calls=%d",
			modelCalls.Load(), fake.calls, sendCalls.Load())
	}
	if count, size := reopened.stats(); count != 0 || size != 0 {
		t.Fatalf("recovered status left outbox count=%d bytes=%d", count, size)
	}
}

func TestDeviceStatusRejectsParameterizationAndInconsistentWireStates(t *testing.T) {
	if !allowedSemanticAction("device-status") || statusCommandAllowed("health") ||
		statusCommandAllowed("network.status extra") {
		t.Fatal("status allowlist is not exact")
	}
	if action, directive, err := parseActionDirective("P1F_ACTION:device-status"); err != nil || !directive || action != "device-status" {
		t.Fatalf("device directive action=%q directive=%t err=%v", action, directive, err)
	}
	if _, directive, err := parseActionDirective("P1F_ACTION:device-status network.status"); !directive || err == nil {
		t.Fatalf("parameterized directive directive=%t err=%v", directive, err)
	}
	badNetwork := strings.Replace(validDeviceStatusResponses["network.status"],
		`"interface":"wlan0"`, `"interface":"eth1"`, 1)
	if _, err := decodeNetworkStatus([]byte(badNetwork)); err == nil {
		t.Fatal("non-allowlisted network interface was accepted")
	}
	badMotor := strings.Replace(validDeviceStatusResponses["motor.status"],
		`"ready":false`, `"ready":true`, 1)
	if _, err := decodeMotorStatus([]byte(badMotor)); err == nil {
		t.Fatal("inconsistent motor readiness was accepted")
	}
	badAudio := strings.Replace(validDeviceStatusResponses["audio.status"],
		`"capture_configured":false`, `"capture_configured":true`, 1)
	if _, err := decodeAudioStatus([]byte(badAudio)); err == nil {
		t.Fatal("audio capture capability was invented")
	}
	badCamera := strings.Replace(validDeviceStatusResponses["vision.status"],
		`"sensor":"sc5336p"`, `"sensor":"other"`, 1)
	if _, err := decodeCameraStatus([]byte(badCamera)); err == nil {
		t.Fatal("non-P1F camera contract was accepted")
	}
}

func TestDeviceStatusDurableValidationFailsClosed(t *testing.T) {
	summary := worstCaseDeviceStatusSummary()
	requestID := hardwareActionRequestID("durable-device-status")
	result := hardwareActionResult{
		OK: true, Service: "p1f-hwsvc", ActionProtocolVersion: actionProtocolVersion,
		RequestID: requestID, Action: "device-status", Status: "completed", Reason: "ok",
		DeviceStatus: summary,
	}
	if err := validHardwareActionResult(result, requestID, "device-status"); err != nil {
		t.Fatal(err)
	}
	tampered := result
	tamperedSummary := *summary
	tamperedSummary.Motor.MotionAllowed = true
	tampered.DeviceStatus = &tamperedSummary
	if err := validHardwareActionResult(tampered, requestID, "device-status"); err == nil {
		t.Fatal("tampered motor permission was accepted")
	}
	missing := result
	missing.DeviceStatus = nil
	if err := validHardwareActionResult(missing, requestID, "device-status"); err == nil {
		t.Fatal("missing device status was accepted")
	}
	unrelated := result
	unrelated.CameraConfigured = true
	if err := validHardwareActionResult(unrelated, requestID, "device-status"); err == nil {
		t.Fatal("unrelated camera action payload was accepted")
	}
}

func TestDeviceStatusModelPromptKeepsReadOnlyBoundary(t *testing.T) {
	prompt := semanticActionSystemPrompt()
	for _, phrase := range []string{"device-status", "只读取四项固定状态", "不执行运动、采集、播放或文件操作"} {
		if !strings.Contains(prompt, phrase) {
			t.Fatalf("prompt lacks %q", phrase)
		}
	}
}
