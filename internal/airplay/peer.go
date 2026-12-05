package airplay

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"net"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

// AudioTrace describes the local stages of one timed audio request.
type AudioTrace struct {
	DueNS, BeforeWriteNS, AfterWriteNS, BeforeAckNS, AfterAckNS uint64
}

type Config struct {
	TraceClock     func() uint64
	TraceAudio     func(AudioTrace)
	Process        receiver.Token
	Nonce          string
	Format         pcm.Format
	LabNullOutput  bool
	Scheduled      bool
	StartupSilence bool // Suppress verified untimed S16LE priming before clocked PCM.
	CaptureBytes   int
	ProcessExited  func(receiver.Token) bool
}
type Snapshot struct {
	Scope                                                                              string `json:"scope"`
	Hello                                                                              bool   `json:"hello"`
	Clock                                                                              uint16 `json:"clock"`
	Sessions, Stops, Packets, TimedFrames, UntimedFrames, Flushes, Polls, StopRequests uint64
	LastRTP                                                                            uint32 `json:"last_rtp"`
	LastPlayTimeNS                                                                     uint64 `json:"last_play_time_ns"`
	SessionFrames                                                                      uint64 `json:"session_frames"`
	SessionPrimingFrames                                                               uint64 `json:"session_priming_frames,omitempty"`
	SessionHash                                                                        uint64 `json:"session_hash"`
	CaptureBytes                                                                       int    `json:"capture_bytes"`
	Reason                                                                             string `json:"reason"`
}
type selection struct {
	state source.Snapshot
	err   error
}
type nativeSession struct {
	header                                             Header
	handle                                             playback.Handle
	lease                                              source.Ticket
	input                                              *playback.Input
	ready, stopped                                     chan struct{}
	result                                             chan selection
	readySeen, stopSeen, stopRequested, openAckAttempt bool
	frames, priming                                    uint64
	digest                                             hash.Hash64
}
type Peer struct {
	mu                        sync.Mutex
	writeMu                   sync.Mutex
	conn                      net.Conn
	config                    Config
	nonce                     [16]byte
	controller                *playback.Controller
	current                   *nativeSession
	lastSequence, lastSession uint64
	state                     Snapshot
	capture                   []byte
	ready, lost               chan struct{}
	readyOnce, closeOnce      sync.Once
	serving                   atomic.Bool
}

const maxPrimingSeconds = 2

var identifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func New(conn net.Conn, config Config) (*Peer, error) {
	nonce, err := hex.DecodeString(config.Nonce)
	if conn == nil || err != nil || len(nonce) != 16 || !config.LabNullOutput || config.Format.FrameBytes() == 0 || config.CaptureBytes < 0 || config.CaptureBytes > 65536 || !identifier.MatchString(config.Process.ID) || len(config.Process.Instance) != 32 || config.Process.Generation == 0 {
		return nil, ErrState
	}
	if config.StartupSilence && (!config.Scheduled || config.Format.Encoding != pcm.S16LE) {
		return nil, ErrState
	}
	if b, err := hex.DecodeString(config.Process.Instance); err != nil || len(b) != 16 {
		return nil, ErrState
	}
	p := &Peer{conn: conn, config: config, ready: make(chan struct{}), lost: make(chan struct{}), state: Snapshot{Scope: "lab_unscheduled_null", Reason: "not_observed"}}
	if config.StartupSilence {
		p.state.Scope = "lab_timed_pcm"
	} else if config.Scheduled {
		p.state.Scope = "lab_scheduled_null"
	}
	copy(p.nonce[:], nonce)
	return p, nil
}
func (p *Peer) Attach(controller *playback.Controller) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if controller == nil || p.controller != nil || p.serving.Load() || controller.Snapshot().Scope != "lab_candidate" {
		return ErrState
	}
	p.controller = controller
	return nil
}
func (p *Peer) Snapshot() Snapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.state
	s.CaptureBytes = len(p.capture)
	return s
}

// Capture is private bounded test evidence, deliberately excluded from Snapshot.
func (p *Peer) Capture() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.capture...)
}
func (p *Peer) Ready(ctx context.Context) error {
	if ctx == nil {
		return ErrState
	}
	select {
	case <-p.ready:
		select {
		case <-p.lost:
			return ErrState
		default:
			return nil
		}
	case <-p.lost:
		return ErrState
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (p *Peer) Close() error {
	p.closeOnce.Do(func() {
		_ = p.conn.Close()
		close(p.lost)
		p.mu.Lock()
		s := p.current
		c := p.controller
		var lease source.Ticket
		var handle playback.Handle
		if s != nil {
			lease = s.lease
			handle = s.handle
		}
		p.state.Reason = "stream_closed"
		p.mu.Unlock()
		if s != nil && c != nil && lease.Sequence != 0 {
			_ = c.ObserveLost(lease, handle)
		}
	})
	return nil
}
func (p *Peer) Idle(ctx context.Context) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.lost:
		return p.current == nil && p.config.ProcessExited != nil && p.config.ProcessExited(p.config.Process), nil
	default:
	}
	return p.state.Hello && p.current == nil, nil
}
func (p *Peer) Start(ctx context.Context, r playback.StartRequest) (playback.Started, error) {
	p.mu.Lock()
	s := p.current
	if s == nil || s.input != nil || s.handle.Session != r.Session.ID || s.header.Format != r.Format {
		p.mu.Unlock()
		return playback.Started{}, ErrState
	}
	s.lease = r.Lease
	s.input = r.Input
	s.openAckAttempt = true
	p.mu.Unlock()
	result := playback.Started{Lease: r.Lease, Handle: s.handle, Format: s.header.Format}
	select {
	case <-p.lost:
		return result, ErrState
	default:
	}
	if err := p.ack(ctx, s.header, Accepted); err != nil {
		return result, err
	}
	select {
	case <-s.ready:
		result.Routed = true
		return result, nil
	case <-p.lost:
		return result, ErrState
	case <-ctx.Done():
		return result, ctx.Err()
	}
}
func (p *Peer) Stop(ctx context.Context, h playback.Handle) (playback.Stopped, error) {
	p.mu.Lock()
	s := p.current
	if s == nil || s.handle != h {
		p.mu.Unlock()
		return playback.Stopped{}, ErrState
	}
	if s.stopSeen {
		p.mu.Unlock()
		return playback.Stopped{Handle: h, Stopped: true}, nil
	}
	s.stopRequested = true
	p.state.StopRequests++
	p.mu.Unlock()
	select {
	case <-s.stopped:
		return playback.Stopped{Handle: h, Stopped: true}, nil
	case <-p.lost:
		if p.config.ProcessExited != nil && p.config.ProcessExited(h.Process) {
			p.mu.Lock()
			if p.current == s {
				p.current = nil
			}
			p.mu.Unlock()
			return playback.Stopped{Handle: h, Stopped: true}, nil
		}
		return playback.Stopped{}, ErrState
	case <-ctx.Done():
		return playback.Stopped{}, ctx.Err()
	}
}
func (p *Peer) ack(ctx context.Context, h Header, effect Effect) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := p.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	b := encode(h, "SPSA", effect)
	for len(b) > 0 {
		n, err := p.conn.Write(b)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(b) {
			return io.ErrNoProgress
		}
		b = b[n:]
	}
	return nil
}
func (p *Peer) Serve(ctx context.Context) error {
	if ctx == nil || !p.serving.CompareAndSwap(false, true) {
		return ErrState
	}
	defer p.Close()
	p.mu.Lock()
	controller := p.controller
	p.mu.Unlock()
	if controller == nil {
		return ErrState
	}
	stop := context.AfterFunc(ctx, func() { _ = p.Close() })
	defer stop()
	buffer := make([]byte, MaxPayload)
	for {
		deadline := time.Now().Add(30 * time.Second)
		if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		_ = p.conn.SetReadDeadline(deadline)
		var raw [HeaderBytes]byte
		if _, err := io.ReadFull(p.conn, raw[:]); err != nil {
			return err
		}
		h, err := decode(raw[:])
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(h.Nonce[:], p.nonce[:]) != 1 || h.Sequence <= p.lastSequence {
			return ErrProtocol
		}
		p.lastSequence = h.Sequence
		if h.PayloadBytes > 0 {
			if _, err = io.ReadFull(p.conn, buffer[:h.PayloadBytes]); err != nil {
				return err
			}
		}
		if err = p.handle(ctx, h, buffer[:h.PayloadBytes]); err != nil {
			return err
		}
	}
}
func (p *Peer) handle(ctx context.Context, h Header, data []byte) error {
	if h.Operation == Hello {
		if p.config.StartupSilence && pcm.Clock(h.Clock) != pcm.ClockMonotonicRaw {
			return ErrProtocol
		}
		p.mu.Lock()
		if p.state.Hello {
			p.mu.Unlock()
			return ErrProtocol
		}
		p.state.Hello = true
		p.state.Clock = h.Clock
		p.state.Reason = "connected"
		p.mu.Unlock()
		operation, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		state, err := p.controller.Reconcile(operation, time.Now().Add(5*time.Second))
		if err != nil || !state.OutputKnown {
			return ErrState
		}
		if err = p.ack(operation, h, Accepted); err != nil {
			return err
		}
		p.readyOnce.Do(func() { close(p.ready) })
		return nil
	}
	p.mu.Lock()
	hello, clock, s := p.state.Hello, p.state.Clock, p.current
	p.mu.Unlock()
	if !hello || h.Clock != clock || h.Format != p.config.Format {
		return ErrProtocol
	}
	if h.Operation == Open {
		if s != nil || h.Session <= p.lastSession {
			return ErrState
		}
		p.lastSession = h.Session
		s = &nativeSession{header: h, handle: playback.Handle{Process: p.config.Process, Session: fmt.Sprintf("sps_%d_%d", h.Connection, h.Session)}, ready: make(chan struct{}), stopped: make(chan struct{}), result: make(chan selection, 1), digest: fnv.New64a()}
		p.mu.Lock()
		p.current = s
		p.state.Sessions++
		p.state.SessionFrames = 0
		p.state.SessionPrimingFrames = 0
		p.state.SessionHash = s.digest.Sum64()
		p.capture = nil
		p.mu.Unlock()
		go func() {
			operation, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			state, err := p.controller.Select(operation, source.Session{Source: source.AirPlay, ID: s.handle.Session, Owner: "native_airplay_lab", Priority: source.User, Trusted: true}, false, time.Now().Add(5*time.Second))
			p.mu.Lock()
			attempted := s.openAckAttempt
			lease := s.lease
			p.mu.Unlock()
			if !attempted {
				if (lease.Sequence == 0 && state.OutputKnown) || err != nil {
					p.mu.Lock()
					if p.current == s {
						p.current = nil
					}
					p.mu.Unlock()
				}
				_ = p.ack(operation, h, Rejected)
			}
			s.result <- selection{state, err}
		}()
		return nil
	}
	if s == nil || s.header.Session != h.Session || s.header.Connection != h.Connection {
		return ErrState
	}
	p.mu.Lock()
	frames, ready, stopped, requested, input := s.frames, s.readySeen, s.stopSeen, s.stopRequested, s.input
	p.mu.Unlock()
	if h.FirstFrame != frames {
		return ErrProtocol
	}
	if h.Operation == Ready {
		if ready || input == nil {
			return ErrState
		}
		p.mu.Lock()
		s.readySeen = true
		close(s.ready)
		p.mu.Unlock()
		select {
		case result := <-s.result:
			if result.err != nil || !result.state.OutputKnown || result.state.Active == nil || result.state.Active.Ticket != s.lease {
				return ErrState
			}
			return p.ack(ctx, h, Accepted)
		case <-ctx.Done():
			return ctx.Err()
		case <-p.lost:
			return ErrState
		}
	}
	if !ready || stopped {
		return ErrState
	}
	switch h.Operation {
	case Poll:
		p.mu.Lock()
		p.state.Polls++
		p.mu.Unlock()
		if requested {
			return p.ack(ctx, h, StopRequested)
		}
		return p.ack(ctx, h, Accepted)
	case Flush:
		p.mu.Lock()
		p.state.Flushes++
		p.mu.Unlock()
		return p.ack(ctx, h, Accepted) // observed only; not a hardware flush receipt
	case Audio:
		if requested {
			return p.ack(ctx, h, StopRequested)
		}
		if p.config.StartupSilence && h.SampleType == 0 {
			return p.acceptPriming(ctx, s, h, data)
		}
		operation, cancel := context.WithTimeout(ctx, time.Second)
		var timing pcm.Timing
		if p.config.Scheduled && h.SampleType == 1 {
			timing = pcm.Timing{Clock: pcm.Clock(h.Clock), PlayTimeNS: h.PlayTimeNS}
		}
		var trace AudioTrace
		if timing.PlayTimeNS != 0 && p.config.TraceAudio != nil && p.config.TraceClock != nil {
			trace.DueNS = timing.PlayTimeNS
			trace.BeforeWriteNS = p.config.TraceClock()
		}
		err := input.WriteTimed(operation, data, timing)
		if trace.BeforeWriteNS != 0 {
			trace.AfterWriteNS = p.config.TraceClock()
		}
		cancel()
		if err != nil {
			p.mu.Lock()
			requested = s.stopRequested
			p.mu.Unlock()
			if requested && err == pcm.ErrClosed {
				return p.ack(ctx, h, StopRequested)
			}
			return err
		}
		p.mu.Lock()
		s.frames += uint64(h.Frames)
		_, _ = s.digest.Write(data)
		p.state.Packets++
		p.state.SessionFrames = s.frames - s.priming
		p.state.SessionHash = s.digest.Sum64()
		if h.SampleType == 1 {
			p.state.TimedFrames += uint64(h.Frames)
			p.state.LastRTP = h.RTP
			p.state.LastPlayTimeNS = h.PlayTimeNS
			if len(p.capture) < p.config.CaptureBytes {
				n := min(len(data), p.config.CaptureBytes-len(p.capture))
				p.capture = append(p.capture, data[:n]...)
			}
		} else {
			p.state.UntimedFrames += uint64(h.Frames)
		}
		p.mu.Unlock()
		if trace.BeforeWriteNS != 0 {
			trace.BeforeAckNS = p.config.TraceClock()
		}
		err = p.ack(ctx, h, Accepted)
		if trace.BeforeAckNS != 0 {
			trace.AfterAckNS = p.config.TraceClock()
			p.config.TraceAudio(trace)
		}
		return err
	case Stop:
		p.mu.Lock()
		s.stopSeen = true
		close(s.stopped)
		p.state.Stops++
		p.mu.Unlock()
		operation, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if !requested {
			state, err := p.controller.Release(operation, s.lease, time.Now().Add(5*time.Second))
			if err != nil || !state.OutputKnown || state.Phase != "idle" {
				return ErrState
			}
		} else {
			for {
				state := p.controller.Snapshot()
				if state.Policy.OutputKnown && state.Policy.Phase == "idle" && state.Binding == nil {
					break
				}
				if state.Policy.Phase == "unknown" && state.Policy.Pending == nil {
					return ErrState
				}
				select {
				case <-operation.Done():
					return operation.Err()
				case <-time.After(time.Millisecond):
				}
			}
		}
		p.mu.Lock()
		if p.current == s {
			p.current = nil
		}
		p.mu.Unlock()
		return p.ack(operation, h, Accepted)
	default:
		return ErrProtocol
	}
}

// acceptPriming acknowledges the receiver's wire frames without forwarding
// them to PCM. Only the initial quiet prefix belongs to the startup policy.
func (p *Peer) acceptPriming(ctx context.Context, s *nativeSession, h Header, data []byte) error {
	frames := uint64(h.Frames)
	if s.frames != s.priming || s.priming+frames > uint64(h.Format.Rate)*maxPrimingSeconds {
		return ErrProtocol
	}
	for offset := 0; offset < len(data); offset += 2 {
		sample := int16(binary.LittleEndian.Uint16(data[offset:]))
		if sample < -1 || sample > 1 {
			return ErrProtocol
		}
	}
	p.mu.Lock()
	s.frames += frames
	s.priming += frames
	p.state.SessionPrimingFrames = s.priming
	p.state.UntimedFrames += frames
	p.state.Packets++
	p.mu.Unlock()
	return p.ack(ctx, h, Accepted)
}
