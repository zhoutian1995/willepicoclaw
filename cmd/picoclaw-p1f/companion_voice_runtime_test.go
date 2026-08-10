//go:build p1f_minimal

package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func testCompanionVoiceRuntime(
	t *testing.T, eligible func() bool,
	runTurn func(context.Context) (companionVoiceTurn, error),
) *companionVoiceRuntime {
	t.Helper()
	runtime, err := newCompanionVoiceRuntime(
		eligible, runTurn,
		time.Millisecond, 7*time.Millisecond,
		2*time.Millisecond, 8*time.Millisecond,
	)
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

func TestCompanionVoiceRuntimeWaitsForEligibleWindow(t *testing.T) {
	var eligible atomic.Bool
	calls := 0
	runtime := testCompanionVoiceRuntime(
		t, eligible.Load,
		func(context.Context) (companionVoiceTurn, error) {
			calls++
			return companionVoiceTurn{}, nil
		},
	)
	var delays []time.Duration
	runtime.wait = func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		if len(delays) == 1 {
			eligible.Store(true)
			return true
		}
		return false
	}
	runtime.Run(context.Background())
	if calls != 1 {
		t.Fatalf("voice calls=%d", calls)
	}
	if len(delays) != 2 || delays[0] != time.Millisecond ||
		delays[1] != 7*time.Millisecond {
		t.Fatalf("voice delays=%v", delays)
	}
}

func TestCompanionVoiceRuntimeBacksOffAndResets(t *testing.T) {
	calls := 0
	runtime := testCompanionVoiceRuntime(
		t, func() bool { return true },
		func(context.Context) (companionVoiceTurn, error) {
			calls++
			if calls < 3 {
				return companionVoiceTurn{}, errors.New("temporary failure")
			}
			return companionVoiceTurn{}, nil
		},
	)
	var delays []time.Duration
	runtime.wait = func(_ context.Context, delay time.Duration) bool {
		delays = append(delays, delay)
		return len(delays) < 3
	}
	runtime.Run(context.Background())
	want := []time.Duration{
		2 * time.Millisecond,
		4 * time.Millisecond,
		7 * time.Millisecond,
	}
	if calls != 3 || len(delays) != len(want) {
		t.Fatalf("calls=%d delays=%v", calls, delays)
	}
	for index := range want {
		if delays[index] != want[index] {
			t.Fatalf("delays=%v want=%v", delays, want)
		}
	}
}

func TestCompanionVoiceRuntimeCancelsWhenWindowCloses(t *testing.T) {
	var eligible atomic.Bool
	eligible.Store(true)
	started := make(chan struct{})
	canceled := make(chan struct{})
	runtime := testCompanionVoiceRuntime(
		t, eligible.Load,
		func(ctx context.Context) (companionVoiceTurn, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return companionVoiceTurn{}, ctx.Err()
		},
	)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runtime.Run(ctx)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("voice turn did not start")
	}
	eligible.Store(false)
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("voice turn was not canceled when the window closed")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("voice runtime did not stop")
	}
}

func TestCompanionRuntimeVoiceWindowTracksOwnerAndNetwork(t *testing.T) {
	hardware := &fakeCompanionHardware{
		status: runtimeVisionStatus("owner", 1, 1_000_000),
		result: hardwareActionResult{Status: "completed", Action: "play-cue"},
	}
	runtime := newTestCompanionRuntime(t, hardware)
	if runtime.VoiceWindowOpen() {
		t.Fatal("voice window opened before the owner greeting")
	}
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !runtime.VoiceWindowOpen() {
		t.Fatal("voice window did not open after the verified owner greeting")
	}
	if err := runtime.SetNetworkOnline(false); err != nil {
		t.Fatal(err)
	}
	if runtime.VoiceWindowOpen() {
		t.Fatal("voice window remained open while offline")
	}
	if err := runtime.SetNetworkOnline(true); err != nil {
		t.Fatal(err)
	}
	if !runtime.VoiceWindowOpen() {
		t.Fatal("voice window did not reopen with the owner still present")
	}
	hardware.status = runtimeVisionStatus("visitor", 2, 2_000_000)
	if err := runtime.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runtime.VoiceWindowOpen() {
		t.Fatal("voice window remained open after the owner left")
	}
}

func TestNormalizeCompanionVoiceRuntimeDefaultsAndBounds(t *testing.T) {
	cfg := &config{}
	voice := &cfg.Companion.Voice
	voice.Enabled = true
	voice.CueBinary = "/tmp/cue"
	voice.CaptureBinary = "/tmp/capture"
	voice.KWSBinary = "/tmp/kws"
	voice.CapturePath = "/tmp/capture.wav"
	voice.KWSModelPath = "/tmp/model.img"
	voice.KWSUnitsPath = "/tmp/units.txt"
	voice.KWSKeywordsPath = "/tmp/keywords.txt"
	if err := normalizeCompanionVoiceConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if voice.IdlePollMillis != 1000 ||
		voice.ListenIntervalSeconds != 3 ||
		voice.FailureBackoffSeconds != 5 ||
		voice.MaxFailureBackoffSeconds != 60 ||
		voice.TTSModel != "gpt-4o-mini-tts" ||
		voice.TTSVoice != "alloy" ||
		voice.TTSTimeoutSeconds != 30 ||
		voice.WakePhrase != defaultWakePhrase {
		t.Fatalf("voice runtime defaults=%+v", *voice)
	}
	voice.FailureBackoffSeconds = 30
	voice.MaxFailureBackoffSeconds = 10
	if err := normalizeCompanionVoiceConfig(cfg); err == nil {
		t.Fatal("voice runtime accepted a maximum backoff below the initial delay")
	}
}

func TestNormalizeCompanionGreetingDefaults(t *testing.T) {
	cfg := &config{}
	cfg.Companion.Enabled = true
	cfg.Runtime.StateDir = "/tmp/p1f-state"
	if err := normalizeCompanionConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Companion.GreetingText != defaultCompanionGreetingText {
		t.Fatalf("greeting default=%q", cfg.Companion.GreetingText)
	}
	if cfg.Companion.PollIntervalMillis != 1000 ||
		cfg.Companion.GreetingCooldownSeconds != 300 {
		t.Fatalf("companion defaults=%+v", cfg.Companion)
	}
}

func TestRunServiceStartsAndStopsCompanionVoiceRuntime(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	voiceRuntime := testCompanionVoiceRuntime(
		t, func() bool { return true },
		func(ctx context.Context) (companionVoiceTurn, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return companionVoiceTurn{}, ctx.Err()
		},
	)
	svc := &service{
		executor:     newSessionExecutor(),
		voiceRuntime: voiceRuntime,
	}
	parent, cancel := context.WithCancel(context.Background())
	err := runService(
		parent, svc,
		func(context.Context) error { return nil },
		func(ctx context.Context) error {
			select {
			case <-started:
				cancel()
			case <-time.After(time.Second):
				return errors.New("companion voice runtime did not start")
			}
			<-ctx.Done()
			return ctx.Err()
		},
		time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("companion voice runtime did not stop with the service")
	}
}
