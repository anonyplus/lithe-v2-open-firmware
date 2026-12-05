package control

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"context"
	"speakerplatform/internal/source"
)

func sourceEngine(t *testing.T, delay time.Duration) *Engine {
	t.Helper()
	e, err := NewWithOptions(&Simulated{}, Options{QueueDepth: 8, SimulateSources: true, SourceSimulationDelay: delay})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}
func waitSource(t *testing.T, e *Engine, id string) SourceCommand {
	t.Helper()
	end := time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		if c, ok := e.SourceCommand(id); ok && terminal(c.Status) {
			return c
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("source command did not finish")
	return SourceCommand{}
}
func submitSource(t *testing.T, e *Engine, r SourceRequest, want string) SourceCommand {
	t.Helper()
	if r.Timeout == 0 {
		r.Timeout = time.Second
	}
	if _, _, err := e.SubmitSource(r); err != nil {
		t.Fatal(err)
	}
	c := waitSource(t, e, r.ID)
	if c.Status != want {
		t.Fatalf("%+v", c)
	}
	return c
}

func TestSourceAdmissionEventsAndModeledTakeover(t *testing.T) {
	e := sourceEngine(t, time.Millisecond)
	if c := e.SourceCapability(); !c.Available || c.Mode != "simulated" {
		t.Fatalf("%+v", c)
	}
	events, stop, err := e.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	<-events
	var observed []Event
	drain := func() {
		for {
			select {
			case ev := <-events:
				observed = append(observed, ev)
			default:
				return
			}
		}
	}
	submitSource(t, e, SourceRequest{ID: "initial", Operation: ReconcileSource}, "confirmed")
	drain()
	first := SourceRequest{ID: "first", Operation: SelectSource, Source: source.AirPlay, SessionID: "phone", Timeout: time.Second}
	submitSource(t, e, first, "confirmed")
	drain()
	lease := e.Snapshot().Source.Policy.Active.Ticket
	revision := e.Snapshot().Revision
	first.Timeout = 2 * time.Second
	if _, replay, err := e.SubmitSource(first); err != nil || !replay || e.Snapshot().Revision != revision {
		t.Fatal("source replay dispatched or extended state")
	}
	submitSource(t, e, SourceRequest{ID: "busy", Operation: SelectSource, Source: source.Cast, SessionID: "tv"}, "failed")
	drain()
	if e.Snapshot().Source.Policy.Active.Ticket != lease {
		t.Fatal("implicit takeover displaced owner")
	}
	submitSource(t, e, SourceRequest{ID: "takeover", Operation: SelectSource, Source: source.Cast, SessionID: "tv", Takeover: true}, "confirmed")
	drain()
	s := e.Snapshot()
	if s.HardwareConnected || s.Source.Reported != "cast" || !s.Source.Fresh || s.Source.Provenance != "simulated_output_ownership" || s.Source.Policy.Active.Session.Owner != "development-client" || s.Source.Policy.Active.Session.Priority != source.User {
		t.Fatalf("%+v", s.Source)
	}
	for _, health := range []ComponentHealth{s.Health.MCU, s.Health.Receivers, s.Health.Audio, s.Health.HardwareLink} {
		if health.Status != "unknown" {
			t.Fatal("model changed hardware health")
		}
	}
	before := s.Revision
	if err := e.ReceiverOwnerLost(lease); !errors.Is(err, source.ErrStale) || e.Snapshot().Revision != before {
		t.Fatal("old receiver callback changed new owner")
	}
	newLease := s.Source.Policy.Active.Ticket
	if err := e.ReceiverOwnerLost(newLease); err != nil {
		t.Fatal(err)
	}
	drain()
	s = e.Snapshot()
	if s.Source.Fresh || s.Source.Reported != "cast" || s.Source.Policy.OutputKnown {
		t.Fatal("owner loss became output release")
	}
	// Rejection while ownership is unknown is a failed new request, not an
	// uncertain dispatch inherited from the preceding callback.
	submitSource(t, e, SourceRequest{ID: "unobserved", Operation: SelectSource, Source: source.Spotify, SessionID: "music", Takeover: true}, "failed")
	drain()
	barrier := false
	last := uint64(0)
	for _, ev := range observed {
		if ev.Snapshot.Revision <= last {
			t.Fatal("event revision regressed")
		}
		last = ev.Snapshot.Revision
		if ev.Type == "source" && ev.Snapshot.Source.Policy.Phase == "starting" && ev.Snapshot.Source.Policy.OutputKnown && ev.Snapshot.Source.Reported == "none" {
			barrier = true
		}
		if ev.Type == "source_command" && ev.SourceCommand == nil {
			t.Fatal("source outcome event missing command")
		}
	}
	if !barrier {
		t.Fatal("release-before-start barrier not published")
	}
}

func TestSourcePermissionsAreCheckedAtSerializedDispatch(t *testing.T) {
	e := sourceEngine(t, time.Millisecond)
	submitSource(t, e, SourceRequest{ID: "ready", Operation: ReconcileSource}, "confirmed")
	submitSource(t, e, SourceRequest{ID: "blocked_aux", Operation: SelectSource, Source: source.AUX, SessionID: "line"}, "failed")
	if _, _, err := e.Submit("enable_aux", "aux_available", 1, time.Second); err != nil {
		t.Fatal(err)
	}
	// Shares the settings queue: the earlier permission write must be observed
	// before the later source request is evaluated.
	submitSource(t, e, SourceRequest{ID: "aux", Operation: SelectSource, Source: source.AUX, SessionID: "line"}, "confirmed")
	if waitFor(t, e, "enable_aux").Status != "confirmed" || e.Snapshot().Source.Reported != "aux" {
		t.Fatal("source bypassed permission/queue ordering")
	}
	lease := e.Snapshot().Source.Policy.Active.Ticket
	submitSource(t, e, SourceRequest{ID: "release", Operation: ReleaseSource, Lease: lease}, "confirmed")
	if s := e.Snapshot(); s.Source.Reported != "none" || !s.Source.Fresh || s.Source.Policy.Active != nil {
		t.Fatalf("%+v", s.Source)
	}
}

func TestSourceQueueExpiryConflictAndSnapshotIsolation(t *testing.T) {
	e, err := NewWithOptions(&Simulated{Delay: 120 * time.Millisecond}, Options{QueueDepth: 2, SimulateSources: true, SourceSimulationDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	_, _, err = e.Submit("block", "bass", 1, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().Add(time.Second)
	for {
		c, _ := e.Command("block")
		if c.Status == "running" {
			break
		}
		if time.Now().After(end) {
			t.Fatal("worker did not start")
		}
		time.Sleep(time.Millisecond)
	}
	r := SourceRequest{ID: "expires", Operation: ReconcileSource, Timeout: 50 * time.Millisecond}
	_, _, err = e.SubmitSource(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = e.Submit("expires", "bass", 2, time.Second); !errors.Is(err, ErrConflict) {
		t.Fatal("source/setting ID collision accepted")
	}
	if _, _, err = e.SubmitSource(SourceRequest{ID: "block", Operation: ReconcileSource, Timeout: time.Second}); !errors.Is(err, ErrConflict) {
		t.Fatal("setting/source ID collision accepted")
	}
	if waitSource(t, e, "expires").Status != "expired_before_dispatch" || e.Snapshot().Source.Policy.Revision != 0 {
		t.Fatal("expired source reached adapter")
	}
	r.ID = "isolation"
	r.Timeout = time.Second
	result := submitSource(t, e, r, "confirmed")
	result.Policy.OutputKnown = false
	copy, _ := e.SourceCommand(r.ID)
	if !copy.Policy.OutputKnown {
		t.Fatal("history result has mutable policy alias")
	}
	r.Operation = SelectSource
	r.Source = source.Cast
	r.SessionID = "changed"
	if _, _, err = e.SubmitSource(r); !errors.Is(err, ErrConflict) {
		t.Fatal("changed source request reused ID")
	}
}

func TestSourceTimeoutShutdownAndBoundedHistory(t *testing.T) {
	e := sourceEngine(t, 100*time.Millisecond)
	r := SourceRequest{ID: "timeout", Operation: ReconcileSource, Timeout: 50 * time.Millisecond}
	c := submitSource(t, e, r, "outcome_unknown")
	if c.Policy.OutputKnown || e.Snapshot().Source.Fresh {
		t.Fatal("timeout confirmed modeled output")
	}
	end := time.Now().Add(time.Second)
	for {
		_, _, err := e.SubmitSource(SourceRequest{ID: "after", Operation: ReconcileSource, Timeout: time.Second})
		if err == nil {
			break
		}
		if !errors.Is(err, ErrBusy) || time.Now().After(end) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	e.Close()
	if c, _ := e.SourceCommand("after"); !terminal(c.Status) {
		t.Fatal("shutdown left source command pending")
	}
	if s := e.Snapshot(); s.Source.Fresh || s.Source.Policy.OutputKnown || s.Source.Policy.Outcome != "controller_stopped" {
		t.Fatal("stopped source remains fresh")
	}
	fast := sourceEngine(t, time.Microsecond)
	submitSource(t, fast, SourceRequest{ID: "ready", Operation: ReconcileSource}, "confirmed")
	for i := 0; i < 140; i++ {
		submitSource(t, fast, SourceRequest{ID: fmt.Sprintf("history_%d", i), Operation: SelectSource, Source: source.AirPlay, SessionID: "same"}, "confirmed")
	}
	fast.mu.Lock()
	defer fast.mu.Unlock()
	if len(fast.sourceCommands) != 128 || len(fast.sourceOrder) != 128 {
		t.Fatal("source history not bounded")
	}
}

func TestUncorrelatedPermissionReadbackCannotAdmitSource(t *testing.T) {
	b := &fixtureBackend{apply: func(ctx context.Context, field string, value int) ApplyResult {
		r := validBridgeResult(time.Now().UTC())
		r.Observation.Field = field
		r.Observation.Value = value
		return ApplyResult{Bridge: &r}
	}}
	e, err := NewWithOptions(b, Options{QueueDepth: 4, SimulateSources: true, SourceSimulationDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	submitSource(t, e, SourceRequest{ID: "ready", Operation: ReconcileSource}, "confirmed")
	_, _, err = e.Submit("uncertain_permission", "aux_available", 1, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if c := waitFor(t, e, "uncertain_permission"); c.Status != "outcome_unknown" {
		t.Fatalf("%+v", c)
	}
	if s := e.Snapshot().Settings["aux_available"]; s.Reported != true || s.Fresh {
		t.Fatal("fixture did not produce stale enabled observation")
	}
	submitSource(t, e, SourceRequest{ID: "rejected_aux", Operation: SelectSource, Source: source.AUX, SessionID: "line"}, "failed")
	if e.Snapshot().Source.Policy.Active != nil {
		t.Fatal("uncorrelated permission admitted source")
	}
}
