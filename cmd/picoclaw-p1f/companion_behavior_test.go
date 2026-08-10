//go:build p1f_minimal

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const behaviorTestDeviceID = "f41c26ea332b"

func behaviorEvent(
	now time.Time, kind behaviorHardwareEventKind, identity behaviorIdentity,
	generation, eventID, monotonic uint64,
) behaviorHardwareEvent {
	return behaviorHardwareEvent{
		ProtocolVersion: companionBehaviorProtocolVersion,
		EventID:         eventID, MonotonicMillis: monotonic,
		ExpiresUnixMilli: now.Add(time.Minute).UnixMilli(),
		DeviceID:         behaviorTestDeviceID, HWGeneration: generation,
		Kind: kind, Identity: identity,
	}
}

func readyBehaviorMachine(t *testing.T, online bool) (*companionBehaviorMachine, time.Time) {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	machine, err := newCompanionBehaviorMachine(behaviorTestDeviceID, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if state := machine.SetNetworkOnline(now, online).State; state != behaviorBooting {
		t.Fatalf("network before hardware state=%q", state)
	}
	decision, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorHardwareReady, behaviorIdentityNone, 1, 1, 1),
	)
	if err != nil {
		t.Fatal(err)
	}
	want := behaviorIdle
	if !online {
		want = behaviorOffline
	}
	if decision.State != want {
		t.Fatalf("ready state=%q want=%q", decision.State, want)
	}
	return machine, now
}

func TestCompanionBehaviorArrivalCooldownAndCycleDedupe(t *testing.T) {
	machine, now := readyBehaviorMachine(t, true)
	decision, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorOwnerPresent, behaviorIdentityOwner, 1, 2, 2),
	)
	if err != nil || !decision.GreetingRequested || decision.LocalOnly ||
		decision.State != behaviorOwnerArrival {
		t.Fatalf("first arrival decision=%+v err=%v", decision, err)
	}
	if _, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorOwnerPresent, behaviorIdentityOwner, 1, 3, 3),
	); err != nil {
		t.Fatal(err)
	}
	if machine.Snapshot().ArrivalCycle != 1 {
		t.Fatalf("duplicate owner event created another cycle: %+v", machine.Snapshot())
	}
	if decision, err = machine.MarkGreetingStarted(now); err != nil || decision.State != behaviorGreeting {
		t.Fatalf("greeting start=%+v err=%v", decision, err)
	}
	if decision, err = machine.MarkGreetingFinished(now); err != nil || decision.State != behaviorWaitingWake {
		t.Fatalf("greeting finish=%+v err=%v", decision, err)
	}
	if _, err = machine.ApplyHardwareEvent(
		now.Add(time.Second), behaviorEvent(now.Add(time.Second), behaviorOwnerLeft, behaviorIdentityNone, 1, 4, 4),
	); err != nil {
		t.Fatal(err)
	}
	decision, err = machine.ApplyHardwareEvent(
		now.Add(2*time.Second), behaviorEvent(now.Add(2*time.Second), behaviorOwnerPresent, behaviorIdentityOwner, 1, 5, 5),
	)
	if err != nil || decision.GreetingRequested {
		t.Fatalf("cooldown arrival decision=%+v err=%v", decision, err)
	}
	if _, err = machine.ApplyHardwareEvent(
		now.Add(3*time.Second), behaviorEvent(now.Add(3*time.Second), behaviorOwnerLeft, behaviorIdentityNone, 1, 6, 6),
	); err != nil {
		t.Fatal(err)
	}
	afterCooldown := now.Add(6 * time.Minute)
	decision, err = machine.ApplyHardwareEvent(
		afterCooldown, behaviorEvent(afterCooldown, behaviorOwnerPresent, behaviorIdentityOwner, 1, 7, 7),
	)
	if err != nil || !decision.GreetingRequested || machine.Snapshot().ArrivalCycle != 3 {
		t.Fatalf("post-cooldown arrival decision=%+v snapshot=%+v err=%v",
			decision, machine.Snapshot(), err)
	}
}

func TestCompanionBehaviorBlockingModesConsumeCurrentArrival(t *testing.T) {
	tests := map[string]func(*companionBehaviorMachine, time.Time, bool) behaviorDecision{
		"privacy": (*companionBehaviorMachine).SetPrivacy,
		"sleep":   (*companionBehaviorMachine).SetSleeping,
		"mute":    (*companionBehaviorMachine).SetMuted,
		"pause":   (*companionBehaviorMachine).SetPaused,
	}
	for name, setMode := range tests {
		t.Run(name, func(t *testing.T) {
			machine, now := readyBehaviorMachine(t, true)
			if decision := setMode(machine, now, true); !decision.CancelActive {
				t.Fatalf("enable %s decision=%+v", name, decision)
			}
			decision, err := machine.ApplyHardwareEvent(
				now, behaviorEvent(now, behaviorOwnerPresent, behaviorIdentityOwner, 1, 2, 2),
			)
			if err != nil || decision.GreetingRequested {
				t.Fatalf("blocked arrival decision=%+v err=%v", decision, err)
			}
			setMode(machine, now, false)
			decision, err = machine.ApplyHardwareEvent(
				now, behaviorEvent(now, behaviorOwnerPresent, behaviorIdentityOwner, 1, 3, 3),
			)
			if err != nil || decision.GreetingRequested {
				t.Fatalf("same arrival replayed after %s disabled: %+v err=%v", name, decision, err)
			}
		})
	}
}

func TestCompanionBehaviorOfflineGreetingIsLocalAndNotReplayed(t *testing.T) {
	machine, now := readyBehaviorMachine(t, false)
	decision, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorOwnerPresent, behaviorIdentityOwner, 1, 2, 2),
	)
	if err != nil || !decision.GreetingRequested || !decision.LocalOnly ||
		decision.State != behaviorOffline {
		t.Fatalf("offline arrival decision=%+v err=%v", decision, err)
	}
	decision = machine.SetNetworkOnline(now.Add(time.Second), true)
	if decision.GreetingRequested || decision.State != behaviorOwnerArrival {
		t.Fatalf("network restore replayed greeting: %+v", decision)
	}
}

func TestCompanionBehaviorRejectsReplayExpiryAndGenerationDrift(t *testing.T) {
	machine, now := readyBehaviorMachine(t, true)
	for name, event := range map[string]behaviorHardwareEvent{
		"duplicate":              behaviorEvent(now, behaviorPersonPresence, behaviorIdentityVisitor, 1, 1, 2),
		"old-monotonic":          behaviorEvent(now, behaviorPersonPresence, behaviorIdentityVisitor, 1, 2, 1),
		"wrong-generation":       behaviorEvent(now, behaviorPersonPresence, behaviorIdentityVisitor, 2, 2, 2),
		"owner-without-identity": behaviorEvent(now, behaviorOwnerPresent, behaviorIdentityVisitor, 1, 2, 2),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := machine.ApplyHardwareEvent(now, event); err == nil {
				t.Fatalf("unsafe event accepted: %+v", event)
			}
		})
	}
	expired := behaviorEvent(now, behaviorPersonPresence, behaviorIdentityVisitor, 1, 2, 2)
	expired.ExpiresUnixMilli = now.UnixMilli()
	if _, err := machine.ApplyHardwareEvent(now, expired); err == nil {
		t.Fatal("expired event accepted")
	}
	decision, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorHardwareReady, behaviorIdentityNone, 2, 1, 1),
	)
	if err != nil || decision.State != behaviorIdle || machine.Snapshot().HardwareGeneration != 2 {
		t.Fatalf("new generation decision=%+v snapshot=%+v err=%v",
			decision, machine.Snapshot(), err)
	}
}

func TestCompanionBehaviorPersonPresenceNeverCreatesOwnerGreeting(t *testing.T) {
	machine, now := readyBehaviorMachine(t, true)
	for index, identity := range []behaviorIdentity{
		behaviorIdentityVisitor, behaviorIdentityUncertain, behaviorIdentityNone,
	} {
		decision, err := machine.ApplyHardwareEvent(
			now, behaviorEvent(now, behaviorPersonPresence, identity, 1,
				uint64(index+2), uint64(index+2)),
		)
		if err != nil || decision.GreetingRequested || machine.Snapshot().OwnerPresent {
			t.Fatalf("presence identity=%q decision=%+v snapshot=%+v err=%v",
				identity, decision, machine.Snapshot(), err)
		}
	}
	owner := behaviorEvent(now, behaviorPersonPresence, behaviorIdentityOwner, 1, 5, 5)
	if _, err := machine.ApplyHardwareEvent(now, owner); err == nil {
		t.Fatal("person presence escalated to owner")
	}
}

func TestCompanionBehaviorFaultAndStopCancelActive(t *testing.T) {
	machine, now := readyBehaviorMachine(t, true)
	if _, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorOwnerPresent, behaviorIdentityOwner, 1, 2, 2),
	); err != nil {
		t.Fatal(err)
	}
	decision, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorHardwareFault, behaviorIdentityNone, 1, 3, 3),
	)
	if err != nil || decision.State != behaviorFault || !decision.CancelActive {
		t.Fatalf("fault decision=%+v err=%v", decision, err)
	}
	decision = machine.Stop(now)
	if decision.State != behaviorStopping || !decision.CancelActive {
		t.Fatalf("stop decision=%+v", decision)
	}
}

func validVisionStatus() companionVisionStatus {
	return companionVisionStatus{
		OK: true, Service: "p1f-hwsvc", ProtocolVersion: actionProtocolVersion,
		Configured: true, Ready: false, State: "cold", Generation: 3,
		Width: 640, Height: 352, ProbeLastPTS: 2_000_000,
		PersonProbe: true, PersonCold: true, PersonFrames: 16,
		PersonDetections: 1, PersonStatusVersion: 1, PersonEventSequence: 2,
		PersonFrameID: 16, PersonPTSUS: 2_000_000,
		PersonState: "present", PersonDirection: "center", PersonCount: 1,
		PersonConfidenceMilli: 875, PersonTargetXMilli: 400,
		PersonTargetYMilli: 100, PersonTargetWidthMilli: 250,
		PersonTargetHeightMilli: 700, PersonTrackID: 42,
		PersonTargetValid: true, PersonTrackingAllowed: true,
		PersonShouldEmit: false,
	}
}

func TestCompanionVisionStatusMapsPersonToVisitorOnly(t *testing.T) {
	machine, now := readyBehaviorMachine(t, true)
	status := validVisionStatus()
	decision, err := machine.ApplyVisionStatus(now, status)
	if err != nil || decision.GreetingRequested ||
		machine.Snapshot().PersonIdentity != behaviorIdentityVisitor ||
		machine.Snapshot().OwnerPresent {
		t.Fatalf("vision decision=%+v snapshot=%+v err=%v",
			decision, machine.Snapshot(), err)
	}
	for name, mutate := range map[string]func(*companionVisionStatus){
		"service": func(value *companionVisionStatus) { value.Service = "other" },
		"running": func(value *companionVisionStatus) {
			value.Ready = true
			value.State = "running"
			value.PersonCold = false
		},
		"frames":    func(value *companionVisionStatus) { value.PersonFrames = 15 },
		"frame-id":  func(value *companionVisionStatus) { value.PersonFrameID = 15 },
		"pts":       func(value *companionVisionStatus) { value.PersonPTSUS-- },
		"ambiguous": func(value *companionVisionStatus) { value.PersonCount = 2 },
		"range":     func(value *companionVisionStatus) { value.PersonConfidenceMilli = 1001 },
		"direction": func(value *companionVisionStatus) { value.PersonDirection = "behind" },
		"version":   func(value *companionVisionStatus) { value.PersonStatusVersion = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := validVisionStatus()
			mutate(&candidate)
			if _, err := machine.ApplyVisionStatus(now, candidate); err == nil {
				t.Fatalf("invalid status accepted: %+v", candidate)
			}
		})
	}
}

func TestDecodeCompanionVisionStatusRejectsDuplicateKeys(t *testing.T) {
	data, err := json.Marshal(validVisionStatus())
	if err != nil {
		t.Fatal(err)
	}
	duplicate := append(append([]byte{}, data[:len(data)-1]...),
		[]byte(`,"generation":4}`)...)
	if _, err := decodeCompanionVisionStatus(duplicate); err == nil {
		t.Fatal("duplicate vision status key accepted")
	}
}

func TestCompanionVisionStatusMapsNoneAndUncertainWithoutGreeting(t *testing.T) {
	for name, configure := range map[string]func(*companionVisionStatus){
		"none": func(status *companionVisionStatus) {
			status.PersonDetections = 0
			status.PersonEventSequence = 0
			status.PersonState = "none"
			status.PersonDirection = "none"
			status.PersonCount = 0
			status.PersonConfidenceMilli = 0
			status.PersonTargetXMilli = 0
			status.PersonTargetYMilli = 0
			status.PersonTargetWidthMilli = 0
			status.PersonTargetHeightMilli = 0
			status.PersonTrackID = 0
			status.PersonTargetValid = false
			status.PersonTrackingAllowed = false
		},
		"uncertain": func(status *companionVisionStatus) {
			status.PersonState = "uncertain"
			status.PersonTrackingAllowed = false
		},
	} {
		t.Run(name, func(t *testing.T) {
			machine, now := readyBehaviorMachine(t, true)
			status := validVisionStatus()
			configure(&status)
			decision, err := machine.ApplyVisionStatus(now, status)
			if err != nil || decision.GreetingRequested || machine.Snapshot().OwnerPresent {
				t.Fatalf("decision=%+v snapshot=%+v err=%v", decision, machine.Snapshot(), err)
			}
			want := behaviorIdentityUncertain
			if name == "none" {
				want = behaviorIdentityNone
			}
			if machine.Snapshot().PersonIdentity != want {
				t.Fatalf("identity=%q want=%q", machine.Snapshot().PersonIdentity, want)
			}
		})
	}
}

func TestCompanionVisionStatusRejectsReplayEquivocationAndPTSRegression(t *testing.T) {
	machine, now := readyBehaviorMachine(t, true)
	status := validVisionStatus()
	if _, err := machine.ApplyVisionStatus(now, status); err != nil {
		t.Fatal(err)
	}
	snapshot := machine.Snapshot()
	decision, err := machine.ApplyVisionStatus(now, status)
	if err != nil || decision.Reason != "person-presence-duplicate" ||
		machine.Snapshot() != snapshot {
		t.Fatalf("duplicate decision=%+v snapshot=%+v err=%v", decision, machine.Snapshot(), err)
	}
	equivocated := status
	equivocated.PersonConfidenceMilli++
	if _, err := machine.ApplyVisionStatus(now, equivocated); err == nil {
		t.Fatal("same generation with changed metadata accepted")
	}
	regressed := status
	regressed.Generation--
	if _, err := machine.ApplyVisionStatus(now, regressed); err == nil {
		t.Fatal("regressed generation accepted")
	}
	next := status
	next.Generation++
	next.ProbeLastPTS--
	next.PersonPTSUS--
	if _, err := machine.ApplyVisionStatus(now, next); err == nil {
		t.Fatal("advanced generation with regressed PTS accepted")
	}
}

func TestHardwareGenerationResetClearsVisionReplayBoundary(t *testing.T) {
	machine, now := readyBehaviorMachine(t, true)
	status := validVisionStatus()
	if _, err := machine.ApplyVisionStatus(now, status); err != nil {
		t.Fatal(err)
	}
	if _, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorHardwareReady, behaviorIdentityNone, 2, 1, 1),
	); err != nil {
		t.Fatal(err)
	}
	cleared := machine.Snapshot()
	if cleared.LastVisionGeneration != 0 || cleared.LastVisionDigest != "" ||
		cleared.PersonIdentity != behaviorIdentityNone {
		t.Fatalf("vision replay boundary not cleared: %+v", cleared)
	}
	status.Generation = 1
	status.ProbeLastPTS = 1000
	status.PersonPTSUS = 1000
	if _, err := machine.ApplyVisionStatus(now, status); err != nil {
		t.Fatalf("new hardware generation did not accept fresh vision source: %v", err)
	}
}

func TestCompanionVisionStatusCannotOverwriteVerifiedOwner(t *testing.T) {
	machine, now := readyBehaviorMachine(t, true)
	if _, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorOwnerPresent, behaviorIdentityOwner, 1, 2, 2),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := machine.ApplyVisionStatus(now, validVisionStatus()); err != nil {
		t.Fatal(err)
	}
	snapshot := machine.Snapshot()
	if !snapshot.OwnerPresent || snapshot.PersonIdentity != behaviorIdentityOwner ||
		snapshot.LastVisionGeneration != 3 {
		t.Fatalf("generic vision changed verified owner: %+v", snapshot)
	}
}

func TestUnixHardwareVisionStatusClient(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "hwsvc.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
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
		if line != "vision.status\n" {
			serverErr <- fmt.Errorf("unexpected command %q", line)
			return
		}
		data, marshalErr := json.Marshal(validVisionStatus())
		if marshalErr == nil {
			_, marshalErr = connection.Write(append(data, '\n'))
		}
		serverErr <- marshalErr
	}()
	client := newUnixHardwareActionClient(socketPath, time.Second)
	status, err := client.VisionStatus(context.Background())
	if err != nil || status.PersonState != "present" || status.PersonFrames != 16 {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestCompanionBehaviorStoreRoundTripAndMetadataGates(t *testing.T) {
	stateDir := t.TempDir()
	store, err := openCompanionBehaviorStore(stateDir, behaviorTestDeviceID)
	if err != nil {
		t.Fatal(err)
	}
	machine, now := readyBehaviorMachine(t, true)
	if _, err := machine.ApplyVisionStatus(now, validVisionStatus()); err != nil {
		t.Fatal(err)
	}
	if _, err := machine.ApplyHardwareEvent(
		now, behaviorEvent(now, behaviorOwnerPresent, behaviorIdentityOwner, 1, 2, 2),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := machine.MarkGreetingStarted(now); err != nil {
		t.Fatal(err)
	}
	if _, err := machine.MarkGreetingFinished(now); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(machine.Snapshot()); err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Lstat(store.dir)
	if err != nil || dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("behavior dir mode=%v err=%v", dirInfo.Mode().Perm(), err)
	}
	fileInfo, err := os.Lstat(store.path)
	if err != nil || fileInfo.Mode().Perm() != 0600 {
		t.Fatalf("behavior file mode=%v err=%v", fileInfo.Mode().Perm(), err)
	}
	snapshot, exists, err := store.Load()
	if err != nil || !exists {
		t.Fatalf("load exists=%v err=%v", exists, err)
	}
	restored, err := restoreCompanionBehaviorMachine(snapshot, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := restored.ApplyHardwareEvent(
		now.Add(time.Second), behaviorEvent(now.Add(time.Second), behaviorOwnerPresent, behaviorIdentityOwner, 1, 3, 3),
	)
	if err != nil || decision.GreetingRequested {
		t.Fatalf("restart replayed current arrival: %+v err=%v", decision, err)
	}

	backup := store.path + ".backup"
	if err := os.Link(store.path, backup); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(); err == nil {
		t.Fatal("hard-linked behavior snapshot accepted")
	}
	if err := os.Remove(backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(store.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(stateDir, "missing"), store.path); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(); err == nil {
		t.Fatal("symlinked behavior snapshot accepted")
	}
}

func TestDecodeCompanionBehaviorSnapshotRejectsUnknownAndTrailingData(t *testing.T) {
	machine, _ := readyBehaviorMachine(t, true)
	data, err := json.Marshal(machine.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatal(err)
	}
	object["unexpected"] = true
	unknown, _ := json.Marshal(object)
	if _, err := decodeCompanionBehaviorSnapshot(unknown); err == nil {
		t.Fatal("unknown snapshot field accepted")
	}
	if _, err := decodeCompanionBehaviorSnapshot(append(data, []byte("{}")...)); err == nil {
		t.Fatal("trailing snapshot data accepted")
	}
	invalid := machine.Snapshot()
	invalid.HandledArrivalCycle = invalid.ArrivalCycle + 1
	invalidData, _ := json.Marshal(invalid)
	if _, err := decodeCompanionBehaviorSnapshot(invalidData); err == nil {
		t.Fatal("invalid cycle counters accepted")
	}
}

func TestCompanionBehaviorConstructorRejectsUnsafeInputs(t *testing.T) {
	if _, err := newCompanionBehaviorMachine("bad", time.Minute); err == nil {
		t.Fatal("invalid device ID accepted")
	}
	if _, err := newCompanionBehaviorMachine(behaviorTestDeviceID, 0); err == nil {
		t.Fatal("zero cooldown accepted")
	}
	if _, err := restoreCompanionBehaviorMachine(companionBehaviorSnapshot{}, time.Minute); err == nil {
		t.Fatal("empty snapshot accepted")
	}
	if _, err := openCompanionBehaviorStore("", behaviorTestDeviceID); err == nil {
		t.Fatal("empty state directory accepted")
	}
}

func TestCompanionOwnerMissingGraceEndsArrivalAfterDelay(t *testing.T) {
	machine, now := readyBehaviorMachine(t, true)
	owner := validVisionStatus()
	owner.IdentityState = "owner"
	owner.IdentitySimilarityMilli = 820
	owner.IdentityGeneration = 1
	decision, err := machine.ApplyVisionStatus(now, owner)
	if err != nil || !decision.GreetingRequested {
		t.Fatalf("owner decision=%+v err=%v", decision, err)
	}
	if _, err := machine.MarkGreetingStarted(now); err != nil {
		t.Fatal(err)
	}
	if _, err := machine.MarkGreetingFinished(now); err != nil {
		t.Fatal(err)
	}

	none := validVisionStatus()
	none.Generation = 4
	none.ProbeLastPTS = 3_000_000
	none.PersonPTSUS = 3_000_000
	none.PersonDetections = 0
	none.PersonEventSequence = 0
	none.PersonState = "none"
	none.PersonDirection = "none"
	none.PersonCount = 0
	none.PersonConfidenceMilli = 0
	none.PersonTargetXMilli = 0
	none.PersonTargetYMilli = 0
	none.PersonTargetWidthMilli = 0
	none.PersonTargetHeightMilli = 0
	none.PersonTrackID = 0
	none.PersonTargetValid = false
	none.PersonTrackingAllowed = false
	none.IdentityState = "none"
	none.IdentityGeneration = 4

	decision, err = machine.ApplyVisionStatus(now.Add(time.Second), none)
	if err != nil || decision.Reason != "owner-missing-grace" ||
		!machine.Snapshot().OwnerPresent ||
		machine.Snapshot().OwnerMissingSinceUnixMilli == 0 {
		t.Fatalf("grace decision=%+v snapshot=%+v err=%v",
			decision, machine.Snapshot(), err)
	}
	none.Generation = 5
	none.ProbeLastPTS = 4_000_000
	none.PersonPTSUS = 4_000_000
	decision, err = machine.ApplyVisionStatus(
		now.Add(companionOwnerLeaveGrace+2*time.Second), none,
	)
	if err != nil || machine.Snapshot().OwnerPresent ||
		machine.Snapshot().PersonIdentity != behaviorIdentityNone ||
		machine.Snapshot().OwnerMissingSinceUnixMilli != 0 {
		t.Fatalf("leave decision=%+v snapshot=%+v err=%v",
			decision, machine.Snapshot(), err)
	}
}
