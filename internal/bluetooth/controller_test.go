package bluetooth

import (
	"context"
	"testing"
)

type mockRunner struct {
	powered      bool
	connectable  bool
	pairable     bool
	discoverable bool
	disconnected []string
}

func (m *mockRunner) SetPower(_ context.Context, _ string, on bool) error {
	m.powered = on
	return nil
}

func (m *mockRunner) SetConnectable(_ context.Context, _ string, on bool) error {
	m.connectable = on
	return nil
}

func (m *mockRunner) SetPairable(_ context.Context, _ string, on bool) error {
	m.pairable = on
	return nil
}

func (m *mockRunner) SetDiscoverable(_ context.Context, _ string, on bool) error {
	m.discoverable = on
	return nil
}

func (m *mockRunner) DisconnectPeer(_ context.Context, _, mac string) error {
	m.disconnected = append(m.disconnected, mac)
	return nil
}

func TestGuestPairingLockPreservesPairedConnectability(t *testing.T) {
	runner := &mockRunner{}
	ctrl, err := NewController("hci0", runner)
	if err != nil {
		t.Fatalf("NewController failed: %v", err)
	}

	ctx := context.Background()
	if err := ctrl.ApplyAvailability(ctx, true); err != nil {
		t.Fatalf("ApplyAvailability(true) failed: %v", err)
	}
	if !runner.powered || !runner.connectable || runner.pairable || runner.discoverable {
		t.Fatalf("expected powered+connectable with guest pairing off, got %+v", runner)
	}

	// Paired phone connects cleanly when no other source owns output
	if err := ctrl.HandleIncomingConnection(ctx, "AA:BB:CC:DD:EE:FF", false); err != nil {
		t.Fatalf("expected paired phone to connect cleanly, got %v", err)
	}
	if ctrl.State().ActivePeer != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("expected active peer recorded, got %+v", ctrl.State())
	}

	// Enable guest pairing temporarily, then disable it again
	if err := ctrl.SetGuestPairing(ctx, true); err != nil {
		t.Fatalf("SetGuestPairing(true) failed: %v", err)
	}
	if !runner.pairable || !runner.discoverable {
		t.Fatalf("expected pairable+discoverable enabled, got %+v", runner)
	}
	if err := ctrl.SetGuestPairing(ctx, false); err != nil {
		t.Fatalf("SetGuestPairing(false) failed: %v", err)
	}
	if runner.pairable || runner.discoverable || !runner.connectable {
		t.Fatalf("expected pairable/discoverable off while connectable stays on, got %+v", runner)
	}
}

func TestPairedPhoneBlockedWhenAirPlayOrCastActive(t *testing.T) {
	runner := &mockRunner{}
	ctrl, err := NewController("hci0", runner)
	if err != nil {
		t.Fatalf("NewController failed: %v", err)
	}

	ctx := context.Background()
	_ = ctrl.ApplyAvailability(ctx, true)

	if err := ctrl.HandleIncomingConnection(ctx, "11:22:33:44:55:66", true); err != ErrLeaseBusy {
		t.Fatalf("expected ErrLeaseBusy when other source active, got %v", err)
	}
	if len(runner.disconnected) != 1 || runner.disconnected[0] != "11:22:33:44:55:66" {
		t.Fatalf("expected immediate peer disconnect on lease conflict, got %v", runner.disconnected)
	}
}
