package source

import (
	"context"
	"sync"
	"time"
)

// Simulated is a closed output-ownership model, without sockets, processes,
// codecs, files, audio or hardware. Its verified effects apply only to the model.
type Simulated struct {
	mu     sync.Mutex
	active *Lease
	delay  time.Duration
	calls  uint64
}

func NewSimulated(delay time.Duration) *Simulated { return &Simulated{delay: delay} }

func (s *Simulated) Execute(ctx context.Context, a Action) Reply {
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return Reply{Effect: NotApplied, ObservedAt: time.Now()}
	case <-timer.C:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return Reply{Effect: NotApplied, ObservedAt: time.Now()}
	}
	s.calls++
	effect := NotApplied
	switch a.Operation {
	case VerifyIdle:
		if s.active == nil {
			effect = IdleVerified
		} else {
			effect = EffectUnknown
		}
	case Start:
		if s.active == nil {
			s.active = &Lease{Ticket: a.Ticket, Session: a.Session}
			effect = StartedVerified
		}
	case Stop:
		if s.active != nil && s.active.Ticket == a.Lease {
			s.active = nil
			effect = ReleasedVerified
		}
	default:
		effect = EffectUnknown
	}
	return Reply{Effect: effect, ObservedAt: time.Now()}
}

func (s *Simulated) CallCount() uint64 { s.mu.Lock(); defer s.mu.Unlock(); return s.calls }
