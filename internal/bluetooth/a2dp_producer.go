package bluetooth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

// A2DPProducer bridges decoded Bluetooth A2DP stereo S16LE PCM frames into the
// speaker's playback.Controller, owning the source.Bluetooth audio lease cleanly.
type A2DPProducer struct {
	mu          sync.Mutex
	processID   string
	instanceHex string
	generation  uint64
	active      bool
	preempted   bool
	handle      playback.Handle
	input       *playback.Input
	lease       source.Ticket
	format      pcm.Format
	controller  *playback.Controller
	sessionSeq  uint64
	protector   *pcm.DriverProtector
	resampler   pcm.StereoResampler
	onActive    func(active bool, codec CodecType)

	pcmBuf    []byte
	pcmNotify chan struct{}
	stopCh    chan struct{}
	pacerDone chan struct{}
}

// NewA2DPProducer creates an A2DP playback producer for playback.Controller.
func NewA2DPProducer(onActive func(active bool, codec CodecType)) (*A2DPProducer, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return &A2DPProducer{
		processID:   fmt.Sprintf("bt-a2dp-%d", os.Getpid()),
		instanceHex: hex.EncodeToString(nonce[:]),
		protector:   pcm.NewDriverProtector(),
		onActive:    onActive,
	}, nil
}

// SetController binds the playback.Controller used to claim/release Bluetooth output.
func (p *A2DPProducer) SetController(ctrl *playback.Controller) {
	p.mu.Lock()
	p.controller = ctrl
	p.mu.Unlock()
}

// Idle implements playback.Producer.
func (p *A2DPProducer) Idle(_ context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.active, nil
}

// Start implements playback.Producer.
func (p *A2DPProducer) Start(ctx context.Context, req playback.StartRequest) (playback.Started, error) {
	if ctx == nil || req.Input == nil {
		return playback.Started{}, playback.ErrInput
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active {
		return playback.Started{}, errors.New("bluetooth a2dp: already active")
	}
	p.generation++
	h := playback.Handle{
		Process: receiver.Token{
			ID:         p.processID,
			Instance:   p.instanceHex,
			Generation: p.generation,
		},
		Session: fmt.Sprintf("bt_a2dp_%d", p.generation),
	}
	p.active = true
	p.preempted = false
	p.handle = h
	p.input = req.Input
	p.lease = req.Lease
	p.format = req.Format
	p.resampler = pcm.StereoResampler{}
	p.pcmBuf = p.pcmBuf[:0]
	stopCh := make(chan struct{})
	done := make(chan struct{})
	notify := make(chan struct{}, 1)
	p.stopCh = stopCh
	p.pacerDone = done
	p.pcmNotify = notify
	go p.runPacer(req.Input, req.Format, stopCh, done, notify)
	return playback.Started{
		Lease:  req.Lease,
		Handle: h,
		Format: req.Format,
		Routed: true,
	}, nil
}

// Stop implements playback.Producer.
func (p *A2DPProducer) Stop(_ context.Context, handle playback.Handle) (playback.Stopped, error) {
	p.mu.Lock()
	if !p.active || p.handle != handle {
		p.mu.Unlock()
		return playback.Stopped{Handle: handle, Stopped: false}, nil
	}
	p.active = false
	p.input = nil
	stopCh := p.stopCh
	done := p.pacerDone
	p.stopCh = nil
	p.pacerDone = nil
	p.pcmNotify = nil
	p.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
	if done != nil {
		<-done
	}
	return playback.Stopped{Handle: handle, Stopped: true}, nil
}

// ForceStop preempts any active Bluetooth A2DP playback lease synchronously
// without triggering onActive(false) so another source (e.g. AirPlay) can open
// the audio output immediately.
func (p *A2DPProducer) ForceStop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.preempted = true
	ctrl := p.controller
	active := p.active
	lease := p.lease
	handle := p.handle
	p.mu.Unlock()
	if !active || ctrl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	deadline := time.Now().Add(1500 * time.Millisecond)
	if _, err := ctrl.ReleaseEnded(ctx, lease, handle, deadline); err != nil && !errors.Is(err, source.ErrStale) {
		fmt.Fprintf(os.Stderr, "bluetooth a2dp preempt: release failed: %v\n", err)
		if err := ctrl.ObserveLost(lease, handle); err == nil {
			_, _ = ctrl.RecoverOwned(ctx, lease, deadline)
		}
	}
}

// OnStreamState handles AVDTP START/SUSPEND/CLOSE transitions by claiming or releasing
// the source.Bluetooth lease on playback.Controller.
func (p *A2DPProducer) OnStreamState(streaming bool, codec CodecType) {
	p.mu.Lock()
	p.preempted = false
	ctrl := p.controller
	active := p.active
	lease := p.lease
	handle := p.handle
	onActive := p.onActive
	p.mu.Unlock()

	if streaming {
		if onActive != nil {
			onActive(true, codec)
		}
		if !active && ctrl != nil {
			p.mu.Lock()
			p.sessionSeq++
			seq := p.sessionSeq
			p.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if !ctrl.Snapshot().Policy.OutputKnown {
				_, _ = ctrl.Reconcile(ctx, time.Now().Add(2*time.Second))
			}
			_, err := ctrl.Select(
				ctx,
				source.Session{
					Source:   source.Bluetooth,
					ID:       fmt.Sprintf("a2dp-%s-%d", codec, seq),
					Owner:    "bluetooth_a2dp",
					Priority: source.User,
					Trusted:  true,
				},
				true,
				time.Now().Add(3*time.Second),
			)
			if err != nil {
				fmt.Fprintf(os.Stderr, "bluetooth a2dp select failed (codec=%s): %v\n", codec, err)
				if onActive != nil {
					onActive(false, codec)
				}
			}
		}
		return
	}

	if active && ctrl != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		deadline := time.Now().Add(2 * time.Second)
		if _, err := ctrl.ReleaseEnded(ctx, lease, handle, deadline); err != nil && !errors.Is(err, source.ErrStale) {
			fmt.Fprintf(os.Stderr, "bluetooth a2dp end: verified release failed: %v\n", err)
			if err := ctrl.ObserveLost(lease, handle); err == nil {
				if _, recErr := ctrl.RecoverOwned(ctx, lease, deadline); recErr != nil {
					fmt.Fprintf(os.Stderr, "bluetooth a2dp end: recovery failed: %v\n", recErr)
				}
			}
		}
	}
	if onActive != nil {
		onActive(false, codec)
	}
}

// OnPCM buffers decoded stereo S16LE PCM frames for the active playback pacer.
func (p *A2DPProducer) OnPCM(pcmBytes []byte, sampleRate int) {
	if len(pcmBytes) == 0 {
		return
	}
	p.mu.Lock()
	if !p.active || p.preempted || p.input == nil {
		p.mu.Unlock()
		return
	}
	pcmBytes = p.resampler.Convert(pcmBytes, sampleRate, int(p.format.Rate))
	if len(pcmBytes) > 0 && p.protector != nil {
		pcmBytes = p.protector.Process(pcmBytes)
	}
	if len(pcmBytes) > 0 {
		frameBytes := p.format.FrameBytes()
		if frameBytes <= 0 {
			frameBytes = 4
		}
		rate := int(p.format.Rate)
		if rate <= 0 {
			rate = 44100
		}
		maxBufBytes := (rate * frameBytes) / 4
		p.pcmBuf = append(p.pcmBuf, pcmBytes...)
		if len(p.pcmBuf) > maxBufBytes {
			excess := len(p.pcmBuf) - maxBufBytes
			drop := ((excess + frameBytes - 1) / frameBytes) * frameBytes
			if drop > len(p.pcmBuf) {
				drop = (len(p.pcmBuf) / frameBytes) * frameBytes
			}
			rem := len(p.pcmBuf) - drop
			copy(p.pcmBuf[:rem], p.pcmBuf[drop:])
			p.pcmBuf = p.pcmBuf[:rem]
		}
		if p.pcmNotify != nil {
			select {
			case p.pcmNotify <- struct{}{}:
			default:
			}
		}
	}
	p.mu.Unlock()
}

func (p *A2DPProducer) runPacer(in *playback.Input, format pcm.Format, stopCh, done chan struct{}, notify <-chan struct{}) {
	defer close(done)
	frameBytes := format.FrameBytes()
	if frameBytes <= 0 {
		frameBytes = 4
	}
	prefillBytes := 2560 * frameBytes   // ~58ms at 44.1kHz (>= 5 ALSA periods)
	minRealWrite := 512 * frameBytes    // 1 ALSA period (11.6ms)
	maxRealWrite := 1024 * frameBytes   // 23.2ms per write
	keepaliveBytes := 2048 * frameBytes // 46.4ms keepalive > 30ms timeout
	const keepaliveTimeout = 30 * time.Millisecond

	bufLen := func() int {
		p.mu.Lock()
		n := len(p.pcmBuf)
		p.mu.Unlock()
		return n
	}
	takeReal := func(limitBytes int) []byte {
		p.mu.Lock()
		defer p.mu.Unlock()
		avail := (len(p.pcmBuf) / frameBytes) * frameBytes
		if avail == 0 {
			return nil
		}
		n := avail
		if n > limitBytes {
			n = (limitBytes / frameBytes) * frameBytes
		}
		out := append([]byte(nil), p.pcmBuf[:n]...)
		rem := len(p.pcmBuf) - n
		copy(p.pcmBuf[:rem], p.pcmBuf[n:])
		p.pcmBuf = p.pcmBuf[:rem]
		return out
	}
	writeChunk := func(data []byte) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
		err := in.Write(ctx, data)
		cancel()
		if err != nil {
			if !errors.Is(err, pcm.ErrClosed) {
				fmt.Fprintf(os.Stderr, "bluetooth a2dp pcm write error: %v\n", err)
			}
			return false
		}
		return true
	}
	flushRemaining := func() {
		for {
			chunk := takeReal(maxRealWrite)
			if len(chunk) == 0 {
				return
			}
			if !writeChunk(chunk) {
				return
			}
		}
	}

	// Phase 1: Wait for first real audio before opening/starting ALSA playback.
	for bufLen() == 0 {
		select {
		case <-stopCh:
			return
		case <-notify:
		}
	}
	prefillTimer := time.NewTimer(60 * time.Millisecond)
	for bufLen() < prefillBytes {
		select {
		case <-stopCh:
			prefillTimer.Stop()
			flushRemaining()
			return
		case <-prefillTimer.C:
			goto active
		case <-notify:
		}
	}
	prefillTimer.Stop()

active:
	// Phase 2: Drain real audio smoothly and inject silence keepalive during RTP gaps
	// before AVDTP SUSPEND so untimed ALSA hw:0,0 never hits -EPIPE underrun.
	timer := time.NewTimer(keepaliveTimeout)
	defer timer.Stop()
	for {
		select {
		case <-stopCh:
			flushRemaining()
			return
		default:
		}
		if bufLen() >= minRealWrite {
			if chunk := takeReal(maxRealWrite); len(chunk) > 0 {
				if !writeChunk(chunk) {
					return
				}
			}
			continue
		}
		timer.Reset(keepaliveTimeout)
		select {
		case <-stopCh:
			flushRemaining()
			return
		case <-notify:
			timer.Stop()
		case <-timer.C:
			real := takeReal(keepaliveBytes)
			chunk := make([]byte, keepaliveBytes)
			copy(chunk, real)
			if !writeChunk(chunk) {
				return
			}
		}
	}
}
