//go:build p1f_minimal

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	maxCompanionOwnerIdentityBytes = 4096
	companionOwnerIdentityTimeout  = 60 * time.Second
)

type companionOwnerIdentityFailure struct {
	Reason string
}

func (e *companionOwnerIdentityFailure) Error() string {
	return "owner identity failed: " + e.Reason
}

type companionOwnerIdentityResult struct {
	OK              bool   `json:"ok"`
	Service         string `json:"service"`
	ProtocolVersion int    `json:"protocol_version"`
	Error           string `json:"error,omitempty"`
	Outcome         string `json:"outcome"`
	SimilarityMilli uint64 `json:"similarity_milli"`
	Frames          uint64 `json:"frames"`
	FaceFrames      uint64 `json:"face_frames"`
	ValidFeatures   uint64 `json:"valid_features"`
	State           string `json:"state"`
	Generation      uint64 `json:"generation"`
}

func rejectDuplicateOwnerIdentityKeys(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return errors.New("owner identity response must be a JSON object")
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return errors.New("owner identity response contains a non-string key")
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("owner identity response contains duplicate key %q", key)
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
		return errors.New("owner identity response is not closed")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("owner identity response contains trailing JSON")
	}
	return nil
}

func validateCompanionOwnerIdentityResult(result companionOwnerIdentityResult) error {
	if result.Service != "p1f-hwsvc" || result.ProtocolVersion != actionProtocolVersion {
		return errors.New("owner identity response identity mismatch")
	}
	if !result.OK {
		if result.Error == "" || len(result.Error) > 64 {
			return errors.New("owner identity failure reason is invalid")
		}
		return &companionOwnerIdentityFailure{Reason: result.Error}
	}
	if result.Error != "" || result.State != "cold" || result.Generation == 0 ||
		result.Frames != 16 || result.FaceFrames > result.Frames ||
		result.ValidFeatures > result.FaceFrames || result.SimilarityMilli > 1000 {
		return errors.New("owner identity result metadata is inconsistent")
	}
	switch result.Outcome {
	case "owner", "visitor":
		if result.FaceFrames == 0 || result.ValidFeatures == 0 {
			return errors.New("owner identity classification lacks a valid face feature")
		}
	case "no-face":
		if result.FaceFrames != 0 || result.ValidFeatures != 0 || result.SimilarityMilli != 0 {
			return errors.New("no-face identity result contains face metadata")
		}
	case "uncertain":
	default:
		return errors.New("owner identity result outcome is unknown")
	}
	return nil
}

func decodeCompanionOwnerIdentityResult(data []byte) (companionOwnerIdentityResult, error) {
	if len(data) == 0 || len(data) > maxCompanionOwnerIdentityBytes {
		return companionOwnerIdentityResult{}, errors.New("owner identity response size is invalid")
	}
	if err := rejectDuplicateOwnerIdentityKeys(data); err != nil {
		return companionOwnerIdentityResult{}, err
	}
	var result companionOwnerIdentityResult
	if err := json.Unmarshal(data, &result); err != nil {
		return companionOwnerIdentityResult{}, err
	}
	if err := validateCompanionOwnerIdentityResult(result); err != nil {
		return companionOwnerIdentityResult{}, err
	}
	return result, nil
}

func (c *unixHardwareActionClient) OwnerIdentify(
	ctx context.Context,
) (companionOwnerIdentityResult, error) {
	if c == nil || c.path == "" || c.timeout <= 0 {
		return companionOwnerIdentityResult{}, errors.New("owner identity client is not configured")
	}
	now := time.Now()
	deadline := now.Add(companionOwnerIdentityTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if !deadline.After(now) {
		return companionOwnerIdentityResult{}, context.DeadlineExceeded
	}
	dialTimeout := c.timeout
	if remaining := time.Until(deadline); remaining < dialTimeout {
		dialTimeout = remaining
	}
	dialer := net.Dialer{Timeout: dialTimeout}
	connection, err := dialer.DialContext(ctx, "unix", c.path)
	if err != nil {
		return companionOwnerIdentityResult{}, fmt.Errorf("connect hardware service: %w", err)
	}
	defer connection.Close()
	cancelWatchDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = connection.Close()
		case <-cancelWatchDone:
		}
	}()
	defer close(cancelWatchDone)
	if err := connection.SetDeadline(deadline); err != nil {
		return companionOwnerIdentityResult{}, err
	}
	if _, err := io.WriteString(connection, "owner.identify\n"); err != nil {
		return companionOwnerIdentityResult{}, err
	}
	closeWriter, ok := connection.(interface{ CloseWrite() error })
	if !ok {
		return companionOwnerIdentityResult{}, errors.New("hardware service connection cannot half-close")
	}
	if err := closeWriter.CloseWrite(); err != nil {
		return companionOwnerIdentityResult{}, err
	}
	reader := bufio.NewReader(io.LimitReader(connection, maxCompanionOwnerIdentityBytes+1))
	data, err := io.ReadAll(reader)
	if err != nil {
		return companionOwnerIdentityResult{}, err
	}
	return decodeCompanionOwnerIdentityResult(data)
}
