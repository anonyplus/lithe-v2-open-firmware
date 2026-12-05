package bridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/legacy"
)

// All fixtures are self-authored streams carrying sanitized settings bytes.
type fixtureStream struct {
	input        [][]byte
	written      []byte
	writeLimit   int
	writeErr     error
	zeroWrite    bool
	invalidWrite bool
	deadlineErr  bool
	closed       bool
	deadlines    []time.Time
	calls        int
}

func (s *fixtureStream) SetDeadline(d time.Time) error {
	s.deadlines = append(s.deadlines, d)
	if s.deadlineErr {
		return errors.New("fixture failure")
	}
	return nil
}
func (s *fixtureStream) Close() error { s.closed = true; return nil }
func (s *fixtureStream) Write(p []byte) (int, error) {
	s.calls++
	if s.invalidWrite {
		return len(p) + 1, nil
	}
	if s.zeroWrite {
		return 0, s.writeErr
	}
	n := len(p)
	if s.writeLimit > 0 && s.writeLimit < n {
		n = s.writeLimit
	}
	s.written = append(s.written, p[:n]...)
	return n, s.writeErr
}
func (s *fixtureStream) Read(p []byte) (int, error) {
	if len(s.input) == 0 {
		return 0, io.EOF
	}
	chunk := s.input[0]
	s.input = s.input[1:]
	return copy(p, chunk), nil
}
func exchange(t *testing.T, generation uint64) *Exchange {
	t.Helper()
	e, err := New(generation, "treble", 2, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestShortWritesAndFragmentedObservations(t *testing.T) {
	reply := []byte{0, 4, 0, 9, 1, 2}
	setter, _ := legacy.Setter("treble", 2)
	getter, _ := legacy.Getter("treble")
	want := append(setter, getter...)
	for limit := 1; limit <= len(setter); limit++ {
		for split := 1; split < len(reply); split++ {
			s := &fixtureStream{writeLimit: limit, input: [][]byte{reply[:split], reply[split:]}}
			e := exchange(t, 7)
			r := e.Run(context.Background(), s)
			if !bytes.Equal(s.written, want) || !r.Dispatch.Complete || r.Dispatch.WrittenBytes != len(want) || !r.Dispatch.Possible || !s.closed {
				t.Fatalf("limit=%d split=%d dispatch=%+v bytes=%x closed=%v", limit, split, r.Dispatch, s.written, s.closed)
			}
			if len(s.deadlines) != 1 || !s.deadlines[0].Equal(e.deadline) {
				t.Fatal("absolute deadline changed")
			}
			if r.ContractVersion != 1 || r.Evidence != FieldMatchOnly || r.Outcome != OutcomeUnknown || r.Observation == nil || r.Observation.Value != 2 || r.Observation.Ticket.Generation != 7 || r.Observation.ReceivedAt.IsZero() {
				t.Fatalf("field match promoted or lost: %+v", r)
			}
			before := s.calls
			if again := e.Run(context.Background(), s); again.Code != "exchange_used" || s.calls != before {
				t.Fatal("exchange replayed")
			}
		}
	}
}

func TestDispatchUncertainty(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stream   fixtureStream
		possible bool
		bytes    int
		code     string
	}{
		{"deadline setup", fixtureStream{deadlineErr: true}, false, 0, "deadline_setup_failed"},
		{"zero error", fixtureStream{zeroWrite: true, writeErr: io.ErrClosedPipe}, true, 0, "write_failed"},
		{"zero progress", fixtureStream{zeroWrite: true}, true, 0, "write_failed"},
		{"partial error", fixtureStream{writeLimit: 2, writeErr: io.ErrClosedPipe}, true, 2, "write_failed"},
		{"full setter plus error", fixtureStream{writeErr: io.ErrClosedPipe}, true, 6, "write_failed"},
		{"invalid count", fixtureStream{invalidWrite: true}, true, 0, "invalid_write_count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.stream
			r := exchange(t, 1).Run(context.Background(), &s)
			if r.Dispatch.Possible != tc.possible || r.Dispatch.WrittenBytes != tc.bytes || r.Code != tc.code || r.Observation != nil || !s.closed {
				t.Fatalf("%+v", r)
			}
			if tc.possible && r.Outcome != OutcomeUnknown {
				t.Fatal("uncertain dispatch called safe")
			}
			if !tc.possible && r.Outcome != NotDispatched {
				t.Fatal("pre-write failure called dispatched")
			}
			if s.calls > 1 {
				t.Fatal("failed prefix resent")
			}
		})
	}
}

func TestAmbiguousAndMismatchedStreams(t *testing.T) {
	reply := []byte{0, 4, 0, 9, 1, 2}
	echo, _ := legacy.Setter("treble", 2)
	for _, tc := range []struct {
		name        string
		chunks      [][]byte
		observation bool
	}{
		{"missing", nil, false},
		{"partial EOF", [][]byte{reply[:3]}, false},
		{"duplicate", [][]byte{append(append([]byte{}, reply...), reply...)}, false},
		{"trailing partial", [][]byte{append(append([]byte{}, reply...), 0)}, false},
		{"echo", [][]byte{echo}, false},
		{"wrong field", [][]byte{{0, 4, 0, 9, 3, 2}}, false},
		{"invalid value", [][]byte{{0, 4, 0, 9, 1, 7}}, false},
		{"malformed", [][]byte{{255, 255, 0, 0}}, false},
		{"mismatch observation", [][]byte{{0, 4, 0, 9, 1, 3}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := exchange(t, 1).Run(context.Background(), &fixtureStream{input: tc.chunks})
			if r.Outcome != OutcomeUnknown || (r.Observation != nil) != tc.observation {
				t.Fatalf("%+v", r)
			}
		})
	}
	// An old response with the same value and a newly allocated local generation
	// is indistinguishable. It must still never produce command confirmation.
	for _, g := range []uint64{1, 2} {
		r := exchange(t, g).Run(context.Background(), &fixtureStream{input: [][]byte{reply}})
		if r.Outcome != OutcomeUnknown || r.Observation == nil {
			t.Fatalf("%+v", r)
		}
	}
}

func TestCancelledBeforeWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &fixtureStream{}
	r := exchange(t, 1).Run(ctx, s)
	if r.Outcome != NotDispatched || s.calls != 0 || !s.closed {
		t.Fatalf("%+v", r)
	}
}

func TestInputAndDeadlineBounds(t *testing.T) {
	for _, tc := range []struct {
		generation uint64
		field      string
		value      int
	}{
		{0, "treble", 2}, {1, "reset", 0}, {1, "treble", 7},
	} {
		if _, err := New(tc.generation, tc.field, tc.value, time.Now().Add(time.Second)); err == nil {
			t.Fatal("invalid request accepted")
		}
	}
	for _, deadline := range []time.Time{time.Now().Add(-time.Second), time.Now().Add(6 * time.Second)} {
		e, _ := New(1, "treble", 2, deadline)
		s := &fixtureStream{}
		r := e.Run(context.Background(), s)
		if r.Outcome != NotDispatched || r.Evidence != NoObservation || s.calls != 0 || !s.closed {
			t.Fatalf("%+v", r)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	s := &fixtureStream{}
	e := exchange(t, 1)
	r := e.Run(ctx, s)
	want, _ := ctx.Deadline()
	if r.Dispatch.WrittenBytes != 11 || len(s.deadlines) != 1 || !s.deadlines[0].Equal(want) {
		t.Fatal("context deadline not used")
	}
}

type notifiedStream struct {
	net.Conn
	once    sync.Once
	writing chan struct{}
}

func (s *notifiedStream) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.writing) })
	return s.Conn.Write(p)
}

func TestPipeCancellationAndDeadline(t *testing.T) {
	for _, blockWrite := range []bool{false, true} {
		for _, cancelInstead := range []bool{false, true} {
			client, peer := net.Pipe()
			stream := &notifiedStream{Conn: client, writing: make(chan struct{})}
			ctx, cancel := context.WithCancel(context.Background())
			e := exchange(t, 1)
			e.deadline = time.Now().Add(80 * time.Millisecond)
			done := make(chan Result, 1)
			go func() { done <- e.Run(ctx, stream) }()
			<-stream.writing
			if !blockWrite {
				p := make([]byte, 11)
				if _, err := io.ReadFull(peer, p); err != nil {
					t.Fatal(err)
				}
			}
			if cancelInstead {
				cancel()
			}
			select {
			case r := <-done:
				if r.Outcome != OutcomeUnknown || r.Observation != nil {
					t.Fatalf("%+v", r)
				}
			case <-time.After(time.Second):
				t.Fatal("blocked I/O did not stop")
			}
			cancel()
			peer.Close()
		}
	}
}

func TestConcurrentRunHasOneOwner(t *testing.T) {
	e := exchange(t, 1)
	client, peer := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer peer.Close()
	var wg sync.WaitGroup
	results := make(chan Result, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); results <- e.Run(ctx, client) }()
	}
	first := <-results
	if first.Code != "exchange_used" {
		t.Fatalf("%+v", first)
	}
	cancel()
	wg.Wait()
	second := <-results
	if second.Code == "exchange_used" {
		t.Fatal("neither owner ran")
	}
}

func TestOuterExchangeShortWritesAndCRCVerification(t *testing.T) {
	innerReply := []byte{0, 4, 0, 9, 1, 2}
	outerReply, err := legacy.WrapMailbox112(legacy.OuterKindResponse, 1, innerReply)
	if err != nil {
		t.Fatal(err)
	}
	setter, _ := legacy.OuterSetter("treble", 2)
	getter, _ := legacy.OuterGetter("treble")
	want := append(setter, getter...)

	for _, split := range []int{1, 5, 10, 15} {
		s := &fixtureStream{writeLimit: 5, input: [][]byte{outerReply[:split], outerReply[split:]}}
		e, err := NewOuter(9, "treble", 2, time.Now().Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		r := e.Run(context.Background(), s)
		if !bytes.Equal(s.written, want) || !r.Dispatch.Complete || r.Dispatch.WrittenBytes != 31 {
			t.Fatalf("split=%d dispatch=%+v", split, r.Dispatch)
		}
		if r.Outcome != OutcomeUnknown || r.Evidence != FieldMatchOnly || r.Observation == nil ||
			r.Observation.Value != 2 || r.Observation.Provenance != "legacy_outer_crc_field_match_only" {
			t.Fatalf("split=%d unexpected result: %+v", split, r)
		}
	}

	// Corrupting the outer CRC byte must reject the reply as ambiguous while keeping OutcomeUnknown.
	corrupt := append([]byte(nil), outerReply...)
	corrupt[7] ^= 0xFF
	e, err := NewOuter(10, "treble", 2, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	r := e.Run(context.Background(), &fixtureStream{input: [][]byte{corrupt}})
	if r.Outcome != OutcomeUnknown || r.Observation != nil || r.Code != "ambiguous_reply" {
		t.Fatalf("corrupt outer CRC accepted: %+v", r)
	}
}
