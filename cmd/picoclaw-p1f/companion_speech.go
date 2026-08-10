//go:build p1f_minimal

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	speechPlaybackApproval  = "P1F_AUDIO_PLAY_WAV_V1"
	speechPlaybackPath      = "/tmp/p1f-companion-response.wav"
	maxSpeechPCMBytes       = 1152000
	maxSpeechContainerBytes = maxSpeechPCMBytes + 65536
	maxSpeechDuration       = 12 * time.Second
	maxSpeechTextBytes      = 1024
	maxSpeechTextRunes      = 160
)

type companionSpeaker interface {
	Speak(context.Context, string) error
}

type openAICompanionSpeechPlayer struct {
	endpoint       string
	apiKey         string
	model          string
	voice          string
	playbackBinary string
	playbackPath   string
	customHeaders  map[string]string
	httpClient     *http.Client
	runner         companionVoiceRunner
	timeout        time.Duration
}

func speechEndpoint(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	for _, suffix := range []string{"/audio/transcriptions", "/chat/completions"} {
		if strings.HasSuffix(base, suffix) {
			base = strings.TrimSuffix(base, suffix)
			break
		}
	}
	if strings.HasSuffix(base, "/audio/speech") {
		return base
	}
	return base + "/audio/speech"
}

func newOpenAICompanionSpeechPlayer(
	base, apiKey, model, voice, playbackBinary string,
	customHeaders map[string]string,
	httpClient *http.Client,
	runner companionVoiceRunner,
	timeout time.Duration,
) *openAICompanionSpeechPlayer {
	return &openAICompanionSpeechPlayer{
		endpoint: speechEndpoint(base), apiKey: apiKey,
		model: model, voice: voice, playbackBinary: playbackBinary,
		playbackPath: speechPlaybackPath, customHeaders: customHeaders,
		httpClient: httpClient, runner: runner, timeout: timeout,
	}
}

func validateSpeechWAV(data []byte) error {
	if len(data) < 12 || len(data) > maxSpeechContainerBytes ||
		!bytes.Equal(data[0:4], []byte("RIFF")) ||
		!bytes.Equal(data[8:12], []byte("WAVE")) ||
		uint64(binary.LittleEndian.Uint32(data[4:8]))+8 != uint64(len(data)) {
		return errors.New("speech response is not a bounded RIFF/WAVE file")
	}
	offset := 12
	formatFound := false
	dataFound := false
	sampleRate := uint32(0)
	dataBytes := uint32(0)
	for offset < len(data) {
		if len(data)-offset < 8 {
			return errors.New("speech WAV chunk header is truncated")
		}
		size := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
		start := offset + 8
		end64 := uint64(start) + uint64(size)
		padded64 := end64 + uint64(size&1)
		if end64 > uint64(len(data)) || padded64 > uint64(len(data)) {
			return errors.New("speech WAV chunk exceeds the response")
		}
		padded := int(padded64)
		switch string(data[offset : offset+4]) {
		case "fmt ":
			if formatFound || size < 16 {
				return errors.New("speech WAV format chunk is invalid")
			}
			format := binary.LittleEndian.Uint16(data[start : start+2])
			channels := binary.LittleEndian.Uint16(data[start+2 : start+4])
			sampleRate = binary.LittleEndian.Uint32(data[start+4 : start+8])
			byteRate := binary.LittleEndian.Uint32(data[start+8 : start+12])
			blockAlign := binary.LittleEndian.Uint16(data[start+12 : start+14])
			bits := binary.LittleEndian.Uint16(data[start+14 : start+16])
			if format != 1 || channels != 1 || bits != 16 ||
				sampleRate < 8000 || sampleRate > 48000 ||
				blockAlign != 2 || byteRate != sampleRate*2 {
				return errors.New("speech WAV format is unsupported")
			}
			formatFound = true
		case "data":
			if dataFound || size == 0 || size&1 != 0 ||
				size > maxSpeechPCMBytes {
				return errors.New("speech WAV data chunk is invalid")
			}
			dataBytes = size
			dataFound = true
		}
		offset = padded
	}
	if !formatFound || !dataFound {
		return errors.New("speech WAV is missing format or data")
	}
	samples := uint64(dataBytes / 2)
	duration := time.Duration(
		(samples*1000+uint64(sampleRate)-1)/uint64(sampleRate),
	) * time.Millisecond
	if duration <= 0 || duration > maxSpeechDuration {
		return errors.New("speech WAV duration exceeds the limit")
	}
	return nil
}

func writeSpeechWAVAtomic(path string, data []byte) (err error) {
	if err := validateCanonicalAbsolutePath(path); err != nil {
		return fmt.Errorf("invalid speech playback path: %w", err)
	}
	directory := filepath.Dir(path)
	file, err := os.CreateTemp(directory, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create speech temp file: %w", err)
	}
	tempPath := file.Name()
	defer func() {
		_ = file.Close()
		_ = os.Remove(tempPath)
	}()
	if err := file.Chmod(0o600); err != nil {
		return fmt.Errorf("set speech temp permissions: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write speech temp file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync speech temp file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close speech temp file: %w", err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("publish speech WAV: %w", err)
	}
	return nil
}

func (p *openAICompanionSpeechPlayer) Speak(
	ctx context.Context, text string,
) error {
	if p == nil || p.endpoint == "" || p.apiKey == "" || p.model == "" ||
		p.voice == "" || p.playbackBinary == "" || p.playbackPath == "" ||
		p.httpClient == nil || p.runner == nil || p.timeout <= 0 {
		return errors.New("companion speech player is incomplete")
	}
	text = strings.TrimSpace(text)
	if text == "" || !utf8.ValidString(text) ||
		len(text) > maxSpeechTextBytes ||
		utf8.RuneCountInString(text) > maxSpeechTextRunes {
		return errors.New("companion speech text is invalid or too long")
	}
	body, err := json.Marshal(map[string]string{
		"model": p.model, "input": text, "voice": p.voice,
		"response_format": "wav",
	})
	if err != nil {
		return err
	}
	speechCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(
		speechCtx, http.MethodPost, p.endpoint, bytes.NewReader(body),
	)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+p.apiKey)
	request.Header.Set("Content-Type", "application/json")
	for name, value := range p.customHeaders {
		request.Header.Set(name, value)
	}
	response, err := p.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("request companion speech: %w", err)
	}
	defer response.Body.Close()
	audio, err := io.ReadAll(io.LimitReader(
		response.Body, maxSpeechContainerBytes+1,
	))
	if err != nil {
		return fmt.Errorf("read companion speech: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("companion speech HTTP status %d", response.StatusCode)
	}
	if len(audio) > maxSpeechContainerBytes {
		return errors.New("companion speech response exceeds the byte limit")
	}
	if err := validateSpeechWAV(audio); err != nil {
		return err
	}
	_ = os.Remove(p.playbackPath)
	defer os.Remove(p.playbackPath)
	if err := writeSpeechWAVAtomic(p.playbackPath, audio); err != nil {
		return err
	}
	_, err = p.runner.Run(
		speechCtx, p.playbackBinary,
		"--play-wav", "--approval", speechPlaybackApproval,
	)
	if err != nil {
		return fmt.Errorf("play companion speech: %w", err)
	}
	return nil
}
