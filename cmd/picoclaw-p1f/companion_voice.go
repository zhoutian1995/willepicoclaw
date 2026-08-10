//go:build p1f_minimal

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	voiceCueApproval       = "P1F_AUDIO_PLAY_CUE_V1"
	voiceCaptureApproval   = "P1F_KWS_LISTEN_V1"
	maxVoiceCommandOutput  = 64 * 1024
	maxVoiceCaptureBytes   = 1024 * 1024
	maxTranscriptionBytes  = 64 * 1024
	defaultWakePhrase      = "呼叫手机"
	defaultTranscriptModel = "gpt-4o-mini-transcribe"
	defaultTTSModel        = "gpt-4o-mini-tts"
	defaultTTSVoice        = "alloy"
)

type companionVoiceConfig struct {
	CueBinary          string
	CaptureBinary      string
	KWSBinary          string
	CapturePath        string
	KWSModelPath       string
	KWSUnitsPath       string
	KWSKeywordsPath    string
	WakePhrase         string
	TranscriptionModel string
	CueTimeout         time.Duration
	CaptureTimeout     time.Duration
	KWSTimeout         time.Duration
}

type companionVoiceTurn struct {
	WakeDetected bool   `json:"wake_detected"`
	WakePhrase   string `json:"wake_phrase,omitempty"`
	Transcript   string `json:"transcript,omitempty"`
	Reply        string `json:"reply,omitempty"`
}

type companionVoiceRunner interface {
	Run(context.Context, string, ...string) ([]byte, error)
}

type companionTranscriber interface {
	Transcribe(context.Context, string) (string, error)
}

type osCompanionVoiceRunner struct{}

func (osCompanionVoiceRunner) Run(
	ctx context.Context, name string, args ...string,
) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	output, err := command.CombinedOutput()
	if len(output) > maxVoiceCommandOutput {
		return nil, errors.New("companion voice command output exceeds limit")
	}
	if err != nil {
		return output, fmt.Errorf("run %s: %w", filepath.Base(name), err)
	}
	return output, nil
}

type openAITranscriptionClient struct {
	endpoint      string
	apiKey        string
	model         string
	customHeaders map[string]string
	httpClient    *http.Client
}

type companionVoicePipeline struct {
	config      companionVoiceConfig
	speaker     companionSpeaker
	runner      companionVoiceRunner
	transcriber companionTranscriber
}

func normalizeCompanionVoiceConfig(cfg *config) error {
	voice := &cfg.Companion.Voice
	if !voice.Enabled {
		return nil
	}
	paths := map[string]string{
		"cue_binary":        voice.CueBinary,
		"capture_binary":    voice.CaptureBinary,
		"kws_binary":        voice.KWSBinary,
		"capture_path":      voice.CapturePath,
		"kws_model_path":    voice.KWSModelPath,
		"kws_units_path":    voice.KWSUnitsPath,
		"kws_keywords_path": voice.KWSKeywordsPath,
	}
	for name, path := range paths {
		if err := validateCanonicalAbsolutePath(path); err != nil {
			return fmt.Errorf("companion voice %s is invalid: %w", name, err)
		}
	}
	voice.WakePhrase = strings.TrimSpace(voice.WakePhrase)
	if voice.WakePhrase == "" {
		voice.WakePhrase = defaultWakePhrase
	}
	if !utf8.ValidString(voice.WakePhrase) || len(voice.WakePhrase) > 64 {
		return errors.New("companion voice wake_phrase is invalid")
	}
	voice.TranscriptionModel = strings.TrimSpace(voice.TranscriptionModel)
	if voice.TranscriptionModel == "" {
		voice.TranscriptionModel = defaultTranscriptModel
	}
	if len(voice.TranscriptionModel) > 128 {
		return errors.New("companion voice transcription_model is too long")
	}
	voice.TTSModel = strings.TrimSpace(voice.TTSModel)
	if voice.TTSModel == "" {
		voice.TTSModel = defaultTTSModel
	}
	if len(voice.TTSModel) > 128 {
		return errors.New("companion voice tts_model is too long")
	}
	voice.TTSVoice = strings.TrimSpace(voice.TTSVoice)
	if voice.TTSVoice == "" {
		voice.TTSVoice = defaultTTSVoice
	}
	if !utf8.ValidString(voice.TTSVoice) || len(voice.TTSVoice) > 64 {
		return errors.New("companion voice tts_voice is invalid")
	}
	if voice.CueTimeoutSeconds == 0 {
		voice.CueTimeoutSeconds = 15
	}
	if voice.CaptureTimeoutSecs == 0 {
		voice.CaptureTimeoutSecs = 20
	}
	if voice.KWSTimeoutSeconds == 0 {
		voice.KWSTimeoutSeconds = 40
	}
	if voice.TTSTimeoutSeconds == 0 {
		voice.TTSTimeoutSeconds = 30
	}
	if voice.IdlePollMillis == 0 {
		voice.IdlePollMillis = 1000
	}
	if voice.ListenIntervalSeconds == 0 {
		voice.ListenIntervalSeconds = 3
	}
	if voice.FailureBackoffSeconds == 0 {
		voice.FailureBackoffSeconds = 5
	}
	if voice.MaxFailureBackoffSeconds == 0 {
		voice.MaxFailureBackoffSeconds = 60
	}
	if voice.CueTimeoutSeconds < 1 || voice.CueTimeoutSeconds > 30 ||
		voice.CaptureTimeoutSecs < 8 || voice.CaptureTimeoutSecs > 60 ||
		voice.KWSTimeoutSeconds < 1 || voice.KWSTimeoutSeconds > 60 ||
		voice.TTSTimeoutSeconds < 5 || voice.TTSTimeoutSeconds > 60 {
		return errors.New("companion voice timeout is outside the supported range")
	}
	if voice.IdlePollMillis < 250 || voice.IdlePollMillis > 5000 ||
		voice.ListenIntervalSeconds < 1 || voice.ListenIntervalSeconds > 300 ||
		voice.FailureBackoffSeconds < 1 || voice.FailureBackoffSeconds > 300 ||
		voice.MaxFailureBackoffSeconds < 1 ||
		voice.MaxFailureBackoffSeconds > 600 {
		return errors.New("companion voice runtime delay is outside the supported range")
	}
	if voice.MaxFailureBackoffSeconds < voice.FailureBackoffSeconds {
		return errors.New(
			"companion voice max_failure_backoff_seconds is below failure_backoff_seconds",
		)
	}
	return nil
}

func transcriptionEndpoint(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(base, "/audio/transcriptions") {
		return base
	}
	return base + "/audio/transcriptions"
}

func newCompanionVoicePipelineFromConfig(
	cfg *config, apiKey string, customHeaders map[string]string,
	httpClient *http.Client,
) (*companionVoicePipeline, error) {
	if err := normalizeCompanionVoiceConfig(cfg); err != nil {
		return nil, err
	}
	if !cfg.Companion.Voice.Enabled {
		return nil, errors.New("companion voice is disabled")
	}
	if apiKey == "" || httpClient == nil {
		return nil, errors.New("companion voice transcription client is incomplete")
	}
	voice := cfg.Companion.Voice
	runner := osCompanionVoiceRunner{}
	return &companionVoicePipeline{
		config: companionVoiceConfig{
			CueBinary: voice.CueBinary, CaptureBinary: voice.CaptureBinary,
			KWSBinary: voice.KWSBinary, CapturePath: voice.CapturePath,
			KWSModelPath: voice.KWSModelPath, KWSUnitsPath: voice.KWSUnitsPath,
			KWSKeywordsPath:    voice.KWSKeywordsPath,
			WakePhrase:         voice.WakePhrase,
			TranscriptionModel: voice.TranscriptionModel,
			CueTimeout:         time.Duration(voice.CueTimeoutSeconds) * time.Second,
			CaptureTimeout:     time.Duration(voice.CaptureTimeoutSecs) * time.Second,
			KWSTimeout:         time.Duration(voice.KWSTimeoutSeconds) * time.Second,
		},
		runner: runner,
		speaker: newOpenAICompanionSpeechPlayer(
			cfg.Model.APIBase, apiKey, voice.TTSModel, voice.TTSVoice,
			voice.CueBinary, customHeaders, httpClient, runner,
			time.Duration(voice.TTSTimeoutSeconds)*time.Second,
		),
		transcriber: &openAITranscriptionClient{
			endpoint: transcriptionEndpoint(cfg.Model.APIBase), apiKey: apiKey,
			model: voice.TranscriptionModel, customHeaders: customHeaders,
			httpClient: httpClient,
		},
	}, nil
}

func parseWakeDetection(output []byte, phrase string) bool {
	needle := "text=" + phrase
	for _, line := range strings.Split(string(output), "\n") {
		if strings.Contains(line, "Wake word detected.") &&
			strings.Contains(line, needle) {
			return true
		}
	}
	return false
}

func stripWakePhrase(transcript, phrase string) string {
	transcript = strings.TrimSpace(transcript)
	if strings.HasPrefix(transcript, phrase) {
		transcript = strings.TrimSpace(strings.TrimPrefix(transcript, phrase))
		transcript = strings.TrimLeft(transcript, "，,。！？!?：: ")
	}
	return strings.TrimSpace(transcript)
}

func inspectVoiceCapture(path string) error {
	fd, err := syscall.Open(path,
		syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open voice capture: %w", err)
	}
	defer syscall.Close(fd)
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return fmt.Errorf("inspect voice capture: %w", err)
	}
	if stat.Mode&syscall.S_IFMT != syscall.S_IFREG || stat.Nlink != 1 ||
		stat.Size < 44 || stat.Size > maxVoiceCaptureBytes {
		return errors.New("voice capture metadata is invalid")
	}
	return nil
}

func (p *companionVoicePipeline) runCue(ctx context.Context) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		cueCtx, cancel := context.WithTimeout(ctx, p.config.CueTimeout)
		_, lastErr = p.runner.Run(cueCtx, p.config.CueBinary,
			"--play-cue", "--approval", voiceCueApproval)
		cancel()
		if lastErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt < 2 {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return fmt.Errorf("play voice cue after three attempts: %w", lastErr)
}

func (p *companionVoicePipeline) ListenOnce(
	ctx context.Context,
) (companionVoiceTurn, error) {
	if p == nil || p.runner == nil || p.transcriber == nil {
		return companionVoiceTurn{}, errors.New("companion voice pipeline is incomplete")
	}
	_ = os.Remove(p.config.CapturePath)
	defer os.Remove(p.config.CapturePath)
	if err := p.runCue(ctx); err != nil {
		return companionVoiceTurn{}, err
	}
	captureCtx, captureCancel := context.WithTimeout(ctx, p.config.CaptureTimeout)
	_, err := p.runner.Run(captureCtx, p.config.CaptureBinary,
		"--capture-wav", voiceCaptureApproval)
	captureCancel()
	if err != nil {
		return companionVoiceTurn{}, fmt.Errorf("capture wake audio: %w", err)
	}
	if err := inspectVoiceCapture(p.config.CapturePath); err != nil {
		return companionVoiceTurn{}, err
	}
	kwsCtx, kwsCancel := context.WithTimeout(ctx, p.config.KWSTimeout)
	output, err := p.runner.Run(kwsCtx, p.config.KWSBinary,
		"-i", p.config.CapturePath,
		"-m", p.config.KWSModelPath,
		"-u", p.config.KWSUnitsPath,
		"-K", p.config.KWSKeywordsPath)
	kwsCancel()
	if err != nil {
		return companionVoiceTurn{}, fmt.Errorf("recognize wake phrase: %w", err)
	}
	turn := companionVoiceTurn{WakeDetected: parseWakeDetection(output, p.config.WakePhrase)}
	if !turn.WakeDetected {
		return turn, nil
	}
	turn.WakePhrase = p.config.WakePhrase
	transcript, err := p.transcriber.Transcribe(ctx, p.config.CapturePath)
	if err != nil {
		return companionVoiceTurn{}, fmt.Errorf("transcribe wake audio: %w", err)
	}
	turn.Transcript = stripWakePhrase(transcript, p.config.WakePhrase)
	if turn.Transcript == "" {
		return companionVoiceTurn{}, errors.New("wake phrase was detected but no user request remained")
	}
	return turn, nil
}

func (c *openAITranscriptionClient) Transcribe(
	ctx context.Context, path string,
) (string, error) {
	if c == nil || c.endpoint == "" || c.apiKey == "" || c.model == "" ||
		c.httpClient == nil {
		return "", errors.New("transcription client is incomplete")
	}
	if err := inspectVoiceCapture(path); err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read voice capture: %w", err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("model", c.model); err != nil {
		return "", err
	}
	part, err := writer.CreateFormFile("file", "p1f-voice.wav")
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.endpoint, &body)
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	for name, value := range c.customHeaders {
		request.Header.Set(name, value)
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	responseData, err := io.ReadAll(io.LimitReader(response.Body, maxTranscriptionBytes+1))
	if err != nil {
		return "", err
	}
	if len(responseData) > maxTranscriptionBytes {
		return "", errors.New("transcription response exceeds limit")
	}
	var decoded struct {
		Text  string `json:"text"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}
	if err := json.Unmarshal(responseData, &decoded); err != nil {
		return "", fmt.Errorf("decode transcription response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if decoded.Error != nil && decoded.Error.Message != "" {
			return "", errors.New(decoded.Error.Message)
		}
		return "", fmt.Errorf("transcription HTTP status %d", response.StatusCode)
	}
	text := strings.TrimSpace(decoded.Text)
	if text == "" || !utf8.ValidString(text) {
		return "", errors.New("transcription returned empty or invalid text")
	}
	return text, nil
}

func (s *service) runCompanionVoiceOnce(
	ctx context.Context,
) (companionVoiceTurn, error) {
	if s == nil || s.voice == nil || s.model == nil {
		return companionVoiceTurn{}, errors.New("companion voice is not configured")
	}
	turn, err := s.voice.ListenOnce(ctx)
	if err != nil || !turn.WakeDetected {
		return turn, err
	}
	messages := []chatMessage{}
	if prompt := s.modelSystemPrompt(); prompt != "" {
		messages = append(messages, chatMessage{Role: "system", Content: prompt})
	}
	messages = append(messages, chatMessage{Role: "user", Content: turn.Transcript})
	modelCtx, cancel := context.WithTimeout(ctx,
		time.Duration(s.cfg.Model.TimeoutSecs)*time.Second)
	reply, err := s.model.complete(modelCtx, messages)
	cancel()
	if err != nil {
		return companionVoiceTurn{}, fmt.Errorf("complete voice request: %w", err)
	}
	actionCtx, actionCancel := context.WithTimeout(ctx,
		time.Duration(s.cfg.Hardware.ActionTimeoutMillis)*time.Millisecond)
	turn.Reply = s.resolveModelReply(actionCtx,
		fmt.Sprintf("companion-voice-%d", time.Now().UnixNano()), reply)
	actionCancel()
	if s.voice.speaker != nil {
		if err := s.voice.speaker.Speak(ctx, turn.Reply); err != nil {
			return turn, fmt.Errorf("speak voice reply: %w", err)
		}
	}
	return turn, nil
}
