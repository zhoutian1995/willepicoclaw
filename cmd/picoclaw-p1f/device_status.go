//go:build p1f_minimal

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	deviceStatusVersion          = 1
	maxDeviceStatusResponseBytes = 4096
	statusFailureUnavailable     = "unavailable"
	statusFailureInvalidResponse = "invalid-response"
)

var deviceStatusCommands = [...]string{
	"network.status",
	"vision.status",
	"motor.status",
	"audio.status",
}

type deviceNetworkSummary struct {
	Available    bool   `json:"available"`
	Failure      string `json:"failure,omitempty"`
	Present      bool   `json:"present"`
	Interface    string `json:"interface,omitempty"`
	Transport    string `json:"transport,omitempty"`
	DefaultRoute bool   `json:"default_route"`
	Carrier      int    `json:"carrier"`
	Operstate    string `json:"operstate,omitempty"`
	WiredPresent bool   `json:"wired_present"`
	WiFiPresent  bool   `json:"wifi_present"`
}

type deviceCameraSummary struct {
	Available   bool   `json:"available"`
	Failure     string `json:"failure,omitempty"`
	Configured  bool   `json:"configured"`
	Ready       bool   `json:"ready"`
	State       string `json:"state,omitempty"`
	Generation  uint64 `json:"generation"`
	Backend     string `json:"backend,omitempty"`
	Sensor      string `json:"sensor,omitempty"`
	FPS         uint64 `json:"fps"`
	Width       uint64 `json:"width"`
	Height      uint64 `json:"height"`
	PixelFormat string `json:"pixel_format,omitempty"`
}

type deviceMotorSummary struct {
	Available           bool   `json:"available"`
	Failure             string `json:"failure,omitempty"`
	Configured          bool   `json:"configured"`
	Ready               bool   `json:"ready"`
	State               string `json:"state,omitempty"`
	Generation          uint64 `json:"generation"`
	OwnerActive         bool   `json:"owner_active"`
	DirectionMapping    string `json:"direction_mapping,omitempty"`
	PhysicalCalibration string `json:"physical_calibration,omitempty"`
	MotionAllowed       bool   `json:"motion_allowed"`
}

type deviceAudioSummary struct {
	Available         bool   `json:"available"`
	Failure           string `json:"failure,omitempty"`
	Configured        bool   `json:"configured"`
	Ready             bool   `json:"ready"`
	State             string `json:"state,omitempty"`
	Generation        uint64 `json:"generation"`
	OwnerActive       bool   `json:"owner_active"`
	SampleRate        uint64 `json:"sample_rate"`
	Channels          uint64 `json:"channels"`
	BitsPerSample     uint64 `json:"bits_per_sample"`
	SafeVolumePercent uint64 `json:"safe_volume_percent"`
	CaptureConfigured bool   `json:"capture_configured"`
	PlaybackAllowed   bool   `json:"playback_allowed"`
}

type deviceStatusSummary struct {
	Version int                  `json:"version"`
	Network deviceNetworkSummary `json:"network"`
	Camera  deviceCameraSummary  `json:"camera"`
	Motor   deviceMotorSummary   `json:"motor"`
	Audio   deviceAudioSummary   `json:"audio"`
}

type networkStatusWire struct {
	OK           bool   `json:"ok"`
	Service      string `json:"service"`
	Protocol     int    `json:"protocol_version"`
	Interface    string `json:"interface"`
	Transport    string `json:"transport"`
	DefaultRoute bool   `json:"default_route"`
	Present      bool   `json:"present"`
	WiredPresent bool   `json:"wired_present"`
	WiFiPresent  bool   `json:"wifi_present"`
	Carrier      int    `json:"carrier"`
	Operstate    string `json:"operstate"`
	Address      string `json:"address"`
}

type cameraStatusWire struct {
	OK          bool   `json:"ok"`
	Service     string `json:"service"`
	Protocol    int    `json:"protocol_version"`
	Error       string `json:"error"`
	Configured  bool   `json:"configured"`
	Ready       bool   `json:"ready"`
	State       string `json:"state"`
	Generation  uint64 `json:"generation"`
	Backend     string `json:"backend"`
	Sensor      string `json:"sensor"`
	Pad         uint64 `json:"pad"`
	FPS         uint64 `json:"fps"`
	Width       uint64 `json:"width"`
	Height      uint64 `json:"height"`
	PixelFormat string `json:"pixel_format"`
}

type motorStatusWire struct {
	OK                  bool   `json:"ok"`
	Service             string `json:"service"`
	Protocol            int    `json:"protocol_version"`
	Configured          bool   `json:"configured"`
	Ready               bool   `json:"ready"`
	State               string `json:"state"`
	Generation          uint64 `json:"generation"`
	OwnerActive         bool   `json:"owner_active"`
	DirectionMapping    string `json:"direction_mapping"`
	PhysicalCalibration string `json:"physical_calibration"`
	MotionAllowed       bool   `json:"motion_allowed"`
}

type audioStatusWire struct {
	OK                bool   `json:"ok"`
	Service           string `json:"service"`
	Protocol          int    `json:"protocol_version"`
	Configured        bool   `json:"configured"`
	Ready             bool   `json:"ready"`
	State             string `json:"state"`
	Generation        uint64 `json:"generation"`
	OwnerActive       bool   `json:"owner_active"`
	SampleRate        uint64 `json:"sample_rate"`
	Channels          uint64 `json:"channels"`
	BitsPerSample     uint64 `json:"bits_per_sample"`
	SafeVolumePercent uint64 `json:"safe_volume_percent"`
	CaptureConfigured bool   `json:"capture_configured"`
	PlaybackAllowed   bool   `json:"playback_allowed"`
}

func statusCommandAllowed(command string) bool {
	for _, allowed := range deviceStatusCommands {
		if command == allowed {
			return true
		}
	}
	return false
}

func rejectDuplicateStatusKeys(data []byte, label string) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := token.(json.Delim); !ok || delimiter != '{' {
		return fmt.Errorf("%s status must be a JSON object", label)
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return fmt.Errorf("%s status contains a non-string key", label)
		}
		if _, exists := seen[key]; exists {
			return fmt.Errorf("%s status contains duplicate key %q", label, key)
		}
		seen[key] = struct{}{}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s status contains trailing JSON", label)
	}
	return nil
}

func decodeDeviceStatusObject(data []byte, label string, value any, strict bool) error {
	if len(data) == 0 || len(data) > maxDeviceStatusResponseBytes || !utf8.Valid(data) {
		return fmt.Errorf("%s status size or encoding is invalid", label)
	}
	if err := rejectDuplicateStatusKeys(data, label); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if strict {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return fmt.Errorf("%s status has trailing data: %w", label, err)
	}
	return nil
}

func validStatusIdentity(ok bool, service string, protocol int) bool {
	return ok && service == "p1f-hwsvc" && protocol == actionProtocolVersion
}

func validOperstate(value string) bool {
	switch value {
	case "up", "down", "unknown", "dormant", "lowerlayerdown", "notpresent", "testing", "missing":
		return true
	default:
		return false
	}
}

func decodeNetworkStatus(data []byte) (deviceNetworkSummary, error) {
	var wire networkStatusWire
	if err := decodeDeviceStatusObject(data, "network", &wire, true); err != nil {
		return deviceNetworkSummary{}, err
	}
	if !validStatusIdentity(wire.OK, wire.Service, wire.Protocol) ||
		wire.Carrier < -1 || wire.Carrier > 1 || !validOperstate(wire.Operstate) {
		return deviceNetworkSummary{}, errors.New("network status identity or state is invalid")
	}
	switch wire.Interface {
	case "none":
		if wire.Transport != "none" || wire.Present || wire.DefaultRoute ||
			wire.WiredPresent || wire.WiFiPresent || wire.Carrier != -1 ||
			wire.Operstate != "missing" || wire.Address != "missing" {
			return deviceNetworkSummary{}, errors.New("missing network status is inconsistent")
		}
	case "ethsta0":
		if wire.Transport != "wired" || !wire.Present || !wire.WiredPresent {
			return deviceNetworkSummary{}, errors.New("wired network status is inconsistent")
		}
	case "wlan0":
		if wire.Transport != "wifi" || !wire.Present || !wire.WiFiPresent {
			return deviceNetworkSummary{}, errors.New("wifi network status is inconsistent")
		}
	default:
		return deviceNetworkSummary{}, errors.New("network interface is not allowlisted")
	}
	if wire.DefaultRoute && !wire.Present {
		return deviceNetworkSummary{}, errors.New("network default route has no interface")
	}
	if wire.Present && wire.Address != "unknown" {
		if _, err := net.ParseMAC(wire.Address); err != nil {
			return deviceNetworkSummary{}, errors.New("network address is invalid")
		}
	}
	return deviceNetworkSummary{
		Available: true, Present: wire.Present, Interface: wire.Interface,
		Transport: wire.Transport, DefaultRoute: wire.DefaultRoute,
		Carrier: wire.Carrier, Operstate: wire.Operstate,
		WiredPresent: wire.WiredPresent, WiFiPresent: wire.WiFiPresent,
	}, nil
}

func validCameraState(value string) bool {
	switch value {
	case "cold", "partial", "initialized", "running":
		return true
	default:
		return false
	}
}

func decodeCameraStatus(data []byte) (deviceCameraSummary, error) {
	var wire cameraStatusWire
	if err := decodeDeviceStatusObject(data, "camera", &wire, false); err != nil {
		return deviceCameraSummary{}, err
	}
	if wire.Service != "p1f-hwsvc" || wire.Protocol != actionProtocolVersion ||
		!validCameraState(wire.State) || wire.Sensor != "sc5336p" || wire.Pad != 0 ||
		wire.FPS != 15 || wire.Width != 640 || wire.Height != 352 || wire.PixelFormat != "NV12" {
		return deviceCameraSummary{}, errors.New("camera status identity or P1F contract is invalid")
	}
	if wire.Configured {
		if !wire.OK || wire.Error != "" || wire.Backend == "" || wire.Backend == "not-configured" ||
			wire.Ready != (wire.State == "running") {
			return deviceCameraSummary{}, errors.New("configured camera status is inconsistent")
		}
	} else if wire.OK || wire.Ready || wire.Error != "backend-not-configured" ||
		wire.Backend != "not-configured" || wire.State != "cold" {
		return deviceCameraSummary{}, errors.New("unconfigured camera status is inconsistent")
	}
	return deviceCameraSummary{
		Available: true, Configured: wire.Configured, Ready: wire.Ready,
		State: wire.State, Generation: wire.Generation, Backend: wire.Backend,
		Sensor: wire.Sensor, FPS: wire.FPS, Width: wire.Width, Height: wire.Height,
		PixelFormat: wire.PixelFormat,
	}, nil
}

func validMotorState(value string) bool {
	switch value {
	case "identity-unknown", "ready", "stopping", "fault-latched":
		return true
	default:
		return false
	}
}

func decodeMotorStatus(data []byte) (deviceMotorSummary, error) {
	var wire motorStatusWire
	if err := decodeDeviceStatusObject(data, "motor", &wire, true); err != nil {
		return deviceMotorSummary{}, err
	}
	ready := wire.Configured && wire.State == "ready" && !wire.OwnerActive
	if !validStatusIdentity(wire.OK, wire.Service, wire.Protocol) ||
		!validMotorState(wire.State) || wire.Configured != (wire.Generation != 0) ||
		wire.Ready != ready || wire.MotionAllowed != ready ||
		wire.DirectionMapping != "unverified" || wire.PhysicalCalibration != "required" {
		return deviceMotorSummary{}, errors.New("motor status is inconsistent")
	}
	if !wire.Configured && (wire.State != "identity-unknown" || wire.OwnerActive) {
		return deviceMotorSummary{}, errors.New("unconfigured motor status contains an owner or known state")
	}
	return deviceMotorSummary{
		Available: true, Configured: wire.Configured, Ready: wire.Ready,
		State: wire.State, Generation: wire.Generation, OwnerActive: wire.OwnerActive,
		DirectionMapping:    wire.DirectionMapping,
		PhysicalCalibration: wire.PhysicalCalibration,
		MotionAllowed:       wire.MotionAllowed,
	}, nil
}

func validAudioState(value string) bool {
	switch value {
	case "unconfigured", "ready", "playing", "stopping", "fault-latched":
		return true
	default:
		return false
	}
}

func decodeAudioStatus(data []byte) (deviceAudioSummary, error) {
	var wire audioStatusWire
	if err := decodeDeviceStatusObject(data, "audio", &wire, true); err != nil {
		return deviceAudioSummary{}, err
	}
	ready := wire.Configured && wire.State == "ready" && !wire.OwnerActive
	if !validStatusIdentity(wire.OK, wire.Service, wire.Protocol) ||
		!validAudioState(wire.State) || wire.Configured != (wire.Generation != 0) ||
		wire.Ready != ready || wire.PlaybackAllowed != ready || wire.CaptureConfigured {
		return deviceAudioSummary{}, errors.New("audio status is inconsistent")
	}
	if wire.Configured {
		if wire.SampleRate < 8000 || wire.SampleRate > 48000 || wire.Channels != 1 ||
			wire.BitsPerSample != 16 || wire.SafeVolumePercent == 0 || wire.SafeVolumePercent > 5 {
			return deviceAudioSummary{}, errors.New("audio configuration is outside the safe contract")
		}
	} else if wire.SampleRate != 0 || wire.Channels != 0 || wire.BitsPerSample != 0 ||
		wire.SafeVolumePercent != 0 || wire.State != "unconfigured" || wire.OwnerActive {
		return deviceAudioSummary{}, errors.New("unconfigured audio status is inconsistent")
	}
	return deviceAudioSummary{
		Available: true, Configured: wire.Configured, Ready: wire.Ready,
		State: wire.State, Generation: wire.Generation, OwnerActive: wire.OwnerActive,
		SampleRate: wire.SampleRate, Channels: wire.Channels,
		BitsPerSample: wire.BitsPerSample, SafeVolumePercent: wire.SafeVolumePercent,
		CaptureConfigured: wire.CaptureConfigured, PlaybackAllowed: wire.PlaybackAllowed,
	}, nil
}

func validFailure(value string) bool {
	return value == statusFailureUnavailable || value == statusFailureInvalidResponse
}

func validateDeviceStatusSummary(summary deviceStatusSummary) error {
	if summary.Version != deviceStatusVersion {
		return errors.New("device status version is invalid")
	}
	if !summary.Network.Available {
		copy := summary.Network
		failure := copy.Failure
		copy.Failure = ""
		if !validFailure(failure) || copy != (deviceNetworkSummary{}) {
			return errors.New("unavailable network summary contains status data")
		}
	} else if _, err := decodeNetworkStatus(mustJSON(networkStatusWire{
		OK: true, Service: "p1f-hwsvc", Protocol: actionProtocolVersion,
		Interface: summary.Network.Interface, Transport: summary.Network.Transport,
		DefaultRoute: summary.Network.DefaultRoute, Present: summary.Network.Present,
		WiredPresent: summary.Network.WiredPresent, WiFiPresent: summary.Network.WiFiPresent,
		Carrier: summary.Network.Carrier, Operstate: summary.Network.Operstate,
		Address: summaryAddress(summary.Network),
	})); err != nil || summary.Network.Failure != "" {
		return errors.New("available network summary is invalid")
	}
	if err := validateCameraSummary(summary.Camera); err != nil {
		return err
	}
	if err := validateMotorSummary(summary.Motor); err != nil {
		return err
	}
	if err := validateAudioSummary(summary.Audio); err != nil {
		return err
	}
	return nil
}

func summaryAddress(summary deviceNetworkSummary) string {
	if !summary.Present {
		return "missing"
	}
	return "unknown"
}

func mustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

func validateCameraSummary(summary deviceCameraSummary) error {
	if !summary.Available {
		copy := summary
		failure := copy.Failure
		copy.Failure = ""
		if !validFailure(failure) || copy != (deviceCameraSummary{}) {
			return errors.New("unavailable camera summary contains status data")
		}
		return nil
	}
	if summary.Failure != "" || !validCameraState(summary.State) ||
		summary.Sensor != "sc5336p" || summary.FPS != 15 || summary.Width != 640 ||
		summary.Height != 352 || summary.PixelFormat != "NV12" ||
		summary.Ready != (summary.Configured && summary.State == "running") {
		return errors.New("available camera summary is invalid")
	}
	if summary.Configured == (summary.Backend == "not-configured" || summary.Backend == "") {
		return errors.New("camera summary backend is inconsistent")
	}
	if !summary.Configured && summary.State != "cold" {
		return errors.New("unconfigured camera summary is not cold")
	}
	return nil
}

func validateMotorSummary(summary deviceMotorSummary) error {
	if !summary.Available {
		copy := summary
		failure := copy.Failure
		copy.Failure = ""
		if !validFailure(failure) || copy != (deviceMotorSummary{}) {
			return errors.New("unavailable motor summary contains status data")
		}
		return nil
	}
	ready := summary.Configured && summary.State == "ready" && !summary.OwnerActive
	if summary.Failure != "" || !validMotorState(summary.State) ||
		summary.Configured != (summary.Generation != 0) || summary.Ready != ready ||
		summary.MotionAllowed != ready || summary.DirectionMapping != "unverified" ||
		summary.PhysicalCalibration != "required" {
		return errors.New("available motor summary is invalid")
	}
	if !summary.Configured && (summary.State != "identity-unknown" || summary.OwnerActive) {
		return errors.New("unconfigured motor summary contains an owner or known state")
	}
	return nil
}

func deviceStatusResultHasLegacyPayload(result hardwareActionResult) bool {
	return result.CameraState != "" || result.CameraReady || result.CameraConfigured ||
		result.Frames != 0 || result.Width != 0 || result.Height != 0 ||
		result.AverageIntervalUS != 0 || result.LumaMean != 0 ||
		result.LumaDeltaMeanX1000 != 0
}

func validateAudioSummary(summary deviceAudioSummary) error {
	if !summary.Available {
		copy := summary
		failure := copy.Failure
		copy.Failure = ""
		if !validFailure(failure) || copy != (deviceAudioSummary{}) {
			return errors.New("unavailable audio summary contains status data")
		}
		return nil
	}
	ready := summary.Configured && summary.State == "ready" && !summary.OwnerActive
	if summary.Failure != "" || !validAudioState(summary.State) ||
		summary.Configured != (summary.Generation != 0) || summary.Ready != ready ||
		summary.PlaybackAllowed != ready || summary.CaptureConfigured {
		return errors.New("available audio summary is invalid")
	}
	if summary.Configured {
		if summary.SampleRate < 8000 || summary.SampleRate > 48000 || summary.Channels != 1 ||
			summary.BitsPerSample != 16 || summary.SafeVolumePercent == 0 ||
			summary.SafeVolumePercent > 5 {
			return errors.New("available audio summary exceeds safe bounds")
		}
	} else if summary.State != "unconfigured" || summary.OwnerActive ||
		summary.SampleRate != 0 || summary.Channels != 0 || summary.BitsPerSample != 0 ||
		summary.SafeVolumePercent != 0 {
		return errors.New("unconfigured audio summary contains configuration")
	}
	return nil
}

func (c *unixHardwareActionClient) readStatusCommand(
	ctx context.Context, command string,
) ([]byte, error) {
	if c == nil || c.path == "" || c.timeout <= 0 {
		return nil, errors.New("hardware status client is not configured")
	}
	if !statusCommandAllowed(command) {
		return nil, errors.New("hardware status command is not allowlisted")
	}
	deadline := time.Now().Add(c.timeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if !deadline.After(time.Now()) {
		return nil, context.DeadlineExceeded
	}
	dialer := net.Dialer{Timeout: time.Until(deadline)}
	connection, err := dialer.DialContext(ctx, "unix", c.path)
	if err != nil {
		return nil, fmt.Errorf("connect hardware status service: %w", err)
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
		return nil, err
	}
	if _, err := io.WriteString(connection, command+"\n"); err != nil {
		return nil, err
	}
	closeWriter, ok := connection.(interface{ CloseWrite() error })
	if !ok {
		return nil, errors.New("hardware status connection cannot half-close")
	}
	if err := closeWriter.CloseWrite(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(connection, maxDeviceStatusResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxDeviceStatusResponseBytes {
		return nil, errors.New("hardware status response size is invalid")
	}
	return data, nil
}

func (c *unixHardwareActionClient) readStatusCommandWithBudget(
	ctx context.Context, command string, commandsRemaining int,
) ([]byte, error) {
	if commandsRemaining <= 0 {
		return nil, errors.New("hardware status command budget is invalid")
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return c.readStatusCommand(ctx, command)
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	budget := remaining / time.Duration(commandsRemaining)
	if budget <= 0 {
		return nil, context.DeadlineExceeded
	}
	commandCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return c.readStatusCommand(commandCtx, command)
}

func unavailableReason(readErr, decodeErr error) string {
	if readErr != nil {
		return statusFailureUnavailable
	}
	if decodeErr != nil {
		return statusFailureInvalidResponse
	}
	return ""
}

func (c *unixHardwareActionClient) DeviceStatus(
	ctx context.Context,
) (deviceStatusSummary, error) {
	if c == nil || c.path == "" || c.timeout <= 0 {
		return deviceStatusSummary{}, errors.New("hardware status client is not configured")
	}
	deadline := time.Now().Add(c.timeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	statusCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	summary := deviceStatusSummary{Version: deviceStatusVersion}

	data, readErr := c.readStatusCommandWithBudget(
		statusCtx, "network.status", len(deviceStatusCommands),
	)
	if err := statusCtx.Err(); err != nil {
		return deviceStatusSummary{}, err
	}
	network, decodeErr := decodeNetworkStatus(data)
	if readErr != nil || decodeErr != nil {
		summary.Network.Failure = unavailableReason(readErr, decodeErr)
	} else {
		summary.Network = network
	}

	data, readErr = c.readStatusCommandWithBudget(
		statusCtx, "vision.status", len(deviceStatusCommands)-1,
	)
	if err := statusCtx.Err(); err != nil {
		return deviceStatusSummary{}, err
	}
	camera, decodeErr := decodeCameraStatus(data)
	if readErr != nil || decodeErr != nil {
		summary.Camera.Failure = unavailableReason(readErr, decodeErr)
	} else {
		summary.Camera = camera
	}

	data, readErr = c.readStatusCommandWithBudget(
		statusCtx, "motor.status", len(deviceStatusCommands)-2,
	)
	if err := statusCtx.Err(); err != nil {
		return deviceStatusSummary{}, err
	}
	motor, decodeErr := decodeMotorStatus(data)
	if readErr != nil || decodeErr != nil {
		summary.Motor.Failure = unavailableReason(readErr, decodeErr)
	} else {
		summary.Motor = motor
	}

	data, readErr = c.readStatusCommandWithBudget(
		statusCtx, "audio.status", len(deviceStatusCommands)-3,
	)
	if err := statusCtx.Err(); err != nil {
		return deviceStatusSummary{}, err
	}
	audio, decodeErr := decodeAudioStatus(data)
	if readErr != nil || decodeErr != nil {
		summary.Audio.Failure = unavailableReason(readErr, decodeErr)
	} else {
		summary.Audio = audio
	}
	if err := validateDeviceStatusSummary(summary); err != nil {
		return deviceStatusSummary{}, err
	}
	return summary, nil
}

func worstCaseDeviceStatusSummary() *deviceStatusSummary {
	return &deviceStatusSummary{
		Version: deviceStatusVersion,
		Network: deviceNetworkSummary{
			Available: true, Present: true, Interface: "wlan0", Transport: "wifi",
			DefaultRoute: true, Carrier: 1, Operstate: "up",
			WiredPresent: true, WiFiPresent: true,
		},
		Camera: deviceCameraSummary{
			Available: true, Configured: true, State: "cold", Generation: ^uint64(0),
			Backend: "mi-c13", Sensor: "sc5336p", FPS: 15, Width: 640,
			Height: 352, PixelFormat: "NV12",
		},
		Motor: deviceMotorSummary{
			Available: true, State: "identity-unknown",
			DirectionMapping: "unverified", PhysicalCalibration: "required",
		},
		Audio: deviceAudioSummary{Available: true, State: "unconfigured"},
	}
}

func renderDeviceStatusSummary(summary deviceStatusSummary) string {
	if err := validateDeviceStatusSummary(summary); err != nil {
		return "整机状态结果无效，设备没有把它解释为可用状态。"
	}
	var builder strings.Builder
	builder.WriteString("P1F 当前状态：\n")
	if !summary.Network.Available {
		builder.WriteString("- 网络：状态暂时不可读取。\n")
	} else if !summary.Network.Present {
		builder.WriteString("- 网络：未发现有线或 Wi-Fi 接口，当前离线。\n")
	} else {
		transport := "Wi-Fi"
		if summary.Network.Transport == "wired" {
			transport = "有线网络"
		}
		if summary.Network.DefaultRoute &&
			(summary.Network.Carrier == 1 || summary.Network.Operstate == "up") {
			fmt.Fprintf(&builder, "- 网络：%s（%s）在线，当前为默认路由。\n",
				transport, summary.Network.Interface)
		} else {
			fmt.Fprintf(&builder, "- 网络：%s（%s）存在，但当前不能确认默认路由可用。\n",
				transport, summary.Network.Interface)
		}
	}
	if !summary.Camera.Available {
		builder.WriteString("- 摄像头：状态暂时不可读取。\n")
	} else if !summary.Camera.Configured {
		builder.WriteString("- 摄像头：后端未配置，当前不能采集图像。\n")
	} else {
		state := map[string]string{
			"cold": "待机", "initialized": "已初始化未出流",
			"running": "运行中", "partial": "部分资源未清理",
		}[summary.Camera.State]
		fmt.Fprintf(&builder, "- 摄像头：已配置，%s，%d×%d@%d fps，代次 %d。\n",
			state, summary.Camera.Width, summary.Camera.Height,
			summary.Camera.FPS, summary.Camera.Generation)
	}
	if !summary.Motor.Available {
		builder.WriteString("- 电机：状态暂时不可读取；不允许据此运动。\n")
	} else if summary.Motor.State == "identity-unknown" {
		builder.WriteString("- 电机：身份尚未进入已配置状态，方向未验证、物理标定未完成，运动禁止。\n")
	} else if summary.Motor.State == "fault-latched" {
		builder.WriteString("- 电机：故障已锁存，运动禁止。\n")
	} else if summary.Motor.OwnerActive || summary.Motor.State == "stopping" {
		builder.WriteString("- 电机：正在停止或仍有 owner，占用结束前不接受新动作。\n")
	} else if summary.Motor.MotionAllowed {
		builder.WriteString("- 电机：服务报告动作允许，但物理方向映射仍未验证，不能把逻辑方向当成左右上下。\n")
	} else {
		builder.WriteString("- 电机：当前未允许运动。\n")
	}
	if !summary.Audio.Available {
		builder.WriteString("- 音频：状态暂时不可读取；不允许据此采集或播放。")
	} else if !summary.Audio.Configured {
		builder.WriteString("- 音频：未配置，麦克风采集未启用，喇叭播放禁止。")
	} else if summary.Audio.State == "fault-latched" {
		builder.WriteString("- 音频：故障已锁存，采集和播放禁止。")
	} else if summary.Audio.OwnerActive || summary.Audio.State == "playing" ||
		summary.Audio.State == "stopping" {
		builder.WriteString("- 音频：当前忙或正在停止，不接受新的播放请求。")
	} else if summary.Audio.PlaybackAllowed {
		fmt.Fprintf(&builder, "- 音频：已配置，%d Hz/%d bit；播放允许，麦克风采集仍未启用。",
			summary.Audio.SampleRate, summary.Audio.BitsPerSample)
	} else {
		builder.WriteString("- 音频：当前未允许播放，麦克风采集仍未启用。")
	}
	return builder.String()
}
