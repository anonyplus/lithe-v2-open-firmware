package pairingclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"regexp"
	"time"

	"speakerplatform/internal/control"
)

var ErrStreamIdle = errors.New("event stream idle deadline elapsed")
var ErrStreamBaseline = errors.New("event stream initial snapshot deadline elapsed")
var bootPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)
var schemaPattern = regexp.MustCompile(`^1\.[0-9]+$`)

// StateUpdate is a full state replacement, never an event/command history.
// Unavailable updates omit state so an old boot/connection cannot stay fresh.
// Generation fences a connection, while State.BootID fences a service process.
type StateUpdate struct {
	Available  bool              `json:"available"`
	Generation uint64            `json:"generation"`
	Reason     string            `json:"reason"`
	State      *control.Snapshot `json:"state,omitempty"`
}

type WatchOptions struct {
	RetryMin    time.Duration
	RetryMax    time.Duration
	IdleTimeout time.Duration
}

func (o WatchOptions) defaults() (WatchOptions, error) {
	if o.RetryMin == 0 {
		o.RetryMin = 250 * time.Millisecond
	}
	if o.RetryMax == 0 {
		o.RetryMax = 5 * time.Second
	}
	if o.IdleTimeout == 0 {
		o.IdleTimeout = 45 * time.Second
	}
	if o.RetryMin < 10*time.Millisecond || o.RetryMax < o.RetryMin || o.RetryMax > 30*time.Second || o.IdleTimeout < 100*time.Millisecond || o.IdleTimeout > 2*time.Minute {
		return o, fmt.Errorf("%w: invalid watch deadlines/backoff", ErrConfig)
	}
	return o, nil
}

type activityReader struct {
	io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (r activityReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(r.idle)
	}
	return n, err
}

func readActiveSSE(ctx context.Context, cancel context.CancelCauseFunc, input io.Reader, idle time.Duration, out chan<- StreamEvent) error {
	timer := time.AfterFunc(idle, func() { cancel(ErrStreamIdle) })
	defer timer.Stop()
	err := readSSEStream(ctx, activityReader{input, timer, idle}, out)
	if errors.Is(context.Cause(ctx), ErrStreamIdle) {
		return ErrStreamIdle
	}
	return err
}

// streamCursor requires a new snapshot at each connection. A changed boot in
// the middle of a connection or a backwards revision requires a new baseline.
type streamCursor struct {
	boot     string
	revision uint64
	ready    bool
}

func (s *streamCursor) accept(event StreamEvent) error {
	state := event.Event.Snapshot
	if state.APIVersion != 1 || !schemaPattern.MatchString(state.SchemaVersion) || !bootPattern.MatchString(state.BootID) || state.Backend != "simulated" || state.HardwareConnected || state.Settings == nil {
		return fmt.Errorf("%w: invalid state envelope", ErrProtocol)
	}
	if event.ID != fmt.Sprintf("%s:%d", state.BootID, state.Revision) || event.Type != event.Event.Type {
		return fmt.Errorf("%w: event cursor does not match state", ErrProtocol)
	}
	if !s.ready {
		if event.Type != "snapshot" {
			return fmt.Errorf("%w: stream did not start with snapshot", ErrProtocol)
		}
		if state.BootID == s.boot && state.Revision < s.revision {
			return fmt.Errorf("%w: reconnect snapshot went backwards within the same boot", ErrProtocol)
		}
	} else if state.BootID != s.boot || state.Revision <= s.revision || event.Type == "snapshot" {
		return fmt.Errorf("%w: changed boot or stale event", ErrProtocol)
	}
	s.ready, s.boot, s.revision = true, state.BootID, state.Revision
	return nil
}

// WatchState reconnects read-only SSE subscriptions, always taking the new
// stream's initial snapshot rather than replaying commands/Last-Event-ID.
// The single-slot output retains the latest full state/availability only; slow
// consumers cannot accumulate state history. Authentication and pin failures
// stop the watcher without re-pairing. Callers must cancel ctx when finished.
func (c *Client) WatchState(ctx context.Context, options WatchOptions) (<-chan StateUpdate, <-chan error, error) {
	options, err := options.defaults()
	if err != nil {
		return nil, nil, err
	}
	if c.Token() == "" {
		return nil, nil, ErrUnauthorized
	}
	updates := make(chan StateUpdate, 1)
	errs := make(chan error, 1)
	go func() {
		defer close(updates)
		defer close(errs)
		publish := func(update StateUpdate) {
			select {
			case updates <- update:
				return
			default:
			}
			select {
			case <-updates:
			default:
			}
			updates <- update
		}
		var generation uint64
		cursor := streamCursor{}
		backoff := options.RetryMin
		for ctx.Err() == nil {
			generation++
			publish(StateUpdate{Generation: generation, Reason: "connecting"})
			streamCtx, stop := context.WithCancelCause(ctx)
			events, failures, streamErr := c.subscribeEvents(streamCtx, options.IdleTimeout)
			readyAt := time.Time{}
			if streamErr == nil {
				baseline := time.AfterFunc(options.IdleTimeout, func() { stop(ErrStreamBaseline) })
				cursor.ready = false // retain the prior boot/revision across reconnects
				for event := range events {
					if ctx.Err() != nil {
						break
					}
					if streamErr = cursor.accept(event); streamErr != nil {
						break
					}
					if readyAt.IsZero() {
						baseline.Stop()
						readyAt = time.Now()
					}
					state := event.Event.Snapshot
					publish(StateUpdate{Available: true, Generation: generation, Reason: "snapshot", State: &state})
				}
				baseline.Stop()
				stop(nil)
				for range events {
				} // wait for the retired reader before reconnecting
				for failure := range failures {
					if streamErr == nil {
						streamErr = failure
					}
				}
				if errors.Is(context.Cause(streamCtx), ErrStreamBaseline) {
					streamErr = ErrStreamBaseline
				}
			}
			stop(nil)
			if ctx.Err() != nil {
				publish(StateUpdate{Generation: generation, Reason: "stopped"})
				return
			}
			reason := "disconnected"
			switch {
			case errors.Is(streamErr, ErrUnauthorized):
				reason = "unauthorized"
			case errors.Is(streamErr, ErrIdentityMismatch):
				reason = "identity_mismatch"
			case errors.Is(streamErr, ErrProtocol):
				reason = "invalid_stream"
			case errors.Is(streamErr, ErrStreamIdle):
				reason = "idle_timeout"
			case errors.Is(streamErr, ErrStreamBaseline):
				reason = "snapshot_timeout"
			}
			publish(StateUpdate{Generation: generation, Reason: reason})
			if reason == "unauthorized" || reason == "identity_mismatch" {
				errs <- streamErr
				return
			}
			// Briefly successful connections do not reset reconnect backoff.
			if !readyAt.IsZero() && time.Since(readyAt) >= options.IdleTimeout {
				backoff = options.RetryMin
			}
			delay := backoff + time.Duration(rand.Int64N(int64(backoff/4)+1))
			var cooldown *CooldownError
			if errors.As(streamErr, &cooldown) && cooldown.RetryAfter > delay {
				delay = cooldown.RetryAfter
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				publish(StateUpdate{Generation: generation, Reason: "stopped"})
				return
			case <-timer.C:
			}
			if backoff < options.RetryMax/2 {
				backoff *= 2
			} else {
				backoff = options.RetryMax
			}
		}
	}()
	return updates, errs, nil
}
