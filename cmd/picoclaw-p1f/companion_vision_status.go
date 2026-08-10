//go:build p1f_minimal

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const maxCompanionVisionStatusBytes = 4096

type companionVisionStatus struct {
	OK                      bool   `json:"ok"`
	Service                 string `json:"service"`
	ProtocolVersion         int    `json:"protocol_version"`
	Configured              bool   `json:"configured"`
	Ready                   bool   `json:"ready"`
	State                   string `json:"state"`
	Generation              uint64 `json:"generation"`
	Width                   uint64 `json:"width"`
	Height                  uint64 `json:"height"`
	ProbeLastPTS            uint64 `json:"last_pts"`
	PersonProbe             bool   `json:"person_probe"`
	PersonCold              bool   `json:"person_cold"`
	PersonFrames            uint64 `json:"person_frames"`
	PersonDetections        uint64 `json:"person_detections"`
	PersonStatusVersion     uint64 `json:"person_status_version"`
	PersonEventSequence     uint64 `json:"person_event_sequence"`
	PersonFrameID           uint64 `json:"person_frame_id"`
	PersonPTSUS             uint64 `json:"person_pts_us"`
	PersonState             string `json:"person_state"`
	PersonDirection         string `json:"person_direction"`
	PersonCount             uint64 `json:"person_count"`
	PersonConfidenceMilli   uint64 `json:"person_confidence_milli"`
	PersonTargetXMilli      uint64 `json:"person_target_x_milli"`
	PersonTargetYMilli      uint64 `json:"person_target_y_milli"`
	PersonTargetWidthMilli  uint64 `json:"person_target_width_milli"`
	PersonTargetHeightMilli uint64 `json:"person_target_height_milli"`
	PersonTrackID           uint64 `json:"person_track_id"`
	PersonTargetValid       bool   `json:"person_target_valid"`
	PersonTrackingAllowed   bool   `json:"person_tracking_allowed"`
	PersonShouldEmit        bool   `json:"person_should_emit"`
	IdentityState           string `json:"identity_state,omitempty"`
	IdentitySimilarityMilli uint64 `json:"identity_similarity_milli,omitempty"`
	IdentityGeneration      uint64 `json:"identity_generation,omitempty"`
}

func decodeCompanionVisionStatus(data []byte) (companionVisionStatus, error) {
	if len(data) == 0 || len(data) > maxCompanionVisionStatusBytes {
		return companionVisionStatus{}, errors.New("vision status size is invalid")
	}
	if err := rejectDuplicateVisionStatusKeys(data); err != nil {
		return companionVisionStatus{}, err
	}
	var status companionVisionStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return companionVisionStatus{}, err
	}
	if err := validateCompanionVisionStatus(status); err != nil {
		return companionVisionStatus{}, err
	}
	return status, nil
}

func rejectDuplicateVisionStatusKeys(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return errors.New("vision status must be a JSON object")
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("vision status contains a non-string key")
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("vision status contains duplicate key %q", key)
		}
		seen[key] = struct{}{}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
	}
	closing, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := closing.(json.Delim); !ok || delimiter != '}' {
		return errors.New("vision status object is not closed")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("vision status contains trailing JSON")
	}
	return nil
}

func validateCompanionVisionStatus(status companionVisionStatus) error {
	if !status.OK || status.Service != "p1f-hwsvc" ||
		status.ProtocolVersion != actionProtocolVersion {
		return errors.New("vision status identity mismatch")
	}
	if !status.Configured || !status.PersonProbe || !status.PersonCold ||
		status.Ready || status.State != "cold" {
		return errors.New("person result is not from a completed cold probe")
	}
	if status.Generation == 0 || status.Width != 640 || status.Height != 352 ||
		status.PersonFrames != 16 || status.PersonFrameID != status.PersonFrames ||
		status.PersonPTSUS == 0 || status.PersonPTSUS != status.ProbeLastPTS {
		return errors.New("person result dimensions, generation or frame count mismatch")
	}
	if status.PersonDetections > 200 || status.PersonCount > status.PersonDetections ||
		status.PersonStatusVersion != 1 ||
		status.PersonEventSequence > status.PersonFrameID ||
		(status.PersonShouldEmit && status.PersonEventSequence == 0) ||
		status.PersonConfidenceMilli > 1000 ||
		status.PersonTargetXMilli > 1000 || status.PersonTargetYMilli > 1000 ||
		status.PersonTargetWidthMilli > 1000 || status.PersonTargetHeightMilli > 1000 {
		return errors.New("person result metadata is out of range")
	}
	targetMetadataIsZero := status.PersonConfidenceMilli == 0 &&
		status.PersonTargetXMilli == 0 && status.PersonTargetYMilli == 0 &&
		status.PersonTargetWidthMilli == 0 && status.PersonTargetHeightMilli == 0 &&
		status.PersonTrackID == 0
	validDirection := status.PersonDirection == "left" ||
		status.PersonDirection == "center" || status.PersonDirection == "right"
	validTarget := status.PersonTargetValid && validDirection &&
		status.PersonConfidenceMilli >= 600 &&
		status.PersonTargetWidthMilli > 0 && status.PersonTargetHeightMilli > 0 &&
		status.PersonTargetXMilli+status.PersonTargetWidthMilli <= 1000 &&
		status.PersonTargetYMilli+status.PersonTargetHeightMilli <= 1000
	switch status.PersonState {
	case "none":
		if status.PersonCount != 0 || status.PersonTargetValid || status.PersonTrackingAllowed ||
			status.PersonDirection != "none" || !targetMetadataIsZero {
			return errors.New("none person result contains a target")
		}
	case "present":
		if status.PersonCount != 1 || !validTarget || !status.PersonTrackingAllowed {
			return errors.New("present person result is ambiguous")
		}
	case "uncertain":
		if status.PersonTrackingAllowed {
			return errors.New("uncertain person result allows tracking")
		}
		if status.PersonTargetValid {
			if status.PersonCount != 1 || !validTarget {
				return errors.New("uncertain person target is inconsistent")
			}
		} else if status.PersonDirection != "none" || !targetMetadataIsZero {
			return errors.New("uncertain result has metadata without a target")
		}
	default:
		return errors.New("person result state is unknown")
	}
	if status.PersonTrackingAllowed &&
		(status.PersonState != "present" || !status.PersonTargetValid) {
		return errors.New("tracking permission is inconsistent")
	}
	switch status.IdentityState {
	case "":
		if status.IdentitySimilarityMilli != 0 || status.IdentityGeneration != 0 {
			return errors.New("identity metadata exists without a classification")
		}
	case "none":
		if status.PersonState != "none" || status.IdentitySimilarityMilli != 0 ||
			status.IdentityGeneration == 0 {
			return errors.New("none identity is inconsistent with person presence")
		}
	case "owner":
		if status.PersonState != "present" || status.PersonCount != 1 ||
			status.IdentitySimilarityMilli < 500 ||
			status.IdentitySimilarityMilli > 1000 || status.IdentityGeneration == 0 {
			return errors.New("owner identity is inconsistent with the person result")
		}
	case "visitor":
		if status.PersonState != "present" || status.PersonCount != 1 ||
			status.IdentitySimilarityMilli > 1000 || status.IdentityGeneration == 0 {
			return errors.New("visitor identity is inconsistent with the person result")
		}
	case "uncertain":
		if status.PersonState == "none" || status.IdentitySimilarityMilli > 1000 ||
			status.IdentityGeneration == 0 {
			return errors.New("uncertain identity is inconsistent with the person result")
		}
	default:
		return errors.New("identity result state is unknown")
	}
	return nil
}

func (s companionVisionStatus) digest() (string, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func (s companionVisionStatus) privacySafeIdentity() behaviorIdentity {
	switch s.IdentityState {
	case "owner":
		return behaviorIdentityOwner
	case "visitor":
		return behaviorIdentityVisitor
	case "uncertain":
		return behaviorIdentityUncertain
	case "none":
		return behaviorIdentityNone
	}
	switch s.PersonState {
	case "none":
		return behaviorIdentityNone
	case "present":
		// A person detector proves presence, never owner identity.
		return behaviorIdentityVisitor
	default:
		return behaviorIdentityUncertain
	}
}

func (m *companionBehaviorMachine) ApplyVisionStatus(
	now time.Time, status companionVisionStatus,
) (behaviorDecision, error) {
	if err := validateCompanionVisionStatus(status); err != nil {
		return behaviorDecision{}, err
	}
	digest, err := status.digest()
	if err != nil {
		return behaviorDecision{}, err
	}
	if status.Generation < m.snapshot.LastVisionGeneration {
		return behaviorDecision{}, errors.New("person result generation regressed")
	}
	if status.Generation == m.snapshot.LastVisionGeneration {
		if digest != m.snapshot.LastVisionDigest {
			return behaviorDecision{}, errors.New("person result generation equivocated")
		}
		return m.decision(now, "person-presence-duplicate"), nil
	}
	if m.snapshot.LastVisionPTSUS != 0 &&
		status.PersonPTSUS <= m.snapshot.LastVisionPTSUS {
		return behaviorDecision{}, errors.New("person result PTS did not advance")
	}
	m.snapshot.LastVisionGeneration = status.Generation
	m.snapshot.LastVisionEventSequence = status.PersonEventSequence
	m.snapshot.LastVisionFrameID = status.PersonFrameID
	m.snapshot.LastVisionPTSUS = status.PersonPTSUS
	m.snapshot.LastVisionDigest = digest
	if !m.snapshot.HardwareReady {
		m.snapshot.HardwareReady = true
		m.snapshot.HardwareGeneration = status.Generation
	}
	identity := status.privacySafeIdentity()
	if identity == behaviorIdentityOwner {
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
				decision := m.decision(now, "owner-arrival-from-vision")
				decision.GreetingRequested = true
				decision.LocalOnly = !m.snapshot.NetworkOnline
				return decision, nil
			}
		}
	} else if status.IdentityState != "" && m.snapshot.OwnerPresent {
		if identity == behaviorIdentityVisitor {
			m.snapshot.OwnerPresent = false
			m.snapshot.PersonIdentity = identity
			m.snapshot.OwnerMissingSinceUnixMilli = 0
			m.snapshot.GreetingPending = false
			m.snapshot.GreetingInProgress = false
			m.snapshot.ActiveState = behaviorIdle
		} else {
			if m.snapshot.OwnerMissingSinceUnixMilli == 0 {
				m.snapshot.OwnerMissingSinceUnixMilli = now.UnixMilli()
			}
			missingSince := time.UnixMilli(m.snapshot.OwnerMissingSinceUnixMilli)
			if now.Sub(missingSince) >= companionOwnerLeaveGrace {
				m.snapshot.OwnerPresent = false
				m.snapshot.PersonIdentity = identity
				m.snapshot.OwnerMissingSinceUnixMilli = 0
				m.snapshot.GreetingPending = false
				m.snapshot.GreetingInProgress = false
				m.snapshot.ActiveState = behaviorIdle
			} else {
				return m.decision(now, "owner-missing-grace"), nil
			}
		}
	} else if !m.snapshot.OwnerPresent {
		m.snapshot.PersonIdentity = identity
	}
	return m.decision(now, "vision-identity"), nil
}

func (c *unixHardwareActionClient) VisionStatus(
	ctx context.Context,
) (companionVisionStatus, error) {
	if c == nil || c.path == "" || c.timeout <= 0 {
		return companionVisionStatus{}, errors.New("hardware status client is not configured")
	}
	deadline := time.Now().Add(c.timeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	dialer := net.Dialer{Timeout: time.Until(deadline)}
	connection, err := dialer.DialContext(ctx, "unix", c.path)
	if err != nil {
		return companionVisionStatus{}, fmt.Errorf("connect hardware service: %w", err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(deadline); err != nil {
		return companionVisionStatus{}, err
	}
	if _, err := io.WriteString(connection, "vision.status\n"); err != nil {
		return companionVisionStatus{}, err
	}
	unixConnection, ok := connection.(*net.UnixConn)
	if !ok {
		return companionVisionStatus{}, errors.New("hardware status connection is not Unix")
	}
	if err := unixConnection.CloseWrite(); err != nil {
		return companionVisionStatus{}, err
	}
	reader := bufio.NewReader(io.LimitReader(connection, maxCompanionVisionStatusBytes+1))
	data, err := io.ReadAll(reader)
	if err != nil {
		return companionVisionStatus{}, err
	}
	if len(data) > maxCompanionVisionStatusBytes {
		return companionVisionStatus{}, errors.New("vision status exceeds protocol limit")
	}
	return decodeCompanionVisionStatus(data)
}
