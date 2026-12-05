// Package bluetooth manages the BlueZ 5.x + bluez-alsa A2DP sink lifecycle on hci0,
// enforcing guest-pairing locks (Pairable=false while keeping Connectable=true) and
// preventing auto-reconnecting paired phones from hijacking active AirPlay/Cast leases.
package bluetooth

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
)

var (
	ErrUnavailable = errors.New("bluetooth controller unavailable")
	ErrLeaseBusy   = errors.New("another source currently owns audio output")
)

// State captures the managed BlueZ adapter policy state.
type State struct {
	Adapter      string `json:"adapter"`
	Powered      bool   `json:"powered"`
	Connectable  bool   `json:"connectable"`
	Pairable     bool   `json:"pairable"`
	Discoverable bool   `json:"discoverable"`
	ActivePeer   string `json:"active_peer,omitempty"`
}

// CommandRunner executes BlueZ/btmgmt operations against the host adapter.
type CommandRunner interface {
	SetPower(ctx context.Context, adapter string, on bool) error
	SetConnectable(ctx context.Context, adapter string, on bool) error
	SetPairable(ctx context.Context, adapter string, on bool) error
	SetDiscoverable(ctx context.Context, adapter string, on bool) error
	DisconnectPeer(ctx context.Context, adapter, mac string) error
}

// BtmgmtRunner drives BlueZ 5.x via btmgmt on the target Linux host (/fw or /lsync).
type BtmgmtRunner struct{}

func (BtmgmtRunner) run(ctx context.Context, adapter string, args ...string) error {
	full := append([]string{"--index", adapter}, args...)
	cmd := exec.CommandContext(ctx, "btmgmt", full...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("btmgmt %v failed: %w (%s)", args, err, string(out))
	}
	return nil
}

func (r BtmgmtRunner) SetPower(ctx context.Context, adapter string, on bool) error {
	return r.run(ctx, adapter, "power", boolArg(on))
}

func (r BtmgmtRunner) SetConnectable(ctx context.Context, adapter string, on bool) error {
	return r.run(ctx, adapter, "connectable", boolArg(on))
}

func (r BtmgmtRunner) SetPairable(ctx context.Context, adapter string, on bool) error {
	return r.run(ctx, adapter, "pairable", boolArg(on))
}

func (r BtmgmtRunner) SetDiscoverable(ctx context.Context, adapter string, on bool) error {
	return r.run(ctx, adapter, "discov", boolArg(on))
}

func (r BtmgmtRunner) DisconnectPeer(ctx context.Context, adapter, mac string) error {
	return r.run(ctx, adapter, "disconnect", mac)
}

func boolArg(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// Controller coordinates BlueZ 5.x adapter state with speakerd source policies.
type Controller struct {
	mu     sync.Mutex
	runner CommandRunner
	state  State
}

// NewController creates a BlueZ 5.x controller for the named HCI adapter (default "hci0").
// By default, guest pairing and discoverability are disabled while connectable remains on
// so previously paired devices can still reconnect when allowed.
func NewController(adapter string, runner CommandRunner) (*Controller, error) {
	if runner == nil {
		return nil, ErrUnavailable
	}
	if adapter == "" {
		adapter = "hci0"
	}
	return &Controller{
		runner: runner,
		state: State{
			Adapter:     adapter,
			Powered:     false,
			Connectable: true,
			Pairable:    false,
		},
	}, nil
}

// State returns a snapshot of the current Bluetooth adapter policy state.
func (c *Controller) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// ApplyAvailability enables or disables the Bluetooth adapter while preserving
// the current guest-pairing lock (Pairable=false keeps paired devices connectable).
func (c *Controller) ApplyAvailability(ctx context.Context, available bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !available {
		if c.state.ActivePeer != "" {
			_ = c.runner.DisconnectPeer(ctx, c.state.Adapter, c.state.ActivePeer)
			c.state.ActivePeer = ""
		}
		if err := c.runner.SetPower(ctx, c.state.Adapter, false); err != nil {
			return err
		}
		c.state.Powered = false
		return nil
	}

	if err := c.runner.SetPower(ctx, c.state.Adapter, true); err != nil {
		return err
	}
	c.state.Powered = true
	if err := c.runner.SetConnectable(ctx, c.state.Adapter, true); err != nil {
		return err
	}
	c.state.Connectable = true
	if err := c.runner.SetPairable(ctx, c.state.Adapter, c.state.Pairable); err != nil {
		return err
	}
	if err := c.runner.SetDiscoverable(ctx, c.state.Adapter, c.state.Discoverable); err != nil {
		return err
	}
	return nil
}

// SetGuestPairing toggles whether new devices can pair (Pairable & Discoverable),
// without breaking already-paired devices when turned off.
func (c *Controller) SetGuestPairing(ctx context.Context, allow bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.state.Pairable = allow
	c.state.Discoverable = allow
	if !c.state.Powered {
		return nil
	}
	if err := c.runner.SetPairable(ctx, c.state.Adapter, allow); err != nil {
		return err
	}
	return c.runner.SetDiscoverable(ctx, c.state.Adapter, allow)
}

// HandleIncomingConnection enforces speakerd lease arbitration so an already-paired
// phone walking into range cannot steal output from an active AirPlay/Cast session.
func (c *Controller) HandleIncomingConnection(ctx context.Context, peerMAC string, otherSourceActive bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.state.Powered || otherSourceActive {
		_ = c.runner.DisconnectPeer(ctx, c.state.Adapter, peerMAC)
		return ErrLeaseBusy
	}
	c.state.ActivePeer = peerMAC
	return nil
}
