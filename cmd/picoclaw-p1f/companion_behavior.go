//go:build p1f_minimal

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	companionBehaviorProtocolVersion = 1
	companionBehaviorSnapshotVersion = 2
	companionBehaviorDirectory       = "picoclaw-p1f-behavior"
	companionBehaviorStateFile       = "state.json"
	maxCompanionBehaviorStateBytes   = 4096
	maxCompanionBehaviorEventFuture  = 5 * time.Minute
	companionOwnerLeaveGrace         = 10 * time.Second
)

type behaviorState string

const (
	behaviorBooting      behaviorState = "booting"
	behaviorIdle         behaviorState = "idle"
	behaviorOwnerArrival behaviorState = "owner-arrival"
	behaviorGreeting     behaviorState = "greeting"
	behaviorWaitingWake  behaviorState = "waiting-wake"
	behaviorCooldown     behaviorState = "cooldown"
	behaviorPrivacy      behaviorState = "privacy"
	behaviorSleep        behaviorState = "sleep"
	behaviorMute         behaviorState = "mute"
	behaviorPaused       behaviorState = "paused"
	behaviorOffline      behaviorState = "offline"
	behaviorStopping     behaviorState = "stopping"
	behaviorFault        behaviorState = "fault"
)

type behaviorIdentity string

const (
	behaviorIdentityNone      behaviorIdentity = "none"
	behaviorIdentityVisitor   behaviorIdentity = "visitor"
	behaviorIdentityUncertain behaviorIdentity = "uncertain"
	behaviorIdentityOwner     behaviorIdentity = "owner"
)

type behaviorHardwareEventKind string

const (
	behaviorHardwareReady  behaviorHardwareEventKind = "hardware-ready"
	behaviorHardwareFault  behaviorHardwareEventKind = "hardware-fault"
	behaviorOwnerPresent   behaviorHardwareEventKind = "owner-present"
	behaviorOwnerLeft      behaviorHardwareEventKind = "owner-left"
	behaviorPersonPresence behaviorHardwareEventKind = "person-presence"
)

type behaviorHardwareEvent struct {
	ProtocolVersion  int                       `json:"protocol_version"`
	EventID          uint64                    `json:"event_id"`
	MonotonicMillis  uint64                    `json:"monotonic_millis"`
	ExpiresUnixMilli int64                     `json:"expires_unix_milli"`
	DeviceID         string                    `json:"device_id"`
	HWGeneration     uint64                    `json:"hw_generation"`
	Kind             behaviorHardwareEventKind `json:"kind"`
	Identity         behaviorIdentity          `json:"identity"`
}

type behaviorDecision struct {
	State             behaviorState
	GreetingRequested bool
	LocalOnly         bool
	CancelActive      bool
	Reason            string
}

type companionBehaviorSnapshot struct {
	Version                    int              `json:"version"`
	DeviceID                   string           `json:"device_id"`
	HardwareGeneration         uint64           `json:"hardware_generation"`
	LastEventID                uint64           `json:"last_event_id"`
	LastMonotonicMillis        uint64           `json:"last_monotonic_millis"`
	HardwareReady              bool             `json:"hardware_ready"`
	NetworkOnline              bool             `json:"network_online"`
	Privacy                    bool             `json:"privacy"`
	Sleeping                   bool             `json:"sleeping"`
	Muted                      bool             `json:"muted"`
	Paused                     bool             `json:"paused,omitempty"`
	Faulted                    bool             `json:"faulted"`
	Stopping                   bool             `json:"stopping"`
	OwnerPresent               bool             `json:"owner_present"`
	PersonIdentity             behaviorIdentity `json:"person_identity"`
	OwnerMissingSinceUnixMilli int64            `json:"owner_missing_since_unix_milli,omitempty"`
	ArrivalCycle               uint64           `json:"arrival_cycle"`
	HandledArrivalCycle        uint64           `json:"handled_arrival_cycle"`
	GreetingPending            bool             `json:"greeting_pending"`
	GreetingInProgress         bool             `json:"greeting_in_progress"`
	ActiveState                behaviorState    `json:"active_state"`
	CooldownUntilUnixMilli     int64            `json:"cooldown_until_unix_milli"`
	LastVisionGeneration       uint64           `json:"last_vision_generation"`
	LastVisionEventSequence    uint64           `json:"last_vision_event_sequence"`
	LastVisionFrameID          uint64           `json:"last_vision_frame_id"`
	LastVisionPTSUS            uint64           `json:"last_vision_pts_us"`
	LastVisionDigest           string           `json:"last_vision_digest"`
}

type companionBehaviorMachine struct {
	snapshot companionBehaviorSnapshot
	cooldown time.Duration
}

func validBehaviorState(state behaviorState) bool {
	switch state {
	case behaviorBooting, behaviorIdle, behaviorOwnerArrival,
		behaviorGreeting, behaviorWaitingWake, behaviorCooldown,
		behaviorPrivacy, behaviorSleep, behaviorMute, behaviorPaused,
		behaviorOffline,
		behaviorStopping, behaviorFault:
		return true
	default:
		return false
	}
}

func validActiveBehaviorState(state behaviorState) bool {
	switch state {
	case behaviorIdle, behaviorOwnerArrival, behaviorGreeting,
		behaviorWaitingWake:
		return true
	default:
		return false
	}
}

func validBehaviorIdentity(identity behaviorIdentity) bool {
	switch identity {
	case behaviorIdentityNone, behaviorIdentityVisitor,
		behaviorIdentityUncertain, behaviorIdentityOwner:
		return true
	default:
		return false
	}
}

func validVisionDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') &&
			(character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func newCompanionBehaviorMachine(
	deviceID string, cooldown time.Duration,
) (*companionBehaviorMachine, error) {
	if !validRuntimeDeviceID(deviceID) {
		return nil, errors.New("behavior machine requires a valid P1F device ID")
	}
	if cooldown < time.Second || cooldown > 24*time.Hour {
		return nil, errors.New("behavior cooldown must be between one second and 24 hours")
	}
	return &companionBehaviorMachine{
		snapshot: companionBehaviorSnapshot{
			Version:  companionBehaviorSnapshotVersion,
			DeviceID: deviceID, PersonIdentity: behaviorIdentityNone,
			ActiveState: behaviorIdle,
		},
		cooldown: cooldown,
	}, nil
}

func restoreCompanionBehaviorMachine(
	snapshot companionBehaviorSnapshot, cooldown time.Duration,
) (*companionBehaviorMachine, error) {
	if err := validateCompanionBehaviorSnapshot(snapshot); err != nil {
		return nil, err
	}
	if cooldown < time.Second || cooldown > 24*time.Hour {
		return nil, errors.New("behavior cooldown must be between one second and 24 hours")
	}
	return &companionBehaviorMachine{snapshot: snapshot, cooldown: cooldown}, nil
}

func validateCompanionBehaviorSnapshot(snapshot companionBehaviorSnapshot) error {
	if snapshot.Version != companionBehaviorSnapshotVersion {
		return fmt.Errorf("unsupported behavior snapshot version %d", snapshot.Version)
	}
	if !validRuntimeDeviceID(snapshot.DeviceID) {
		return errors.New("behavior snapshot device ID is invalid")
	}
	if !validBehaviorState(snapshot.ActiveState) ||
		!validActiveBehaviorState(snapshot.ActiveState) ||
		!validBehaviorIdentity(snapshot.PersonIdentity) {
		return errors.New("behavior snapshot contains an unknown state or identity")
	}
	if snapshot.CooldownUntilUnixMilli < 0 {
		return errors.New("behavior snapshot cooldown is invalid")
	}
	if snapshot.HardwareReady != (snapshot.HardwareGeneration > 0) {
		return errors.New("behavior snapshot hardware readiness is inconsistent")
	}
	if snapshot.HardwareGeneration == 0 &&
		(snapshot.LastEventID != 0 || snapshot.LastMonotonicMillis != 0) {
		return errors.New("behavior snapshot has event counters without hardware generation")
	}
	if snapshot.OwnerPresent != (snapshot.PersonIdentity == behaviorIdentityOwner) {
		return errors.New("behavior snapshot owner presence and identity disagree")
	}
	if snapshot.OwnerMissingSinceUnixMilli < 0 {
		return errors.New("behavior snapshot owner missing timestamp is invalid")
	}
	if !snapshot.OwnerPresent && snapshot.OwnerMissingSinceUnixMilli != 0 {
		return errors.New("behavior snapshot has an owner missing timestamp without an owner")
	}
	if snapshot.LastVisionGeneration == 0 {
		if snapshot.LastVisionEventSequence != 0 || snapshot.LastVisionFrameID != 0 ||
			snapshot.LastVisionPTSUS != 0 || snapshot.LastVisionDigest != "" {
			return errors.New("behavior snapshot has vision metadata without a generation")
		}
	} else if snapshot.LastVisionFrameID != 16 || snapshot.LastVisionPTSUS == 0 ||
		snapshot.LastVisionEventSequence > snapshot.LastVisionFrameID ||
		!validVisionDigest(snapshot.LastVisionDigest) {
		return errors.New("behavior snapshot vision metadata is inconsistent")
	}
	if snapshot.HandledArrivalCycle > snapshot.ArrivalCycle {
		return errors.New("behavior snapshot handled cycle exceeds arrival cycle")
	}
	if snapshot.GreetingPending && snapshot.GreetingInProgress {
		return errors.New("behavior snapshot cannot have pending and active greeting")
	}
	if (snapshot.GreetingPending || snapshot.GreetingInProgress) &&
		(!snapshot.OwnerPresent || snapshot.HandledArrivalCycle != snapshot.ArrivalCycle) {
		return errors.New("behavior snapshot greeting is not bound to the current owner cycle")
	}
	if (snapshot.Privacy || snapshot.Sleeping || snapshot.Muted ||
		snapshot.Paused || snapshot.Faulted || snapshot.Stopping) &&
		(snapshot.GreetingPending || snapshot.GreetingInProgress) {
		return errors.New("behavior snapshot has a greeting under a blocking state")
	}
	return nil
}

func (m *companionBehaviorMachine) Snapshot() companionBehaviorSnapshot {
	return m.snapshot
}

func (m *companionBehaviorMachine) visibleState(now time.Time) behaviorState {
	switch {
	case m.snapshot.Stopping:
		return behaviorStopping
	case m.snapshot.Faulted:
		return behaviorFault
	case m.snapshot.Privacy:
		return behaviorPrivacy
	case m.snapshot.Sleeping:
		return behaviorSleep
	case m.snapshot.Paused:
		return behaviorPaused
	case m.snapshot.Muted:
		return behaviorMute
	case !m.snapshot.HardwareReady:
		return behaviorBooting
	case !m.snapshot.NetworkOnline:
		return behaviorOffline
	case m.snapshot.ActiveState == behaviorIdle &&
		now.UnixMilli() < m.snapshot.CooldownUntilUnixMilli:
		return behaviorCooldown
	default:
		return m.snapshot.ActiveState
	}
}

func (m *companionBehaviorMachine) decision(
	now time.Time, reason string,
) behaviorDecision {
	return behaviorDecision{State: m.visibleState(now), Reason: reason}
}

func (m *companionBehaviorMachine) blockGreetingForCurrentCycle() {
	if m.snapshot.OwnerPresent && m.snapshot.ArrivalCycle > 0 {
		m.snapshot.HandledArrivalCycle = m.snapshot.ArrivalCycle
	}
	m.snapshot.GreetingPending = false
	m.snapshot.GreetingInProgress = false
	m.snapshot.ActiveState = behaviorIdle
}

func (m *companionBehaviorMachine) ApplyHardwareEvent(
	now time.Time, event behaviorHardwareEvent,
) (behaviorDecision, error) {
	if event.ProtocolVersion != companionBehaviorProtocolVersion {
		return behaviorDecision{}, errors.New("hardware event protocol mismatch")
	}
	if event.DeviceID != m.snapshot.DeviceID || !validRuntimeDeviceID(event.DeviceID) {
		return behaviorDecision{}, errors.New("hardware event device mismatch")
	}
	if event.EventID == 0 || event.MonotonicMillis == 0 || event.HWGeneration == 0 {
		return behaviorDecision{}, errors.New("hardware event counters are invalid")
	}
	if event.ExpiresUnixMilli <= now.UnixMilli() {
		return behaviorDecision{}, errors.New("hardware event is expired")
	}
	if event.ExpiresUnixMilli > now.Add(maxCompanionBehaviorEventFuture).UnixMilli() {
		return behaviorDecision{}, errors.New("hardware event expiry is too far in the future")
	}
	newGeneration := event.Kind == behaviorHardwareReady &&
		event.HWGeneration > m.snapshot.HardwareGeneration
	if !newGeneration {
		if !m.snapshot.HardwareReady {
			return behaviorDecision{}, errors.New("hardware event arrived before hardware-ready")
		}
		if event.HWGeneration != m.snapshot.HardwareGeneration {
			return behaviorDecision{}, errors.New("hardware event generation mismatch")
		}
		if event.EventID <= m.snapshot.LastEventID ||
			event.MonotonicMillis <= m.snapshot.LastMonotonicMillis {
			return behaviorDecision{}, errors.New("hardware event is duplicate or out of order")
		}
	}

	switch event.Kind {
	case behaviorHardwareReady:
		if event.Identity != behaviorIdentityNone {
			return behaviorDecision{}, errors.New("hardware-ready must not carry identity")
		}
		if event.HWGeneration < m.snapshot.HardwareGeneration {
			return behaviorDecision{}, errors.New("hardware-ready generation regressed")
		}
		if newGeneration {
			m.snapshot.OwnerPresent = false
			m.snapshot.PersonIdentity = behaviorIdentityNone
			m.snapshot.OwnerMissingSinceUnixMilli = 0
			m.snapshot.LastVisionGeneration = 0
			m.snapshot.LastVisionEventSequence = 0
			m.snapshot.LastVisionFrameID = 0
			m.snapshot.LastVisionPTSUS = 0
			m.snapshot.LastVisionDigest = ""
			m.snapshot.GreetingPending = false
			m.snapshot.GreetingInProgress = false
			m.snapshot.ActiveState = behaviorIdle
			m.snapshot.Faulted = false
		}
		m.snapshot.HardwareGeneration = event.HWGeneration
		m.snapshot.HardwareReady = true
	case behaviorHardwareFault:
		if event.Identity != behaviorIdentityNone {
			return behaviorDecision{}, errors.New("hardware-fault must not carry identity")
		}
		m.blockGreetingForCurrentCycle()
		m.snapshot.Faulted = true
	case behaviorOwnerPresent:
		if event.Identity != behaviorIdentityOwner {
			return behaviorDecision{}, errors.New("owner-present requires verified owner identity")
		}
		newArrival := !m.snapshot.OwnerPresent
		m.snapshot.OwnerPresent = true
		m.snapshot.PersonIdentity = behaviorIdentityOwner
		m.snapshot.OwnerMissingSinceUnixMilli = 0
		if newArrival {
			if m.snapshot.ArrivalCycle == ^uint64(0) {
				return behaviorDecision{}, errors.New("arrival cycle counter is exhausted")
			}
			m.snapshot.ArrivalCycle++
			m.snapshot.HandledArrivalCycle = m.snapshot.ArrivalCycle
			blocked := m.snapshot.Privacy || m.snapshot.Sleeping ||
				m.snapshot.Muted || m.snapshot.Paused || m.snapshot.Faulted ||
				m.snapshot.Stopping ||
				now.UnixMilli() < m.snapshot.CooldownUntilUnixMilli
			if !blocked {
				m.snapshot.GreetingPending = true
				m.snapshot.ActiveState = behaviorOwnerArrival
				decision := m.decision(now, "owner-arrival")
				decision.GreetingRequested = true
				decision.LocalOnly = !m.snapshot.NetworkOnline
				m.snapshot.LastEventID = event.EventID
				m.snapshot.LastMonotonicMillis = event.MonotonicMillis
				return decision, nil
			}
		}
	case behaviorOwnerLeft:
		if event.Identity != behaviorIdentityNone {
			return behaviorDecision{}, errors.New("owner-left must carry none identity")
		}
		m.snapshot.OwnerPresent = false
		m.snapshot.PersonIdentity = behaviorIdentityNone
		m.snapshot.OwnerMissingSinceUnixMilli = 0
		m.snapshot.GreetingPending = false
		m.snapshot.GreetingInProgress = false
		m.snapshot.ActiveState = behaviorIdle
	case behaviorPersonPresence:
		if event.Identity != behaviorIdentityNone &&
			event.Identity != behaviorIdentityVisitor &&
			event.Identity != behaviorIdentityUncertain {
			return behaviorDecision{}, errors.New("person-presence cannot establish owner identity")
		}
		if !m.snapshot.OwnerPresent {
			m.snapshot.PersonIdentity = event.Identity
		}
	default:
		return behaviorDecision{}, errors.New("unknown hardware event kind")
	}

	m.snapshot.LastEventID = event.EventID
	m.snapshot.LastMonotonicMillis = event.MonotonicMillis
	decision := m.decision(now, string(event.Kind))
	if event.Kind == behaviorHardwareFault {
		decision.CancelActive = true
	}
	return decision, nil
}

func (m *companionBehaviorMachine) SetNetworkOnline(
	now time.Time, online bool,
) behaviorDecision {
	wasOnline := m.snapshot.NetworkOnline
	m.snapshot.NetworkOnline = online
	decision := m.decision(now, "network-online")
	if !online {
		decision.Reason = "network-offline"
		decision.CancelActive = wasOnline &&
			(m.snapshot.ActiveState == behaviorGreeting ||
				m.snapshot.ActiveState == behaviorWaitingWake)
	}
	return decision
}

func (m *companionBehaviorMachine) setBlockingMode(
	now time.Time, target *bool, enabled bool, state behaviorState,
) behaviorDecision {
	changed := *target != enabled
	*target = enabled
	decision := m.decision(now, string(state))
	if enabled {
		m.blockGreetingForCurrentCycle()
		decision = m.decision(now, string(state))
		decision.CancelActive = changed
	}
	return decision
}

func (m *companionBehaviorMachine) SetPrivacy(
	now time.Time, enabled bool,
) behaviorDecision {
	return m.setBlockingMode(now, &m.snapshot.Privacy, enabled, behaviorPrivacy)
}

func (m *companionBehaviorMachine) SetSleeping(
	now time.Time, enabled bool,
) behaviorDecision {
	return m.setBlockingMode(now, &m.snapshot.Sleeping, enabled, behaviorSleep)
}

func (m *companionBehaviorMachine) SetMuted(
	now time.Time, enabled bool,
) behaviorDecision {
	return m.setBlockingMode(now, &m.snapshot.Muted, enabled, behaviorMute)
}

func (m *companionBehaviorMachine) SetPaused(
	now time.Time, enabled bool,
) behaviorDecision {
	return m.setBlockingMode(now, &m.snapshot.Paused, enabled, behaviorPaused)
}

func (m *companionBehaviorMachine) MarkGreetingStarted(
	now time.Time,
) (behaviorDecision, error) {
	if !m.snapshot.GreetingPending || !m.snapshot.OwnerPresent ||
		m.snapshot.Privacy || m.snapshot.Sleeping || m.snapshot.Muted ||
		m.snapshot.Paused || m.snapshot.Faulted || m.snapshot.Stopping {
		return behaviorDecision{}, errors.New("greeting cannot start in the current state")
	}
	m.snapshot.GreetingPending = false
	m.snapshot.GreetingInProgress = true
	m.snapshot.ActiveState = behaviorGreeting
	return m.decision(now, "greeting-started"), nil
}

func (m *companionBehaviorMachine) MarkGreetingFinished(
	now time.Time,
) (behaviorDecision, error) {
	if !m.snapshot.GreetingInProgress {
		return behaviorDecision{}, errors.New("no greeting is in progress")
	}
	m.snapshot.GreetingInProgress = false
	m.snapshot.ActiveState = behaviorWaitingWake
	m.snapshot.CooldownUntilUnixMilli = now.Add(m.cooldown).UnixMilli()
	return m.decision(now, "greeting-finished"), nil
}

func (m *companionBehaviorMachine) EnterCooldown(now time.Time) behaviorDecision {
	m.snapshot.GreetingPending = false
	m.snapshot.GreetingInProgress = false
	m.snapshot.ActiveState = behaviorIdle
	m.snapshot.CooldownUntilUnixMilli = now.Add(m.cooldown).UnixMilli()
	return m.decision(now, "cooldown")
}

func (m *companionBehaviorMachine) Tick(now time.Time) behaviorDecision {
	if m.snapshot.CooldownUntilUnixMilli > 0 &&
		now.UnixMilli() >= m.snapshot.CooldownUntilUnixMilli {
		m.snapshot.CooldownUntilUnixMilli = 0
	}
	return m.decision(now, "tick")
}

func (m *companionBehaviorMachine) Stop(now time.Time) behaviorDecision {
	m.blockGreetingForCurrentCycle()
	m.snapshot.Stopping = true
	decision := m.decision(now, "stopping")
	decision.CancelActive = true
	return decision
}

type companionBehaviorStore struct {
	dir      string
	path     string
	deviceID string
}

func openCompanionBehaviorStore(
	stateDir, deviceID string,
) (*companionBehaviorStore, error) {
	if strings.TrimSpace(stateDir) == "" || !validRuntimeDeviceID(deviceID) {
		return nil, errors.New("behavior store requires state directory and device ID")
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, fmt.Errorf("create behavior state root: %w", err)
	}
	dir := filepath.Join(stateDir, companionBehaviorDirectory)
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create behavior directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("inspect behavior directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("behavior directory must be a real 0700 directory")
	}
	return &companionBehaviorStore{
		dir: dir, path: filepath.Join(dir, companionBehaviorStateFile), deviceID: deviceID,
	}, nil
}

func decodeCompanionBehaviorSnapshot(data []byte) (companionBehaviorSnapshot, error) {
	if len(data) == 0 || len(data) > maxCompanionBehaviorStateBytes {
		return companionBehaviorSnapshot{}, errors.New("behavior snapshot size is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var snapshot companionBehaviorSnapshot
	if err := decoder.Decode(&snapshot); err != nil {
		return companionBehaviorSnapshot{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return companionBehaviorSnapshot{}, errors.New("behavior snapshot has trailing data")
	}
	if err := validateCompanionBehaviorSnapshot(snapshot); err != nil {
		return companionBehaviorSnapshot{}, err
	}
	return snapshot, nil
}

func (s *companionBehaviorStore) Load() (companionBehaviorSnapshot, bool, error) {
	fd, err := syscall.Open(s.path,
		syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		return companionBehaviorSnapshot{}, false, nil
	}
	if err != nil {
		return companionBehaviorSnapshot{}, false, fmt.Errorf("open behavior snapshot: %w", err)
	}
	file := os.NewFile(uintptr(fd), s.path)
	if file == nil {
		syscall.Close(fd)
		return companionBehaviorSnapshot{}, false, errors.New("wrap behavior snapshot descriptor")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return companionBehaviorSnapshot{}, false, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || stat.Nlink != 1 ||
		info.Size() <= 0 || info.Size() > maxCompanionBehaviorStateBytes {
		return companionBehaviorSnapshot{}, false, errors.New("behavior snapshot metadata is unsafe")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCompanionBehaviorStateBytes+1))
	if err != nil {
		return companionBehaviorSnapshot{}, false, err
	}
	snapshot, err := decodeCompanionBehaviorSnapshot(data)
	if err != nil {
		return companionBehaviorSnapshot{}, false, err
	}
	if snapshot.DeviceID != s.deviceID {
		return companionBehaviorSnapshot{}, false, errors.New("behavior snapshot belongs to another device")
	}
	return snapshot, true, nil
}

func (s *companionBehaviorStore) Save(snapshot companionBehaviorSnapshot) error {
	if snapshot.DeviceID != s.deviceID {
		return errors.New("behavior snapshot device mismatch")
	}
	if err := validateCompanionBehaviorSnapshot(snapshot); err != nil {
		return err
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > maxCompanionBehaviorStateBytes {
		return errors.New("behavior snapshot exceeds size limit")
	}
	temp, err := os.CreateTemp(s.dir, ".tmp-behavior-")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	renamed := false
	defer func() {
		if !renamed {
			temp.Close()
			_ = os.Remove(tempName)
		}
	}()
	if err := temp.Chmod(0600); err != nil {
		return err
	}
	if _, err := temp.Write(data); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, s.path); err != nil {
		return err
	}
	renamed = true
	return syncDirectory(s.dir)
}
