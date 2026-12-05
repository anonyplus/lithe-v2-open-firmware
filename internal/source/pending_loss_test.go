package source

import (
	"errors"
	"testing"
	"time"
)

func TestOwnerLostFencesOnlyDispatchedPendingStart(t *testing.T) {
	c, _ := New("pending_boot")
	now := time.Now()
	deadline := now.Add(time.Second)
	a, err := c.Reconcile(deadline, now)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Dispatch(a.Ticket, now)
	_, err = c.Complete(a.Ticket, Reply{Effect: IdleVerified, ObservedAt: now}, now)
	if err != nil {
		t.Fatal(err)
	}
	a, err = c.Select(Session{Source: AirPlay, ID: "native", Owner: "fixture", Priority: User, Trusted: true}, false, deadline, now)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.OwnerLost(a.Ticket, now); !errors.Is(err, ErrStale) {
		t.Fatal("undispatched pending ticket invalidated")
	}
	_ = c.Dispatch(a.Ticket, now)
	foreign := a.Ticket
	foreign.Sequence++
	if err = c.OwnerLost(foreign, now); !errors.Is(err, ErrStale) {
		t.Fatal("foreign pending ticket invalidated")
	}
	if err = c.OwnerLost(a.Ticket, now); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Complete(a.Ticket, Reply{Effect: StartedVerified, ObservedAt: now}, now); !errors.Is(err, ErrStale) {
		t.Fatal("late start restored lost owner")
	}
	if c.Snapshot().OutputKnown || c.Snapshot().Active != nil || c.Snapshot().Pending != nil {
		t.Fatalf("%+v", c.Snapshot())
	}
}
