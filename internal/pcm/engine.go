// Package pcm gates framed PCM and explicit output release for one cooperating
// owner. Accepted samples are not proof of playback, timing or physical output.
package pcm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"sync"
	"time"
)

var (
	ErrInput    = errors.New("invalid PCM request")
	ErrBusy     = errors.New("PCM command queue is full")
	ErrStale    = errors.New("PCM session is not current")
	ErrState    = errors.New("PCM lifecycle does not permit this operation")
	ErrUnknown  = errors.New("PCM output state is unknown")
	ErrEvidence = errors.New("PCM reply does not prove the requested effect")
	ErrClosed   = errors.New("PCM engine is closed")
)

type Encoding uint16

const (
	S16LE Encoding = 1
	S24LE Encoding = 2
	S32LE Encoding = 3
)

type Format struct {
	Rate     uint32   `json:"rate"`
	Channels uint16   `json:"channels"`
	Encoding Encoding `json:"encoding"`
}

func (f Format) FrameBytes() int {
	width := 0
	switch f.Encoding {
	case S16LE:
		width = 2
	case S24LE:
		width = 3
	case S32LE:
		width = 4
	}
	if f.Channels < 1 || f.Channels > 8 {
		return 0
	}
	switch f.Rate {
	case 8000, 16000, 22050, 32000, 44100, 48000, 88200, 96000, 176400, 192000:
	default:
		return 0
	}
	return int(f.Channels) * width
}

type Token struct {
	Instance   string `json:"instance"`
	Generation uint64 `json:"generation"`
}
type Operation uint16

const (
	VerifyIdle Operation = 1
	Open       Operation = 2
	Write      Operation = 3
	Release    Operation = 4
)

type Effect uint16

const (
	Accepted Effect = 1
	Idle     Effect = 2
	Released Effect = 3
	Rejected Effect = 4
	Unknown  Effect = 5
)

type Clock uint16

const (
	ClockMonotonicRaw Clock = 1
	ClockMonotonic    Clock = 2
)

// Timing names a same-host clock and the first frame's absolute play time.
// The zero value describes an untimed write.
type Timing struct {
	Clock      Clock
	PlayTimeNS uint64
}

func (t Timing) valid() bool {
	return t == (Timing{}) || (t.PlayTimeNS != 0 && (t.Clock == ClockMonotonicRaw || t.Clock == ClockMonotonic))
}

// Request and Reply are a narrow trusted adapter contract, never management JSON.
// FirstFrame counts complete interleaved frames (one sample per channel).
// Release uses FirstFrame as the final accepted frame count, with no payload.
type Request struct {
	Operation  Operation
	Sequence   uint64
	Token      Token
	Format     Format
	FirstFrame uint64
	Frames     uint32
	Data       []byte
	Timing     Timing
}
type Reply struct {
	Operation  Operation
	Sequence   uint64
	Token      Token
	Format     Format
	FirstFrame uint64
	Frames     uint32
	Effect     Effect
	Timing     Timing
}

// Driver owns one output path. Exchange is serialized by Engine. Close must
// promptly interrupt I/O and may race Exchange; it never proves output release.
// An implementation ignoring both cancellation and Close remains the sole stuck
// worker; no replacement or retry is started behind it.
type Driver interface {
	Exchange(context.Context, Request) (Reply, error)
	Close() error
}
type Limits struct {
	QueueDepth       int
	MaxPacketBytes   int
	OperationTimeout time.Duration
}
type Snapshot struct {
	Token          Token  `json:"token"`
	Revision       uint64 `json:"revision"`
	Phase          string `json:"phase"`
	Format         Format `json:"format"`
	AcceptedFrames uint64 `json:"accepted_frames"`
	ProducerEnded  bool   `json:"producer_ended"`
	OutputReleased bool   `json:"output_released"`
	Reason         string `json:"reason"`
}
type command struct {
	ctx         context.Context
	op          Operation
	token       Token
	format      Format
	data        []byte
	timing      Timing
	end         bool
	dispatched  bool // protected by Engine.mu
	abandoned   bool
	finished    bool
	invalidated bool
	completed   result
	result      chan result
}
type result struct {
	snapshot Snapshot
	err      error
}
type Engine struct {
	mu            sync.Mutex
	driver        Driver
	limits        Limits
	state         Snapshot
	sequence      uint64
	queue         chan *command
	done          chan struct{}
	stop          chan struct{}
	closed        bool
	ingressActive bool
	ingressCancel context.CancelFunc
	current       *command
}

func New(driver Driver, limits Limits) (*Engine, error) {
	if driver == nil {
		return nil, ErrInput
	}
	if limits.QueueDepth == 0 {
		limits.QueueDepth = 4
	}
	if limits.MaxPacketBytes == 0 {
		limits.MaxPacketBytes = 16384
	}
	if limits.OperationTimeout == 0 {
		limits.OperationTimeout = time.Second
	}
	if limits.QueueDepth < 1 || limits.QueueDepth > 16 || limits.MaxPacketBytes < 32 || limits.MaxPacketBytes > 65536 || limits.OperationTimeout < 10*time.Millisecond || limits.OperationTimeout > 30*time.Second {
		return nil, ErrInput
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	e := &Engine{driver: driver, limits: limits, state: Snapshot{Token: Token{Instance: hex.EncodeToString(nonce)}, Phase: "unknown", Reason: "not_observed"}, queue: make(chan *command, limits.QueueDepth), done: make(chan struct{}), stop: make(chan struct{})}
	go e.work()
	return e, nil
}
func (e *Engine) Snapshot() Snapshot { e.mu.Lock(); defer e.mu.Unlock(); return e.state }
func (e *Engine) VerifyIdle(ctx context.Context) (Snapshot, error) {
	return e.call(ctx, &command{op: VerifyIdle})
}
func (e *Engine) Open(ctx context.Context, format Format) (Snapshot, error) {
	if format.FrameBytes() == 0 {
		return e.Snapshot(), ErrInput
	}
	return e.call(ctx, &command{op: Open, format: format})
}
func (e *Engine) Write(ctx context.Context, token Token, data []byte) (Snapshot, error) {
	return e.WriteTimed(ctx, token, data, Timing{})
}

func (e *Engine) WriteTimed(ctx context.Context, token Token, data []byte, timing Timing) (Snapshot, error) {
	if len(data) == 0 || len(data) > e.limits.MaxPacketBytes || !timing.valid() {
		return e.Snapshot(), ErrInput
	}
	// Copy only after a bounded input check. At most queueDepth+one active copy
	// are retained inside the engine, plus each admitted caller's transient copy.
	return e.call(ctx, &command{op: Write, token: token, data: data, timing: timing})
}

// EndProducer is a trusted ingress EOF/stop fence. It forbids further samples;
// it does not assert a remote receiver or a hardware buffer has stopped.
func (e *Engine) EndProducer(ctx context.Context, token Token) (Snapshot, error) {
	return e.call(ctx, &command{token: token, end: true})
}
func (e *Engine) Release(ctx context.Context, token Token) (Snapshot, error) {
	return e.call(ctx, &command{op: Release, token: token})
}
func (e *Engine) call(parent context.Context, c *command) (Snapshot, error) {
	if parent == nil {
		return e.Snapshot(), ErrInput
	}
	ctx, cancel := context.WithTimeout(parent, e.limits.OperationTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return e.Snapshot(), ctx.Err()
	}
	c.ctx = ctx
	c.result = make(chan result, 1)
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return e.Snapshot(), ErrClosed
	}
	// Reserve queue space and copy under the lock so concurrent callers cannot
	// retain an unbounded number of copies while blocked on queue admission.
	if len(e.queue) == cap(e.queue) {
		e.mu.Unlock()
		return e.Snapshot(), ErrBusy
	}
	c.data = append([]byte(nil), c.data...)
	e.queue <- c
	e.mu.Unlock()
	select {
	case r := <-c.result:
		return r.snapshot, r.err
	case <-ctx.Done():
		e.mu.Lock()
		if c.finished {
			r := c.completed
			e.mu.Unlock()
			return r.snapshot, r.err
		}
		c.abandoned = true
		if c.dispatched {
			e.unknown("operation_cancelled")
		}
		snapshot := e.state
		e.mu.Unlock()
		return snapshot, ctx.Err()
	case <-e.stop:
		return e.Snapshot(), ErrClosed
	}
}
func (e *Engine) unknown(reason string) {
	e.state.Phase = "unknown"
	e.state.OutputReleased = false
	e.state.Reason = reason
	e.state.Revision++
}
func (e *Engine) prepare(c *command) (Request, error) {
	if e.closed {
		return Request{}, ErrClosed
	}
	if c.ctx.Err() != nil || c.abandoned {
		return Request{}, c.ctx.Err()
	}
	if e.sequence == math.MaxUint64 {
		return Request{}, ErrState
	}
	if c.op == Open {
		if e.state.Phase != "idle" || !e.state.OutputReleased {
			return Request{}, ErrUnknown
		}
		if e.state.Token.Generation == math.MaxUint64 {
			return Request{}, ErrState
		}
		e.state.Token.Generation++
		e.state.Format = c.format
		e.state.AcceptedFrames = 0
		e.state.ProducerEnded = false
		e.state.OutputReleased = false
		e.state.Phase = "opening"
		e.state.Reason = "open_pending"
		e.state.Revision++
	} else if c.op == VerifyIdle {
		// VerifyIdle is read-only and must not interrupt a live producer/session.
		if e.state.Phase != "idle" && e.state.Phase != "unknown" {
			return Request{}, ErrState
		}
	} else {
		if c.token != e.state.Token {
			return Request{}, ErrStale
		}
		if e.state.Phase != "streaming" {
			return Request{}, ErrUnknown
		}
		if c.end {
			if e.state.ProducerEnded {
				return Request{}, ErrState
			}
			e.state.ProducerEnded = true
			e.state.Reason = "producer_ended"
			e.state.Revision++
			return Request{}, nil
		}
		if c.op == Write {
			bytes := e.state.Format.FrameBytes()
			if e.state.ProducerEnded {
				return Request{}, ErrState
			}
			if bytes == 0 || len(c.data)%bytes != 0 || len(c.data)/bytes > 4096 {
				return Request{}, ErrInput
			}
			if uint64(len(c.data)/bytes) > math.MaxUint64-e.state.AcceptedFrames {
				return Request{}, ErrState
			}
		} else if c.op == Release {
			if !e.state.ProducerEnded {
				return Request{}, ErrState
			}
			e.state.Phase = "releasing"
			e.state.Reason = "drain_release_pending"
			e.state.Revision++
		} else {
			return Request{}, ErrInput
		}
	}
	e.sequence++
	r := Request{Operation: c.op, Sequence: e.sequence, Token: e.state.Token, Format: e.state.Format, FirstFrame: e.state.AcceptedFrames, Data: c.data, Timing: c.timing}
	if c.op == VerifyIdle {
		r.Format = Format{}
		r.FirstFrame = 0
	}
	if c.op == Write {
		r.Frames = uint32(len(c.data) / r.Format.FrameBytes())
	}
	c.dispatched = true
	e.current = c
	return r, nil
}
func matches(r Request, p Reply) bool {
	return p.Operation == r.Operation && p.Sequence == r.Sequence && p.Token == r.Token && p.Format == r.Format && p.FirstFrame == r.FirstFrame && p.Frames == r.Frames && p.Timing == r.Timing
}
func (e *Engine) complete(c *command, r Request, p Reply, err error) error {
	if e.closed {
		e.unknown("engine_closed")
		return ErrClosed
	}
	if c.abandoned || c.ctx.Err() != nil {
		e.unknown("late_or_cancelled_reply")
		return c.ctx.Err()
	}
	if c.invalidated {
		e.unknown("producer_fenced_during_operation")
		return ErrUnknown
	}
	if err != nil {
		e.unknown("driver_error")
		return err
	}
	if !matches(r, p) {
		e.unknown("reply_correlation_failed")
		return ErrEvidence
	}
	want := Accepted
	switch r.Operation {
	case VerifyIdle:
		want = Idle
	case Release:
		want = Released
	}
	if p.Effect != want {
		e.unknown("effect_not_verified")
		return ErrEvidence
	}
	switch r.Operation {
	case VerifyIdle:
		e.state.Phase = "idle"
		e.state.OutputReleased = true
		e.state.ProducerEnded = true
		e.state.Reason = "idle_verified"
	case Open:
		e.state.Phase = "streaming"
		e.state.Reason = "adapter_opened"
	case Write:
		e.state.AcceptedFrames += uint64(r.Frames)
		e.state.Reason = "frames_accepted"
	case Release:
		e.state.Phase = "idle"
		e.state.OutputReleased = true
		e.state.Reason = "drained_and_released"
	}
	e.state.Revision++
	return nil
}
func (e *Engine) work() {
	defer close(e.done)
	for {
		select {
		case <-e.stop:
			return
		case c := <-e.queue:
			e.mu.Lock()
			r, err := e.prepare(c)
			if err != nil || c.end {
				out := result{e.state, err}
				c.finished = true
				c.completed = out
				e.mu.Unlock()
				c.result <- out
				continue
			}
			e.mu.Unlock()
			p, err := exchange(e.driver, c.ctx, r)
			e.mu.Lock()
			err = e.complete(c, r, p, err)
			e.current = nil
			out := result{e.state, err}
			c.finished = true
			c.completed = out
			e.mu.Unlock()
			c.result <- out
		}
	}
}
func exchange(driver Driver, ctx context.Context, r Request) (p Reply, err error) {
	defer func() {
		if recover() != nil {
			err = ErrEvidence
		}
	}()
	return driver.Exchange(ctx, r)
}

// Close fences admission and interrupts driver I/O; it does not claim drain or
// release. No new worker is started if an uncooperative driver remains stuck.
func (e *Engine) Close(ctx context.Context) error {
	if ctx == nil {
		return ErrInput
	}
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		if e.ingressCancel != nil {
			e.ingressCancel()
		}
		e.unknown("engine_closed")
		close(e.stop)
		go func() { defer func() { _ = recover() }(); _ = e.driver.Close() }()
	}
	e.mu.Unlock()
	select {
	case <-e.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Done returns a channel that is closed when the engine worker loop exits.
func (e *Engine) Done() <-chan struct{} {
	return e.done
}
