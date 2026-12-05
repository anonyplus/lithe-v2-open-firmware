package source

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"
)

type rig struct {
	t   *testing.T
	c   *Coordinator
	now time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	c, err := New("boot_test")
	if err != nil {
		t.Fatal(err)
	}
	return &rig{t, c, time.Unix(1700000000, 0)}
}
func (r *rig) tick() time.Time { r.now = r.now.Add(time.Millisecond); return r.now }
func session(src Source, id string, p Priority) Session {
	return Session{Source: src, ID: id, Owner: "family", Priority: p, Trusted: true}
}
func (r *rig) ack(a *Action, e Effect) *Action {
	r.t.Helper()
	if a == nil {
		r.t.Fatal("missing action")
	}
	if err := r.c.Dispatch(a.Ticket, r.tick()); err != nil {
		r.t.Fatal(err)
	}
	at := r.tick()
	next, err := r.c.Complete(a.Ticket, Reply{e, at}, r.tick())
	if err != nil {
		r.t.Fatal(err)
	}
	return next
}
func (r *rig) idle() {
	r.t.Helper()
	a, err := r.c.Reconcile(r.now.Add(time.Second), r.tick())
	if err != nil {
		r.t.Fatal(err)
	}
	if r.ack(a, IdleVerified) != nil {
		r.t.Fatal("idle probe started receiver")
	}
}
func (r *rig) start(s Session) Ticket {
	r.t.Helper()
	a, err := r.c.Select(s, false, r.now.Add(time.Second), r.tick())
	if err != nil {
		r.t.Fatal(err)
	}
	r.ack(a, StartedVerified)
	return r.c.Snapshot().Active.Ticket
}

func TestUnknownOutputRequiresExplicitIdleEvidence(t *testing.T) {
	r := newRig(t)
	if _, err := r.c.Select(session(AirPlay, "phone", User), false, r.now.Add(time.Second), r.tick()); !errors.Is(err, ErrUnobserved) {
		t.Fatal(err)
	}
	if s := r.c.Snapshot(); s.OutputKnown || s.Active != nil || s.Pending != nil {
		t.Fatalf("%+v", s)
	}
	r.idle()
	if s := r.c.Snapshot(); !s.OutputKnown || s.Phase != "idle" || s.Active != nil {
		t.Fatalf("%+v", s)
	}
}

func TestAllSourceHandoversReleaseBeforeStarting(t *testing.T) {
	sources := []Source{AirPlay, Cast, Spotify, Bluetooth, AUX, Announcement}
	for _, old := range sources {
		for _, next := range sources {
			t.Run(string(old)+"_to_"+string(next), func(t *testing.T) {
				r := newRig(t)
				r.idle()
				oldLease := r.start(session(old, "old", User))
				deadline := r.now.Add(time.Second)
				a, err := r.c.Select(session(next, "new", User), true, deadline, r.tick())
				if err != nil {
					t.Fatal(err)
				}
				if a.Operation != Stop || a.Lease != oldLease || a.Session.Source != old {
					t.Fatalf("%+v", a)
				}
				before := r.c.Snapshot()
				wrong := a.Ticket
				wrong.Sequence++
				if _, err := r.c.Complete(wrong, Reply{ReleasedVerified, r.now}, r.now); !errors.Is(err, ErrStale) {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(before, r.c.Snapshot()) {
					t.Fatal("stale callback changed state")
				}
				start := r.ack(a, ReleasedVerified)
				if start == nil || start.Operation != Start || start.Session.Source != next || start.Ticket == a.Ticket || !start.Deadline.Equal(deadline) {
					t.Fatalf("%+v", start)
				}
				if s := r.c.Snapshot(); s.Active != nil || !s.OutputKnown {
					t.Fatal("old output retained after verified release")
				}
				r.ack(start, StartedVerified)
				if s := r.c.Snapshot(); s.Active.Session.Source != next || s.Active.Session.ID != "new" || !s.OutputKnown {
					t.Fatalf("%+v", s)
				}
				if _, err := r.c.Complete(a.Ticket, Reply{ReleasedVerified, r.now}, r.now); !errors.Is(err, ErrStale) {
					t.Fatal("duplicate release reused")
				}
			})
		}
	}
}

func TestTakeoverPriorityAndUntrustedAdmission(t *testing.T) {
	r := newRig(t)
	r.idle()
	r.start(session(Spotify, "schedule", Automation))
	for _, tc := range []struct {
		s        Session
		takeover bool
		want     error
	}{
		{session(Cast, "person", User), false, ErrBusy},
		{session(Cast, "person", User), true, ErrPriority},
		{Session{Source: AirPlay, ID: "guest", Owner: "guest", Priority: AnnouncementPriority}, true, ErrInput},
	} {
		if _, err := r.c.Select(tc.s, tc.takeover, r.now.Add(time.Second), r.tick()); !errors.Is(err, tc.want) {
			t.Fatalf("got %v wanted %v", err, tc.want)
		}
	}
	a, err := r.c.Select(session(Announcement, "doorbell", AnnouncementPriority), true, r.now.Add(time.Second), r.tick())
	if err != nil || a.Operation != Stop {
		t.Fatal(err)
	}
	start := r.ack(a, ReleasedVerified)
	r.ack(start, StartedVerified)
}

func TestExpiryBeforeAndAfterDispatch(t *testing.T) {
	for _, attempted := range []bool{false, true} {
		t.Run(fmt.Sprint(attempted), func(t *testing.T) {
			r := newRig(t)
			r.idle()
			lease := r.start(session(AirPlay, "phone", User))
			deadline := r.now.Add(10 * time.Millisecond)
			a, err := r.c.Select(session(Cast, "cast", User), true, deadline, r.tick())
			if err != nil {
				t.Fatal(err)
			}
			if attempted {
				if err := r.c.Dispatch(a.Ticket, r.tick()); err != nil {
					t.Fatal(err)
				}
			}
			r.now = deadline
			if err := r.c.Expire(r.now); err != nil {
				t.Fatal(err)
			}
			s := r.c.Snapshot()
			if s.Pending != nil || s.Active.Ticket != lease || s.OutputKnown == attempted {
				t.Fatalf("%+v", s)
			}
			if attempted && (s.Phase != "unknown" || s.Outcome != "outcome_unknown") {
				t.Fatalf("%+v", s)
			}
			if !attempted && (s.Phase != "active" || s.Outcome != "expired_before_dispatch") {
				t.Fatalf("%+v", s)
			}
			if _, err := r.c.Complete(a.Ticket, Reply{ReleasedVerified, r.now}, r.tick()); !errors.Is(err, ErrStale) {
				t.Fatal("late stop accepted")
			}
		})
	}
}

func TestCancelledStartAfterReleaseLeavesVerifiedIdle(t *testing.T) {
	r := newRig(t)
	r.idle()
	r.start(session(AirPlay, "phone", User))
	a, _ := r.c.Select(session(Cast, "cast", User), true, r.now.Add(time.Second), r.tick())
	start := r.ack(a, ReleasedVerified)
	if err := r.c.Cancel(start.Ticket, r.tick()); err != nil {
		t.Fatal(err)
	}
	s := r.c.Snapshot()
	if s.Phase != "idle" || !s.OutputKnown || s.Active != nil || s.Pending != nil {
		t.Fatalf("%+v", s)
	}
}

func TestNoEffectPreservesOwnerAndNewIntentCanBeWithdrawn(t *testing.T) {
	r := newRig(t)
	r.idle()
	old := session(Spotify, "old", User)
	lease := r.start(old)
	a, _ := r.c.Select(session(Cast, "next", User), true, r.now.Add(time.Second), r.tick())
	r.ack(a, NotApplied)
	s := r.c.Snapshot()
	if !s.OutputKnown || s.Active.Ticket != lease || s.Outcome != "not_applied" {
		t.Fatalf("%+v", s)
	}
	a, err := r.c.Select(old, false, r.now.Add(time.Second), r.tick())
	if err != nil || a != nil {
		t.Fatal("same owner restarted")
	}
	s = r.c.Snapshot()
	if s.Requested.ID != "old" || s.Outcome != "completed" {
		t.Fatal("new intent did not withdraw failed takeover")
	}
}

func TestOldOwnerDeathCannotClearNewLease(t *testing.T) {
	r := newRig(t)
	r.idle()
	old := r.start(session(AirPlay, "same_name", User))
	a, _ := r.c.Release(old, r.now.Add(time.Second), r.tick())
	r.ack(a, ReleasedVerified)
	current := r.start(session(AirPlay, "same_name", User))
	before := r.c.Snapshot()
	if err := r.c.OwnerLost(old, r.tick()); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, r.c.Snapshot()) {
		t.Fatal("old death removed replacement")
	}
	if err := r.c.OwnerLost(current, r.tick()); err != nil {
		t.Fatal(err)
	}
	if s := r.c.Snapshot(); s.OutputKnown || s.Phase != "unknown" {
		t.Fatal("disconnect became release proof")
	}
	if _, err := r.c.Select(session(Cast, "next", User), true, r.now.Add(time.Second), r.tick()); !errors.Is(err, ErrUnobserved) {
		t.Fatal(err)
	}
}

func TestInvalidCurrentEvidenceSealsUnknown(t *testing.T) {
	for _, effect := range []Effect{StartedVerified, "semaphore_post", ReleasedVerified} {
		t.Run(string(effect), func(t *testing.T) {
			r := newRig(t)
			a, _ := r.c.Reconcile(r.now.Add(time.Second), r.tick())
			if err := r.c.Dispatch(a.Ticket, r.tick()); err != nil {
				t.Fatal(err)
			}
			if _, err := r.c.Complete(a.Ticket, Reply{effect, r.tick()}, r.tick()); !errors.Is(err, ErrEvidence) {
				t.Fatal(err)
			}
			if s := r.c.Snapshot(); s.OutputKnown || s.Pending != nil || s.Phase != "unknown" {
				t.Fatalf("%+v", s)
			}
		})
	}
	for _, delta := range []time.Duration{-time.Hour, time.Hour} {
		t.Run(delta.String(), func(t *testing.T) {
			r := newRig(t)
			a, _ := r.c.Reconcile(r.now.Add(time.Second), r.tick())
			_ = r.c.Dispatch(a.Ticket, r.tick())
			if _, err := r.c.Complete(a.Ticket, Reply{IdleVerified, r.now.Add(delta)}, r.tick()); !errors.Is(err, ErrEvidence) {
				t.Fatal(err)
			}
		})
	}
}

func TestUndispatchedAndClockBounds(t *testing.T) {
	r := newRig(t)
	a, _ := r.c.Reconcile(r.now.Add(time.Second), r.tick())
	if _, err := r.c.Complete(a.Ticket, Reply{IdleVerified, r.now}, r.now); !errors.Is(err, ErrNotDispatched) {
		t.Fatal(err)
	}
	if err := r.c.Dispatch(a.Ticket, r.now.Add(-time.Second)); !errors.Is(err, ErrClock) {
		t.Fatal(err)
	}
	if err := r.c.Dispatch(a.Ticket, r.tick()); err != nil {
		t.Fatal(err)
	}
	if err := r.c.Dispatch(a.Ticket, r.tick()); !errors.Is(err, ErrBusy) {
		t.Fatal("same action dispatched twice")
	}
}

func TestSnapshotIsolationAndBoundedConcurrentAdmission(t *testing.T) {
	r := newRig(t)
	r.idle()
	var wg sync.WaitGroup
	accepted := make(chan *Action, 32)
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := r.c.Select(session(Cast, "cast", User), false, r.now.Add(time.Second), r.now)
			if err == nil {
				accepted <- a
			}
		}()
	}
	wg.Wait()
	close(accepted)
	if len(accepted) != 1 {
		t.Fatalf("admitted %d competing starts", len(accepted))
	}
	a := <-accepted
	s := r.c.Snapshot()
	s.Pending.Operation = Stop
	s.Requested.Owner = "mutated"
	if actual := r.c.Snapshot(); actual.Pending.Operation != Start || actual.Requested.Owner != "family" {
		t.Fatal("mutable snapshot")
	}
	r.ack(a, StartedVerified)
	s = r.c.Snapshot()
	s.Active.Session.Owner = "mutated"
	if r.c.Snapshot().Active.Session.Owner != "family" {
		t.Fatal("mutable active lease")
	}
}

func TestTicketExhaustionNeverWrapsOrStartsAfterRelease(t *testing.T) {
	r := newRig(t)
	r.idle()
	r.start(session(AirPlay, "old", User))
	r.c.sequence = math.MaxUint64 - 1
	a, _ := r.c.Select(session(Cast, "new", User), true, r.now.Add(time.Second), r.tick())
	_ = r.c.Dispatch(a.Ticket, r.tick())
	if next, err := r.c.Complete(a.Ticket, Reply{ReleasedVerified, r.tick()}, r.tick()); next != nil || !errors.Is(err, ErrExhausted) {
		t.Fatal(err)
	}
	if s := r.c.Snapshot(); !s.OutputKnown || s.Phase != "idle" || s.Active != nil {
		t.Fatal("ticket overflow changed ownership")
	}
}

func FuzzLifecycleNeverIssuesStartWithAnExistingOwner(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 512 {
			data = data[:512]
		}
		r := newRig(t)
		for i, b := range data {
			now := r.tick()
			deadline := now.Add(20 * time.Millisecond)
			s := r.c.Snapshot()
			switch b % 9 {
			case 0:
				_, _ = r.c.Reconcile(deadline, now)
			case 1:
				_, _ = r.c.Select(session(AirPlay, fmt.Sprintf("s%d", i), User), true, deadline, now)
			case 2:
				if s.Pending != nil {
					_ = r.c.Dispatch(s.Pending.Ticket, now)
				}
			case 3:
				if s.Pending != nil {
					effect := map[Operation]Effect{VerifyIdle: IdleVerified, Start: StartedVerified, Stop: ReleasedVerified}[s.Pending.Operation]
					_, _ = r.c.Complete(s.Pending.Ticket, Reply{effect, now}, now)
				}
			case 4:
				if s.Pending != nil {
					_ = r.c.Cancel(s.Pending.Ticket, now)
				}
			case 5:
				if s.Active != nil {
					_, _ = r.c.Release(s.Active.Ticket, deadline, now)
				}
			case 6:
				if s.Active != nil {
					_ = r.c.OwnerLost(s.Active.Ticket, now)
				}
			case 7:
				r.now = now.Add(30 * time.Millisecond)
				_ = r.c.Expire(r.now)
			case 8:
				if s.Pending != nil {
					_, _ = r.c.Complete(Ticket{"wrong_boot", s.Pending.Ticket.Sequence}, Reply{ReleasedVerified, now}, now)
				}
			}
			s = r.c.Snapshot()
			if s.Pending != nil && s.Pending.Operation == Start && s.Active != nil {
				t.Fatal("start issued while old owner remained")
			}
			if s.Attempted && s.OutputKnown {
				t.Fatal("in-flight operation claimed known output")
			}
			if s.Phase == "active" && (!s.OutputKnown || s.Active == nil) {
				t.Fatal("invalid active ownership")
			}
		}
	})
}
