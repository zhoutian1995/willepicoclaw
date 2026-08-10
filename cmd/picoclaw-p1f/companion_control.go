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
	"os"
	"strings"
	"time"
)

const (
	defaultCompanionControlSocket    = "/var/run/picoclaw-p1f-control.sock"
	maxCompanionControlCommandBytes  = 64
	maxCompanionControlResponseBytes = 2048
	companionControlTimeout          = 3 * time.Second
)

type companionControlTarget interface {
	SetMuted(bool) error
	SetPaused(bool) error
	ControlStatus() companionControlStatus
}

type companionControlStopper interface {
	StopAll(context.Context) error
}

type companionControlResponse struct {
	OK          bool          `json:"ok"`
	Command     string        `json:"command"`
	State       behaviorState `json:"state,omitempty"`
	Muted       bool          `json:"muted"`
	Paused      bool          `json:"paused"`
	VoiceWindow bool          `json:"voice_window_open"`
	Error       string        `json:"error,omitempty"`
}

type companionControlServer struct {
	socketPath string
	target     companionControlTarget
	stopper    companionControlStopper
}

func validCompanionControlCommand(command string) bool {
	switch command {
	case "status", "mute", "unmute", "pause", "resume":
		return true
	default:
		return false
	}
}

func newCompanionControlServer(
	socketPath string,
	target companionControlTarget,
	stopper companionControlStopper,
) (*companionControlServer, error) {
	if target == nil {
		return nil, errors.New("companion control requires a runtime")
	}
	if err := validateCanonicalAbsolutePath(socketPath); err != nil {
		return nil, fmt.Errorf("invalid companion control socket: %w", err)
	}
	if len(socketPath) >= 104 {
		return nil, errors.New("companion control socket path is too long")
	}
	return &companionControlServer{
		socketPath: socketPath, target: target, stopper: stopper,
	}, nil
}

func (s *companionControlServer) response(
	command string, commandErr error,
) companionControlResponse {
	status := s.target.ControlStatus()
	response := companionControlResponse{
		OK: commandErr == nil, Command: command,
		State: status.State, Muted: status.Muted, Paused: status.Paused,
		VoiceWindow: status.VoiceWindow,
	}
	if commandErr != nil {
		response.Error = commandErr.Error()
	}
	return response
}

func (s *companionControlServer) execute(
	ctx context.Context, command string,
) companionControlResponse {
	if !validCompanionControlCommand(command) {
		return s.response(command, errors.New("unknown companion control command"))
	}
	var err error
	switch command {
	case "status":
	case "mute":
		err = s.target.SetMuted(true)
	case "unmute":
		err = s.target.SetMuted(false)
	case "pause":
		err = s.target.SetPaused(true)
		if err == nil && s.stopper != nil {
			stopCtx, cancel := context.WithTimeout(ctx, companionControlTimeout)
			err = s.stopper.StopAll(stopCtx)
			cancel()
			if err != nil {
				err = fmt.Errorf("pause persisted but stop-all failed: %w", err)
			}
		}
	case "resume":
		err = s.target.SetPaused(false)
	}
	return s.response(command, err)
}

func (s *companionControlServer) handleConnection(
	ctx context.Context, connection net.Conn,
) {
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(companionControlTimeout))
	reader := bufio.NewReaderSize(connection, maxCompanionControlCommandBytes+1)
	line, err := reader.ReadString('\n')
	if err != nil {
		_ = json.NewEncoder(connection).Encode(
			s.response("", errors.New("read companion control command")),
		)
		return
	}
	if len(line) > maxCompanionControlCommandBytes {
		_ = json.NewEncoder(connection).Encode(
			s.response("", errors.New("companion control command is too long")),
		)
		return
	}
	command := strings.TrimSpace(line)
	response := s.execute(ctx, command)
	_ = json.NewEncoder(connection).Encode(response)
}

func removeStaleCompanionControlSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return errors.New("companion control path exists and is not a socket")
	}
	connection, dialErr := net.DialTimeout("unix", path, 100*time.Millisecond)
	if dialErr == nil {
		_ = connection.Close()
		return errors.New("companion control socket is already active")
	}
	return os.Remove(path)
}

func (s *companionControlServer) Run(ctx context.Context) error {
	if s == nil || s.target == nil {
		return errors.New("companion control server is unavailable")
	}
	if err := removeStaleCompanionControlSocket(s.socketPath); err != nil {
		return err
	}
	listener, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return fmt.Errorf("listen on companion control socket: %w", err)
	}
	defer listener.Close()
	defer os.Remove(s.socketPath)
	if err := os.Chmod(s.socketPath, 0600); err != nil {
		return fmt.Errorf("set companion control socket permissions: %w", err)
	}
	stopWatcher := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
		case <-stopWatcher:
		}
	}()
	defer close(stopWatcher)
	for {
		connection, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept companion control connection: %w", err)
		}
		s.handleConnection(ctx, connection)
	}
}

func sendCompanionControlCommand(
	socketPath, command string,
) (companionControlResponse, error) {
	if !validCompanionControlCommand(command) {
		return companionControlResponse{}, errors.New("invalid companion control command")
	}
	if err := validateCanonicalAbsolutePath(socketPath); err != nil {
		return companionControlResponse{}, err
	}
	connection, err := net.DialTimeout(
		"unix", socketPath, companionControlTimeout,
	)
	if err != nil {
		return companionControlResponse{}, err
	}
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(companionControlTimeout))
	if _, err := fmt.Fprintln(connection, command); err != nil {
		return companionControlResponse{}, err
	}
	var response companionControlResponse
	decoder := json.NewDecoder(
		io.LimitReader(connection, maxCompanionControlResponseBytes+1),
	)
	if err := decoder.Decode(&response); err != nil {
		return companionControlResponse{}, err
	}
	if response.Command != command {
		return companionControlResponse{}, errors.New("companion control response mismatch")
	}
	return response, nil
}
