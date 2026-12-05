package control

import (
	"time"

	"speakerplatform/internal/bridge"
	"speakerplatform/internal/legacy"
)

// ApplyResult is a tagged union: exactly one branch must be present. A simulated
// logical readback can confirm simulated intent. A bridge field observation can
// update a reported value but can never confirm a legacy command.
type ApplyResult struct {
	Simulation *SimulationResult
	Bridge     *bridge.Result
}

// SimulationResult does not fabricate transport byte counts. Attempted describes
// only the modeled operation; Observation is the model's logical readback.
type SimulationResult struct {
	Attempted   bool
	Observation *LogicalObservation
}

type LogicalObservation struct {
	Value      int
	ObservedAt time.Time
}

type evaluatedResult struct {
	status      string
	message     string
	observation *LogicalObservation
	provenance  string
	fresh       bool
	attempted   bool
	responded   bool
}

func validObservationTime(at time.Time, c Command, finished time.Time) bool {
	return !at.IsZero() && !at.Before(c.AcceptedAt) && at.Before(c.ExpiresAt) && !at.After(finished)
}

// evaluateResult fails closed on contradictory or malformed adapter evidence.
// It returns values only; the engine publishes all changes under its state lock.
func evaluateResult(c Command, result ApplyResult, cancelled bool, finished time.Time) evaluatedResult {
	unknown := evaluatedResult{status: "outcome_unknown", message: "no reliable readback after dispatch", attempted: true}
	if (result.Simulation == nil) == (result.Bridge == nil) {
		unknown.message = "invalid backend result"
		return unknown
	}
	if sim := result.Simulation; sim != nil {
		if !sim.Attempted {
			if sim.Observation != nil {
				unknown.message = "contradictory backend result"
				return unknown
			}
			return evaluatedResult{status: "expired_before_dispatch", message: "simulated operation did not start"}
		}
		if cancelled || sim.Observation == nil {
			return unknown
		}
		if _, err := legacy.Encode(c.Field, sim.Observation.Value); err != nil || !validObservationTime(sim.Observation.ObservedAt, c, finished) {
			unknown.message = "invalid simulated readback"
			return unknown
		}
		observation := *sim.Observation
		evaluated := evaluatedResult{status: "confirmed", message: "reported setting matched; simulated backend only",
			observation: &observation, provenance: "simulated_readback", fresh: true, attempted: true, responded: true}
		if observation.Value != c.raw {
			evaluated.status, evaluated.message = "failed", "readback differs from requested value"
		}
		return evaluated
	}
	r := result.Bridge
	innerSetter, _ := legacy.Setter(c.Field, c.raw)
	innerGetter, _ := legacy.Getter(c.Field)
	outerSetter, _ := legacy.OuterSetter(c.Field, c.raw)
	outerGetter, _ := legacy.OuterGetter(c.Field)
	innerExpected := len(innerSetter) + len(innerGetter)
	outerExpected := len(outerSetter) + len(outerGetter)
	d := r.Dispatch
	validExpected := d.ExpectedBytes == innerExpected || d.ExpectedBytes == outerExpected
	if r.ContractVersion != bridge.ContractVersion || r.FinishedAt.IsZero() || r.FinishedAt.Before(c.AcceptedAt) || r.FinishedAt.After(finished) ||
		!validExpected || d.WrittenBytes < 0 || d.WrittenBytes > d.ExpectedBytes ||
		d.WriteCalls < 0 || d.WriteCalls > d.ExpectedBytes || d.Possible != (d.WriteCalls > 0) ||
		(d.WrittenBytes > 0 && !d.Possible) || d.Complete != (d.WrittenBytes == d.ExpectedBytes) {
		unknown.message = "invalid bridge dispatch evidence"
		return unknown
	}
	if r.Outcome == bridge.NotDispatched && !d.Possible && r.Observation == nil && r.Evidence == bridge.NoObservation {
		return evaluatedResult{status: "failed", message: "bridge rejected operation before dispatch"}
	}
	if r.Outcome != bridge.OutcomeUnknown || !d.Possible {
		unknown.message = "contradictory bridge outcome"
		return unknown
	}
	unknown.message = "legacy command causality is unverified"
	if r.Observation == nil {
		return unknown
	}
	observation := r.Observation
	validProvenance := observation.Provenance == bridge.InnerFieldMatchProvenance
	if d.ExpectedBytes == outerExpected {
		validProvenance = observation.Provenance == bridge.OuterCRCFieldMatchProvenance ||
			observation.Provenance == bridge.StockMCUFieldMatchProvenance
	}
	// A late receipt can be retained only if it was sampled inside this command's
	// window. Local generation consistency is a callback fence, not peer causality.
	if r.Evidence != bridge.FieldMatchOnly || !d.Complete || r.Ticket.Generation == 0 || r.Ticket.Sequence != 1 ||
		observation.Ticket != r.Ticket || observation.Field != c.Field ||
		!validProvenance ||
		!validObservationTime(observation.ReceivedAt, c, r.FinishedAt) {
		unknown.message = "invalid bridge observation"
		return unknown
	}
	if _, err := legacy.Encode(c.Field, observation.Value); err != nil {
		// Native getters can report preset indices that this service does not
		// offer as setters. Preserve valid observed indices without offering them.
		if c.Field != "preset_index" || observation.Value < 0 || observation.Value > 8 {
			unknown.message = "invalid bridge observation value"
			return unknown
		}
	}
	unknown.observation = &LogicalObservation{Value: observation.Value, ObservedAt: observation.ReceivedAt}
	unknown.provenance = "simulated_legacy_field_observation"
	// Stale for command confirmation: the wire could contain an earlier reply.
	// This also cannot establish a successful current round trip for health.
	return unknown
}
