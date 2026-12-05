package control

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"speakerplatform/internal/bridge"
	"speakerplatform/internal/legacy"
)

// This adapter only uses trusted in-memory pipes. Naming the backend simulated
// retains all API/health labels; no device or network opener is introduced.
type fixtureBackend struct {
	apply func(context.Context, string, int) ApplyResult
	calls atomic.Int32
}

func (*fixtureBackend) Name() string            { return "simulated" }
func (*fixtureBackend) Initial() map[string]int { return (&Simulated{}).Initial() }
func (b *fixtureBackend) Apply(ctx context.Context, field string, value int) ApplyResult {
	b.calls.Add(1)
	return b.apply(ctx, field, value)
}

func TestEngineConsumesBridgeObservationWithoutConfirmingOrRetrying(t *testing.T) {
	for _, field := range []string{"treble", "mid", "bass", "balance", "preset_index", "output", "loudness", "night_mode", "bluetooth_available", "aux_available"} {
		t.Run(field, func(t *testing.T) {
			b := &fixtureBackend{}
			b.apply = func(ctx context.Context, field string, value int) ApplyResult {
				deadline, _ := ctx.Deadline()
				exchange, err := bridge.New(1, field, value, deadline)
				if err != nil {
					t.Error(err)
					return ApplyResult{}
				}
				client, peer := net.Pipe()
				defer peer.Close()
				go func() {
					defer peer.Close()
					buffer := make([]byte, 11)
					if _, err := io.ReadFull(peer, buffer); err != nil {
						return
					}
					f := legacy.Fields()[field]
					raw, _ := legacy.Encode(field, value)
					_, _ = peer.Write([]byte{0, 4, 0, f.Command, f.Getter, raw})
				}()
				result := exchange.Run(ctx, client)
				return ApplyResult{Bridge: &result}
			}
			e, err := New(b, 2)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			events, stop, err := e.Subscribe()
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			<-events
			_, _, err = e.Submit("candidate", field, 1, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			command := waitFor(t, e, "candidate")
			state := e.Snapshot()
			setting := state.Settings[field]
			if command.Status != "outcome_unknown" || setting.Fresh || setting.Reported != display(field, 1) || setting.Desired != display(field, 1) || setting.Provenance != "simulated_legacy_field_observation" {
				t.Fatalf("command=%+v setting=%+v", command, setting)
			}
			if state.Health.SimulatedControl.Status != "degraded" || state.Health.MCU.Status != "unknown" || state.HardwareConnected {
				t.Fatal("uncorrelated data promoted health")
			}
			if _, replayed, err := e.Submit("candidate", field, 1, time.Second); err != nil || !replayed || b.calls.Load() != 1 {
				t.Fatal("uncertain write repeated")
			}
			for range 3 {
				event := <-events
				if event.Command.Status == "confirmed" {
					t.Fatal("event promoted uncorrelated data")
				}
				if terminal(event.Command.Status) && (event.Snapshot.Settings[field].Fresh || event.Snapshot.Settings[field].Reported != display(field, 1)) {
					t.Fatal("terminal event disagrees with observed state")
				}
			}
		})
	}
}

func TestNewerIntentSurvivesEarlierFieldObservation(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	b := &fixtureBackend{apply: func(ctx context.Context, field string, value int) ApplyResult {
		if value == 2 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ApplyResult{Simulation: &SimulationResult{Attempted: true}}
			}
			r := validBridgeResult(time.Now().UTC())
			r.Observation.Value = 2
			return ApplyResult{Bridge: &r}
		}
		return ApplyResult{Simulation: &SimulationResult{Attempted: true, Observation: &LogicalObservation{Value: value, ObservedAt: time.Now().UTC()}}}
	}}
	e, err := New(b, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	events, stop, err := e.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	<-events
	_, _, err = e.Submit("earlier", "treble", 2, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	_, _, err = e.Submit("newer", "treble", 4, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	if waitFor(t, e, "newer").Status != "confirmed" {
		t.Fatal("newer simulation did not complete")
	}
	found := false
	for range 6 {
		event := <-events
		if event.Command.ID == "earlier" && terminal(event.Command.Status) {
			s := event.Snapshot.Settings["treble"]
			if event.Command.Status != "outcome_unknown" || s.Desired != 4 || s.Reported != 2 || s.Fresh {
				t.Fatalf("%+v %+v", event.Command, s)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("earlier observation event missing")
	}
}

func validBridgeResult(now time.Time) bridge.Result {
	ticket := legacy.Ticket{Generation: 1, Sequence: 1}
	return bridge.Result{ContractVersion: 1, Outcome: bridge.OutcomeUnknown, Evidence: bridge.FieldMatchOnly,
		Ticket: ticket, FinishedAt: now,
		Dispatch:    bridge.Dispatch{ExpectedBytes: 11, WrittenBytes: 11, WriteCalls: 2, Possible: true, Complete: true},
		Observation: &bridge.Observation{Field: "treble", Value: 3, Ticket: ticket, ReceivedAt: now, Provenance: "legacy_field_match_only"}}
}

func TestReportedObservationTimeCannotRegressAcrossQueuedCommands(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var olderSample time.Time
	b := &fixtureBackend{apply: func(ctx context.Context, field string, value int) ApplyResult {
		if value == 2 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return ApplyResult{Simulation: &SimulationResult{Attempted: true}}
			}
			// Windows may assign identical wall timestamps to adjacent calls.
			// Establish distinct samples for this deliberately older-receipt case.
			for !time.Now().UTC().After(olderSample) {
				select {
				case <-ctx.Done():
					return ApplyResult{Simulation: &SimulationResult{Attempted: true}}
				case <-time.After(time.Millisecond):
				}
			}
			return ApplyResult{Simulation: &SimulationResult{Attempted: true, Observation: &LogicalObservation{Value: 2, ObservedAt: time.Now().UTC()}}}
		}
		r := validBridgeResult(time.Now().UTC())
		r.Observation.ReceivedAt = olderSample
		return ApplyResult{Bridge: &r}
	}}
	e, err := New(b, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	_, _, err = e.Submit("first", "treble", 2, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	queued, _, err := e.Submit("second", "treble", 3, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	olderSample = queued.AcceptedAt
	close(release)
	if waitFor(t, e, "second").Status != "outcome_unknown" {
		t.Fatal("older observation accepted")
	}
	s := e.Snapshot().Settings["treble"]
	if s.Reported != 2 || s.Desired != 3 || s.Fresh || s.Provenance != "simulated_readback" || !s.ObservedAt.After(olderSample) {
		t.Fatalf("reported state regressed: %+v", s)
	}
}

func TestMalformedBackendEvidenceCannotOverwriteReportedState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*bridge.Result)
	}{
		{"version", func(r *bridge.Result) { r.ContractVersion = 2 }},
		{"partial write", func(r *bridge.Result) { r.Dispatch.WrittenBytes = 3; r.Dispatch.Complete = false }},
		{"contradictory bytes", func(r *bridge.Result) { r.Dispatch.WrittenBytes = 12 }},
		{"unknown evidence", func(r *bridge.Result) { r.Evidence = "peer_confirmed" }},
		{"wrong field", func(r *bridge.Result) { r.Observation.Field = "bass" }},
		{"wrong local ticket", func(r *bridge.Result) { r.Observation.Ticket.Generation = 2 }},
		{"zero ticket", func(r *bridge.Result) { r.Ticket.Generation = 0; r.Observation.Ticket = r.Ticket }},
		{"old sample", func(r *bridge.Result) { r.Observation.ReceivedAt = time.Now().Add(-time.Hour) }},
		{"future sample", func(r *bridge.Result) { r.Observation.ReceivedAt = time.Now().Add(time.Hour) }},
		{"old finish", func(r *bridge.Result) { r.FinishedAt = time.Now().Add(-time.Hour) }},
		{"invalid value", func(r *bridge.Result) { r.Observation.Value = 7 }},
		{"contradictory outcome", func(r *bridge.Result) { r.Outcome = bridge.NotDispatched }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &fixtureBackend{apply: func(context.Context, string, int) ApplyResult {
				r := validBridgeResult(time.Now().UTC())
				tc.change(&r)
				return ApplyResult{Bridge: &r}
			}}
			e, err := New(b, 2)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			_, _, err = e.Submit("invalid", "treble", 2, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if c := waitFor(t, e, "invalid"); c.Status != "outcome_unknown" {
				t.Fatalf("%+v", c)
			}
			s := e.Snapshot().Settings["treble"]
			if s.Reported != 0 || s.Desired != 2 || s.Fresh {
				t.Fatalf("invalid evidence published: %+v", s)
			}
		})
	}
}

func TestTypedResultUnionAndPreDispatchFailure(t *testing.T) {
	now := time.Now().UTC()
	c := Command{Field: "treble", raw: 2, AcceptedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Second)}
	r := validBridgeResult(now)
	for _, result := range []ApplyResult{{}, {Simulation: &SimulationResult{}, Bridge: &r}, {Simulation: &SimulationResult{Observation: &LogicalObservation{Value: 2, ObservedAt: now}}}} {
		if got := evaluateResult(c, result, false, now); got.status != "outcome_unknown" || got.observation != nil {
			t.Fatalf("%+v", got)
		}
	}
	r = bridge.Result{ContractVersion: 1, Outcome: bridge.NotDispatched, Evidence: bridge.NoObservation, FinishedAt: now, Dispatch: bridge.Dispatch{ExpectedBytes: 11}}
	got := evaluateResult(c, ApplyResult{Bridge: &r}, false, now)
	if got.status != "failed" || got.attempted || got.observation != nil {
		t.Fatalf("%+v", got)
	}
	got = evaluateResult(c, ApplyResult{Simulation: &SimulationResult{}}, true, now)
	if got.status != "expired_before_dispatch" || got.attempted {
		t.Fatalf("%+v", got)
	}
	// Cancellation does not erase a valid in-window observation. It remains stale
	// and unknown because cancellation cannot undo an attempted write.
	r = validBridgeResult(now)
	got = evaluateResult(c, ApplyResult{Bridge: &r}, true, now)
	if got.status != "outcome_unknown" || got.observation == nil || got.fresh || got.responded {
		t.Fatalf("%+v", got)
	}
}

func TestEngineConsumesOuterFramedBridgeObservation(t *testing.T) {
	b := &fixtureBackend{apply: func(ctx context.Context, field string, value int) ApplyResult {
		deadline, _ := ctx.Deadline()
		exchange, err := bridge.NewOuter(1, field, value, deadline)
		if err != nil {
			t.Error(err)
			return ApplyResult{}
		}
		client, peer := net.Pipe()
		defer peer.Close()
		go func() {
			defer peer.Close()
			buffer := make([]byte, 31)
			if _, err := io.ReadFull(peer, buffer); err != nil {
				return
			}
			f := legacy.Fields()[field]
			raw, _ := legacy.Encode(field, value)
			outerReply, err := legacy.WrapMailbox112(legacy.OuterKindResponse, 1, []byte{0, 4, 0, f.Command, f.Getter, raw})
			if err != nil {
				return
			}
			_, _ = peer.Write(outerReply)
		}()
		result := exchange.Run(ctx, client)
		return ApplyResult{Bridge: &result}
	}}
	e, err := New(b, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, _, err := e.Submit("outer-cmd", "bass", -3, time.Second); err != nil {
		t.Fatal(err)
	}
	cmd := waitFor(t, e, "outer-cmd")
	setting := e.Snapshot().Settings["bass"]
	if cmd.Status != "outcome_unknown" || setting.Fresh || setting.Reported != -3 ||
		setting.Desired != -3 || setting.Provenance != "simulated_legacy_field_observation" {
		t.Fatalf("cmd=%+v setting=%+v", cmd, setting)
	}
}
