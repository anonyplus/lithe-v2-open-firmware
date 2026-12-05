package indicator

import (
	"context"
	"errors"
	"time"
)

const (
	// MinLease keeps a crashed host from leaving the LED latched for a long
	// time; MaxLease caps finite leases. PersistentLease (0xFFFF ms) instructs
	// the patched MCU to hold the colour until the next Set/Release/fault/boot
	// so steady states require zero periodic UART polling.
	MinLease        = 250 * time.Millisecond
	MaxLease        = 10 * time.Second
	PersistentLease = 0xFFFF * time.Millisecond
	MaxLevel        = 100
)

// Override is a leased request for the MCU to drive the status LED directly.
// The lease is enforced on the MCU: losing Linux, SSH or the network must not
// leave a forced colour latched.
type Override struct {
	Levels   Levels
	Lease    time.Duration
	Sequence uint16
}

func (o Override) Validate() error {
	if o.Lease != PersistentLease && (o.Lease < MinLease || o.Lease > MaxLease) {
		return errors.New("override lease out of range")
	}
	for _, level := range o.Levels {
		if level > MaxLevel {
			return errors.New("override level above maximum")
		}
	}
	return nil
}

// Capability is what the MCU reports about its LED actuator. The installed
// application reports nothing because no such command exists there; a zero
// Capability therefore means "unsupported", never "assume defaults".
type Capability struct {
	Version  string
	Channels int
	MaxLevel uint8
	MaxLease time.Duration
}

// Supports gates an override on a reported capability. A missing or older
// report refuses the request instead of guessing a wire format.
func (c Capability) Supports(o Override) bool {
	if c.Version == "" || c.Channels != len(o.Levels) {
		return false
	}
	if c.MaxLevel == 0 || c.MaxLevel > MaxLevel {
		return false
	}
	if o.Lease != PersistentLease && o.Lease > c.MaxLease {
		return false
	}
	for _, level := range o.Levels {
		if level > c.MaxLevel {
			return false
		}
	}
	return true
}

// Actuator carries overrides to the MCU. No implementation ships until the MCU
// answers a capability query with a verified, versioned command; a transport
// that silently no-ops would be worse than none.
type Actuator interface {
	Capability(ctx context.Context) (Capability, error)
	Apply(ctx context.Context, o Override) error
	Release(ctx context.Context) error
}
