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
	PersonProbe             bool   `json:"person_probe"`
	PersonCold              bool   `json:"person_cold"`
	PersonFrames            uint64 `json:"person_frames"`
	PersonState             string `json:"person_state"`
	PersonCount             uint64 `json:"person_count"`
	PersonConfidenceMilli   uint64 `json:"person_confidence_milli"`
	PersonTargetXMilli      uint64 `json:"person_target_x_milli"`
	PersonTargetYMilli      uint64 `json:"person_target_y_milli"`
	PersonTargetWidthMilli  uint64 `json:"person_target_width_milli"`
	PersonTargetHeightMilli uint64 `json:"person_target_height_milli"`
	PersonTargetValid       bool   `json:"person_target_valid"`
	PersonTrackingAllowed   bool   `json:"person_tracking_allowed"`
}

func decodeCompanionVisionStatus(data []byte) (companionVisionStatus, error) {
	if len(data) == 0 || len(data) > maxCompanionVisionStatusBytes {
		return companionVisionStatus{}, errors.New("vision status size is invalid")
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
		status.PersonFrames != 16 {
		return errors.New("person result dimensions, generation or frame count mismatch")
	}
	if status.PersonCount > 200 || status.PersonConfidenceMilli > 1000 ||
		status.PersonTargetXMilli > 1000 || status.PersonTargetYMilli > 1000 ||
		status.PersonTargetWidthMilli > 1000 || status.PersonTargetHeightMilli > 1000 {
		return errors.New("person result metadata is out of range")
	}
	switch status.PersonState {
	case "none":
		if status.PersonCount != 0 || status.PersonTargetValid || status.PersonTrackingAllowed {
			return errors.New("none person result contains a target")
		}
	case "present":
		if status.PersonCount != 1 || !status.PersonTargetValid {
			return errors.New("present person result is ambiguous")
		}
	case "uncertain":
		if status.PersonTrackingAllowed {
			return errors.New("uncertain person result allows tracking")
		}
	default:
		return errors.New("person result state is unknown")
	}
	if status.PersonTrackingAllowed &&
		(status.PersonState != "present" || !status.PersonTargetValid) {
		return errors.New("tracking permission is inconsistent")
	}
	return nil
}

func (s companionVisionStatus) privacySafeIdentity() behaviorIdentity {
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
	if !m.snapshot.OwnerPresent {
		m.snapshot.PersonIdentity = status.privacySafeIdentity()
	}
	return m.decision(now, "person-presence-without-owner-identity"), nil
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
