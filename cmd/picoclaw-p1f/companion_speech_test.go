//go:build p1f_minimal

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeTestSpeechWAV(sampleRate uint32, channels uint16, samples int) []byte {
	dataBytes := samples * int(channels) * 2
	data := make([]byte, 44+dataBytes)
	copy(data[0:4], "RIFF")
	binary.LittleEndian.PutUint32(data[4:8], uint32(len(data)-8))
	copy(data[8:12], "WAVE")
	copy(data[12:16], "fmt ")
	binary.LittleEndian.PutUint32(data[16:20], 16)
	binary.LittleEndian.PutUint16(data[20:22], 1)
	binary.LittleEndian.PutUint16(data[22:24], channels)
	binary.LittleEndian.PutUint32(data[24:28], sampleRate)
	binary.LittleEndian.PutUint32(data[28:32], sampleRate*uint32(channels)*2)
	binary.LittleEndian.PutUint16(data[32:34], channels*2)
	binary.LittleEndian.PutUint16(data[34:36], 16)
	copy(data[36:40], "data")
	binary.LittleEndian.PutUint32(data[40:44], uint32(dataBytes))
	for index := 0; index < dataBytes/2; index++ {
		binary.LittleEndian.PutUint16(
			data[44+index*2:46+index*2], uint16(index*31),
		)
	}
	return data
}

type fakeSpeechPlaybackRunner struct {
	path  string
	calls int
	err   error
}

func (r *fakeSpeechPlaybackRunner) Run(
	_ context.Context, name string, args ...string,
) ([]byte, error) {
	if filepath.Base(name) != "audio-probe" ||
		strings.Join(args, " ") !=
			"--play-wav --approval P1F_AUDIO_PLAY_WAV_V1" {
		return nil, io.ErrUnexpectedEOF
	}
	data, err := os.ReadFile(r.path)
	if err != nil {
		return nil, err
	}
	if err := validateSpeechWAV(data); err != nil {
		return nil, err
	}
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return []byte("{\"result\":\"ok\"}"), nil
}

func TestSpeechEndpointNormalization(t *testing.T) {
	cases := map[string]string{
		"https://example.test/v1":                      "https://example.test/v1/audio/speech",
		"https://example.test/v1/audio/speech":         "https://example.test/v1/audio/speech",
		"https://example.test/v1/audio/transcriptions": "https://example.test/v1/audio/speech",
		"https://example.test/v1/chat/completions":     "https://example.test/v1/audio/speech",
	}
	for input, expected := range cases {
		if actual := speechEndpoint(input); actual != expected {
			t.Fatalf("speechEndpoint(%q)=%q want %q", input, actual, expected)
		}
	}
}

func TestCompanionSpeechSynthesisAndFixedPlayback(t *testing.T) {
	audio := makeTestSpeechWAV(24000, 1, 2400)
	var requestBody map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter, request *http.Request,
	) {
		if request.Header.Get("Authorization") != "Bearer test-key" ||
			request.Header.Get("X-P1F-Test") != "yes" {
			t.Error("speech request headers are missing")
		}
		if err := json.NewDecoder(request.Body).Decode(&requestBody); err != nil {
			t.Error(err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		writer.Header().Set("Content-Type", "audio/wav")
		_, _ = writer.Write(audio)
	}))
	defer server.Close()

	playbackPath := filepath.Join(t.TempDir(), "response.wav")
	runner := &fakeSpeechPlaybackRunner{path: playbackPath}
	player := &openAICompanionSpeechPlayer{
		endpoint: server.URL, apiKey: "test-key", model: "tts-test",
		voice: "alloy", playbackBinary: "/opt/audio-probe",
		playbackPath:  playbackPath,
		customHeaders: map[string]string{"X-P1F-Test": "yes"},
		httpClient:    server.Client(), runner: runner, timeout: time.Second,
	}
	reply := "\u5468\u8001\u677f\uff0c\u5df2\u7ecf\u51c6\u5907\u597d\u4e86\u3002"
	if err := player.Speak(context.Background(), reply); err != nil {
		t.Fatal(err)
	}
	if runner.calls != 1 || requestBody["model"] != "tts-test" ||
		requestBody["voice"] != "alloy" ||
		requestBody["response_format"] != "wav" ||
		requestBody["input"] != reply {
		t.Fatalf("calls=%d request=%v", runner.calls, requestBody)
	}
	if _, err := os.Stat(playbackPath); !os.IsNotExist(err) {
		t.Fatalf("speech playback file was not removed: %v", err)
	}
}

func TestCompanionSpeechRejectsInvalidAudioAndLongText(t *testing.T) {
	invalid := makeTestSpeechWAV(16000, 2, 160)
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter, _ *http.Request,
	) {
		_, _ = writer.Write(invalid)
	}))
	defer server.Close()
	playbackPath := filepath.Join(t.TempDir(), "response.wav")
	runner := &fakeSpeechPlaybackRunner{path: playbackPath}
	player := &openAICompanionSpeechPlayer{
		endpoint: server.URL, apiKey: "test-key", model: "tts-test",
		voice: "alloy", playbackBinary: "/opt/audio-probe",
		playbackPath: playbackPath, httpClient: server.Client(),
		runner: runner, timeout: time.Second,
	}
	if err := player.Speak(context.Background(), "\u6d4b\u8bd5"); err == nil {
		t.Fatal("stereo speech WAV unexpectedly passed")
	}
	if err := player.Speak(
		context.Background(), strings.Repeat("\u4e2d", maxSpeechTextRunes+1),
	); err == nil {
		t.Fatal("overlong speech text unexpectedly passed")
	}
	if runner.calls != 0 {
		t.Fatalf("invalid speech reached playback: %d", runner.calls)
	}
}

func TestCompanionSpeechRemovesTemporaryWAVAfterPlaybackFailure(t *testing.T) {
	audio := makeTestSpeechWAV(24000, 1, 2400)
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter, _ *http.Request,
	) {
		_, _ = writer.Write(audio)
	}))
	defer server.Close()

	playbackPath := filepath.Join(t.TempDir(), "response.wav")
	runner := &fakeSpeechPlaybackRunner{
		path: playbackPath,
		err:  errors.New("playback failed"),
	}
	player := &openAICompanionSpeechPlayer{
		endpoint: server.URL, apiKey: "test-key", model: "tts-test",
		voice: "alloy", playbackBinary: "/opt/audio-probe",
		playbackPath: playbackPath, httpClient: server.Client(),
		runner: runner, timeout: time.Second,
	}
	if err := player.Speak(
		context.Background(), "test playback failure",
	); err == nil {
		t.Fatal("playback failure unexpectedly passed")
	}
	if runner.calls != 1 {
		t.Fatalf("playback calls=%d", runner.calls)
	}
	if _, err := os.Stat(playbackPath); !os.IsNotExist(err) {
		t.Fatalf("failed playback left temporary WAV: %v", err)
	}
}
