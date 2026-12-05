// Package bridge provides trusted-stream fixtures for the future sole hardware
// owner. It has no device/socket opener and is not an enabled control backend.
package bridge

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"speakerplatform/internal/legacy"
)

// Stream must implement bounded, deadline-aware I/O. SetDeadline must be safe
// concurrently with Read/Write and unblock them when its deadline passes (as
// net.Conn does). Close must unblock I/O and be safe concurrently with it.
// An io.Reader/io.Writer without these guarantees is insufficient.
// Run takes ownership and closes the stream, even on success: a
// completed legacy exchange provides no barrier against future delayed bytes.
type Stream interface {
	io.Reader
	io.Writer
	io.Closer
	SetDeadline(time.Time) error
}

type Outcome string

// ContractVersion is an internal Go result contract, independent of HTTP v1.
const ContractVersion = 1

type Evidence string

const (
	NoObservation  Evidence = "no_observation"
	FieldMatchOnly Evidence = "field_match_only"
)

const (
	InnerFieldMatchProvenance    = "legacy_field_match_only"
	OuterCRCFieldMatchProvenance = "legacy_outer_crc_field_match_only"
	StockMCUFieldMatchProvenance = "legacy_outer_zero_crc_field_match_only"
)

const (
	NotDispatched  Outcome = "not_dispatched"
	OutcomeUnknown Outcome = "outcome_unknown"
)

// Dispatch describes transport acceptance, never MCU receipt or execution.
// Possible becomes true BEFORE invoking Write, even if Write returns (0, err).
type Dispatch struct {
	ExpectedBytes int
	WrittenBytes  int
	WriteCalls    int
	Possible      bool
	Complete      bool
}

type Observation struct {
	Field      string
	Value      int
	Ticket     legacy.Ticket
	ReceivedAt time.Time
	Provenance string
}

// Result keeps transport progress and field evidence separate. There is no
// legacy command-confirmed outcome. A matching value remains OutcomeUnknown;
// relabeled old wire bytes are indistinguishable from a new response.
// Code is an allowlisted diagnostic; raw transport errors/bytes are not exported.
type Result struct {
	ContractVersion int
	Outcome         Outcome
	Evidence        Evidence
	Code            string
	Ticket          legacy.Ticket
	Dispatch        Dispatch
	Observation     *Observation
	FinishedAt      time.Time
}

// Exchange can be run once. This prevents accidental resend of uncertain work;
// the future actor must also allocate generations monotonically and include its
// boot ID when persisting results. This object does not establish process-wide
// ownership, generation uniqueness, or a cross-process hardware lock.
type Exchange struct {
	mu         sync.Mutex
	used       bool
	provenance string
	field      string
	setter     []byte
	getter     []byte
	session    *legacy.Session
	deadline   time.Time
}

func New(generation uint64, field string, value int, deadline time.Time) (*Exchange, error) {
	setter, err := legacy.Setter(field, value)
	if err != nil {
		return nil, err
	}
	getter, err := legacy.Getter(field)
	if err != nil {
		return nil, err
	}
	session, err := legacy.NewSession(generation)
	if err != nil {
		return nil, err
	}
	return &Exchange{provenance: InnerFieldMatchProvenance, field: field, setter: setter, getter: getter, session: session, deadline: deadline}, nil
}

// NewOuter constructs a single-use Exchange that wraps the allowlisted inner
// setter and getter in the 10-byte Mailbox 112 outer UART envelope with
// CRC-16/XMODEM verification on both outbound frames and the inbound readback.
// Like New, it never claims causal command confirmation.
func NewOuter(generation uint64, field string, value int, deadline time.Time) (*Exchange, error) {
	return newOuter(generation, field, value, deadline, false)
}

// NewStockMCU keeps CRC-framed requests and rehearses zero-CRC settings
// replies from the archived MCU. It returns only field observations.
func NewStockMCU(generation uint64, field string, value int, deadline time.Time) (*Exchange, error) {
	return newOuter(generation, field, value, deadline, true)
}

func newOuter(generation uint64, field string, value int, deadline time.Time, stockMCUReply bool) (*Exchange, error) {
	setter, err := legacy.OuterSetter(field, value)
	if err != nil {
		return nil, err
	}
	getter, err := legacy.OuterGetter(field)
	if err != nil {
		return nil, err
	}
	newSession, provenance := legacy.NewOuterSession, OuterCRCFieldMatchProvenance
	if stockMCUReply {
		newSession, provenance = legacy.NewStockMCUSession, StockMCUFieldMatchProvenance
	}
	session, err := newSession(generation)
	if err != nil {
		return nil, err
	}
	return &Exchange{provenance: provenance, field: field, setter: setter, getter: getter, session: session, deadline: deadline}, nil
}

// Run writes a validated setter then getter using remaining slices and one
// absolute deadline, then obtains at most one field observation.
// Only the owner calls Run; a second/concurrent call is rejected before I/O.
func (e *Exchange) Run(ctx context.Context, stream Stream) (result Result) {
	result.ContractVersion, result.Evidence = ContractVersion, NoObservation
	result.Outcome, result.Code = NotDispatched, "not_started"
	result.Dispatch.ExpectedBytes = len(e.setter) + len(e.getter)
	defer func() { result.FinishedAt = time.Now().UTC() }()
	e.mu.Lock()
	if e.used {
		e.mu.Unlock()
		result.Code = "exchange_used"
		return
	}
	e.used = true
	e.mu.Unlock()
	if ctx == nil || stream == nil {
		result.Code = "invalid_argument"
		return
	}
	var closeOnce sync.Once
	closeStream := func() { closeOnce.Do(func() { _ = stream.Close() }) }
	defer closeStream()
	deadline := e.deadline
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if ctx.Err() != nil || !time.Now().Before(deadline) {
		result.Code = "cancelled_or_expired"
		return
	}
	ticket, err := e.session.Begin(e.field, deadline, time.Now())
	if err != nil {
		result.Code = "invalid_deadline"
		return
	}
	result.Ticket = ticket
	defer e.session.Abandon(ticket)
	if stream.SetDeadline(deadline) != nil {
		result.Code = "deadline_setup_failed"
		return
	}
	// Cancellation interrupts blocked I/O. Join the callback before returning so
	// it cannot mutate a stream after the caller has disposed of this exchange.
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(done); closeStream() })
	defer func() {
		if !stop() {
			<-done
		}
	}()
	for idx, frame := range [][]byte{e.setter, e.getter} {
		if idx > 0 && time.Until(deadline) > 200*time.Millisecond {
			time.Sleep(25 * time.Millisecond)
		}
		for offset := 0; offset < len(frame); {
			if ctx.Err() != nil || !time.Now().Before(deadline) {
				result.Code = "cancelled_or_expired"
				return
			}
			result.Outcome = OutcomeUnknown
			result.Dispatch.Possible = true
			result.Dispatch.WriteCalls++
			n, writeErr := stream.Write(frame[offset:])
			if n < 0 || n > len(frame)-offset {
				result.Code = "invalid_write_count"
				return
			}
			result.Dispatch.WrittenBytes += n
			offset += n
			result.Dispatch.Complete = result.Dispatch.WrittenBytes == result.Dispatch.ExpectedBytes
			// Even (len(p), err) stops; never replay or send the next frame after
			// a failed write. (0, nil) is also terminal to avoid a busy loop.
			if writeErr != nil || n == 0 {
				result.Code = "write_failed"
				return
			}
		}
	}
	buffer := make([]byte, 512)
	for reads, total := 0, 0; reads < 4096; reads++ {
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			result.Code = "cancelled_or_expired"
			return
		}
		n, readErr := stream.Read(buffer)
		now := time.Now()
		if n < 0 || n > len(buffer) {
			result.Code = "invalid_read_count"
			return
		}
		if ctx.Err() != nil || !now.Before(deadline) {
			result.Code = "cancelled_or_expired"
			return
		}
		total += n
		if total > 4096 {
			result.Code = "read_budget_exceeded"
			return
		}
		if n > 0 {
			candidate, feedErr := e.session.Feed(ticket, buffer[:n], now)
			if feedErr != nil {
				result.Code = "ambiguous_reply"
				return
			}
			if candidate != nil {
				result.Evidence = FieldMatchOnly
				result.Observation = &Observation{Field: candidate.Field, Value: candidate.Value,
					Ticket: ticket, ReceivedAt: now.UTC(), Provenance: e.provenance}
				result.Code = "field_observed_without_causality"
				return
			}
		}
		if readErr != nil || n == 0 {
			result.Code = "read_failed"
			if errors.Is(readErr, io.EOF) {
				result.Code = "stream_ended"
			}
			return
		}
	}
	result.Code = "read_budget_exceeded"
	return
}
