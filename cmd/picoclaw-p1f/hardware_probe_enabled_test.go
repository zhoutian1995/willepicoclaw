//go:build p1f_minimal && p1f_hardware_probe

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func setHardwareProbeTestOptions(t *testing.T, requested bool, action, socket, messageID string, timeoutMS int) {
	t.Helper()
	previousRequested := hardwareProbeRequested
	previousAction := hardwareProbeAction
	previousSocket := hardwareProbeSocket
	previousMessageID := hardwareProbeMessageID
	previousTimeoutMS := hardwareProbeTimeoutMS
	hardwareProbeRequested = requested
	hardwareProbeAction = action
	hardwareProbeSocket = socket
	hardwareProbeMessageID = messageID
	hardwareProbeTimeoutMS = timeoutMS
	t.Cleanup(func() {
		hardwareProbeRequested = previousRequested
		hardwareProbeAction = previousAction
		hardwareProbeSocket = previousSocket
		hardwareProbeMessageID = previousMessageID
		hardwareProbeTimeoutMS = previousTimeoutMS
	})
}

func TestHardwareProbeUsesRealUnixActionClient(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "hwsvc.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	const messageID = "probe-message-1"
	const action = "look-left-small"
	requestID := hardwareActionRequestID(messageID)
	serverErr := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverErr <- acceptErr
			return
		}
		defer connection.Close()
		line, readErr := bufio.NewReader(connection).ReadString('\n')
		if readErr != nil {
			serverErr <- readErr
			return
		}
		parts := strings.Split(strings.TrimSuffix(line, "\n"), "|")
		if len(parts) != 5 || parts[0] != "action.v1" || parts[1] != requestID ||
			parts[3] != "0" || parts[4] != action {
			serverErr <- fmt.Errorf("unexpected request %q", line)
			return
		}
		deadlineMS, parseErr := strconv.ParseInt(parts[2], 10, 64)
		if parseErr != nil || deadlineMS <= time.Now().UnixMilli() {
			serverErr <- fmt.Errorf("invalid request deadline %q", parts[2])
			return
		}
		_, writeErr := fmt.Fprintf(connection,
			`{"ok":false,"service":"p1f-hwsvc","action_protocol_version":1,`+
				`"request_id":"%s","action":"%s","status":"rejected",`+
				`"reason":"motor-identity-unknown","generation":4,`+
				`"camera_state":"cold","camera_ready":false,"camera_configured":true}`+"\n",
			requestID, action)
		serverErr <- writeErr
	}()

	setHardwareProbeTestOptions(t, true, action, socketPath, messageID, 2000)
	var output bytes.Buffer
	handled, err := runHardwareProbeIfRequested(&output)
	if err != nil {
		t.Fatal(err)
	}
	if !handled {
		t.Fatal("probe request was not handled")
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	var result hardwareActionResult
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.OK || result.Status != "rejected" || result.Reason != "motor-identity-unknown" ||
		result.RequestID != requestID || result.Action != action || result.Generation != 4 {
		t.Fatalf("unexpected result %+v", result)
	}
}

func TestHardwareProbeValidation(t *testing.T) {
	tests := []struct {
		name      string
		requested bool
		action    string
		socket    string
		messageID string
		timeoutMS int
		handled   bool
		wantError bool
	}{
		{name: "not requested", socket: defaultHWServiceSocket, timeoutMS: 2000},
		{name: "missing action", requested: true, socket: defaultHWServiceSocket, messageID: "id", timeoutMS: 2000, handled: true, wantError: true},
		{name: "unsupported action", requested: true, action: "raw-motor", socket: defaultHWServiceSocket, messageID: "id", timeoutMS: 2000, handled: true, wantError: true},
		{name: "missing message", requested: true, action: "stop-all", socket: defaultHWServiceSocket, timeoutMS: 2000, handled: true, wantError: true},
		{name: "relative socket", requested: true, action: "stop-all", socket: "hwsvc.sock", messageID: "id", timeoutMS: 2000, handled: true, wantError: true},
		{name: "short timeout", requested: true, action: "stop-all", socket: defaultHWServiceSocket, messageID: "id", timeoutMS: 999, handled: true, wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setHardwareProbeTestOptions(t, test.requested, test.action, test.socket, test.messageID, test.timeoutMS)
			var output bytes.Buffer
			handled, err := runHardwareProbeIfRequested(&output)
			if handled != test.handled || (err != nil) != test.wantError {
				t.Fatalf("handled=%t err=%v", handled, err)
			}
			if output.Len() != 0 {
				t.Fatalf("unexpected output %q", output.String())
			}
		})
	}
}
