//go:build p1f_minimal

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func validOwnerIdentityResult() companionOwnerIdentityResult {
	return companionOwnerIdentityResult{
		OK: true, Service: "p1f-hwsvc", ProtocolVersion: actionProtocolVersion,
		Outcome: "owner", SimilarityMilli: 820, Frames: 16,
		FaceFrames: 16, ValidFeatures: 16, State: "cold", Generation: 7,
	}
}

func TestDecodeCompanionOwnerIdentityResult(t *testing.T) {
	data, err := json.Marshal(validOwnerIdentityResult())
	if err != nil {
		t.Fatal(err)
	}
	result, err := decodeCompanionOwnerIdentityResult(data)
	if err != nil || result.Outcome != "owner" || result.SimilarityMilli != 820 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	duplicate := append(append([]byte{}, data[:len(data)-1]...),
		[]byte(`,"generation":8}`)...)
	if _, err := decodeCompanionOwnerIdentityResult(duplicate); err == nil {
		t.Fatal("duplicate owner identity key accepted")
	}
	invalid := validOwnerIdentityResult()
	invalid.Outcome = "no-face"
	if err := validateCompanionOwnerIdentityResult(invalid); err == nil {
		t.Fatal("no-face result with face metadata accepted")
	}
	backendFailure := validOwnerIdentityResult()
	backendFailure.OK = false
	backendFailure.Error = "owner-identify-failed"
	err = validateCompanionOwnerIdentityResult(backendFailure)
	var typedFailure *companionOwnerIdentityFailure
	if !errors.As(err, &typedFailure) ||
		typedFailure.Reason != "owner-identify-failed" {
		t.Fatalf("backend failure=%T %v", err, err)
	}
}

func TestUnixHardwareOwnerIdentifyClient(t *testing.T) {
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
		if line != "owner.identify\n" {
			serverErr <- &unexpectedOwnerIdentifyRequest{line: line}
			return
		}
		data, marshalErr := json.Marshal(validOwnerIdentityResult())
		if marshalErr == nil {
			_, marshalErr = connection.Write(append(data, '\n'))
		}
		serverErr <- marshalErr
	}()
	client := newUnixHardwareActionClient(socketPath, time.Second)
	result, err := client.OwnerIdentify(context.Background())
	if err != nil || result.Outcome != "owner" || result.Generation != 7 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

type unexpectedOwnerIdentifyRequest struct{ line string }

func (e *unexpectedOwnerIdentifyRequest) Error() string {
	return "unexpected owner identity request: " + e.line
}
