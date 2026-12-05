// Package announcement delivers decoded PCM audio for notifications, chimes,
// and priority alerts directly into the playback controller and ALSA/PCM output pipeline.
package announcement

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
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
	ErrInvalidWAV    = errors.New("invalid or unsupported WAV audio format")
	ErrUnsupportedSR = errors.New("unsupported WAV sample rate")
	ErrNotActive     = errors.New("announcement producer is not active")
	ErrAlreadyActive = errors.New("announcement producer session already active")
	ErrNoAudio       = errors.New("no announcement audio is registered for this session")
	ErrInput         = errors.New("invalid announcement start request")
	ErrAssetTooLarge = errors.New("announcement audio exceeds the size limit")
	ErrAssetCapacity = errors.New("announcement asset capacity reached")
)

// stopCeiling bounds how long Stop waits for the delivery worker to exit. It is
// a variable so a test can exercise the timeout path without a real stall.
var stopCeiling = 2 * time.Second

// Asset limits. A notification registers one short asset; they are evicted in
// insertion order so a long-running daemon cannot accumulate audio forever.
const (
	MaxAssetBytes = 2 << 20
	maxAssets     = 32
	maxAssetTotal = 16 << 20
	maxAssetName  = 64
)

// DecodeWAV parses a standard RIFF/WAVE S16LE audio file and extracts the raw PCM samples.
func DecodeWAV(data []byte) (pcmSamples []byte, sampleRate int, channels int, err error) {
	if len(data) < 44 {
		return nil, 0, 0, ErrInvalidWAV
	}
	if string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, 0, ErrInvalidWAV
	}

	offset := 12
	var audioFormat uint16
	var numChannels uint16
	var sRate uint32
	var bitsPerSample uint16
	var pcmData []byte

	for offset+8 <= len(data) {
		chunkID := string(data[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		offset += 8
		if chunkSize < 0 {
			return nil, 0, 0, ErrInvalidWAV
		}
		if offset+chunkSize > len(data) {
			// A truncated final data chunk is usable; anything else is not.
			if chunkID != "data" {
				return nil, 0, 0, ErrInvalidWAV
			}
			chunkSize = len(data) - offset
		}

		switch chunkID {
		case "fmt ":
			if chunkSize < 16 || offset+16 > len(data) {
				return nil, 0, 0, ErrInvalidWAV
			}
			audioFormat = binary.LittleEndian.Uint16(data[offset : offset+2])
			numChannels = binary.LittleEndian.Uint16(data[offset+2 : offset+4])
			sRate = binary.LittleEndian.Uint32(data[offset+4 : offset+8])
			bitsPerSample = binary.LittleEndian.Uint16(data[offset+14 : offset+16])
			if audioFormat != 1 || bitsPerSample != 16 { // PCM S16LE only
				return nil, 0, 0, fmt.Errorf("%w: format %d bits %d (requires 16-bit PCM)", ErrInvalidWAV, audioFormat, bitsPerSample)
			}
		case "data":
			end := offset + chunkSize
			pcmData = data[offset:end]
		}
		// RIFF chunks are word aligned; odd-sized chunks carry one pad byte.
		offset += chunkSize
		if chunkSize%2 == 1 {
			offset++
		}
	}

	if numChannels < 1 || numChannels > 2 {
		return nil, 0, 0, fmt.Errorf("%w: %d channels (requires mono or stereo)", ErrInvalidWAV, numChannels)
	}
	if sRate < 8000 || sRate > 192000 {
		return nil, 0, 0, fmt.Errorf("%w: %d Hz", ErrUnsupportedSR, sRate)
	}
	// Drop a trailing partial sample frame rather than emitting misaligned bytes.
	frame := int(numChannels) * 2
	if len(pcmData) < frame {
		return nil, 0, 0, ErrInvalidWAV
	}
	pcmData = pcmData[:len(pcmData)-(len(pcmData)%frame)]

	return pcmData, int(sRate), int(numChannels), nil
}

// ConvertToStereoS16LE ensures the PCM buffer is stereo (2 channels). If input is mono,
// each 16-bit sample is duplicated across left and right channels.
func ConvertToStereoS16LE(pcmData []byte, channels int) []byte {
	if channels == 2 {
		return pcmData
	}
	if channels != 1 || len(pcmData)%2 != 0 {
		return pcmData
	}
	numSamples := len(pcmData) / 2
	stereo := make([]byte, numSamples*4)
	for i := 0; i < numSamples; i++ {
		sample := pcmData[i*2 : i*2+2]
		stereo[i*4] = sample[0]
		stereo[i*4+1] = sample[1]
		stereo[i*4+2] = sample[0]
		stereo[i*4+3] = sample[1]
	}
	return stereo
}

// ResampleStereo linearly resamples interleaved stereo S16LE audio. It is a
// bounded-quality converter for short announcements; it is not a claim of
// broadcast-grade sample-rate conversion.
func ResampleStereo(data []byte, from, to int) []byte {
	if from <= 0 || to <= 0 || from == to || len(data) < 8 {
		return data
	}
	frames := len(data) / 4
	outFrames := int(math.Round(float64(frames) * float64(to) / float64(from)))
	if outFrames < 1 {
		return nil
	}
	out := make([]byte, outFrames*4)
	step := float64(from) / float64(to)
	for i := 0; i < outFrames; i++ {
		pos := float64(i) * step
		idx := int(pos)
		frac := pos - float64(idx)
		if idx >= frames-1 {
			copy(out[i*4:], data[(frames-1)*4:frames*4])
			continue
		}
		for ch := 0; ch < 2; ch++ {
			a := float64(int16(binary.LittleEndian.Uint16(data[idx*4+ch*2 : idx*4+ch*2+2])))
			b := float64(int16(binary.LittleEndian.Uint16(data[(idx+1)*4+ch*2 : (idx+1)*4+ch*2+2])))
			v := a + (b-a)*frac
			if v > 32767 {
				v = 32767
			} else if v < -32768 {
				v = -32768
			}
			binary.LittleEndian.PutUint16(out[i*4+ch*2:i*4+ch*2+2], uint16(int16(v)))
		}
	}
	return out
}

type toneSegment struct {
	freqStart   float64
	freqEnd     float64
	durationSec float64
	amplitude   float64
	decay       float64
}

func synthesizeToneWAV(sampleRate int, segments []toneSegment) []byte {
	var allSamples []int16
	for _, seg := range segments {
		numSamples := int(float64(sampleRate) * seg.durationSec)
		for i := 0; i < numSamples; i++ {
			t := float64(i) / float64(sampleRate)
			envelope := 1.0
			attackSamples := sampleRate / 200
			if i < attackSamples {
				envelope = float64(i) / float64(attackSamples)
			} else {
				decayFactor := seg.decay
				if decayFactor <= 0 {
					decayFactor = 3.0
				}
				envelope = math.Exp(-decayFactor * (t - float64(attackSamples)/float64(sampleRate)))
			}
			freq := seg.freqStart
			if seg.freqEnd > 0 && seg.freqEnd != seg.freqStart {
				freq = seg.freqStart + (seg.freqEnd-seg.freqStart)*(float64(i)/float64(numSamples))
			}
			val := seg.amplitude * envelope * math.Sin(2*math.Pi*freq*t)
			if val > 32767 {
				val = 32767
			} else if val < -32768 {
				val = -32768
			}
			allSamples = append(allSamples, int16(val))
		}
	}

	dataSize := len(allSamples) * 2
	fileSize := 36 + dataSize
	buf := make([]byte, 44+dataSize)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(fileSize))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1) // Mono
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*2)) // byte rate, mono S16
	binary.LittleEndian.PutUint16(buf[32:34], 2)                    // block align
	binary.LittleEndian.PutUint16(buf[34:36], 16)                   // bits per sample
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataSize))
	for i, s := range allSamples {
		binary.LittleEndian.PutUint16(buf[44+i*2:46+i*2], uint16(s))
	}
	return buf
}

type asset struct {
	data []byte
	at   time.Time
}

// Producer implements playback.Producer for notification chimes, bells, and emergency sirens.
type Producer struct {
	mu          sync.Mutex
	processID   string
	instanceHex string
	generation  uint64
	sounds      map[string][]byte
	assets      map[string]asset
	assetOrder  []string
	assetTotal  int

	active   bool
	handle   playback.Handle
	lease    source.Ticket
	input    *playback.Input
	format   pcm.Format
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce bool
	onEnd    func(source.Ticket, playback.Handle)

	volumePct   atomic.Int32
	framesCount atomic.Uint64
}

// NewProducer creates an announcement playback producer with built-in chimes and alerts.
func NewProducer() (*Producer, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	inst := hex.EncodeToString(raw[:])

	p := &Producer{
		processID:   "announcement_player",
		instanceHex: inst,
		sounds:      make(map[string][]byte),
		assets:      make(map[string]asset),
	}
	p.volumePct.Store(100)

	const sr = 44100
	// Doorbell Ding-Dong
	p.sounds["doorbell"] = synthesizeToneWAV(sr, []toneSegment{
		{freqStart: 880.0, durationSec: 0.35, amplitude: 18000, decay: 3.5},
		{freqStart: 659.25, durationSec: 0.55, amplitude: 18000, decay: 2.8},
	})
	// Westminster Quarters
	p.sounds["westminster"] = synthesizeToneWAV(sr, []toneSegment{
		{freqStart: 830.6, durationSec: 0.25, amplitude: 16000, decay: 3.0},
		{freqStart: 739.9, durationSec: 0.25, amplitude: 16000, decay: 3.0},
		{freqStart: 659.2, durationSec: 0.25, amplitude: 16000, decay: 3.0},
		{freqStart: 493.9, durationSec: 0.45, amplitude: 16000, decay: 2.2},
	})
	// Subtle Ping
	p.sounds["ping"] = synthesizeToneWAV(sr, []toneSegment{
		{freqStart: 1046.5, durationSec: 0.2, amplitude: 14000, decay: 10.0},
	})
	// Emergency Siren
	p.sounds["siren"] = synthesizeToneWAV(sr, []toneSegment{
		{freqStart: 600.0, freqEnd: 1500.0, durationSec: 0.4, amplitude: 22000, decay: 0.1},
		{freqStart: 1500.0, freqEnd: 600.0, durationSec: 0.4, amplitude: 22000, decay: 0.1},
	})

	return p, nil
}

// SetSessionEndHandler registers a callback invoked once when a started session
// finishes its audio without an explicit Stop. The handler must release playback
// ownership through the controller's verified release path; it runs on its own
// goroutine and must not block the delivery loop.
func (p *Producer) SetSessionEndHandler(fn func(source.Ticket, playback.Handle)) {
	p.mu.Lock()
	p.onEnd = fn
	p.mu.Unlock()
}

// SetVolumePercent sets the per-source announcement/automation volume (0-100%).
func (p *Producer) SetVolumePercent(pct int) {
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	p.volumePct.Store(int32(pct))
}

// VolumePercent returns the configured announcement/automation volume (0-100%).
func (p *Producer) VolumePercent() int {
	return int(p.volumePct.Load())
}

// ScalePCM scales S16LE PCM samples by pct (0-100%) using Q15 fixed-point gain.
func ScalePCM(stereoPCM []byte, pct int) []byte {
	if pct >= 100 || len(stereoPCM) < 2 {
		return stereoPCM
	}
	out := make([]byte, len(stereoPCM))
	if pct <= 0 {
		return out
	}
	gainQ15 := int32((pct*32768 + 50) / 100)
	for i := 0; i+1 < len(stereoPCM); i += 2 {
		s := int32(int16(binary.LittleEndian.Uint16(stereoPCM[i : i+2])))
		scaled := (s * gainQ15) >> 15
		if scaled > 32767 {
			scaled = 32767
		} else if scaled < -32768 {
			scaled = -32768
		}
		binary.LittleEndian.PutUint16(out[i:i+2], uint16(int16(scaled)))
	}
	return out
}

// RegisterSound loads or overrides a named WAV audio asset. The name must match
// the session identifier exactly or appear as a whole token inside it.
func (p *Producer) RegisterSound(name string, wavData []byte) error {
	clean := strings.ToLower(strings.TrimSpace(name))
	if clean == "" || len(clean) > maxAssetName {
		return ErrInputName
	}
	if len(wavData) == 0 || len(wavData) > MaxAssetBytes {
		return ErrAssetTooLarge
	}
	if _, _, _, err := DecodeWAV(wavData); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sounds[clean] = wavData
	return nil
}

// ErrInputName reports an unusable asset name.
var ErrInputName = errors.New("invalid announcement asset name")

// assetNamePattern bounds the characters an asset name or session token may use,
// so a token cannot collide with session-id syntax or a path.
var assetNamePattern = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)

// PutAsset stores validated announcement audio under an opaque token. The
// control plane registers the exact bytes it resolved for a notification and
// then names that token in the session id, so a session plays the audio it
// actually selected instead of a name-resemblance guess.
func (p *Producer) PutAsset(token string, wavData []byte) error {
	token = strings.ToLower(strings.TrimSpace(token))
	if !assetNamePattern.MatchString(token) {
		return ErrInputName
	}
	if len(wavData) == 0 || len(wavData) > MaxAssetBytes {
		return ErrAssetTooLarge
	}
	if _, _, _, err := DecodeWAV(wavData); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if old, exists := p.assets[token]; exists {
		p.assetTotal -= len(old.data)
	} else {
		p.assetOrder = append(p.assetOrder, token)
	}
	for len(p.assets) > maxAssets || (p.assetTotal+len(wavData) > maxAssetTotal && len(p.assetOrder) > 1) {
		oldest := p.assetOrder[0]
		p.assetOrder = p.assetOrder[1:]
		if evicted, ok := p.assets[oldest]; ok {
			p.assetTotal -= len(evicted.data)
			delete(p.assets, oldest)
		}
	}
	if p.assetTotal+len(wavData) > maxAssetTotal {
		return ErrAssetCapacity
	}
	p.assets[token] = asset{data: append([]byte(nil), wavData...), at: time.Now()}
	p.assetTotal += len(wavData)
	return nil
}

// Assets returns the number of registered notification assets (test/diagnostic use).
func (p *Producer) Assets() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.assets)
}

// HasAsset reports whether audio is registered under token.
func (p *Producer) HasAsset(token string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.assets[strings.ToLower(strings.TrimSpace(token))]
	return ok
}

// Idle reports whether no announcement is actively occupying the output.
func (p *Producer) Idle(_ context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.active, nil
}

// resolve picks the audio for a session: an exact asset token, an exact
// registered name, or an explicitly named built-in. Anything else is an error,
// never a silent doorbell.
func (p *Producer) resolve(sessionID string) ([]byte, error) {
	lower := strings.ToLower(sessionID)
	if a, ok := p.assets[lower]; ok {
		return a.data, nil
	}
	if wav, ok := p.sounds[lower]; ok {
		return wav, nil
	}
	if token, ok := tokenFromSession(lower); ok {
		if a, ok := p.assets[token]; ok {
			return a.data, nil
		}
		// A notification session names one specific asset. Falling back to a
		// similar-sounding built-in here is how a custom announcement ends up
		// playing the doorbell, so this is a hard error.
		return nil, fmt.Errorf("%w: session %q names no registered asset", ErrNoAudio, sessionID)
	}
	// Non-notification session ids are hand-written and may name a built-in by
	// whole token, e.g. "manual-doorbell-2". Only whole separated tokens match.
	for _, field := range strings.FieldsFunc(lower, func(r rune) bool { return r == '-' || r == '_' || r == '.' }) {
		if wav, ok := p.sounds[field]; ok {
			return wav, nil
		}
	}
	return nil, fmt.Errorf("%w: session %q", ErrNoAudio, sessionID)
}

func tokenFromSession(lower string) (string, bool) {
	const prefix = "notify-"
	if !strings.HasPrefix(lower, prefix) {
		return "", false
	}
	rest := lower[len(prefix):]
	cut := strings.LastIndexByte(rest, '-')
	if cut <= 0 {
		return "", false
	}
	return rest[:cut], true
}

// Start acquires output routing and begins streaming decoded PCM frames into Input.
func (p *Producer) Start(ctx context.Context, req playback.StartRequest) (playback.Started, error) {
	if req.Input == nil {
		return playback.Started{}, ErrInput
	}
	p.mu.Lock()
	if p.active {
		p.mu.Unlock()
		return playback.Started{}, ErrAlreadyActive
	}
	wavBytes, err := p.resolve(req.Session.ID)
	if err != nil {
		p.mu.Unlock()
		return playback.Started{}, err
	}
	p.generation++
	handle := playback.Handle{
		Process: receiver.Token{
			ID:         p.processID,
			Instance:   p.instanceHex,
			Generation: p.generation,
		},
		Session: fmt.Sprintf("announce_%d", p.generation),
	}

	p.active = true
	p.handle = handle
	p.input = req.Input
	p.lease = req.Lease
	p.format = req.Format
	p.stopCh = make(chan struct{})
	p.doneCh = make(chan struct{})
	p.stopOnce = false
	p.framesCount.Store(0)
	stopCh := p.stopCh
	doneCh := p.doneCh
	input := p.input
	p.mu.Unlock()

	// Decode WAV into stereo S16LE PCM frames at the registered output rate.
	pcmData, srcRate, channels, err := DecodeWAV(wavBytes)
	if err != nil {
		p.abortStart()
		return playback.Started{}, err
	}
	stereoPCM := ConvertToStereoS16LE(pcmData, channels)
	if int(req.Format.Rate) > 0 {
		stereoPCM = ResampleStereo(stereoPCM, srcRate, int(req.Format.Rate))
	}
	if len(stereoPCM) < 4 || len(stereoPCM)%4 != 0 {
		p.abortStart()
		return playback.Started{}, ErrInvalidWAV
	}
	stereoPCM = ScalePCM(stereoPCM, int(p.volumePct.Load()))

	// Launch audio delivery goroutine feeding PCM frames to playback.Input. It
	// notifies the owner on every exit path, including a write failure: a session
	// that stops delivering but keeps owning output blocks every later source.
	go func() {
		p.deliver(stopCh, input, stereoPCM, int(req.Format.Rate))
		close(doneCh)
		p.finish(handle, req.Lease)
	}()

	return playback.Started{
		Lease:  req.Lease,
		Handle: handle,
		Format: req.Format,
		Routed: true,
	}, nil
}

func (p *Producer) abortStart() {
	p.mu.Lock()
	p.active = false
	p.input = nil
	p.stopCh = nil
	p.doneCh = nil
	p.mu.Unlock()
}

// deliver writes the whole buffer at real-time pace and reports whether it
// reached the end. Pacing is deadline based, so a blocking output driver slows
// delivery without being slowed twice, and an explicit stop is honoured within
// one chunk.
func (p *Producer) deliver(stopCh <-chan struct{}, input *playback.Input, stereoPCM []byte, rate int) bool {
	const frameBytes = 4 // S16LE stereo
	const chunkFrames = 512
	const chunkSize = chunkFrames * frameBytes
	if rate <= 0 {
		rate = 44100
	}
	start := time.Now()
	var sentFrames uint64

	for offset := 0; offset < len(stereoPCM); offset += chunkSize {
		select {
		case <-stopCh:
			return false
		default:
		}

		end := offset + chunkSize
		if end > len(stereoPCM) {
			end = len(stereoPCM)
		}
		chunk := stereoPCM[offset:end]

		// A full command queue is a transient condition, not the end of the audio.
		var writeErr error
		for attempt := 0; attempt < 6; attempt++ {
			writeCtx, writeCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			writeErr = input.Write(writeCtx, chunk)
			writeCancel()
			if writeErr == nil || !errors.Is(writeErr, pcm.ErrBusy) {
				break
			}
			select {
			case <-stopCh:
				return false
			case <-time.After(5 * time.Millisecond):
			}
		}
		if writeErr != nil {
			return false
		}
		sentFrames += uint64(len(chunk) / frameBytes)
		p.framesCount.Add(uint64(len(chunk) / frameBytes))

		// Sleep only for the time still owed at real-time rate.
		due := time.Duration(float64(sentFrames) / float64(rate) * float64(time.Second))
		if wait := due - time.Since(start); wait > 0 {
			select {
			case <-stopCh:
				return false
			case <-time.After(wait):
			}
		}
	}
	return true
}

// finish records that the delivery worker exited and tells the owner to release
// output ownership through the verified stop path. It deliberately keeps
// active=true until that release completes, so a racing Stop cannot be mistaken
// for "nothing to stop".
func (p *Producer) finish(handle playback.Handle, lease source.Ticket) {
	p.mu.Lock()
	// A Stop in progress already owns the release path; notifying here would
	// start a competing release for the same lease.
	if !p.active || p.handle != handle || p.stopOnce {
		p.mu.Unlock()
		return
	}
	onEnd := p.onEnd
	p.mu.Unlock()

	if onEnd != nil {
		go onEnd(lease, handle)
	}
}

// Stop terminates active announcement playback and flushes PCM delivery. It
// reports Stopped only when the delivery worker has actually exited.
func (p *Producer) Stop(ctx context.Context, h playback.Handle) (playback.Stopped, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if !p.active || p.handle != h {
		p.mu.Unlock()
		return playback.Stopped{Handle: h, Stopped: false}, nil
	}
	if !p.stopOnce {
		p.stopOnce = true
		close(p.stopCh)
	}
	doneCh := p.doneCh
	p.mu.Unlock()

	// Bound the wait by both the caller's context and a hard ceiling; never claim
	// release evidence for a worker that has not exited.
	timer := time.NewTimer(stopCeiling)
	defer timer.Stop()
	select {
	case <-doneCh:
	case <-ctx.Done():
		return playback.Stopped{Handle: h, Stopped: false}, ctx.Err()
	case <-timer.C:
		return playback.Stopped{Handle: h, Stopped: false}, fmt.Errorf("announcement worker did not exit within %s", stopCeiling)
	}

	p.mu.Lock()
	if p.handle != h {
		p.mu.Unlock()
		return playback.Stopped{Handle: h, Stopped: false}, nil
	}
	p.active = false
	p.input = nil
	p.stopCh = nil
	p.doneCh = nil
	p.mu.Unlock()

	return playback.Stopped{
		Handle:  h,
		Stopped: true,
	}, nil
}

// FramesDelivered returns the total count of PCM frames written to the output pipeline.
func (p *Producer) FramesDelivered() uint64 {
	return p.framesCount.Load()
}
