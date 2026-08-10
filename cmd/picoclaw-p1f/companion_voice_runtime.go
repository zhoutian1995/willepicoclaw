//go:build p1f_minimal

package main

import (
	"context"
	"errors"
	"log"
	"time"
)

var errCompanionVoiceWindowClosed = errors.New("companion voice window closed")

type companionVoiceRuntime struct {
	eligible       func() bool
	runTurn        func(context.Context) (companionVoiceTurn, error)
	idlePoll       time.Duration
	listenInterval time.Duration
	failureBackoff time.Duration
	maxBackoff     time.Duration
	wait           func(context.Context, time.Duration) bool
}

func newCompanionVoiceRuntime(
	eligible func() bool,
	runTurn func(context.Context) (companionVoiceTurn, error),
	idlePoll, listenInterval, failureBackoff, maxBackoff time.Duration,
) (*companionVoiceRuntime, error) {
	if eligible == nil || runTurn == nil {
		return nil, errors.New("companion voice runtime is incomplete")
	}
	if idlePoll <= 0 || listenInterval <= 0 || failureBackoff <= 0 ||
		maxBackoff < failureBackoff {
		return nil, errors.New("companion voice runtime timing is invalid")
	}
	return &companionVoiceRuntime{
		eligible: eligible, runTurn: runTurn,
		idlePoll: idlePoll, listenInterval: listenInterval,
		failureBackoff: failureBackoff, maxBackoff: maxBackoff,
		wait: waitForCompanionVoiceRuntime,
	}, nil
}

func waitForCompanionVoiceRuntime(
	ctx context.Context, delay time.Duration,
) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func nextCompanionVoiceBackoff(
	current, maximum time.Duration,
) time.Duration {
	if current >= maximum || current > maximum/2 {
		return maximum
	}
	return current * 2
}

func (r *companionVoiceRuntime) runEligibleTurn(
	ctx context.Context,
) (companionVoiceTurn, error) {
	if r == nil || r.eligible == nil || r.runTurn == nil || !r.eligible() {
		return companionVoiceTurn{}, errCompanionVoiceWindowClosed
	}
	turnCtx, cancel := context.WithCancel(ctx)
	windowClosed := make(chan struct{})
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(r.idlePoll)
		defer ticker.Stop()
		for {
			select {
			case <-turnCtx.Done():
				return
			case <-ticker.C:
				if !r.eligible() {
					close(windowClosed)
					cancel()
					return
				}
			}
		}
	}()
	turn, err := r.runTurn(turnCtx)
	cancel()
	<-monitorDone
	select {
	case <-windowClosed:
		return companionVoiceTurn{}, errCompanionVoiceWindowClosed
	default:
	}
	return turn, err
}

func (r *companionVoiceRuntime) Run(ctx context.Context) {
	if r == nil || r.wait == nil {
		return
	}
	backoff := r.failureBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		if !r.eligible() {
			if !r.wait(ctx, r.idlePoll) {
				return
			}
			continue
		}
		turn, err := r.runEligibleTurn(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errCompanionVoiceWindowClosed) {
			backoff = r.failureBackoff
			continue
		}
		delay := r.listenInterval
		if err != nil {
			delay = backoff
			log.Printf("companion voice turn failed; retrying after %s: %v",
				delay, err)
			backoff = nextCompanionVoiceBackoff(backoff, r.maxBackoff)
		} else {
			backoff = r.failureBackoff
			if turn.WakeDetected {
				log.Printf("companion voice turn completed")
			}
		}
		if !r.wait(ctx, delay) {
			return
		}
	}
}
