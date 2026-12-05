package source

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// modelOutput is an independently maintained output owner. It rejects an
// overlapping start, so tests check external lifecycle effects as well as state.
type modelOutput struct {
	mu         sync.Mutex
	active     *Lease
	actions    []Action
	overlaps   int
	hook       func(context.Context, Action)
	stopEffect Effect
}

func (m *modelOutput) Execute(ctx context.Context, a Action) Reply {
	if m.hook != nil {
		m.hook(ctx, a)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.actions = append(m.actions, a)
	effect := EffectUnknown
	switch a.Operation {
	case VerifyIdle:
		if m.active == nil {
			effect = IdleVerified
		}
	case Start:
		if m.active != nil {
			m.overlaps++
			effect = NotApplied
		} else {
			m.active = &Lease{Ticket: a.Ticket, Session: a.Session}
			effect = StartedVerified
		}
	case Stop:
		if m.stopEffect != "" {
			effect = m.stopEffect
		} else if m.active != nil && m.active.Ticket == a.Lease {
			m.active = nil
			effect = ReleasedVerified
		}
	}
	return Reply{Effect: effect, ObservedAt: time.Now()}
}

func modelRunner(t *testing.T, m Adapter) *Runner {
	t.Helper()
	r, err := NewRunner("model_boot", m)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func reconcile(t *testing.T, r *Runner) {
	t.Helper()
	s, err := r.Reconcile(context.Background(), time.Now().Add(time.Second))
	if err != nil || !s.OutputKnown || s.Phase != "idle" {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestRunnerHandoverNeverOverlapsOutput(t *testing.T) {
	m := &modelOutput{}
	r := modelRunner(t, m)
	reconcile(t, r)
	var previous Ticket
	for i, src := range []Source{AirPlay, Cast, Spotify, Bluetooth, AUX, Announcement} {
		deadline := time.Now().Add(time.Second)
		s, err := r.Select(context.Background(), session(src, string(src), User), i > 0, deadline)
		if err != nil || s.Phase != "active" || s.Active.Session.Source != src || !s.OutputKnown {
			t.Fatalf("%+v %v", s, err)
		}
		m.mu.Lock()
		if m.overlaps != 0 || m.active.Ticket != s.Active.Ticket {
			t.Fatal("model output disagrees with coordinator")
		}
		if i > 0 {
			actions := m.actions[len(m.actions)-2:]
			if actions[0].Operation != Stop || actions[0].Lease != previous || actions[1].Operation != Start || !actions[0].Deadline.Equal(deadline) || !actions[1].Deadline.Equal(deadline) {
				t.Fatal("handover skipped release or extended deadline")
			}
		}
		m.mu.Unlock()
		previous = s.Active.Ticket
	}
	s, err := r.Release(context.Background(), previous, time.Now().Add(time.Second))
	if err != nil || s.Active != nil || !s.OutputKnown || s.Phase != "idle" {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestRunnerUnknownStopNeverStartsReplacement(t *testing.T) {
	m := &modelOutput{stopEffect: EffectUnknown}
	r := modelRunner(t, m)
	reconcile(t, r)
	_, err := r.Select(context.Background(), session(AirPlay, "old", User), false, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	s, err := r.Select(context.Background(), session(Cast, "new", User), true, time.Now().Add(time.Second))
	if err != nil || s.Phase != "unknown" || s.OutputKnown {
		t.Fatalf("%+v %v", s, err)
	}
	m.mu.Lock()
	if len(m.actions) != 3 || m.active.Session.ID != "old" {
		t.Fatal("unknown stop started replacement")
	}
	m.mu.Unlock()
	if _, err := r.Select(context.Background(), session(Spotify, "another", User), true, time.Now().Add(time.Second)); !errors.Is(err, ErrUnobserved) {
		t.Fatal(err)
	}
	s, err = r.Reconcile(context.Background(), time.Now().Add(time.Second))
	if err != nil || s.OutputKnown {
		t.Fatal("probe falsely released active native output")
	}
}

func TestRunnerStuckCallKeepsExecutorExclusiveAfterTimeout(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	m := &modelOutput{hook: func(ctx context.Context, a Action) {
		if a.Operation == Start {
			close(entered)
			<-unblock
		}
	}}
	r := modelRunner(t, m)
	reconcile(t, r)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.Select(ctx, session(AirPlay, "late", User), false, time.Now().Add(time.Second))
		done <- err
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if !MayHaveEffect(err) {
			t.Fatal("post-dispatch cancellation lost effect uncertainty")
		}
	case <-time.After(time.Second):
		t.Fatal("caller cancellation did not return")
	}
	if _, err := r.Reconcile(context.Background(), time.Now().Add(time.Second)); !errors.Is(err, ErrBusy) {
		t.Fatal("competing adapter call admitted")
	}
	close(unblock)
	limit := time.Now().Add(time.Second)
	for r.busy.Load() && time.Now().Before(limit) {
		time.Sleep(time.Millisecond)
	}
	if r.busy.Load() {
		t.Fatal("executor never released after old call exited")
	}
	if s := r.Snapshot(); s.OutputKnown || s.Phase != "unknown" || s.Active != nil {
		t.Fatal("late completion confirmed timed-out start")
	}
	// The late start really happened in the independent model. Reconciliation
	// must refuse to claim idle, rather than starting a second receiver over it.
	s, err := r.Reconcile(context.Background(), time.Now().Add(time.Second))
	if err != nil || s.OutputKnown {
		t.Fatal("late effect erased by reconciliation")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.overlaps != 0 || m.active == nil {
		t.Fatal("model did not exercise late effect")
	}
}

type panicAdapter struct{}

func (panicAdapter) Execute(context.Context, Action) Reply { panic("fixture adapter failure") }

func TestRunnerPanicAndPreCancelledRequests(t *testing.T) {
	r := modelRunner(t, panicAdapter{})
	s, err := r.Reconcile(context.Background(), time.Now().Add(time.Second))
	if err != nil || s.OutputKnown || s.Outcome != "outcome_unknown" {
		t.Fatalf("%+v %v", s, err)
	}
	m := &modelOutput{}
	r = modelRunner(t, m)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = r.Reconcile(ctx, time.Now().Add(time.Second))
	if !errors.Is(err, context.Canceled) || len(m.actions) != 0 {
		t.Fatal("cancelled request reached adapter")
	}
}

func TestRunnerDeadlineDoesNotStartNextStage(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	m := &modelOutput{hook: func(ctx context.Context, a Action) {
		if a.Operation == Stop {
			close(entered)
			<-unblock
		}
	}}
	r := modelRunner(t, m)
	reconcile(t, r)
	_, err := r.Select(context.Background(), session(AirPlay, "old", User), false, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.Select(context.Background(), session(Cast, "new", User), true, time.Now().Add(80*time.Millisecond))
		done <- err
	}()
	<-entered
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("deadline did not return")
	}
	close(unblock)
	limit := time.Now().Add(time.Second)
	for r.busy.Load() && time.Now().Before(limit) {
		time.Sleep(time.Millisecond)
	}
	if r.busy.Load() {
		t.Fatal("old stop did not finish")
	}
	m.mu.Lock()
	if len(m.actions) != 3 || m.active != nil {
		t.Fatal("new receiver started after stop deadline")
	}
	m.mu.Unlock()
	reconcile(t, r)
}

func TestAdmissionFailureDoesNotInheritEarlierUnknownEffect(t *testing.T) {
	m := &modelOutput{}
	r := modelRunner(t, m)
	reconcile(t, r)
	s, err := r.Select(context.Background(), session(AirPlay, "phone", User), false, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.OwnerLost(s.Active.Ticket); err != nil {
		t.Fatal(err)
	}
	s, err = r.Select(context.Background(), session(Cast, "tv", User), true, time.Now().Add(time.Second))
	if !errors.Is(err, ErrUnobserved) || MayHaveEffect(err) || s.Outcome != "outcome_unknown" {
		t.Fatal("admission error borrowed prior dispatch uncertainty")
	}
}
