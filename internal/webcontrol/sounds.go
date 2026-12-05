package webcontrol

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"speakerplatform/internal/announcement"
)

const (
	maxSoundFileSize = 2 * 1024 * 1024 // 2 MiB per sound asset
	maxSoundAssets   = 16
)

var validSoundFilename = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}\.(wav|mp3|ogg)$`)

type toneSegment struct {
	freqStart   float64
	freqEnd     float64
	durationSec float64
	amplitude   float64
	decay       float64
}

// generateToneWAV synthesizes a valid mono 44.1kHz 16-bit PCM WAV file with acoustic tone waveforms.
func generateToneWAV(sampleRate int, segments []toneSegment) []byte {
	var allSamples []int16
	for _, seg := range segments {
		numSamples := int(float64(sampleRate) * seg.durationSec)
		for i := 0; i < numSamples; i++ {
			t := float64(i) / float64(sampleRate)
			envelope := 1.0
			attackSamples := sampleRate / 200 // 5ms attack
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
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataSize))
	for i, s := range allSamples {
		binary.LittleEndian.PutUint16(buf[44+i*2:46+i*2], uint16(s))
	}
	return buf
}

// SoundAsset represents a verified onboard notification or chime audio asset.
type SoundAsset struct {
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	Format     string    `json:"format"`
	UploadedAt time.Time `json:"uploaded_at"`
	Data       []byte    `json:"-"`
}

// SoundRegistry stores onboard chimes with strict limits to prevent storage exhaustion.
type SoundRegistry struct {
	mu     sync.RWMutex
	sounds map[string]SoundAsset
}

func newSoundRegistry() *SoundRegistry {
	r := &SoundRegistry{
		sounds: make(map[string]SoundAsset),
	}
	now := time.Now().UTC()
	const sr = 44100

	// 1. Doorbell Ding-Dong (880Hz Ding then 659Hz Dong)
	dingDong := generateToneWAV(sr, []toneSegment{
		{freqStart: 880.0, durationSec: 0.45, amplitude: 18000, decay: 3.5},
		{freqStart: 659.25, durationSec: 0.75, amplitude: 18000, decay: 2.8},
	})
	r.sounds["doorbell-dingdong.wav"] = SoundAsset{
		Name:       "doorbell-dingdong.wav",
		Size:       int64(len(dingDong)),
		Format:     "audio/wav",
		UploadedAt: now,
		Data:       dingDong,
	}

	// 2. Westminster Quarters (4-note sequence)
	westminster := generateToneWAV(sr, []toneSegment{
		{freqStart: 830.6, durationSec: 0.35, amplitude: 16000, decay: 3.0},
		{freqStart: 739.9, durationSec: 0.35, amplitude: 16000, decay: 3.0},
		{freqStart: 659.2, durationSec: 0.35, amplitude: 16000, decay: 3.0},
		{freqStart: 493.9, durationSec: 0.65, amplitude: 16000, decay: 2.2},
	})
	r.sounds["westminster-quarters.wav"] = SoundAsset{
		Name:       "westminster-quarters.wav",
		Size:       int64(len(westminster)),
		Format:     "audio/wav",
		UploadedAt: now,
		Data:       westminster,
	}

	// 3. Subtle Ping (1046.5Hz quick ping)
	subtlePing := generateToneWAV(sr, []toneSegment{
		{freqStart: 1046.5, durationSec: 0.22, amplitude: 14000, decay: 12.0},
	})
	r.sounds["subtle-ping.wav"] = SoundAsset{
		Name:       "subtle-ping.wav",
		Size:       int64(len(subtlePing)),
		Format:     "audio/wav",
		UploadedAt: now,
		Data:       subtlePing,
	}

	// 4. Emergency Siren (Sweeping frequency 600Hz <-> 1500Hz)
	siren := generateToneWAV(sr, []toneSegment{
		{freqStart: 600.0, freqEnd: 1500.0, durationSec: 0.6, amplitude: 22000, decay: 0.05},
		{freqStart: 1500.0, freqEnd: 600.0, durationSec: 0.6, amplitude: 22000, decay: 0.05},
	})
	r.sounds["emergency-siren.wav"] = SoundAsset{
		Name:       "emergency-siren.wav",
		Size:       int64(len(siren)),
		Format:     "audio/wav",
		UploadedAt: now,
		Data:       siren,
	}

	// 5. Emergency Alarm (Pulsed alarm beeps)
	alarm := generateToneWAV(sr, []toneSegment{
		{freqStart: 950.0, durationSec: 0.2, amplitude: 22000, decay: 0.1},
		{freqStart: 0.0, durationSec: 0.08, amplitude: 0, decay: 1.0},
		{freqStart: 950.0, durationSec: 0.2, amplitude: 22000, decay: 0.1},
		{freqStart: 0.0, durationSec: 0.08, amplitude: 0, decay: 1.0},
		{freqStart: 950.0, durationSec: 0.35, amplitude: 22000, decay: 0.1},
	})
	r.sounds["emergency-alarm.wav"] = SoundAsset{
		Name:       "emergency-alarm.wav",
		Size:       int64(len(alarm)),
		Format:     "audio/wav",
		UploadedAt: now,
		Data:       alarm,
	}
	return r
}

func (r *SoundRegistry) List() []SoundAsset {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SoundAsset, 0, len(r.sounds))
	for _, s := range r.sounds {
		out = append(out, s)
	}
	return out
}

func (r *SoundRegistry) Get(name string) (SoundAsset, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.sounds[name]
	return s, ok
}

func (r *SoundRegistry) Save(name, format string, data []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !validSoundFilename.MatchString(name) {
		return errors.New("invalid sound filename (letters, numbers, hyphens, underscores + .wav/.mp3/.ogg)")
	}
	if len(data) > maxSoundFileSize {
		return fmt.Errorf("file size exceeds maximum limit of %d bytes", maxSoundFileSize)
	}
	if _, exists := r.sounds[name]; !exists && len(r.sounds) >= maxSoundAssets {
		return fmt.Errorf("sound storage capacity reached (max %d sounds)", maxSoundAssets)
	}
	// Verify header magic
	if strings.HasSuffix(name, ".wav") {
		if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
			return errors.New("invalid WAV file header (must be RIFF WAVE)")
		}
	} else if strings.HasSuffix(name, ".ogg") {
		if len(data) < 4 || string(data[:4]) != "OggS" {
			return errors.New("invalid OGG file header")
		}
	}
	r.sounds[name] = SoundAsset{
		Name:       name,
		Size:       int64(len(data)),
		Format:     format,
		UploadedAt: time.Now().UTC(),
		Data:       data,
	}
	return nil
}

// SaveEphemeral stores notification audio that was pushed or fetched for one
// announcement. Unlike an operator-uploaded chime it may be replaced: when the
// registry is full the oldest ephemeral asset is evicted instead of leaving the
// notification route permanently full.
func (r *SoundRegistry) SaveEphemeral(name, format string, data []byte) error {
	r.mu.Lock()
	if _, exists := r.sounds[name]; !exists && len(r.sounds) >= maxSoundAssets {
		var oldestName string
		var oldest time.Time
		for n, s := range r.sounds {
			if !strings.HasPrefix(n, "pushed-") && !strings.HasPrefix(n, "url-") {
				continue
			}
			if oldestName == "" || s.UploadedAt.Before(oldest) {
				oldestName, oldest = n, s.UploadedAt
			}
		}
		if oldestName != "" {
			delete(r.sounds, oldestName)
		}
	}
	r.mu.Unlock()
	return r.Save(name, format, data)
}

// NotifyRequest dispatches a sound notification, doorbell chime, or emergency siren.
// It prioritizes dynamic pushed audio (AudioData or AudioURL) from Home Assistant or
// custom applications; if omitted, it defaults to the verified sound asset stored on speaker.
type NotifyRequest struct {
	Event     string   `json:"event,omitempty"`      // "doorbell", "siren", "alarm", "notification"
	Sound     string   `json:"sound,omitempty"`      // local stored sound name (fallback)
	Priority  int      `json:"priority,omitempty"`   // 1 (Critical Siren/Alarm), 2 (Alert), 3 (Chime)
	AudioURL  string   `json:"audio_url,omitempty"`  // Remote URL stream pushed from HA / custom app
	AudioData string   `json:"audio_data,omitempty"` // Base64 encoded audio pushed directly
	Devices   []string `json:"devices,omitempty"`
}

// NotifyResponse reports notification dispatch outcome across rooms.
type NotifyResponse struct {
	Event         string           `json:"event"`
	Sound         string           `json:"sound"`
	Priority      int              `json:"priority"`
	ResolvedAudio string           `json:"resolved_audio"` // "pushed_data", "pushed_url", or "stored_asset:<name>"
	Results       []SourceResponse `json:"results"`
}

// ResolveAudioPayload resolves whether dynamic pushed audio or stored asset takes precedence.
// It returns the audio bytes that the session must actually play, not just a name.
func (r *SoundRegistry) ResolveAudioPayload(req *NotifyRequest, fetch func(ctx context.Context, url string) ([]byte, error)) (resolvedSound string, resolvedType string, audio []byte, err error) {
	// Normalize priority
	if req.Priority < 1 || req.Priority > 3 {
		if req.Event == "siren" || req.Event == "alarm" {
			req.Priority = 1
		} else {
			req.Priority = 3
		}
	}

	// 1. Prioritize pushed raw AudioData if supplied
	if strings.TrimSpace(req.AudioData) != "" {
		data, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(req.AudioData))
		if decErr != nil {
			return "", "", nil, fmt.Errorf("invalid base64 in audio_data: %w", decErr)
		}
		if len(data) > maxSoundFileSize {
			return "", "", nil, fmt.Errorf("pushed audio data exceeds maximum limit of %d bytes", maxSoundFileSize)
		}
		// Validate before storing: a rejected payload must not leave an unusable
		// asset behind in the sound registry.
		decoded, _, _, wavErr := announcement.DecodeWAV(data)
		if wavErr != nil {
			return "", "", nil, fmt.Errorf("pushed audio is not playable WAV: %w", wavErr)
		}
		dynName := fmt.Sprintf("pushed-%d.wav", time.Now().UnixNano())
		if err := r.SaveEphemeral(dynName, "audio/wav", data); err != nil {
			return "", "", nil, fmt.Errorf("failed registering pushed audio: %w", err)
		}
		req.Sound = dynName
		return dynName, "pushed_data", decoded, nil
	}

	// 2. Prioritize pushed AudioURL if supplied. The gateway fetches it: the
	// speaker is never asked to make an outbound request, and the bytes are
	// bounded before they reach the daemon.
	if strings.TrimSpace(req.AudioURL) != "" {
		url := strings.TrimSpace(req.AudioURL)
		if fetch == nil {
			return "", "", nil, errors.New("remote announcement audio is not enabled")
		}
		fetchCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		data, fetchErr := fetch(fetchCtx, url)
		if fetchErr != nil {
			return "", "", nil, fmt.Errorf("failed fetching audio_url: %w", fetchErr)
		}
		if len(data) == 0 || len(data) > maxSoundFileSize {
			return "", "", nil, fmt.Errorf("audio_url payload must be 1-%d bytes", maxSoundFileSize)
		}
		decoded, _, _, wavErr := announcement.DecodeWAV(data)
		if wavErr != nil {
			return "", "", nil, fmt.Errorf("audio_url is not playable WAV: %w", wavErr)
		}
		dynName := fmt.Sprintf("url-%d.wav", time.Now().UnixNano())
		if err := r.SaveEphemeral(dynName, "audio/wav", data); err != nil {
			return "", "", nil, fmt.Errorf("failed registering audio_url: %w", err)
		}
		req.Sound = dynName
		return dynName, "pushed_url:" + url, decoded, nil
	}

	// 3. Fallback to stored sound asset
	if req.Sound == "" {
		if req.Priority == 1 {
			if req.Event == "alarm" {
				req.Sound = "emergency-alarm.wav"
			} else {
				req.Sound = "emergency-siren.wav"
			}
		} else {
			req.Sound = "doorbell-dingdong.wav"
		}
	}
	asset, ok := r.Get(req.Sound)
	if !ok {
		return "", "", nil, fmt.Errorf("sound asset %q not found on speaker storage", req.Sound)
	}
	decoded, _, _, wavErr := announcement.DecodeWAV(asset.Data)
	if wavErr != nil {
		return "", "", nil, fmt.Errorf("sound asset %q is not playable WAV: %w", req.Sound, wavErr)
	}
	return req.Sound, "stored_asset:" + req.Sound, decoded, nil
}
