//go:build p1f_minimal

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

type companionHardwareClient interface {
	hardwareActionClient
	VisionStatus(context.Context) (companionVisionStatus, error)
}

type companionRuntime struct {
	mu            sync.Mutex
	machine       *companionBehaviorMachine
	store         *companionBehaviorStore
	hardware      companionHardwareClient
	pollInterval  time.Duration
	actionTimeout time.Duration
	now           func() time.Time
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
		!snapshot.Faulted && !snapshot.Stopping
}

func (r *companionRuntime) performGreeting(ctx context.Context) error {
	r.mu.Lock()
	now := r.now()
	if _, err := r.machine.MarkGreetingStarted(now); err != nil {
		r.mu.Unlock()
		return err
	}
	snapshot := r.machine.Snapshot()
	if err := r.saveLocked(); err != nil {
		r.mu.Unlock()
		return err
	}
	r.mu.Unlock()

	actionCtx, cancel := context.WithTimeout(ctx, r.actionTimeout)
	messageID := fmt.Sprintf("companion-greeting-%d-%d",
		snapshot.LastVisionGeneration, snapshot.ArrivalCycle)
	result, actionErr := r.hardware.DoAction(actionCtx, messageID, "play-cue")
	cancel()

	r.mu.Lock()
	defer r.mu.Unlock()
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

func (r *companionRuntime) pollOnce(ctx context.Context) error {
	status, err := r.hardware.VisionStatus(ctx)
	if err != nil {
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
	return r.saveLocked()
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
