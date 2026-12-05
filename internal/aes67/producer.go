package aes67

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

var (
	ErrNotActive      = errors.New("AES67 producer session is not active")
	ErrAlreadyActive  = errors.New("AES67 producer session already active")
	ErrFormatMismatch = errors.New("AES67 audio format unsupported (requires 48kHz S16LE stereo)")
)

// Producer implements playback.Producer for AES67 RTP multicast audio streams.
type Producer struct {
	mu           sync.Mutex
	processID    string
	instanceHex  string
	generation   uint64
	active       bool
	handle       playback.Handle
	input        *playback.Input
	lease        source.Ticket
	format       pcm.Format
	pipeline     *pcm.Pipeline
	jitter       *JitterBuffer
	cancel       context.CancelFunc
	packetCount       atomic.Uint64
	lastPacketSamples atomic.Int32
	micVolumePct      atomic.Int32
	pttVolumePct atomic.Int32
	activeRole   atomic.Value
	controller   *playback.Controller
	udpConn      net.PacketConn
	closed       atomic.Bool
	protector    *pcm.DriverProtector
	onActive     func(bool)
}

// NewProducer creates an AES67 playback producer with a valid receiver token.
func NewProducer() (*Producer, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	inst := hex.EncodeToString(raw[:])
	p := &Producer{
		processID:   "aes67",
		instanceHex: inst,
		jitter:      NewJitterBuffer(64),
		pipeline:    pcm.NewPipeline(pcm.RouteStereoNormal),
		protector:   pcm.NewDriverProtector(),
	}
	p.micVolumePct.Store(100)
	p.pttVolumePct.Store(100)
	p.lastPacketSamples.Store(704)
	p.activeRole.Store("aes67_mic")
	return p, nil
}

// SetMicVolumePercent sets the volume (0-100%) applied to AES67 microphone streams.
func (p *Producer) SetMicVolumePercent(pct int) {
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	p.micVolumePct.Store(int32(pct))
}

// MicVolumePercent returns the configured AES67 microphone volume (0-100%).
func (p *Producer) MicVolumePercent() int {
	return int(p.micVolumePct.Load())
}

// SetPhonePTTVolumePercent sets the volume (0-100%) applied to phone PTT intercom streams.
func (p *Producer) SetPhonePTTVolumePercent(pct int) {
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	p.pttVolumePct.Store(int32(pct))
}

// PhonePTTVolumePercent returns the configured phone PTT intercom volume (0-100%).
func (p *Producer) PhonePTTVolumePercent() int {
	return int(p.pttVolumePct.Load())
}

// SetActiveRole selects whether incoming RTP packets use "phone_ptt" or "aes67_mic" volume.
func (p *Producer) SetActiveRole(role string) {
	if role == "phone_ptt" {
		p.activeRole.Store("phone_ptt")
	} else {
		p.activeRole.Store("aes67_mic")
	}
}

// ActiveRole returns the active intercom volume role ("phone_ptt" or "aes67_mic").
func (p *Producer) ActiveRole() string {
	if v, ok := p.activeRole.Load().(string); ok && v != "" {
		return v
	}
	return "aes67_mic"
}

// SetOnActive registers a callback invoked when AES67/PTT playback acquires or releases output.
func (p *Producer) SetOnActive(fn func(bool)) {
	p.mu.Lock()
	p.onActive = fn
	p.mu.Unlock()
}

// SetRouteMode sets the channel matrixing mode for incoming AES67 audio.
func (p *Producer) SetRouteMode(mode pcm.RouteMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pipeline.SetMode(mode)
}

// RouteMode returns the current channel matrixing mode.
func (p *Producer) RouteMode() pcm.RouteMode {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pipeline.RouteMode()
}

// Idle reports whether the producer currently has no active media session.
func (p *Producer) Idle(_ context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.active, nil
}

// Start activates the producer for the requested session and format.
func (p *Producer) Start(ctx context.Context, req playback.StartRequest) (playback.Started, error) {
	if ctx == nil || req.Input == nil {
		return playback.Started{}, playback.ErrInput
	}
	if (req.Format.Rate != 44100 && req.Format.Rate != 48000) || req.Format.Channels != 2 || req.Format.Encoding != pcm.S16LE {
		return playback.Started{}, ErrFormatMismatch
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.active {
		return playback.Started{}, ErrAlreadyActive
	}

	p.generation++
	h := playback.Handle{
		Process: receiver.Token{
			ID:         p.processID,
			Instance:   p.instanceHex,
			Generation: p.generation,
		},
		Session: fmt.Sprintf("aes67_%d", p.generation),
	}

	p.handle = h
	p.lease = req.Lease
	p.input = req.Input
	p.format = req.Format
	p.active = true
	p.jitter.Reset()
	lowerID := strings.ToLower(req.Session.ID)
	lowerOwner := strings.ToLower(req.Session.Owner)
	p.activeRole.Store("aes67_mic")
	if strings.Contains(lowerID, "ptt") || strings.Contains(lowerOwner, "ptt") || strings.Contains(lowerOwner, "phone") {
		p.activeRole.Store("phone_ptt")
	}

	return playback.Started{
		Lease:  req.Lease,
		Handle: h,
		Format: req.Format,
		Routed: true,
	}, nil
}

// Stop terminates the currently active session.
func (p *Producer) Stop(_ context.Context, h playback.Handle) (playback.Stopped, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.active || p.handle != h {
		return playback.Stopped{Handle: h, Stopped: false}, nil
	}

	if p.cancel != nil {
		p.cancel()
		p.cancel = nil
	}

	p.active = false
	p.input = nil
	p.jitter.Reset()

	return playback.Stopped{
		Handle:  h,
		Stopped: true,
	}, nil
}

// IngestPacket buffers and decodes an incoming RTP packet, matrix-routes its audio,
// and writes the PCM frames to playback.Input.
func (p *Producer) IngestPacket(ctx context.Context, pkt *Packet) error {
	if pkt == nil {
		return playback.ErrInput
	}

	p.mu.Lock()
	if !p.active || p.input == nil {
		p.mu.Unlock()
		return ErrNotActive
	}
	pipeline := p.pipeline
	input := p.input
	jitter := p.jitter
	p.mu.Unlock()

	// Push packet into jitter buffer
	if !jitter.Push(pkt) {
		return nil // Packet dropped (duplicate or excessively stale)
	}

	// Drain any in-order packets ready for playback
	for {
		popped, ok, skipped := jitter.Pop()
		if !ok && !skipped {
			break
		}

		var samples []int16
		var err error

		if skipped {
			// Packet loss concealment matching recent decoded packet size (default 352 stereo frames = 704 samples).
			plcSamples := int(p.lastPacketSamples.Load())
			if plcSamples <= 0 {
				plcSamples = 704
			}
			samples = make([]int16, plcSamples)
		} else {
			if popped.Header.PayloadType == PayloadTypeL24 {
				samples, err = DecodeL24(popped.Payload, 2)
			} else {
				// Default to L16
				samples, err = DecodeL16(popped.Payload, 2)
			}
			if err != nil {
				continue
			}
			if len(samples) > 0 {
				p.lastPacketSamples.Store(int32(len(samples)))
			}
		}

		// Apply DSP channel matrixing (normal, inverted, dual mono, solo master, solo slave)
		pipeline.ProcessS16(samples)

		// Apply per-source intercom software volume (volume_phone_ptt or volume_aes67_mic)
		volPct := p.MicVolumePercent()
		if p.ActiveRole() == "phone_ptt" {
			volPct = p.PhonePTTVolumePercent()
		}
		if volPct <= 0 {
			for i := range samples {
				samples[i] = 0
			}
		} else if volPct < 100 {
			gainQ15 := int32((volPct*32768 + 50) / 100)
			for i, s := range samples {
				scaled := (int32(s) * gainQ15) >> 15
				if scaled > 32767 {
					scaled = 32767
				} else if scaled < -32768 {
					scaled = -32768
				}
				samples[i] = int16(scaled)
			}
		}

		// Convert int16 samples back to little-endian bytes for PCM engine
		pcmBytes := make([]byte, len(samples)*2)
		for i, s := range samples {
			binary.LittleEndian.PutUint16(pcmBytes[2*i:2*i+2], uint16(s))
		}

		if p.protector != nil {
			pcmBytes = p.protector.Process(pcmBytes)
		}
		if err := input.Write(ctx, pcmBytes); err != nil {
			return err
		}
		p.packetCount.Add(1)
	}

	return nil
}

// PacketsDelivered returns the total number of packets written to PCM output.
func (p *Producer) PacketsDelivered() uint64 {
	return p.packetCount.Load()
}

// Attach binds a playback.Controller so incoming AES67 RTP streams can acquire
// and release output ownership.
func (p *Producer) Attach(ctrl *playback.Controller) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.controller = ctrl
}

// ServeUDP listens on a UDP PacketConn for incoming AES67 RTP L16/L24 packets,
// automatically starts an Intercom/Announcement session on the attached
// playback.Controller when packets arrive, feeds decoded PCM to output, and
// releases the lease after 500 ms of RTP inactivity.
func (p *Producer) ServeUDP(ctx context.Context, conn net.PacketConn) error {
	if conn == nil {
		return playback.ErrInput
	}
	p.mu.Lock()
	p.udpConn = conn
	p.mu.Unlock()

	buf := make([]byte, 2048)
	var sessionSeq uint64
	var primeQueue []*Packet
	var primeFrames int
	awaitingSyncMarker := false
	var syncMarkerDeadline time.Time
	receiverSuspended := false
	var pendingRelease source.Ticket
	var lastStartErrLog time.Time

	isAllZeroPayload := func(payload []byte) bool {
		for _, b := range payload {
			if b != 0 {
				return false
			}
		}
		return true
	}

	packetFrames := func(pkt *Packet) int {
		if pkt.Header.PayloadType == PayloadTypeL24 {
			return len(pkt.Payload) / 6
		}
		return len(pkt.Payload) / 4
	}

	resumeReceiver := func(ctrl *playback.Controller, onActive func(bool)) {
		if !receiverSuspended || ctrl == nil || onActive == nil {
			return
		}
		policy := ctrl.Snapshot().Policy
		if policy.OutputKnown && policy.Active == nil {
			onActive(false)
			receiverSuspended = false
		}
	}
	recoverRelease := func(ctrl *playback.Controller) {
		if pendingRelease.Sequence == 0 || ctrl == nil {
			return
		}
		state := ctrl.Snapshot()
		if state.Binding == nil || state.Binding.Lease != pendingRelease {
			pendingRelease = source.Ticket{}
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		deadline, _ := ctx.Deadline()
		var released source.Snapshot
		var err error
		if state.Policy.OutputKnown {
			released, err = ctrl.Release(ctx, pendingRelease, deadline)
		} else {
			released, err = ctrl.RecoverOwned(ctx, pendingRelease, deadline)
		}
		if err != nil || !released.OutputKnown {
			fmt.Fprintf(os.Stderr, "aes67 restore failed (%s): %v\n", released.Outcome, err)
			if errors.Is(err, playback.ErrEvidence) {
				pendingRelease = source.Ticket{}
				recCtx, recCancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, _ = ctrl.Reconcile(recCtx, time.Now().Add(2*time.Second))
				recCancel()
			}
			return
		}
		pendingRelease = source.Ticket{}
	}

	releaseIfActive := func() {
		primeQueue = nil
		primeFrames = 0
		awaitingSyncMarker = false
		p.mu.Lock()
		ctrl := p.controller
		active := p.active
		lease := p.lease
		handle := p.handle
		onActive := p.onActive
		p.mu.Unlock()
		if active && ctrl != nil && pendingRelease.Sequence == 0 {
			relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			released, err := ctrl.ReleaseEnded(relCtx, lease, handle, time.Now().Add(2*time.Second))
			if err != nil || !released.OutputKnown {
				fmt.Fprintf(os.Stderr, "aes67 release failed (%s): %v\n", released.Outcome, err)
				pendingRelease = lease
			}
		}
		recoverRelease(ctrl)
		resumeReceiver(ctrl, onActive)
	}
	defer releaseIfActive()

	startSession := func(ctrl *playback.Controller, firstPkt *Packet) bool {
		if ctrl == nil || firstPkt == nil {
			return false
		}
		recoverRelease(ctrl)
		if pendingRelease.Sequence != 0 {
			return false
		}
		if !ctrl.Snapshot().Policy.OutputKnown {
			recCtx, recCancel := context.WithTimeout(ctx, 2*time.Second)
			_, _ = ctrl.Reconcile(recCtx, time.Now().Add(2*time.Second))
			recCancel()
		}
		sessionSeq++
		sessID := fmt.Sprintf("aes67-rtp-%d", sessionSeq)
		owner := "aes67_udp_receiver"
		prio := source.DedicatedMicPriority
		if firstPkt.Header.SSRC == 0x41503250 { // "AP2P" from phone PTT
			sessID = fmt.Sprintf("aes67-ptt-%d", sessionSeq)
			owner = "phone_ptt"
			prio = source.PhonePTTPriority
		}
		p.mu.Lock()
		onActive := p.onActive
		p.mu.Unlock()
		if onActive != nil {
			onActive(true)
			receiverSuspended = true
		}
		selCtx, selCancel := context.WithTimeout(ctx, 3*time.Second)
		selected, selErr := ctrl.Select(
			selCtx,
			source.Session{
				Source:   source.Announcement,
				ID:       sessID,
				Owner:    owner,
				Priority: prio,
				Trusted:  true,
			},
			true,
			time.Now().Add(3*time.Second),
		)
		selCancel()
		if selErr != nil || !selected.OutputKnown || selected.Active == nil ||
			selected.Active.Session.ID != sessID || selected.Active.Session.Owner != owner {
			state := ctrl.Snapshot()
			if !state.Policy.OutputKnown && state.Binding != nil &&
				state.Binding.Session.ID == sessID && state.Binding.Session.Owner == owner {
				pendingRelease = state.Binding.Lease
				recoverRelease(ctrl)
			}
			resumeReceiver(ctrl, onActive)
			if time.Since(lastStartErrLog) >= 5*time.Second {
				fmt.Fprintf(os.Stderr, "aes67 source did not start (%s, %s): %v\n", owner, selected.Outcome, selErr)
				lastStartErrLog = time.Now()
			}
			if !ctrl.Snapshot().Policy.OutputKnown {
				recCtx, recCancel := context.WithTimeout(ctx, 2*time.Second)
				_, _ = ctrl.Reconcile(recCtx, time.Now().Add(2*time.Second))
				recCancel()
			}
			return false
		}
		return true
	}

	flushPrime := func(ctrl *playback.Controller) {
		if len(primeQueue) == 0 || ctrl == nil {
			return
		}
		p.mu.Lock()
		alreadyActive := p.active
		p.mu.Unlock()
		if !alreadyActive {
			if !startSession(ctrl, primeQueue[0]) {
				primeQueue = nil
				primeFrames = 0
				return
			}
		}
		for _, queued := range primeQueue {
			writeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			err := p.IngestPacket(writeCtx, queued)
			cancel()
			if err != nil {
				fmt.Fprintf(os.Stderr, "aes67 ingest error: %v\n", err)
				primeQueue = nil
				primeFrames = 0
				releaseIfActive()
				return
			}
		}
		primeQueue = nil
		primeFrames = 0
	}

	for {
		if p.closed.Load() || ctx.Err() != nil {
			return ctx.Err()
		}
		readTimeout := 500 * time.Millisecond
		if awaitingSyncMarker {
			rem := time.Until(syncMarkerDeadline)
			if rem <= 0 {
				rem = 10 * time.Millisecond
			}
			if rem < readTimeout {
				readTimeout = rem
			}
		} else if len(primeQueue) > 0 {
			readTimeout = 60 * time.Millisecond
		}
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				p.mu.Lock()
				ctrl := p.controller
				p.mu.Unlock()
				if awaitingSyncMarker && !time.Now().Before(syncMarkerDeadline) {
					awaitingSyncMarker = false
				}
				if len(primeQueue) > 0 && !awaitingSyncMarker {
					flushPrime(ctrl)
					continue
				}
				if !awaitingSyncMarker {
					releaseIfActive()
				}
				continue
			}
			if p.closed.Load() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if n < 12 {
			continue
		}
		pkt, err := ParseRTP(buf[:n])
		if err != nil {
			continue
		}

		p.mu.Lock()
		active := p.active
		ctrl := p.controller
		p.mu.Unlock()

		// For Phone PTT (SSRC=0x41503250), acquire audio focus immediately on packet #1
		// during the phone's silent pre-roll, drain any backlog queued while stopping
		// AirPlay/BT/Cast so slower rooms stay aligned with faster rooms, then align on
		// the RTP Marker packet with a ~64ms (2816 frames / 8 packets) post-marker buffer.
		if !active && ctrl != nil && pkt.Header.SSRC == 0x41503250 {
			if !startSession(ctrl, pkt) {
				continue
			}
			isPrerollSilence := !pkt.Header.Marker && isAllZeroPayload(pkt.Payload)
			if isPrerollSilence {
				awaitingSyncMarker = true
				syncMarkerDeadline = time.Now().Add(450 * time.Millisecond)
			} else {
				awaitingSyncMarker = false
				p.jitter.Reset()
				primeQueue = append(primeQueue, pkt)
			}
			for drained := 0; drained < 64; drained++ {
				_ = conn.SetReadDeadline(time.Now().Add(2 * time.Millisecond))
				dn, _, derr := conn.ReadFrom(buf)
				if derr != nil {
					break
				}
				if dn < 12 {
					continue
				}
				dpkt, perr := ParseRTP(buf[:dn])
				if perr != nil || dpkt.Header.SSRC != 0x41503250 {
					continue
				}
				if awaitingSyncMarker && !dpkt.Header.Marker && isAllZeroPayload(dpkt.Payload) {
					continue
				}
				if awaitingSyncMarker {
					awaitingSyncMarker = false
					p.jitter.Reset()
				}
				primeQueue = append(primeQueue, dpkt)
				if len(primeQueue) > 8 {
					primeQueue = primeQueue[len(primeQueue)-8:]
				}
			}
			if len(primeQueue) > 0 {
				primeFrames = 0
				for _, qp := range primeQueue {
					primeFrames += packetFrames(qp)
				}
				if primeFrames >= 2816 || len(primeQueue) >= 8 {
					flushPrime(ctrl)
				}
			}
			continue
		}

		if active && awaitingSyncMarker && pkt.Header.SSRC == 0x41503250 {
			if !pkt.Header.Marker && isAllZeroPayload(pkt.Payload) && time.Now().Before(syncMarkerDeadline) {
				continue
			}
			awaitingSyncMarker = false
			p.jitter.Reset()
			primeQueue = append(primeQueue, pkt)
			primeFrames += packetFrames(pkt)
			if primeFrames >= 2816 || len(primeQueue) >= 8 {
				flushPrime(ctrl)
			}
			continue
		}

		if active && len(primeQueue) > 0 {
			primeQueue = append(primeQueue, pkt)
			primeFrames += packetFrames(pkt)
			maxPrimeFrames, maxPrimePackets := 2112, 6
			if pkt.Header.SSRC == 0x41503250 {
				maxPrimeFrames, maxPrimePackets = 2816, 8
			}
			if primeFrames < maxPrimeFrames && len(primeQueue) < maxPrimePackets {
				continue
			}
			flushPrime(ctrl)
			continue
		}

		if !active && ctrl != nil {
			// Generic AES67 stream: pre-buffer ~48 ms (2112 frames) before opening hw:0,0.
			primeQueue = append(primeQueue, pkt)
			primeFrames += packetFrames(pkt)
			if primeFrames < 2112 && len(primeQueue) < 6 {
				continue
			}
			flushPrime(ctrl)
			continue
		}

		writeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		err = p.IngestPacket(writeCtx, pkt)
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "aes67 ingest error: %v\n", err)
			releaseIfActive()
		}
	}
}

// Close closes any bound UDP listener.
func (p *Producer) Close() error {
	p.closed.Store(true)
	p.mu.Lock()
	conn := p.udpConn
	p.udpConn = nil
	p.mu.Unlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// CompositeAnnouncementProducer routes "aes67-*" sessions to the AES67 RTP
// producer and all other announcement sessions (stored chimes, sirens, pushed
// WAV assets) to the WAV announcement producer.
type CompositeAnnouncementProducer struct {
	wav   playback.Producer
	aes67 *Producer
}

// NewCompositeAnnouncementProducer joins a WAV announcement producer with an
// AES67 RTP producer under the single source.Announcement registration slot.
func NewCompositeAnnouncementProducer(wav playback.Producer, aes67Prod *Producer) *CompositeAnnouncementProducer {
	return &CompositeAnnouncementProducer{
		wav:   wav,
		aes67: aes67Prod,
	}
}

func (c *CompositeAnnouncementProducer) Idle(ctx context.Context) (bool, error) {
	wIdle, err := c.wav.Idle(ctx)
	if err != nil || !wIdle {
		return wIdle, err
	}
	if c.aes67 == nil {
		return true, nil
	}
	return c.aes67.Idle(ctx)
}

func (c *CompositeAnnouncementProducer) Start(ctx context.Context, req playback.StartRequest) (playback.Started, error) {
	if c.aes67 != nil && len(req.Session.ID) >= 6 && req.Session.ID[:6] == "aes67-" {
		r := req
		if r.Format.Rate != 44100 && r.Format.Rate != 48000 {
			r.Format = pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}
		}
		started, err := c.aes67.Start(ctx, r)
		if err != nil {
			return playback.Started{}, err
		}
		started.Format = req.Format
		return started, nil
	}
	return c.wav.Start(ctx, req)
}

func (c *CompositeAnnouncementProducer) Stop(ctx context.Context, h playback.Handle) (playback.Stopped, error) {
	if c.aes67 != nil && h.Process.ID == c.aes67.processID {
		return c.aes67.Stop(ctx, h)
	}
	return c.wav.Stop(ctx, h)
}
