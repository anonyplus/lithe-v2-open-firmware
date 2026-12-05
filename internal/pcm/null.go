// Package pcm provides audio buffering, rate control, pipeline DSP, and output driver abstraction.
package pcm

import (
	"context"
	"sync"
)

// DefaultMaxRetainedBytes is the default buffer limit for test inspection (64 KiB).
// This bounds memory usage while allowing unit tests to verify recently written frames.
const DefaultMaxRetainedBytes = 64 * 1024

// NullDriver provides an in-memory PCM sink for tests, rehearsals, and development
// without requiring an ALSA sound card or physical DAC.
// Retention is strictly bounded to prevent unbounded memory growth during continuous playback.
type NullDriver struct {
	mu          sync.Mutex
	active      bool
	bytes       []byte
	timing      Timing
	firstFrame  uint64
	maxRetained int
	totalBytes  uint64
}

// NewNullDriver creates a new in-memory NullDriver with a safe bounded buffer (64 KiB).
func NewNullDriver() *NullDriver {
	return &NullDriver{
		maxRetained: DefaultMaxRetainedBytes,
	}
}

// NewDiscardDriver creates a NullDriver that immediately discards all written PCM bytes
// without memory allocation, suitable for long-running daemon fallback mode.
func NewDiscardDriver() *NullDriver {
	return &NullDriver{
		maxRetained: 0,
	}
}

// SetMaxRetained configures the maximum number of recent PCM bytes retained in memory.
// Set to 0 to discard all bytes.
func (d *NullDriver) SetMaxRetained(limit int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.maxRetained = limit
	if limit <= 0 {
		d.bytes = nil
	} else if len(d.bytes) > limit {
		d.bytes = append([]byte(nil), d.bytes[len(d.bytes)-limit:]...)
	}
}

// Exchange implements the Driver interface.
func (d *NullDriver) Exchange(_ context.Context, r Request) (Reply, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	effect := Accepted
	switch r.Operation {
	case VerifyIdle:
		if d.active {
			effect = Unknown
		} else {
			effect = Idle
		}
	case Open:
		d.active = true
	case Write:
		d.totalBytes += uint64(len(r.Data))
		if d.maxRetained > 0 && len(r.Data) > 0 {
			if len(r.Data) >= d.maxRetained {
				d.bytes = append([]byte(nil), r.Data[len(r.Data)-d.maxRetained:]...)
			} else {
				d.bytes = append(d.bytes, r.Data...)
				if len(d.bytes) > d.maxRetained {
					d.bytes = append([]byte(nil), d.bytes[len(d.bytes)-d.maxRetained:]...)
				}
			}
		}
		d.timing = r.Timing
		d.firstFrame = r.FirstFrame
	case Release:
		d.active = false
		effect = Released
	}
	return Reply{
		Operation:  r.Operation,
		Sequence:   r.Sequence,
		Token:      r.Token,
		Format:     r.Format,
		FirstFrame: r.FirstFrame,
		Frames:     r.Frames,
		Timing:     r.Timing,
		Effect:     effect,
	}, nil
}

// Close closes the driver.
func (d *NullDriver) Close() error {
	return nil
}

// Bytes returns a copy of recently accumulated PCM data up to the retained buffer limit.
func (d *NullDriver) Bytes() []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]byte(nil), d.bytes...)
}

// TotalBytes returns the cumulative number of bytes written since inception or reset.
func (d *NullDriver) TotalBytes() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.totalBytes
}

// Reset clears accumulated PCM audio data and resets state.
func (d *NullDriver) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.bytes = nil
	d.active = false
	d.timing = Timing{}
	d.firstFrame = 0
	d.totalBytes = 0
}
