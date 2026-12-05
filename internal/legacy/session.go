package legacy

import (
	"errors"
	"sync"
	"time"
)

var (
	ErrSessionSealed = errors.New("session exhausted; no further exchange is allowed")
	ErrTicket        = errors.New("reply does not belong to the active local exchange")
	ErrReplyDeadline = errors.New("reply deadline elapsed; outcome remains unknown")
	ErrAmbiguous     = errors.New("ambiguous or invalid reply; outcome remains unknown")
)

// Ticket fences queued callbacks locally. These identifiers are NOT on the V2
// wire and cannot prove that the MCU generated a reply for the current command.
type Ticket struct {
	Generation uint64
	Sequence   uint64
}

type ReadbackCandidate struct {
	Field            string `json:"field"`
	Value            int    `json:"value"`
	Generation       uint64 `json:"generation"`
	Evidence         string `json:"evidence"`
	CommandConfirmed bool   `json:"command_confirmed"`
}

// Session is an offline, single-exchange guard around the inner or outer stream
// decoder. Completion, timeout, cancellation or corruption seals it permanently.
// Creating a new Session fences local callbacks only; a reconnect does not flush
// the MCU or prove causality. See docs/BRIDGE-CONTRACT.md before adding a
// physical owner. No transport, write, reset, retry or command confirmation is
// implemented here.
type Session struct {
	mu           sync.Mutex
	generation   uint64
	outer        bool
	active       bool
	sealed       bool
	field        string
	deadline     time.Time
	decoder      Decoder
	outerDecoder OuterDecoder
}

func NewSession(generation uint64) (*Session, error) {
	if generation == 0 {
		return nil, errors.New("nonzero local generation required")
	}
	return &Session{generation: generation}, nil
}

// NewOuterSession constructs a single-exchange guard that decodes 10-byte outer
// UART envelopes (`0xAAAA`, Mailbox 112, CRC-16/XMODEM) before validating the
// inner 6-byte getter readback. Like NewSession, it never claims causal command
// confirmation.
func NewOuterSession(generation uint64) (*Session, error) {
	if generation == 0 {
		return nil, errors.New("nonzero local generation required")
	}
	return &Session{generation: generation, outer: true}, nil
}

// NewStockMCUSession rehearses the archived MCU's directional reply format.
// Field matching remains mandatory and the reply has no checksum evidence.
func NewStockMCUSession(generation uint64) (*Session, error) {
	s, err := NewOuterSession(generation)
	if err != nil {
		return nil, err
	}
	s.outerDecoder.stockMCUReply = true
	return s, nil
}

// Begin arms one expected getter readback. The caller uses a monotonic clock and
// must not call this a dispatch receipt: no bytes are written by this package.
func (s *Session) Begin(field string, deadline, now time.Time) (Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed || s.active {
		return Ticket{}, ErrSessionSealed
	}
	if _, err := Getter(field); err != nil {
		return Ticket{}, err
	}
	if !now.Before(deadline) || deadline.Sub(now) > 5*time.Second {
		return Ticket{}, errors.New("deadline must be in the next five seconds")
	}
	s.field, s.deadline, s.active = field, deadline, true
	return Ticket{Generation: s.generation, Sequence: 1}, nil
}

func (s *Session) matches(t Ticket) bool {
	return s.active && t.Generation == s.generation && t.Sequence == 1
}

func (s *Session) seal() {
	s.sealed, s.active = true, false
	s.decoder.Reset()
	s.outerDecoder.Reset()
}

// Feed returns a field-matched observation, never a command confirmation. Wrong
// local tickets are discarded without touching the active decoder. All bytes in
// a callback must come from that ticket's owner; relabeling old bytes is unsafe.
func (s *Session) Feed(t Ticket, data []byte, now time.Time) (*ReadbackCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.matches(t) {
		return nil, ErrTicket
	}
	if !now.Before(s.deadline) {
		s.seal()
		return nil, ErrReplyDeadline
	}
	if s.outer {
		frames, err := s.outerDecoder.Feed(data)
		if err != nil {
			s.seal()
			return nil, ErrAmbiguous
		}
		if len(frames) == 0 {
			return nil, nil
		}
		if len(frames) != 1 || s.outerDecoder.Pending() != 0 {
			s.seal()
			return nil, ErrAmbiguous
		}
		value, err := ParseOuterReadback(s.field, frames[0])
		s.seal()
		if err != nil {
			return nil, ErrAmbiguous
		}
		evidence := "outer_crc_and_field_match"
		if s.outerDecoder.stockMCUReply {
			evidence = "outer_zero_crc_field_match"
		}
		return &ReadbackCandidate{
			Field:            s.field,
			Value:            value,
			Generation:       s.generation,
			Evidence:         evidence,
			CommandConfirmed: false,
		}, nil
	}
	frames, err := s.decoder.Feed(data)
	if err != nil {
		s.seal()
		return nil, ErrAmbiguous
	}
	if len(frames) == 0 {
		return nil, nil
	}
	// A second complete or partial frame is ambiguous. Do not scan through echoes
	// or unrelated responses and then count a later matching value as success.
	if len(frames) != 1 || len(s.decoder.buffer) != 0 {
		s.seal()
		return nil, ErrAmbiguous
	}
	value, err := ParseReadback(s.field, frames[0])
	s.seal()
	if err != nil {
		return nil, ErrAmbiguous
	}
	return &ReadbackCandidate{Field: s.field, Value: value, Generation: s.generation,
		Evidence: "field_match_only", CommandConfirmed: false}, nil
}

// Abandon seals an uncertain exchange without retrying it. An old callback
// cannot abandon a newer generation's exchange.
func (s *Session) Abandon(t Ticket) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.matches(t) {
		return ErrTicket
	}
	s.seal()
	return nil
}
