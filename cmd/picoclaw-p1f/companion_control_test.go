//go:build p1f_minimal

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fakeCompanionControlTarget struct {
	mu     sync.Mutex
	muted  bool
	paused bool
}

func (f *fakeCompanionControlTarget) SetMuted(enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.muted = enabled
	return nil
}

func (f *fakeCompanionControlTarget) SetPaused(enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = enabled
	return nil
}

func (f *fakeCompanionControlTarget) ControlStatus() companionControlStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := behaviorIdle
	if f.paused {
		state = behaviorPaused
	} else if f.muted {
		state = behaviorMute
	}
	return companionControlStatus{
		State: state, Muted: f.muted, Paused: f.paused,
	}
}

type fakeCompanionControlStopper struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeCompanionControlStopper) StopAll(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.err
}

func waitForCompanionControlSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Lstat(path); err == nil &&
			info.Mode()&os.ModeSocket != 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("companion control socket did not appear: %s", path)
}

func TestCompanionControlServerCommands(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "control.sock")
	target := &fakeCompanionControlTarget{}
	stopper := &fakeCompanionControlStopper{}
	server, err := newCompanionControlServer(socketPath, target, stopper)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx) }()
	waitForCompanionControlSocket(t, socketPath)
	second, err := newCompanionControlServer(socketPath, target, stopper)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Run(context.Background()); err == nil ||
		err.Error() != "companion control socket is already active" {
		t.Fatalf("second control server error = %v", err)
	}

	for _, test := range []struct {
		command string
		muted   bool
		paused  bool
		state   behaviorState
	}{
		{"status", false, false, behaviorIdle},
		{"mute", true, false, behaviorMute},
		{"unmute", false, false, behaviorIdle},
		{"pause", false, true, behaviorPaused},
		{"resume", false, false, behaviorIdle},
	} {
		response, err := sendCompanionControlCommand(socketPath, test.command)
		if err != nil {
			t.Fatalf("%s: %v", test.command, err)
		}
		if !response.OK || response.Muted != test.muted ||
			response.Paused != test.paused || response.State != test.state {
			t.Fatalf("%s: unexpected response: %+v", test.command, response)
		}
	}
	stopper.mu.Lock()
	stopCalls := stopper.calls
	stopper.mu.Unlock()
	if stopCalls != 1 {
		t.Fatalf("pause issued %d stop-all calls", stopCalls)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("companion control server did not stop")
	}
	if _, err := os.Lstat(socketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control socket was not removed: %v", err)
	}
}

func TestCompanionControlPauseKeepsPausedOnStopFailure(t *testing.T) {
	target := &fakeCompanionControlTarget{}
	stopper := &fakeCompanionControlStopper{err: errors.New("stop failed")}
	server, err := newCompanionControlServer(
		"/tmp/p1f-control-test.sock", target, stopper,
	)
	if err != nil {
		t.Fatal(err)
	}
	response := server.execute(context.Background(), "pause")
	if response.OK || !response.Paused ||
		response.Error != "pause persisted but stop-all failed: stop failed" {
		t.Fatalf("unexpected failed pause response: %+v", response)
	}
	if response := server.execute(context.Background(), "sleep"); response.OK {
		t.Fatalf("sleep command unexpectedly accepted: %+v", response)
	}
}

func TestCompanionControlRejectsBadSocketPath(t *testing.T) {
	target := &fakeCompanionControlTarget{}
	if _, err := newCompanionControlServer("relative.sock", target, nil); err == nil {
		t.Fatal("relative control socket was accepted")
	}
	if _, err := sendCompanionControlCommand("/tmp/missing.sock", "sleep"); err == nil {
		t.Fatal("unknown companion control command was accepted")
	}
}
