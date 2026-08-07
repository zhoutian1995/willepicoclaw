//go:build p1f_minimal

package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

type fakeCompanionHardware struct {
	status      companionVisionStatus
	visionCalls int
	actionCalls int
	action      string
	result      hardwareActionResult
	err         error
}

func (f *fakeCompanionHardware) VisionStatus(context.Context) (companionVisionStatus, error) {
	f.visionCalls++
	return f.status, f.err
}

func (f *fakeCompanionHardware) DoAction(
	_ context.Context, messageID, action string,
) (hardwareActionResult, error) {
	f.actionCalls++
	f.action = action
	if messageID == "" {
		return hardwareActionResult{}, fmt.Errorf("message ID is empty")
	}
	return f.result, f.err
}

func runtimeVisionStatus(identity string, generation, pts uint64) companionVisionStatus {
	status := companionVisionStatus{
		OK: true, Service: "p1f-hwsvc", ProtocolVersion: actionProtocolVersion,
		Configured: true, State: "cold", Generation: generation,
		Width: 640, Height: 352, ProbeLastPTS: pts,
		PersonProbe: true, PersonCold: true, PersonFrames: 16,
		PersonDetections: 1, PersonStatusVersion: 1,
		PersonEventSequence: 1, PersonFrameID: 16, PersonPTSUS: pts,
		PersonState: "present", PersonDirection: "center", PersonCount: 1,
		PersonConfidenceMilli: 900, PersonTargetXMilli: 400,
		PersonTargetYMilli: 200, PersonTargetWidthMilli: 200,
		PersonTargetHeightMilli: 500, PersonTrackID: 7,
		PersonTargetValid: true, PersonTrackingAllowed: true,
		IdentityState: identity, IdentityGeneration: 1,
	}
	if identity == "owner" {
		status.IdentitySimilarityMilli = 830
	} else if identity == "visitor" {
		status.IdentitySimilarityMilli = 240
	}
	return status
}

func newTestCompanionRuntime(
	t *testing.T, hardware *fakeCompanionHardware,
) *companionRuntime {
	t.Helper()
	runtime, err := newCompanionRuntime(
		t.TempDir(), behaviorTestDeviceID, hardware,
		time.Second, 5*time.Minute, time.Second,
	)
	if err != nil {
		t.Fatalf("newCompanionRuntime: %v", err)
	}
	now := time.Unix(2_000_000_000, 0)
	runtime.now = func() time.Time { return now }
	if err := runtime.SetNetworkOnline(true); err != nil {
		t.Fatalf("SetNetworkOnline: %v", err)
	}
	return runtime
}

func TestCompanionRuntimeGreetsVerifiedOwnerOnce(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("owner", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "play-cue"},
	}
	runtime := newTestCompanionRuntime(t, hardware)
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("first poll: %v", err)
	}
	if hardware.actionCalls != 1 || hardware.action != "play-cue" {
		t.Fatalf("actions=%d action=%q", hardware.actionCalls, hardware.action)
	}
	if snapshot := runtime.machine.Snapshot(); !snapshot.OwnerPresent ||
		snapshot.GreetingPending || snapshot.GreetingInProgress ||
		snapshot.ActiveState != behaviorWaitingWake {
		t.Fatalf("snapshot after greeting = %+v", snapshot)
	}
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("duplicate poll: %v", err)
	}
	if hardware.actionCalls != 1 {
		t.Fatalf("duplicate status replayed greeting: %d", hardware.actionCalls)
	}
}

func TestCompanionRuntimeDoesNotGreetVisitor(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("visitor", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "play-cue"},
	}
	runtime := newTestCompanionRuntime(t, hardware)
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if hardware.actionCalls != 0 {
		t.Fatalf("visitor triggered %d actions", hardware.actionCalls)
	}
	if snapshot := runtime.machine.Snapshot(); snapshot.OwnerPresent ||
		snapshot.PersonIdentity != behaviorIdentityVisitor {
		t.Fatalf("visitor snapshot = %+v", snapshot)
	}
}

func TestCompanionRuntimeGreetingFailureEntersCooldown(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("owner", 1, 1_000_000),
		result: hardwareActionResult{Status: "rejected", Reason: "audio-not-ready"},
	}
	runtime := newTestCompanionRuntime(t, hardware)
	if err := runtime.pollOnce(context.Background()); err == nil {
		t.Fatal("greeting failure was accepted")
	}
	if snapshot := runtime.machine.Snapshot(); snapshot.GreetingPending ||
		snapshot.GreetingInProgress || snapshot.ActiveState != behaviorIdle ||
		snapshot.CooldownUntilUnixMilli == 0 {
		t.Fatalf("failure snapshot = %+v", snapshot)
	}
}

func TestWaitForCompanionCloudRetriesWithoutStoppingLocalRuntime(t *testing.T) {
	previous := companionCloudRetryDelay
	companionCloudRetryDelay = time.Millisecond
	t.Cleanup(func() { companionCloudRetryDelay = previous })
	calls := 0
	err := waitForCompanionCloud(context.Background(), func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("offline")
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("waitForCompanionCloud calls=%d err=%v", calls, err)
	}
}

func TestCompanionRuntimeRestartClearsTransientStoppingState(t *testing.T) {
	stateDir := t.TempDir()
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("visitor", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "play-cue"},
	}
	first, err := newCompanionRuntime(
		stateDir, behaviorTestDeviceID, hardware,
		time.Second, 5*time.Minute, time.Second,
	)
	if err != nil {
		t.Fatalf("first runtime: %v", err)
	}
	if err := first.stop(); err != nil {
		t.Fatalf("stop first runtime: %v", err)
	}
	second, err := newCompanionRuntime(
		stateDir, behaviorTestDeviceID, hardware,
		time.Second, 5*time.Minute, time.Second,
	)
	if err != nil {
		t.Fatalf("restore runtime: %v", err)
	}
	snapshot := second.machine.Snapshot()
	if snapshot.Stopping || snapshot.ActiveState != behaviorIdle {
		t.Fatalf("restored transient stop state: %+v", snapshot)
	}
}
