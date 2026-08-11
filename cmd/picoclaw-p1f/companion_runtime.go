//go:build p1f_minimal

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type companionHardwareClient interface {
	hardwareActionClient
	VisionStatus(context.Context) (companionVisionStatus, error)
	OwnerIdentify(context.Context) (companionOwnerIdentityResult, error)
}

const (
	defaultCompanionGreetingText          = "周老板你好，很高兴见到你。"
	companionOwnerIdentityRetryBase       = 30 * time.Second
	companionOwnerIdentityRetryMax        = 5 * time.Minute
	companionOwnerIdentityBackendCooldown = 5 * time.Minute
	companionFollowLimitRetryBase         = 2 * time.Minute
	companionFollowLimitRetryMax          = 10 * time.Minute
)

var errCompanionActionsBlocked = errors.New("companion actions are blocked")

type companionRuntime struct {
	mu                    sync.Mutex
	machine               *companionBehaviorMachine
	store                 *companionBehaviorStore
	hardware              companionHardwareClient
	pollInterval          time.Duration
	actionTimeout         time.Duration
	now                   func() time.Time
	nextActionID          uint64
	activeActions         map[uint64]context.CancelFunc
	nextObservationID     uint64
	ownerIdentityFailures uint64
	ownerIdentityRetryAt  time.Time
	followLimitFailures   uint64
	followSuppressedUntil time.Time
	greetingSpeaker       companionSpeaker
	greetingText          string
}

func newCompanionRuntime(
	stateDir, deviceID string,
	hardware companionHardwareClient,
	pollInterval, cooldown, actionTimeout time.Duration,
) (*companionRuntime, error) {
	if hardware == nil {
		return nil, errors.New("companion runtime requires a hardware client")
	}
	if pollInterval < 250*time.Millisecond || pollInterval > time.Minute {
		return nil, errors.New("companion poll interval must be between 250ms and one minute")
	}
	if actionTimeout <= 0 || actionTimeout > 30*time.Second {
		return nil, errors.New("companion action timeout is invalid")
	}
	store, err := openCompanionBehaviorStore(stateDir, deviceID)
	if err != nil {
		return nil, err
	}
	snapshot, found, err := store.Load()
	if err != nil {
		return nil, err
	}
	var machine *companionBehaviorMachine
	if found {
		snapshot.Stopping = false
		snapshot.GreetingPending = false
		snapshot.GreetingInProgress = false
		snapshot.ActiveState = behaviorIdle
		machine, err = restoreCompanionBehaviorMachine(snapshot, cooldown)
	} else {
		machine, err = newCompanionBehaviorMachine(deviceID, cooldown)
	}
	if err != nil {
		return nil, err
	}
	return &companionRuntime{
		machine: machine, store: store, hardware: hardware,
		pollInterval: pollInterval, actionTimeout: actionTimeout, now: time.Now,
		activeActions: make(map[uint64]context.CancelFunc),
		greetingText:  defaultCompanionGreetingText,
	}, nil
}

func (r *companionRuntime) saveLocked() error {
	return r.store.Save(r.machine.Snapshot())
}

func (r *companionRuntime) SetNetworkOnline(online bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.machine.SetNetworkOnline(r.now(), online)
	return r.saveLocked()
}

func (r *companionRuntime) ConfigureSpokenGreeting(
	speaker companionSpeaker, text string,
) error {
	if r == nil || r.machine == nil {
		return errors.New("companion runtime is unavailable")
	}
	text = strings.TrimSpace(text)
	if speaker != nil && (text == "" || !utf8.ValidString(text) ||
		len(text) > maxSpeechTextBytes ||
		utf8.RuneCountInString(text) > maxSpeechTextRunes) {
		return errors.New("companion greeting text is invalid or too long")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.greetingSpeaker = speaker
	if text == "" {
		text = defaultCompanionGreetingText
	}
	r.greetingText = text
	return nil
}

func (r *companionRuntime) VoiceWindowOpen() bool {
	if r == nil || r.machine == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshot := r.machine.Snapshot()
	return snapshot.HardwareReady &&
		snapshot.NetworkOnline &&
		snapshot.OwnerPresent &&
		snapshot.PersonIdentity == behaviorIdentityOwner &&
		snapshot.ActiveState == behaviorWaitingWake &&
		!snapshot.GreetingPending &&
		!snapshot.GreetingInProgress &&
		!snapshot.Privacy && !snapshot.Sleeping && !snapshot.Muted &&
		!snapshot.Paused && !snapshot.Faulted && !snapshot.Stopping
}

func (r *companionRuntime) SetMuted(enabled bool) error {
	if r == nil || r.machine == nil {
		return errors.New("companion runtime is unavailable")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.machine.SetMuted(r.now(), enabled)
	return r.saveLocked()
}

func (r *companionRuntime) actionsBlockedLocked() bool {
	snapshot := r.machine.Snapshot()
	return snapshot.Paused || snapshot.Faulted || snapshot.Stopping
}

func (r *companionRuntime) ActionsAllowed() bool {
	if r == nil || r.machine == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.actionsBlockedLocked()
}

func (r *companionRuntime) cancelActiveActionsLocked() {
	for _, cancel := range r.activeActions {
		cancel()
	}
}

func (r *companionRuntime) beginAction(
	ctx context.Context,
) (context.Context, func(), error) {
	if r == nil || r.machine == nil || r.hardware == nil {
		return nil, nil, errors.New("companion runtime is unavailable")
	}
	r.mu.Lock()
	if r.actionsBlockedLocked() {
		r.mu.Unlock()
		return nil, nil, errCompanionActionsBlocked
	}
	r.nextActionID++
	if r.nextActionID == 0 {
		r.nextActionID++
	}
	actionID := r.nextActionID
	actionCtx, cancel := context.WithCancel(ctx)
	r.activeActions[actionID] = cancel
	r.mu.Unlock()

	var once sync.Once
	finish := func() {
		once.Do(func() {
			cancel()
			r.mu.Lock()
			delete(r.activeActions, actionID)
			r.mu.Unlock()
		})
	}
	return actionCtx, finish, nil
}

func (r *companionRuntime) DoAction(
	ctx context.Context, messageID, action string,
) (hardwareActionResult, error) {
	actionCtx, finish, err := r.beginAction(ctx)
	if err != nil {
		return hardwareActionResult{}, err
	}
	defer finish()
	result, actionErr := r.hardware.DoAction(actionCtx, messageID, action)
	if actionErr == nil {
		return result, nil
	}
	r.mu.Lock()
	blocked := r.actionsBlockedLocked()
	r.mu.Unlock()
	if blocked && actionCtx.Err() != nil {
		return hardwareActionResult{}, errCompanionActionsBlocked
	}
	return hardwareActionResult{}, actionErr
}

func (r *companionRuntime) SetPaused(enabled bool) error {
	if r == nil || r.machine == nil {
		return errors.New("companion runtime is unavailable")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.machine.SetPaused(r.now(), enabled)
	if err := r.saveLocked(); err != nil {
		return err
	}
	if enabled {
		r.cancelActiveActionsLocked()
	}
	return nil
}

type companionControlStatus struct {
	State       behaviorState
	Muted       bool
	Paused      bool
	VoiceWindow bool
}

func (r *companionRuntime) ControlStatus() companionControlStatus {
	if r == nil || r.machine == nil {
		return companionControlStatus{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshot := r.machine.Snapshot()
	voiceWindow := snapshot.HardwareReady && snapshot.NetworkOnline &&
		snapshot.OwnerPresent &&
		snapshot.PersonIdentity == behaviorIdentityOwner &&
		snapshot.ActiveState == behaviorWaitingWake &&
		!snapshot.GreetingPending && !snapshot.GreetingInProgress &&
		!snapshot.Privacy && !snapshot.Sleeping && !snapshot.Muted &&
		!snapshot.Paused && !snapshot.Faulted && !snapshot.Stopping
	return companionControlStatus{
		State: r.machine.visibleState(r.now()), Muted: snapshot.Muted,
		Paused: snapshot.Paused, VoiceWindow: voiceWindow,
	}
}

func (r *companionRuntime) performGreeting(ctx context.Context) error {
	r.mu.Lock()
	now := r.now()
	if _, err := r.machine.MarkGreetingStarted(now); err != nil {
		blocked := r.actionsBlockedLocked()
		r.mu.Unlock()
		if blocked {
			return nil
		}
		return err
	}
	snapshot := r.machine.Snapshot()
	if err := r.saveLocked(); err != nil {
		r.mu.Unlock()
		return err
	}
	speaker := r.greetingSpeaker
	greetingText := r.greetingText
	r.mu.Unlock()

	if speaker != nil && greetingText != "" {
		speechCtx, finish, err := r.beginAction(ctx)
		if errors.Is(err, errCompanionActionsBlocked) {
			return nil
		}
		if err != nil {
			return err
		}
		speechErr := speaker.Speak(speechCtx, greetingText)
		finish()
		if speechErr == nil {
			r.mu.Lock()
			defer r.mu.Unlock()
			if _, err := r.machine.MarkGreetingFinished(r.now()); err != nil {
				return err
			}
			return r.saveLocked()
		}
		r.mu.Lock()
		blocked := r.actionsBlockedLocked()
		r.mu.Unlock()
		if blocked && speechCtx.Err() != nil {
			return nil
		}
		log.Printf("companion spoken greeting failed; falling back to cue: %v",
			speechErr)
	}

	actionCtx, cancel := context.WithTimeout(ctx, r.actionTimeout)
	messageID := fmt.Sprintf("companion-greeting-%d-%d",
		snapshot.LastVisionGeneration, snapshot.ArrivalCycle)
	result, actionErr := r.DoAction(actionCtx, messageID, "play-cue")
	cancel()

	r.mu.Lock()
	defer r.mu.Unlock()
	if errors.Is(actionErr, errCompanionActionsBlocked) {
		return nil
	}
	if actionErr != nil || (result.Status != "completed" && result.Status != "accepted") {
		r.machine.EnterCooldown(r.now())
		if err := r.saveLocked(); err != nil {
			return err
		}
		if actionErr != nil {
			return fmt.Errorf("play local greeting cue: %w", actionErr)
		}
		return fmt.Errorf("play local greeting cue: status=%s reason=%s",
			result.Status, result.Reason)
	}
	if _, err := r.machine.MarkGreetingFinished(r.now()); err != nil {
		return err
	}
	return r.saveLocked()
}

func (r *companionRuntime) nextObservationMessageID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextObservationID++
	if r.nextObservationID == 0 {
		r.nextObservationID++
	}
	return fmt.Sprintf("companion-follow-%d-%d-%d", os.Getpid(),
		r.now().UnixNano(), r.nextObservationID)
}

func companionRetryDelay(
	base, maximum time.Duration, failures uint64,
) time.Duration {
	if failures == 0 {
		return 0
	}
	delay := base
	for count := uint64(1); count < failures && delay < maximum; count++ {
		if delay > maximum/2 {
			return maximum
		}
		delay *= 2
	}
	if delay > maximum {
		return maximum
	}
	return delay
}

func uncertainOwnerIdentity(
	status companionVisionStatus,
) companionVisionStatus {
	status.IdentityState = "uncertain"
	status.IdentitySimilarityMilli = 0
	status.IdentityGeneration = status.Generation
	return status
}

func (r *companionRuntime) ownerIdentityRetryBlocked() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now().Before(r.ownerIdentityRetryAt)
}

func (r *companionRuntime) deferOwnerIdentity(
	identityErr error,
) (time.Duration, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ownerIdentityFailures++
	delay := companionRetryDelay(
		companionOwnerIdentityRetryBase,
		companionOwnerIdentityRetryMax,
		r.ownerIdentityFailures,
	)
	var backendFailure *companionOwnerIdentityFailure
	if errors.As(identityErr, &backendFailure) &&
		delay < companionOwnerIdentityBackendCooldown {
		delay = companionOwnerIdentityBackendCooldown
	}
	r.ownerIdentityRetryAt = r.now().Add(delay)
	return delay, r.ownerIdentityFailures
}

func (r *companionRuntime) clearOwnerIdentityRetry() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ownerIdentityFailures = 0
	r.ownerIdentityRetryAt = time.Time{}
}

func (r *companionRuntime) observationAction() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now().Before(r.followSuppressedUntil) {
		return "camera-inspect-bounded"
	}
	return "person-follow-bounded"
}

func (r *companionRuntime) deferFollowAfterLimit() (time.Duration, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.followLimitFailures++
	delay := companionRetryDelay(
		companionFollowLimitRetryBase,
		companionFollowLimitRetryMax,
		r.followLimitFailures,
	)
	r.followSuppressedUntil = r.now().Add(delay)
	return delay, r.followLimitFailures
}

func (r *companionRuntime) clearFollowLimitRetry() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.followLimitFailures = 0
	r.followSuppressedUntil = time.Time{}
}

func (r *companionRuntime) identifyOwner(
	ctx context.Context, status companionVisionStatus,
) (companionVisionStatus, error) {
	if r.ownerIdentityRetryBlocked() {
		return uncertainOwnerIdentity(status), nil
	}
	actionCtx, finish, err := r.beginAction(ctx)
	if err != nil {
		return companionVisionStatus{}, err
	}
	defer finish()
	identity, err := r.hardware.OwnerIdentify(actionCtx)
	if err != nil {
		if ctx.Err() != nil {
			return companionVisionStatus{}, ctx.Err()
		}
		delay, failures := r.deferOwnerIdentity(err)
		log.Printf(
			"companion owner identity deferred after failure=%d retry=%s: %v",
			failures, delay, err,
		)
		return uncertainOwnerIdentity(status), nil
	}
	r.clearOwnerIdentityRetry()
	status.IdentityGeneration = identity.Generation
	status.IdentitySimilarityMilli = identity.SimilarityMilli
	switch identity.Outcome {
	case "owner":
		status.IdentityState = "owner"
	case "visitor":
		status.IdentityState = "visitor"
	case "no-face", "uncertain":
		status.IdentityState = "uncertain"
	default:
		return companionVisionStatus{}, errors.New("owner identity outcome is unknown")
	}
	return status, nil
}

func (r *companionRuntime) observe(ctx context.Context) (companionVisionStatus, error) {
	action := r.observationAction()
	actionCtx, cancel := context.WithTimeout(ctx, r.actionTimeout)
	result, err := r.DoAction(
		actionCtx, r.nextObservationMessageID(), action,
	)
	cancel()
	if err != nil {
		return companionVisionStatus{}, err
	}
	if result.Status != "completed" {
		if action == "person-follow-bounded" &&
			result.Status == "rejected" &&
			result.Reason == "motor-logical-limit" {
			delay, failures := r.deferFollowAfterLimit()
			log.Printf(
				"companion follow frozen at motor logical limit failure=%d retry=%s",
				failures, delay,
			)
		} else {
			return companionVisionStatus{}, fmt.Errorf(
				"%s did not complete: status=%s reason=%s",
				action, result.Status, result.Reason,
			)
		}
	} else if action == "person-follow-bounded" {
		r.clearFollowLimitRetry()
	}
	status, err := r.hardware.VisionStatus(ctx)
	if err != nil {
		return companionVisionStatus{}, err
	}
	switch status.PersonState {
	case "none":
		status.IdentityState = "none"
		status.IdentitySimilarityMilli = 0
		status.IdentityGeneration = status.Generation
	case "uncertain":
		status.IdentityState = "uncertain"
		status.IdentitySimilarityMilli = 0
		status.IdentityGeneration = status.Generation
	case "present":
		return r.identifyOwner(ctx, status)
	default:
		return companionVisionStatus{}, errors.New("person observation state is unknown")
	}
	return status, nil
}

func (r *companionRuntime) pollOnce(ctx context.Context) error {
	status, err := r.observe(ctx)
	if err != nil {
		if errors.Is(err, errCompanionActionsBlocked) {
			return nil
		}
		return err
	}
	r.mu.Lock()
	decision, err := r.machine.ApplyVisionStatus(r.now(), status)
	if err == nil {
		err = r.saveLocked()
	}
	r.mu.Unlock()
	if err != nil {
		return err
	}
	if decision.GreetingRequested {
		return r.performGreeting(ctx)
	}
	return nil
}

func (r *companionRuntime) stop() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.machine.Stop(r.now())
	if err := r.saveLocked(); err != nil {
		return err
	}
	r.cancelActiveActionsLocked()
	return nil
}

func (r *companionRuntime) Run(ctx context.Context) {
	if err := r.pollOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("companion vision poll: %v", err)
	}
	ticker := time.NewTicker(r.pollInterval)
	defer ticker.Stop()
	defer func() {
		if err := r.stop(); err != nil {
			log.Printf("persist companion stop state: %v", err)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.pollOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("companion vision poll: %v", err)
			}
		}
	}
}
