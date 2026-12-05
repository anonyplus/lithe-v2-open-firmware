package cast

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

var (
	ErrProducerNotActive = errors.New("cast producer session is not active")
	ErrProducerActive    = errors.New("cast producer session already active")
	ErrUnsupportedFormat = errors.New("unsupported audio format (cast requires 44.1kHz or 48kHz S16LE stereo)")
	ErrMisalignedPCMData = errors.New("misaligned PCM payload length")
)

// Config defines execution and audio parameters for the Cast receiver.
type Config struct {
	DeviceName string
	Process    receiver.Token
}

// Producer implements playback.Producer for the Google Cast media receiver.
type Producer struct {
	mu          sync.Mutex
	processID   string
	instanceHex string
	generation  uint64
	active      bool
	handle      playback.Handle
	input       *playback.Input
	lease       source.Ticket
	format      pcm.Format
	pipeline    *pcm.Pipeline
	framesCount atomic.Uint64
	controller  *playback.Controller
	listener    net.Listener
	activeConn  net.Conn
	closed      atomic.Bool
}

// NewProducer instantiates a Google Cast playback producer.
func NewProducer() (*Producer, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	inst := hex.EncodeToString(raw[:])
	return &Producer{
		processID:   "cast_shell",
		instanceHex: inst,
		pipeline:    pcm.NewPipeline(pcm.RouteStereoNormal),
	}, nil
}

// SetRouteMode configures the DSP channel matrixing (stereo normal, inverted, mono, solo).
func (p *Producer) SetRouteMode(mode pcm.RouteMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pipeline.SetMode(mode)
}

// RouteMode returns the currently configured channel matrix mode.
func (p *Producer) RouteMode() pcm.RouteMode {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pipeline.RouteMode()
}

// Idle reports whether no active Cast media session is in progress.
func (p *Producer) Idle(_ context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.active, nil
}

// Start binds an incoming Google Cast playback session into the platform PCM engine.
func (p *Producer) Start(ctx context.Context, req playback.StartRequest) (playback.Started, error) {
	if ctx == nil || req.Input == nil {
		return playback.Started{}, playback.ErrInput
	}
	// Cast standard audio formats are 44.1 kHz or 48 kHz, 2 channels, S16LE
	if (req.Format.Rate != 44100 && req.Format.Rate != 48000) || req.Format.Channels != 2 || req.Format.Encoding != pcm.S16LE {
		return playback.Started{}, ErrUnsupportedFormat
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.active {
		return playback.Started{}, ErrProducerActive
	}

	p.generation++
	h := playback.Handle{
		Process: receiver.Token{
			ID:         p.processID,
			Instance:   p.instanceHex,
			Generation: p.generation,
		},
		Session: fmt.Sprintf("cast_%d", p.generation),
	}

	p.handle = h
	p.lease = req.Lease
	p.input = req.Input
	p.format = req.Format
	p.active = true

	return playback.Started{
		Lease:  req.Lease,
		Handle: h,
		Format: req.Format,
		Routed: true,
	}, nil
}

// Stop quiesces and finishes the active Cast playback session.
func (p *Producer) Stop(_ context.Context, h playback.Handle) (playback.Stopped, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.active || p.handle != h {
		return playback.Stopped{Handle: h, Stopped: false}, nil
	}

	p.active = false
	p.input = nil
	if p.activeConn != nil {
		_ = p.activeConn.Close()
		p.activeConn = nil
	}

	return playback.Stopped{
		Handle:  h,
		Stopped: true,
	}, nil
}

// Attach binds a playback.Controller so incoming IPC receiver connections can
// request source admission and release ownership when the stream ends.
func (p *Producer) Attach(ctrl *playback.Controller) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.controller = ctrl
}

// ActiveLease returns the current active lease and handle if a session is running.
func (p *Producer) ActiveLease() (source.Ticket, playback.Handle, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.active {
		return source.Ticket{}, playback.Handle{}, false
	}
	return p.lease, p.handle, true
}

// Serve accepts incoming S16LE stereo PCM streams from a local Cast receiver
// bridge (e.g. cast_shell / openchromecast pipe adapter), acquires source
// ownership via the attached playback.Controller, streams PCM into the output
// pipeline, and releases ownership when the stream ends.
func (p *Producer) Serve(ctx context.Context, ln net.Listener) error {
	if ln == nil {
		return playback.ErrInput
	}
	p.mu.Lock()
	p.listener = ln
	p.mu.Unlock()

	var connSeq uint64
	for {
		conn, err := ln.Accept()
		if err != nil {
			if p.closed.Load() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		connSeq++
		p.serveConn(ctx, conn, connSeq)
		if p.closed.Load() || ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (p *Producer) serveConn(ctx context.Context, conn net.Conn, seq uint64) {
	defer conn.Close()

	p.mu.Lock()
	ctrl := p.controller
	p.mu.Unlock()
	if ctrl == nil {
		return
	}

	sessionID := fmt.Sprintf("cast_ipc_%d", seq)
	selCtx, selCancel := context.WithTimeout(ctx, 5*time.Second)
	snap, err := ctrl.Select(
		selCtx,
		source.Session{
			Source:   source.Cast,
			ID:       sessionID,
			Owner:    "cast_ipc_bridge",
			Priority: source.User,
			Trusted:  true,
		},
		false,
		time.Now().Add(5*time.Second),
	)
	selCancel()
	if err != nil || !snap.OutputKnown || snap.Active == nil {
		return
	}

	p.mu.Lock()
	if !p.active || p.lease != snap.Active.Ticket {
		p.mu.Unlock()
		return
	}
	lease := p.lease
	handle := p.handle
	p.activeConn = conn
	p.mu.Unlock()

	buf := make([]byte, 4096)
	var rem []byte
	for {
		n, readErr := conn.Read(buf)
		if n > 0 {
			chunk := append(rem, buf[:n]...)
			aligned := len(chunk) - (len(chunk) % 4)
			if aligned > 0 {
				writeCtx, cancel := context.WithTimeout(ctx, time.Second)
				err := p.IngestPCM(writeCtx, chunk[:aligned])
				cancel()
				if err != nil {
					break
				}
			}
			rem = append([]byte(nil), chunk[aligned:]...)
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				// Connection dropped or closed by Stop
			}
			break
		}
	}

	p.mu.Lock()
	if p.activeConn == conn {
		p.activeConn = nil
	}
	stillActive := p.active && p.lease == lease
	p.mu.Unlock()

	if stillActive {
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer relCancel()
		_, _ = ctrl.ReleaseEnded(relCtx, lease, handle, time.Now().Add(4*time.Second))
	}
}

// Close stops accepting IPC connections and closes any active stream socket.
func (p *Producer) Close() error {
	p.closed.Store(true)
	p.mu.Lock()
	ln := p.listener
	conn := p.activeConn
	p.listener = nil
	p.activeConn = nil
	p.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	if ln != nil {
		return ln.Close()
	}
	return nil
}

// IngestPCM applies DSP channel matrixing and writes raw S16LE PCM frames from
// Cast into playback.Input.
func (p *Producer) IngestPCM(ctx context.Context, pcmBytes []byte) error {
	if len(pcmBytes)%4 != 0 {
		return ErrMisalignedPCMData
	}

	p.mu.Lock()
	if !p.active || p.input == nil {
		p.mu.Unlock()
		return ErrProducerNotActive
	}
	pipeline := p.pipeline
	input := p.input
	p.mu.Unlock()

	sampleCount := len(pcmBytes) / 2
	samples := make([]int16, sampleCount)
	for i := 0; i < sampleCount; i++ {
		samples[i] = int16(binary.LittleEndian.Uint16(pcmBytes[2*i : 2*i+2]))
	}

	// Apply DSP channel matrixing (normal, inverted, dual mono, solo master, solo slave)
	pipeline.ProcessS16(samples)

	processedBytes := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(processedBytes[2*i:2*i+2], uint16(s))
	}

	if err := input.Write(ctx, processedBytes); err != nil {
		return err
	}

	p.framesCount.Add(uint64(len(pcmBytes) / 4))
	return nil
}

// FramesDelivered reports the total count of stereo PCM frames delivered to output.
func (p *Producer) FramesDelivered() uint64 {
	return p.framesCount.Load()
}
