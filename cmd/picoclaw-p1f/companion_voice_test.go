//go:build p1f_minimal

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeCompanionVoiceRunner struct {
	capturePath string
	calls       []string
}

func writeTestVoiceWAV(path string) error {
	data := make([]byte, 44+320)
	copy(data[0:4], "RIFF")
	binary.LittleEndian.PutUint32(data[4:8], uint32(len(data)-8))
	copy(data[8:12], "WAVE")
	copy(data[12:16], "fmt ")
	binary.LittleEndian.PutUint32(data[16:20], 16)
	binary.LittleEndian.PutUint16(data[20:22], 1)
	binary.LittleEndian.PutUint16(data[22:24], 1)
	binary.LittleEndian.PutUint32(data[24:28], 16000)
	binary.LittleEndian.PutUint32(data[28:32], 32000)
	binary.LittleEndian.PutUint16(data[32:34], 2)
	binary.LittleEndian.PutUint16(data[34:36], 16)
	copy(data[36:40], "data")
	binary.LittleEndian.PutUint32(data[40:44], uint32(len(data)-44))
	return os.WriteFile(path, data, 0600)
}

func (f *fakeCompanionVoiceRunner) Run(
	_ context.Context, name string, args ...string,
) ([]byte, error) {
	f.calls = append(f.calls, filepath.Base(name)+" "+strings.Join(args, " "))
	switch filepath.Base(name) {
	case "cue":
		return []byte(`{"result":"ok"}`), nil
	case "capture":
		return nil, writeTestVoiceWAV(f.capturePath)
	case "kws":
		return []byte("[INFO] Wake word detected. index=0, text=呼叫手机, score=-0.1\n"), nil
	default:
		return nil, fmt.Errorf("unexpected command %s", name)
	}
}

type fakeCompanionTranscriber struct {
	text  string
	calls int
}

func (f *fakeCompanionTranscriber) Transcribe(
	_ context.Context, path string,
) (string, error) {
	if filepath.Ext(path) != ".wav" {
		return "", fmt.Errorf("unexpected capture path %s", path)
	}
	f.calls++
	return f.text, nil
}

type fakeCompanionSpeaker struct {
	text  string
	calls int
}

func (f *fakeCompanionSpeaker) Speak(
	_ context.Context, text string,
) error {
	f.text = text
	f.calls++
	return nil
}

func TestParseWakeDetectionAndStripPhrase(t *testing.T) {
	output := []byte("[INFO] Wake word detected. index=0, text=呼叫手机, score=-0.371\n")
	if !parseWakeDetection(output, "呼叫手机") || parseWakeDetection(output, "救命救命") {
		t.Fatal("wake detection parser did not bind the configured phrase")
	}
	if got := stripWakePhrase("呼叫手机，今天天气怎么样？", "呼叫手机"); got != "今天天气怎么样？" {
		t.Fatalf("stripped transcript=%q", got)
	}
}

func TestCompanionVoicePipelineRunsFixedProcessSequence(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "capture.wav")
	runner := &fakeCompanionVoiceRunner{capturePath: capturePath}
	transcriber := &fakeCompanionTranscriber{text: "呼叫手机，给我讲个笑话"}
	pipeline := &companionVoicePipeline{
		config: companionVoiceConfig{
			CueBinary: "/tmp/cue", CaptureBinary: "/tmp/capture",
			KWSBinary: "/tmp/kws", CapturePath: capturePath,
			KWSModelPath: "/tmp/model.img", KWSUnitsPath: "/tmp/units.txt",
			KWSKeywordsPath: "/tmp/keywords.txt",
			WakePhrase:      "呼叫手机", TranscriptionModel: "transcribe",
			CueTimeout: time.Second, CaptureTimeout: time.Second,
			KWSTimeout: time.Second,
		},
		runner: runner, transcriber: transcriber,
	}
	turn, err := pipeline.ListenOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !turn.WakeDetected || turn.WakePhrase != "呼叫手机" ||
		turn.Transcript != "给我讲个笑话" || transcriber.calls != 1 {
		t.Fatalf("turn=%+v transcription_calls=%d", turn, transcriber.calls)
	}
	if len(runner.calls) != 3 || !strings.HasPrefix(runner.calls[0], "cue ") ||
		!strings.HasPrefix(runner.calls[1], "capture ") ||
		!strings.HasPrefix(runner.calls[2], "kws ") {
		t.Fatalf("command sequence=%v", runner.calls)
	}
	if _, err := os.Stat(capturePath); !os.IsNotExist(err) {
		t.Fatalf("temporary capture still exists: %v", err)
	}
}

func TestOpenAITranscriptionClientMultipart(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "capture.wav")
	if err := writeTestVoiceWAV(capturePath); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer test-key" ||
			request.Header.Get("X-P1F-Test") != "yes" {
			t.Error("transcription headers are missing")
		}
		mediaType := request.Header.Get("Content-Type")
		_, parameters, err := mime.ParseMediaType(mediaType)
		if err != nil {
			t.Error(err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		reader := multipart.NewReader(request.Body, parameters["boundary"])
		fields := map[string][]byte{}
		for {
			part, partErr := reader.NextPart()
			if partErr == io.EOF {
				break
			}
			if partErr != nil {
				t.Error(partErr)
				break
			}
			data, readErr := io.ReadAll(part)
			if readErr != nil {
				t.Error(readErr)
			}
			fields[part.FormName()] = data
		}
		if string(fields["model"]) != "transcribe-test" || len(fields["file"]) < 44 {
			t.Errorf("multipart fields are invalid")
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]string{"text": "呼叫手机 你好"})
	}))
	defer server.Close()
	client := &openAITranscriptionClient{
		endpoint: server.URL, apiKey: "test-key", model: "transcribe-test",
		customHeaders: map[string]string{"X-P1F-Test": "yes"},
		httpClient:    server.Client(),
	}
	text, err := client.Transcribe(context.Background(), capturePath)
	if err != nil || text != "呼叫手机 你好" {
		t.Fatalf("text=%q err=%v", text, err)
	}
}

func TestServiceRunCompanionVoiceOnceCompletesCloudTurn(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "capture.wav")
	runner := &fakeCompanionVoiceRunner{capturePath: capturePath}
	transcriber := &fakeCompanionTranscriber{
		text: "\u547c\u53eb\u624b\u673a\uff0c\u7ed9\u6211\u8bb2\u4e2a\u7b11\u8bdd",
	}
	var userText string
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter, request *http.Request,
	) {
		if request.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("model authorization header is missing")
		}
		var input completionRequest
		if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
			t.Error(err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if len(input.Messages) > 0 {
			userText = input.Messages[len(input.Messages)-1].Content
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer,
			`{"choices":[{"message":{"role":"assistant","content":"\u8fd9\u662f\u4e00\u4e2a\u6d4b\u8bd5\u7b11\u8bdd\u3002"}}]}`)
	}))
	defer server.Close()
	cfg := &config{}
	cfg.Model.TimeoutSecs = 2
	cfg.Hardware.ActionTimeoutMillis = 250
	speaker := &fakeCompanionSpeaker{}
	svc := &service{
		cfg: cfg,
		voice: &companionVoicePipeline{
			config: companionVoiceConfig{
				CueBinary: "/tmp/cue", CaptureBinary: "/tmp/capture",
				KWSBinary: "/tmp/kws", CapturePath: capturePath,
				KWSModelPath:       "/tmp/model.img",
				KWSUnitsPath:       "/tmp/units.txt",
				KWSKeywordsPath:    "/tmp/keywords.txt",
				WakePhrase:         "\u547c\u53eb\u624b\u673a",
				TranscriptionModel: "transcribe",
				CueTimeout:         time.Second, CaptureTimeout: time.Second,
				KWSTimeout: time.Second,
			},
			runner: runner, transcriber: transcriber, speaker: speaker,
		},
		model: &openAIClient{
			endpoint: server.URL, apiKey: "test-key", model: "test-model",
			httpClient: server.Client(),
		},
	}
	turn, err := svc.runCompanionVoiceOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if userText != "\u7ed9\u6211\u8bb2\u4e2a\u7b11\u8bdd" ||
		turn.Transcript != userText ||
		turn.Reply != "\u8fd9\u662f\u4e00\u4e2a\u6d4b\u8bd5\u7b11\u8bdd\u3002" {
		t.Fatalf("user_text=%q turn=%+v", userText, turn)
	}
	if speaker.calls != 1 || speaker.text != turn.Reply {
		t.Fatalf("speaker calls=%d text=%q", speaker.calls, speaker.text)
	}
	if _, err := os.Stat(capturePath); !os.IsNotExist(err) {
		t.Fatalf("temporary capture still exists: %v", err)
	}
}
