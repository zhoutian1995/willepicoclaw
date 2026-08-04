//go:build p1f_minimal && p1f_hardware_probe

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
)

var (
	hardwareProbeRequested bool
	hardwareProbeAction    string
	hardwareProbeSocket    string
	hardwareProbeMessageID string
	hardwareProbeTimeoutMS int
)

func registerHardwareProbeFlags() {
	flag.BoolVar(&hardwareProbeRequested, "hardware-probe", false,
		"run one hardware action without loading runtime configuration")
	flag.StringVar(&hardwareProbeAction, "hardware-probe-action", "",
		"allowlisted semantic action")
	flag.StringVar(&hardwareProbeSocket, "hardware-probe-socket", defaultHWServiceSocket,
		"canonical absolute p1f-hwsvc Unix socket path")
	flag.StringVar(&hardwareProbeMessageID, "hardware-probe-message-id", "",
		"stable message ID used to derive the action request ID")
	flag.IntVar(&hardwareProbeTimeoutMS, "hardware-probe-timeout-ms", defaultActionTimeoutMS,
		"bounded action timeout in milliseconds")
}

func validateHardwareProbeOptions() error {
	if hardwareProbeAction == "" || strings.TrimSpace(hardwareProbeAction) != hardwareProbeAction {
		return errors.New("action is required and must be canonical")
	}
	if !allowedSemanticAction(hardwareProbeAction) {
		return fmt.Errorf("action %q is not allowlisted", hardwareProbeAction)
	}
	if hardwareProbeMessageID == "" || strings.TrimSpace(hardwareProbeMessageID) != hardwareProbeMessageID {
		return errors.New("message ID is required and must be canonical")
	}
	if len(hardwareProbeMessageID) > 1024 || strings.ContainsAny(hardwareProbeMessageID, "\x00\r\n") {
		return errors.New("message ID is invalid")
	}
	if err := validateCanonicalAbsolutePath(hardwareProbeSocket); err != nil {
		return fmt.Errorf("socket path is invalid: %w", err)
	}
	if len(hardwareProbeSocket) > 103 || strings.ContainsRune(hardwareProbeSocket, '\x00') {
		return errors.New("socket path exceeds the Unix socket limit")
	}
	if hardwareProbeTimeoutMS < minActionTimeoutMS || hardwareProbeTimeoutMS > maxActionTimeoutMS {
		return fmt.Errorf("timeout must be between %d and %d milliseconds",
			minActionTimeoutMS, maxActionTimeoutMS)
	}
	return nil
}

func runHardwareProbeIfRequested(output io.Writer) (bool, error) {
	if !hardwareProbeRequested {
		return false, nil
	}
	if output == nil {
		return true, errors.New("output writer is nil")
	}
	if err := validateHardwareProbeOptions(); err != nil {
		return true, err
	}
	timeout := time.Duration(hardwareProbeTimeoutMS) * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	client := newUnixHardwareActionClient(hardwareProbeSocket, timeout)
	result, err := client.DoAction(ctx, hardwareProbeMessageID, hardwareProbeAction)
	if err != nil {
		return true, err
	}
	encoder := json.NewEncoder(output)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(result); err != nil {
		return true, fmt.Errorf("encode hardware action result: %w", err)
	}
	return true, nil
}
