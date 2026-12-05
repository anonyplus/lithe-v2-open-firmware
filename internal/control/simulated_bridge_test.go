package control

import (
	"testing"
	"time"
)

func TestSimulatedBridgeInnerAndOuterRehearsal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outer    bool
		stockMCU bool
	}{
		{name: "inner_11_byte", outer: false},
		{name: "outer_31_byte_mailbox112_crc", outer: true},
		{name: "outer_stock_zero_crc_reply", stockMCU: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &SimulatedBridge{Outer: tc.outer, StockMCU: tc.stockMCU, Delay: 5 * time.Millisecond}
			e, err := NewWithOptions(b, Options{QueueDepth: 8, SimulateSources: true})
			if err != nil {
				t.Fatalf("NewWithOptions: %v", err)
			}
			defer e.Close()

			if _, _, err := e.Submit("cmd-bass", "bass", -4, time.Second); err != nil {
				t.Fatalf("Submit bass: %v", err)
			}
			cmd := waitFor(t, e, "cmd-bass")
			if cmd.Status != "outcome_unknown" {
				t.Fatalf("expected outcome_unknown, got %+v", cmd)
			}

			snap := e.Snapshot()
			if snap.Backend != "simulated" || snap.HardwareConnected {
				t.Fatalf("unexpected backend/hardware flags: %+v", snap)
			}
			bass := snap.Settings["bass"]
			if bass.Desired != -4 || bass.Reported != -4 || bass.Fresh || bass.Provenance != "simulated_legacy_field_observation" {
				t.Fatalf("unexpected bass setting after bridge rehearsal: %+v", bass)
			}
			if b.CallCount() != 1 {
				t.Fatalf("expected 1 backend call, got %d", b.CallCount())
			}

			// Re-submitting the same command ID replays the stored outcome without re-dispatching.
			if _, replayed, err := e.Submit("cmd-bass", "bass", -4, time.Second); err != nil || !replayed || b.CallCount() != 1 {
				t.Fatalf("expected idempotent replay without second wire exchange (replayed=%v err=%v calls=%d)", replayed, err, b.CallCount())
			}
		})
	}
}

func TestSimulatedBridgeFaultsFailClosedWithoutUpdatingReportedState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*SimulatedBridge)
	}{
		{
			name:      "corrupted_outer_crc",
			configure: func(b *SimulatedBridge) { b.Outer = true; b.CorruptCRC = true },
		},
		{
			name:      "setter_echo_rejected",
			configure: func(b *SimulatedBridge) { b.Outer = true; b.EchoSetter = true },
		},
		{
			name:      "unexpected_crc_in_stock_reply",
			configure: func(b *SimulatedBridge) { b.StockMCU = true; b.CorruptCRC = true },
		},
		{
			name:      "omitted_reply_stream_ended",
			configure: func(b *SimulatedBridge) { b.Outer = true; b.OmitReply = true },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &SimulatedBridge{}
			tc.configure(b)
			e, err := New(b, 4)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer e.Close()

			if _, _, err := e.Submit("cmd-fault", "treble", 3, time.Second); err != nil {
				t.Fatalf("Submit: %v", err)
			}
			cmd := waitFor(t, e, "cmd-fault")
			if cmd.Status != "outcome_unknown" {
				t.Fatalf("expected outcome_unknown, got %+v", cmd)
			}
			treble := e.Snapshot().Settings["treble"]
			if treble.Desired != 3 || treble.Reported != 0 || treble.Fresh || treble.Provenance != "simulated_initial_state" {
				t.Fatalf("faulted reply must not update reported state: %+v", treble)
			}
		})
	}
}
