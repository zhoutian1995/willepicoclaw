//go:build p1f_minimal

package main

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

type fakeCompanionHardware struct {
	status        companionVisionStatus
	visionCalls   int
	identityCalls int
	followCalls   int
	inspectCalls  int
	actionCalls   int
	action        string
	result        hardwareActionResult
	identity      companionOwnerIdentityResult
	followResult  hardwareActionResult
	err           error
	identityErr   error
}

type fakeCompanionGreetingSpeaker struct {
	calls int
	text  string
	err   error
}

func (f *fakeCompanionGreetingSpeaker) Speak(
	ctx context.Context, text string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.calls++
	f.text = text
	return f.err
}

func (f *fakeCompanionHardware) VisionStatus(context.Context) (companionVisionStatus, error) {
	f.visionCalls++
	return f.status, f.err
}

func (f *fakeCompanionHardware) DoAction(
	_ context.Context, messageID, action string,
) (hardwareActionResult, error) {
	if messageID == "" {
		return hardwareActionResult{}, fmt.Errorf("message ID is empty")
	}
	if action == "person-follow-bounded" {
		f.followCalls++
		if f.followResult.Status != "" {
			return f.followResult, f.err
		}
		return hardwareActionResult{
			Status: "completed", Reason: "ok", Action: action,
		}, f.err
	}
	if action == "camera-inspect-bounded" {
		f.inspectCalls++
		return hardwareActionResult{
			Status: "completed", Reason: "ok", Action: action,
		}, f.err
	}
	f.actionCalls++
	f.action = action
	return f.result, f.err
}

func (f *fakeCompanionHardware) OwnerIdentify(
	context.Context,
) (companionOwnerIdentityResult, error) {
	f.identityCalls++
	if f.identityErr != nil {
		return companionOwnerIdentityResult{}, f.identityErr
	}
	if f.identity.Outcome != "" {
		return f.identity, nil
	}
	outcome := f.status.IdentityState
	if outcome == "" {
		outcome = "uncertain"
	}
	return companionOwnerIdentityResult{
		OK: true, Service: "p1f-hwsvc", ProtocolVersion: actionProtocolVersion,
		Outcome: outcome, SimilarityMilli: f.status.IdentitySimilarityMilli,
		Frames: 16, FaceFrames: 16, ValidFeatures: 16, State: "cold",
		Generation: f.status.Generation,
	}, nil
}

type blockingCompanionHardware struct {
	started chan struct{}
	calls   atomic.Int32
}

func (f *blockingCompanionHardware) VisionStatus(
	context.Context,
) (companionVisionStatus, error) {
	return companionVisionStatus{}, errors.New("vision status is not used")
}

func (f *blockingCompanionHardware) DoAction(
	ctx context.Context, _, _ string,
) (hardwareActionResult, error) {
	f.calls.Add(1)
	close(f.started)
	<-ctx.Done()
	return hardwareActionResult{}, ctx.Err()
}

func (f *blockingCompanionHardware) OwnerIdentify(
	context.Context,
) (companionOwnerIdentityResult, error) {
	return companionOwnerIdentityResult{}, errors.New("owner identity is not used")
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
	if hardware.followCalls != 1 || hardware.identityCalls != 1 ||
		hardware.actionCalls != 1 || hardware.action != "play-cue" {
		t.Fatalf("follow=%d identity=%d actions=%d action=%q",
			hardware.followCalls, hardware.identityCalls,
			hardware.actionCalls, hardware.action)
	}
	if snapshot := runtime.machine.Snapshot(); !snapshot.OwnerPresent ||
		snapshot.GreetingPending || snapshot.GreetingInProgress ||
		snapshot.ActiveState != behaviorWaitingWake {
		t.Fatalf("snapshot after greeting = %+v", snapshot)
	}
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("duplicate poll: %v", err)
	}
	if hardware.actionCalls != 1 || hardware.followCalls != 2 ||
		hardware.identityCalls != 2 {
		t.Fatalf("duplicate poll actions=%d follow=%d identity=%d",
			hardware.actionCalls, hardware.followCalls, hardware.identityCalls)
	}
}

func TestCompanionRuntimePrefersSpokenGreeting(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("owner", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "play-cue"},
	}
	speaker := &fakeCompanionGreetingSpeaker{}
	runtime := newTestCompanionRuntime(t, hardware)
	if err := runtime.ConfigureSpokenGreeting(speaker, "welcome home"); err != nil {
		t.Fatal(err)
	}
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if speaker.calls != 1 || speaker.text != "welcome home" {
		t.Fatalf("spoken greeting calls=%d text=%q", speaker.calls, speaker.text)
	}
	if hardware.actionCalls != 0 {
		t.Fatalf("spoken greeting also played %d cue actions", hardware.actionCalls)
	}
	if snapshot := runtime.machine.Snapshot(); snapshot.ActiveState != behaviorWaitingWake ||
		snapshot.GreetingPending || snapshot.GreetingInProgress {
		t.Fatalf("spoken greeting snapshot=%+v", snapshot)
	}
}

func TestCompanionRuntimeFallsBackToCueWhenSpeechFails(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("owner", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "play-cue"},
	}
	speaker := &fakeCompanionGreetingSpeaker{err: errors.New("tts offline")}
	runtime := newTestCompanionRuntime(t, hardware)
	if err := runtime.ConfigureSpokenGreeting(speaker, "welcome home"); err != nil {
		t.Fatal(err)
	}
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if speaker.calls != 1 || hardware.actionCalls != 1 ||
		hardware.action != "play-cue" {
		t.Fatalf("speech calls=%d cue actions=%d action=%q",
			speaker.calls, hardware.actionCalls, hardware.action)
	}
	if snapshot := runtime.machine.Snapshot(); snapshot.ActiveState != behaviorWaitingWake ||
		snapshot.GreetingPending || snapshot.GreetingInProgress {
		t.Fatalf("fallback greeting snapshot=%+v", snapshot)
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
	if hardware.actionCalls != 0 || hardware.followCalls != 1 ||
		hardware.identityCalls != 1 {
		t.Fatalf("visitor actions=%d follow=%d identity=%d",
			hardware.actionCalls, hardware.followCalls, hardware.identityCalls)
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

func TestCompanionRuntimeMutePauseAndResumePersist(t *testing.T) {
	stateDir := t.TempDir()
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("visitor", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "play-cue"},
	}
	runtime, err := newCompanionRuntime(
		stateDir, behaviorTestDeviceID, hardware,
		time.Second, 5*time.Minute, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(2_000_000_000, 0)
	runtime.now = func() time.Time { return now }
	if err := runtime.SetMuted(true); err != nil {
		t.Fatal(err)
	}
	if status := runtime.ControlStatus(); !status.Muted || status.Paused ||
		status.State != behaviorMute || status.VoiceWindow {
		t.Fatalf("muted status = %+v", status)
	}
	if err := runtime.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	if status := runtime.ControlStatus(); !status.Muted || !status.Paused ||
		status.State != behaviorPaused || status.VoiceWindow {
		t.Fatalf("paused status = %+v", status)
	}

	restored, err := newCompanionRuntime(
		stateDir, behaviorTestDeviceID, hardware,
		time.Second, 5*time.Minute, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	restored.now = func() time.Time { return now }
	if status := restored.ControlStatus(); !status.Muted || !status.Paused ||
		status.State != behaviorPaused {
		t.Fatalf("restored control status = %+v", status)
	}
	if _, err := restored.DoAction(
		context.Background(), "restored-paused-action", "nod",
	); !errors.Is(err, errCompanionActionsBlocked) {
		t.Fatalf("restored paused action error=%v", err)
	}
	if hardware.actionCalls != 0 {
		t.Fatalf("restored pause reached hardware %d times", hardware.actionCalls)
	}
	if err := restored.SetMuted(false); err != nil {
		t.Fatal(err)
	}
	if err := restored.SetPaused(false); err != nil {
		t.Fatal(err)
	}
	if status := restored.ControlStatus(); status.Muted || status.Paused ||
		status.State != behaviorBooting {
		t.Fatalf("resumed control status = %+v", status)
	}
}

func TestCompanionRuntimePauseBlocksQueuedGreetingBeforeAction(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("owner", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "play-cue"},
	}
	runtime := newTestCompanionRuntime(t, hardware)
	runtime.mu.Lock()
	decision, err := runtime.machine.ApplyVisionStatus(runtime.now(), hardware.status)
	if err == nil {
		err = runtime.saveLocked()
	}
	runtime.mu.Unlock()
	if err != nil || !decision.GreetingRequested {
		t.Fatalf("queued greeting decision=%+v err=%v", decision, err)
	}
	if err := runtime.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	if err := runtime.performGreeting(context.Background()); err != nil {
		t.Fatalf("paused queued greeting returned an error: %v", err)
	}
	if hardware.actionCalls != 0 {
		t.Fatalf("paused queued greeting issued %d actions", hardware.actionCalls)
	}
}

func TestCompanionRuntimePauseBlocksActionsAndResumeAllowsOnlyNewAction(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("visitor", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "nod"},
	}
	runtime := newTestCompanionRuntime(t, hardware)
	if err := runtime.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	if runtime.ActionsAllowed() {
		t.Fatal("actions remained allowed while paused")
	}
	if _, err := runtime.DoAction(
		context.Background(), "paused-action", "nod",
	); !errors.Is(err, errCompanionActionsBlocked) {
		t.Fatalf("paused action error=%v", err)
	}
	if hardware.actionCalls != 0 {
		t.Fatalf("paused action reached hardware %d times", hardware.actionCalls)
	}
	if err := runtime.SetPaused(false); err != nil {
		t.Fatal(err)
	}
	if !runtime.ActionsAllowed() {
		t.Fatal("new actions remained blocked after resume")
	}
	if _, err := runtime.DoAction(
		context.Background(), "new-action-after-resume", "nod",
	); err != nil {
		t.Fatal(err)
	}
	if hardware.actionCalls != 1 {
		t.Fatalf("resume action calls=%d, want 1", hardware.actionCalls)
	}
}

func TestCompanionRuntimePauseCancelsInFlightAction(t *testing.T) {
	hardware := &blockingCompanionHardware{started: make(chan struct{})}
	runtime, err := newCompanionRuntime(
		t.TempDir(), behaviorTestDeviceID, hardware,
		time.Second, 5*time.Minute, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, actionErr := runtime.DoAction(
			context.Background(), "in-flight-action", "look-left-small",
		)
		result <- actionErr
	}()
	select {
	case <-hardware.started:
	case <-time.After(time.Second):
		t.Fatal("action did not reach the in-flight state")
	}
	if err := runtime.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, errCompanionActionsBlocked) {
			t.Fatalf("in-flight action error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("pause did not cancel the in-flight action")
	}
	if hardware.calls.Load() != 1 {
		t.Fatalf("in-flight hardware calls=%d", hardware.calls.Load())
	}
}

func TestCompanionRuntimeBacksOffOwnerIdentityBackendFailure(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("owner", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "play-cue"},
		identityErr: &companionOwnerIdentityFailure{
			Reason: "owner-identify-failed",
		},
	}
	runtime := newTestCompanionRuntime(t, hardware)
	now := time.Unix(2_000_000_000, 0)
	runtime.now = func() time.Time { return now }
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("first failed identity poll: %v", err)
	}
	if hardware.identityCalls != 1 || hardware.actionCalls != 0 {
		t.Fatalf("identity=%d actions=%d",
			hardware.identityCalls, hardware.actionCalls)
	}
	if snapshot := runtime.machine.Snapshot(); snapshot.OwnerPresent ||
		snapshot.PersonIdentity != behaviorIdentityUncertain {
		t.Fatalf("failed identity snapshot=%+v", snapshot)
	}
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("backoff poll: %v", err)
	}
	if hardware.identityCalls != 1 {
		t.Fatalf("identity retried during backoff: %d", hardware.identityCalls)
	}
	hardware.identityErr = nil
	hardware.status = runtimeVisionStatus("owner", 2, 2_000_000)
	now = now.Add(companionOwnerIdentityBackendCooldown + time.Millisecond)
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("post-backoff identity poll: %v", err)
	}
	if hardware.identityCalls != 2 || hardware.actionCalls != 1 {
		t.Fatalf("post-backoff identity=%d actions=%d",
			hardware.identityCalls, hardware.actionCalls)
	}
}

func TestCompanionRuntimeFreezesFollowAtMotorLogicalLimit(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("visitor", 1, 1_000_000),
		followResult: hardwareActionResult{
			Status: "rejected", Reason: "motor-logical-limit",
			Action: "person-follow-bounded",
		},
	}
	runtime := newTestCompanionRuntime(t, hardware)
	now := time.Unix(2_000_000_000, 0)
	runtime.now = func() time.Time { return now }
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("limit poll: %v", err)
	}
	if hardware.followCalls != 1 || hardware.inspectCalls != 0 ||
		hardware.identityCalls != 1 {
		t.Fatalf("limit follow=%d inspect=%d identity=%d",
			hardware.followCalls, hardware.inspectCalls,
			hardware.identityCalls)
	}
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("frozen poll: %v", err)
	}
	if hardware.followCalls != 1 || hardware.inspectCalls != 1 {
		t.Fatalf("frozen follow=%d inspect=%d",
			hardware.followCalls, hardware.inspectCalls)
	}
	hardware.followResult = hardwareActionResult{}
	now = now.Add(companionFollowLimitRetryBase + time.Millisecond)
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatalf("follow retry poll: %v", err)
	}
	if hardware.followCalls != 2 || hardware.inspectCalls != 1 {
		t.Fatalf("retry follow=%d inspect=%d",
			hardware.followCalls, hardware.inspectCalls)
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
