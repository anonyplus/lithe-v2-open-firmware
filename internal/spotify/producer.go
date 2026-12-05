package spotify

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
	ErrProducerNotActive   = errors.New("spotify producer session is not active")
	ErrProducerActive      = errors.New("spotify producer session already active")
	ErrUnsupportedFormat   = errors.New("unsupported audio format (spotify requires 44.1kHz S16LE stereo)")
	ErrMisalignedPCMData   = errors.New("misaligned PCM payload length")
)

// Bitrate defines Spotify streaming quality.
type Bitrate int

const (
	Bitrate96k  Bitrate = 96
	Bitrate160k Bitrate = 160
	Bitrate320k Bitrate = 320
)

// Config defines execution and audio parameters for the librespot receiver.
type Config struct {
	DeviceName     string
	Bitrate        Bitrate
	VolumeSteps    int
	Normalisation  bool
	CachePath      string
	Process        receiver.Token
}

// Producer implements playback.Producer for the Spotify Connect receiver.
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

// NewProducer instantiates a Spotify Connect playback producer.
func NewProducer() (*Producer, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	inst := hex.EncodeToString(raw[:])
	return &Producer{
		processID:   "librespot",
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

// Idle reports whether no active Spotify media session is in progress.
func (p *Producer) Idle(_ context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.active, nil
}

// Start binds an incoming Spotify Connect playback session into the platform PCM engine.
func (p *Producer) Start(ctx context.Context, req playback.StartRequest) (playback.Started, error) {
	if ctx == nil || req.Input == nil {
		return playback.Started{}, playback.ErrInput
	}
	// Spotify standard audio format is 44.1 kHz, 2 channels, S16LE
	if req.Format.Rate != 44100 || req.Format.Channels != 2 || req.Format.Encoding != pcm.S16LE {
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
		Session: fmt.Sprintf("spotify_%d", p.generation),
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

// Stop quiesces and finishes the active Spotify playback session.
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

// Serve accepts incoming S16LE stereo PCM streams from a local librespot pipe/socket
// bridge, acquires source ownership via the attached playback.Controller, streams
// PCM into the output pipeline, and releases ownership when the stream ends.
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

	sessionID := fmt.Sprintf("spotify_ipc_%d", seq)
	selCtx, selCancel := context.WithTimeout(ctx, 5*time.Second)
	snap, err := ctrl.Select(
		selCtx,
		source.Session{
			Source:   source.Spotify,
			ID:       sessionID,
			Owner:    "librespot_ipc_bridge",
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
// librespot into playback.Input.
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

	// Convert raw byte slice to int16 samples
	sampleCount := len(pcmBytes) / 2
	samples := make([]int16, sampleCount)
	for i := 0; i < sampleCount; i++ {
		samples[i] = int16(binary.LittleEndian.Uint16(pcmBytes[2*i : 2*i+2]))
	}

	// Apply DSP channel matrixing (normal, inverted, dual mono, solo master, solo slave)
	pipeline.ProcessS16(samples)

	// Convert back to little-endian bytes for the PCM engine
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
