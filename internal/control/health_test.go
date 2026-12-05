package control

import (
	"testing"
	"time"
)

func TestFunctionalHealthNeverInfersPhysicalHealthOrActiveSource(t *testing.T) {
	s := &Simulated{Fail: true}
	e := create(t, s, 2)
	initial := e.Snapshot()
	if initial.SchemaVersion != SchemaVersion || initial.Health.Management.Status != "ready" || initial.Health.SimulatedControl.Status != "unobserved" {
		t.Fatalf("initial health %+v", initial)
	}
	for i, want := range []string{"outcome_unknown", "failed", "confirmed"} {
		if i > 0 {
			s.mu.Lock()
			s.Fail = false
			s.Mismatch = i == 1
			s.mu.Unlock()
		}
		id := []string{"missing", "mismatch", "matched"}[i]
		if _, _, err := e.Submit(id, "treble", 2, time.Second); err != nil {
			t.Fatal(err)
		}
		if c := waitFor(t, e, id); c.Status != want {
			t.Fatalf("%+v", c)
		}
		snap := e.Snapshot()
		logical := snap.Health.SimulatedControl
		if i == 0 && (logical.Status != "degraded" || logical.ConsecutiveFailures != 1 || logical.LastFailureAt == nil) {
			t.Fatalf("missing reply not degraded %+v", logical)
		}
		if i > 0 && (logical.Status != "responding" || logical.ConsecutiveFailures != 0 || logical.LastSuccessAt == nil || logical.LastFailureAt == nil) {
			t.Fatalf("readback health conflated with command success %+v", logical)
		}
		for _, h := range []ComponentHealth{snap.Health.HardwareLink, snap.Health.MCU, snap.Health.Audio, snap.Health.Receivers} {
			if h.Status != "unknown" || h.Evidence != "no_hardware_adapter" || h.LastSuccessAt != nil {
				t.Fatalf("simulation became physical evidence %+v", h)
			}
		}
		if snap.Source.Reported != "unknown" || snap.Source.Fresh || snap.Source.ObservedAt != nil || snap.Source.Arbitration != "awaiting_adapter" {
			t.Fatalf("source inferred from settings %+v", snap.Source)
		}
	}
	copy := e.Snapshot()
	*copy.Health.SimulatedControl.LastSuccessAt = time.Time{}
	if e.Snapshot().Health.SimulatedControl.LastSuccessAt.IsZero() {
		t.Fatal("snapshot timestamp alias")
	}
	e.Close()
	if e.Snapshot().Health.Management.Status != "stopped" {
		t.Fatal("stopped controller appears ready")
	}
}

func TestSourcePolicyStartsUnobservedAndSnapshotsAreIndependent(t *testing.T) {
	e := create(t, &Simulated{}, 2)
	s := e.Snapshot()
	if s.Source.Policy == nil || s.Source.Policy.Phase != "unknown" || s.Source.Policy.OutputKnown || s.Source.Policy.Active != nil || s.Source.Policy.Pending != nil || s.Source.Policy.Outcome != "unobserved" {
		t.Fatalf("%+v", s.Source.Policy)
	}
	s.Source.Policy.Phase = "active"
	s.Source.Policy.OutputKnown = true
	if actual := e.Snapshot(); actual.Source.Policy.Phase != "unknown" || actual.Source.Policy.OutputKnown || actual.Source.Reported != "unknown" {
		t.Fatal("mutable source policy snapshot")
	}
}
