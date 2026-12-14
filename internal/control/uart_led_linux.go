//go:build linux

package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"speakerplatform/internal/indicator"
	"speakerplatform/internal/legacy"
)

// NewLEDActuator returns an indicator.Actuator backed by the speaker's UART MCU
// bridge when backend is a *UARTBridge, or nil otherwise.
func NewLEDActuator(backend Backend) indicator.Actuator {
	ub, ok := backend.(*UARTBridge)
	if !ok || ub == nil {
		return nil
	}
	return NewUARTLEDActuator(ub)
}

// UARTLEDActuator drives the MCU LED override protocol (Mailbox 0x0070, command 0x30)
// over an exclusive *UARTBridge.
type UARTLEDActuator struct {
	b       *UARTBridge
	mu      sync.Mutex
	lastSeq uint16
	quietTX atomic.Bool
}

const subSetQuietTX byte = 0x06

func NewUARTLEDActuator(b *UARTBridge) *UARTLEDActuator {
	return &UARTLEDActuator{b: b}
}

// EnableQuietTX probes the MCU for SUB_SET_QUIET_TX (0x06) support and enables
// suppression of non-essential MCU UART2 TX replies (LED Set ACKs, wake/mute/vol
// ACKs, and unsolicited BT status) while keeping EQ readbacks and physical button
// events active. Safe no-op on MCUs without the QUIET_TX patch.
func (a *UARTLEDActuator) EnableQuietTX(ctx context.Context) bool {
	req := []byte{0x00, 0x04, 0x00, indicator.LEDCommandID, subSetQuietTX, 0x01}
	rep, err := a.exchange(ctx, req, subSetQuietTX)
	if err != nil || len(rep) < 6 || rep[4] != subSetQuietTX || rep[5] != 0x01 {
		return false
	}
	a.quietTX.Store(true)
	fmt.Fprintf(os.Stderr, "%s mcu quiet_tx enabled (routine UART RX suppressed)\n", time.Now().Format("2006/01/02 15:04:05"))
	return true
}

func (a *UARTLEDActuator) Capability(ctx context.Context) (indicator.Capability, error) {
	rep, err := a.exchange(ctx, indicator.EncodeCapabilityRequest(), indicator.SubCapability)
	if err != nil {
		return indicator.Capability{}, err
	}
	return indicator.DecodeCapabilityReply(rep)
}

func (a *UARTLEDActuator) Apply(ctx context.Context, o indicator.Override) error {
	req, err := indicator.EncodeSetRequest(o)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.lastSeq = o.Sequence
	a.mu.Unlock()
	if a.quietTX.Load() {
		return a.sendFireAndForget(req)
	}
	rep, err := a.exchange(ctx, req, indicator.SubSet)
	if err != nil {
		return err
	}
	parsed, err := indicator.DecodeSetReply(rep, o.Sequence)
	if err != nil {
		return err
	}
	if !parsed.Accepted {
		return indicator.ErrRejected
	}
	return nil
}

func (a *UARTLEDActuator) sendFireAndForget(req []byte) error {
	if a == nil || a.b == nil {
		return errors.New("UART bridge unavailable")
	}
	a.b.mu.Lock()
	defer a.b.mu.Unlock()
	if a.b.port == nil || a.b.closed.Load() {
		return errors.New("UART port is closed")
	}
	frame := encodeOuterCommand(legacy.OuterSettingsMailbox, 0, req)
	if err := a.b.port.WriteAll(frame, 150*time.Millisecond); err != nil {
		return fmt.Errorf("write LED frame: %w", err)
	}
	return nil
}

func (a *UARTLEDActuator) Release(ctx context.Context) error {
	a.mu.Lock()
	a.lastSeq++
	seq := a.lastSeq
	a.mu.Unlock()
	rep, err := a.exchange(ctx, indicator.EncodeReleaseRequest(seq), indicator.SubRelease)
	if err != nil {
		return err
	}
	return indicator.DecodeReleaseReply(rep, seq)
}

func (a *UARTLEDActuator) exchange(ctx context.Context, req []byte, expectedSub byte) ([]byte, error) {
	if a == nil || a.b == nil {
		return nil, errors.New("UART bridge unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	deadline, hasDeadline := ctx.Deadline()
	maxDeadline := time.Now().Add(250 * time.Millisecond)
	if !hasDeadline || maxDeadline.Before(deadline) {
		deadline = maxDeadline
	}

	a.b.mu.Lock()
	defer a.b.mu.Unlock()
	if a.b.port == nil || a.b.closed.Load() {
		return nil, errors.New("UART port is closed")
	}

	a.b.port.Drain()
	frame := encodeOuterCommand(legacy.OuterSettingsMailbox, 0, req)
	if err := a.b.port.WriteAll(frame, 150*time.Millisecond); err != nil {
		return nil, fmt.Errorf("write LED frame: %w", err)
	}

	stream := a.b.port.NewExchangeStream()
	defer stream.Close()
	_ = stream.SetDeadline(deadline)

	var buf [64]byte
	var pending []byte
	for time.Now().Before(deadline) {
		n, readErr := stream.Read(buf[:])
		if n > 0 {
			pending = append(pending, buf[:n]...)
			if len(pending) > 256 {
				pending = append([]byte(nil), pending[len(pending)-256:]...)
			}
			for len(pending) >= 10 {
				mailbox, payload, rest, ok, needMore := parseUnsolicitedOuterFrame(pending)
				pending = rest
				if needMore {
					break
				}
				if !ok {
					continue
				}
				if mailbox == legacy.OuterSettingsMailbox &&
					len(payload) >= 5 &&
					payload[3] == indicator.LEDCommandID &&
					payload[4] == expectedSub {
					return payload, nil
				}
			}
		}
		if readErr != nil {
			break
		}
	}
	return nil, errors.New("LED command timed out awaiting MCU reply")
}
