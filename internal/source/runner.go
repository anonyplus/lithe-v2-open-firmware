package source

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// ExecutionError separates admission rejection from failure after an adapter
// could have affected output. It describes this call, not an earlier policy error.
type ExecutionError struct {
	cause     error
	Attempted bool
}

func (e *ExecutionError) Error() string { return e.cause.Error() }
func (e *ExecutionError) Unwrap() error { return e.cause }
func MayHaveEffect(err error) bool {
	var execution *ExecutionError
	return errors.As(err, &execution) && execution.Attempted
}

// Adapter performs only the typed lifecycle operation. Replies must assert a
// verified effect, not merely transport acceptance. Implementations must honor
// context cancellation and dispose of their own I/O. Runner keeps a stuck adapter
// exclusive until it exits, rather than starting a competing receiver behind it.
type Adapter interface {
	Execute(context.Context, Action) Reply
}

// Runner owns one coordinator and one adapter executor. There is no waiting
// request queue: concurrent requests receive ErrBusy. At most one adapter worker
// and, after a timeout, one cleanup waiter can remain alive for this instance.
type Runner struct {
	coordinator *Coordinator
	adapter     Adapter
	busy        atomic.Bool
	onChange    func(Snapshot)
}

func NewRunner(bootID string, adapter Adapter) (*Runner, error) {
	return NewObservedRunner(bootID, adapter, nil)
}

// NewObservedRunner publishes copied lifecycle state outside coordinator locks.
// Observers must return promptly. The service uses this to publish one event
// model without holding engine locks across adapter I/O.
func NewObservedRunner(bootID string, adapter Adapter, onChange func(Snapshot)) (*Runner, error) {
	if adapter == nil {
		return nil, ErrInput
	}
	c, err := New(bootID)
	if err != nil {
		return nil, err
	}
	return &Runner{coordinator: c, adapter: adapter, onChange: onChange}, nil
}

// SetObserver updates or registers the lifecycle transition observer callback.
func (r *Runner) SetObserver(onChange func(Snapshot)) {
	r.onChange = onChange
}

func (r *Runner) notify() {
	if r.onChange != nil {
		r.onChange(r.Snapshot())
	}
}

func (r *Runner) Snapshot() Snapshot { return r.coordinator.Snapshot() }

// ExecutionActive includes a cancelled adapter that has not exited yet. It is
// an executor fence, never proof of output ownership or release.
func (r *Runner) ExecutionActive() bool { return r.busy.Load() }

func (r *Runner) Reconcile(ctx context.Context, deadline time.Time) (Snapshot, error) {
	return r.run(ctx, deadline, func(deadline, now time.Time) (*Action, error) { return r.coordinator.Reconcile(deadline, now) })
}

func (r *Runner) Select(ctx context.Context, session Session, takeover bool, deadline time.Time) (Snapshot, error) {
	return r.run(ctx, deadline, func(deadline, now time.Time) (*Action, error) {
		return r.coordinator.Select(session, takeover, deadline, now)
	})
}

func (r *Runner) Release(ctx context.Context, lease Ticket, deadline time.Time) (Snapshot, error) {
	return r.run(ctx, deadline, func(deadline, now time.Time) (*Action, error) { return r.coordinator.Release(lease, deadline, now) })
}

func (r *Runner) OwnerLost(lease Ticket) error {
	err := r.coordinator.OwnerLost(lease, time.Now())
	if err == nil {
		r.notify()
	}
	return err
}

func (r *Runner) run(parent context.Context, deadline time.Time, begin func(time.Time, time.Time) (*Action, error)) (snapshot Snapshot, err error) {
	attempted := false
	defer func() {
		if err != nil {
			err = &ExecutionError{cause: err, Attempted: attempted}
		}
	}()
	if parent == nil {
		return r.Snapshot(), ErrInput
	}
	if !r.busy.CompareAndSwap(false, true) {
		return r.Snapshot(), ErrBusy
	}
	release := true
	defer func() {
		if release {
			r.busy.Store(false)
		}
	}()
	if parent.Err() != nil {
		return r.Snapshot(), parent.Err()
	}
	if d, ok := parent.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	action, err := begin(deadline, time.Now())
	if err != nil {
		return r.Snapshot(), err
	}
	r.notify()
	for action != nil {
		if ctx.Err() != nil {
			_ = r.coordinator.Cancel(action.Ticket, time.Now())
			r.notify()
			return r.Snapshot(), ctx.Err()
		}
		if err = r.coordinator.Dispatch(action.Ticket, time.Now()); err != nil {
			r.notify()
			return r.Snapshot(), err
		}
		attempted = true
		r.notify()
		replies := make(chan Reply, 1)
		exited := make(chan struct{})
		go func(a Action) {
			defer close(exited)
			defer func() {
				if recover() != nil {
					replies <- Reply{Effect: EffectUnknown, ObservedAt: time.Now()}
				}
			}()
			replies <- r.adapter.Execute(ctx, a)
		}(*action)
		var reply Reply
		select {
		case reply = <-replies:
			<-exited
		case <-ctx.Done():
			_ = r.coordinator.Cancel(action.Ticket, time.Now())
			r.notify()
			// Do not release executor ownership while the old call can still
			// affect output. New work stays bounded and rejected until it exits.
			release = false
			go func() { <-exited; r.busy.Store(false) }()
			return r.Snapshot(), ctx.Err()
		}
		if ctx.Err() != nil {
			_ = r.coordinator.Cancel(action.Ticket, time.Now())
			r.notify()
			return r.Snapshot(), ctx.Err()
		}
		action, err = r.coordinator.Complete(action.Ticket, reply, time.Now())
		r.notify()
		if err != nil {
			return r.Snapshot(), err
		}
	}
	return r.Snapshot(), nil
}
