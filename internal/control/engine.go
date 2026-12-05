// Package control owns command serialization, state and a bounded event feed.
package control

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sync"
	"time"

	"speakerplatform/internal/legacy"
	"speakerplatform/internal/source"
)

const APIVersion = 1
const SchemaVersion = "1.3"
const btPinPersistPath = "/system/chrome/rw/bt-pin.json"

var (
	ErrConflict               = errors.New("request id already used for another command")
	ErrBusy                   = errors.New("bounded command capacity exhausted")
	ErrClosed                 = errors.New("controller stopped")
	ErrSystemActionInProgress = errors.New("system action already in progress")
	ErrHighPriorityActive     = errors.New("high_priority_active: speaker is locked for high-priority playback")
)
var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Apply returns typed simulation or bridge evidence, never an acoustic effect.
// No physical backend is enabled by this interface.
type Backend interface {
	Name() string
	Initial() map[string]int
	Apply(context.Context, string, int) ApplyResult
}

// HardwareAudioState describes the physical amplifier volume, left/right channel trim,
// mute, input source, and Bluetooth readiness.
type HardwareAudioState struct {
	Volume              int    `json:"volume"`
	LeftVolume          int    `json:"left_volume"`
	RightVolume         int    `json:"right_volume"`
	ChannelsLinked      bool   `json:"channels_linked"`
	OutputMode          int    `json:"output_mode"`
	Muted               bool   `json:"muted"`
	Source              string `json:"source"`
	BluetoothRadioReady *bool  `json:"bluetooth_radio_ready,omitempty"`
	BluetoothService    string `json:"bluetooth_service,omitempty"`
	BluetoothConnected  bool   `json:"bluetooth_connected"`
	BluetoothPeerName   string `json:"bluetooth_peer_name,omitempty"`
	BluetoothPeerAddr   string `json:"bluetooth_peer_addr,omitempty"`
	BluetoothLocalAddr  string `json:"bluetooth_local_addr,omitempty"`
	WifiRSSIDbm         *int   `json:"wifi_rssi_dbm,omitempty"`
	WifiSignalPct       *int   `json:"wifi_signal_pct,omitempty"`
	WifiNoiseDbm        *int   `json:"wifi_noise_dbm,omitempty"`
	WifiLinkQuality     *int   `json:"wifi_link_quality,omitempty"`
	AirPlayActive       bool   `json:"airplay_active"`
	AirPlayClientName   string `json:"airplay_client_name,omitempty"`
	AirPlayTitle        string `json:"airplay_title,omitempty"`
	AirPlayArtist       string `json:"airplay_artist,omitempty"`
	PriorityLevel       string `json:"priority_level,omitempty"`
	PriorityOwner       string `json:"priority_owner,omitempty"`
	PriorityLabel       string `json:"priority_label,omitempty"`
	PriorityExpiresAt   int64  `json:"priority_expires_at,omitempty"`
}

// HardwareAudioUpdate requests changes to hardware master volume, L/R channel volumes, mute, or input source.
type HardwareAudioUpdate struct {
	Volume         *int
	LeftVolume     *int
	RightVolume    *int
	ChannelsLinked *bool
	Muted          *bool
	Source         *string
	BypassPriority bool
}

// HardwareAudioController is optionally implemented by physical UART backends that
// drive the STM32 amplifier volume/mute/source registers over `/dev/ttyS0`.
type HardwareAudioController interface {
	HardwareAudioStatus() HardwareAudioState
	SetHardwareAudio(volume *int, muted *bool, source *string) (HardwareAudioState, error)
}

// HardwareAudioUpdater extends HardwareAudioController with per-channel L/R volume control.
type HardwareAudioUpdater interface {
	HardwareAudioController
	UpdateHardwareAudio(req HardwareAudioUpdate) (HardwareAudioState, error)
}

// HardwareAudioWaker is optionally implemented by physical UART backends
// whose MCU amplifier can enter standby while idle and needs an idempotent
// wake/unmute refresh when playback begins.
type HardwareAudioWaker interface {
	WakeAudioOutput() error
}

type Setting struct {
	Desired    any       `json:"desired"`
	Reported   any       `json:"reported"`
	Fresh      bool      `json:"fresh"`
	ObservedAt time.Time `json:"observed_at"`
	Provenance string    `json:"provenance"`
}
type Snapshot struct {
	APIVersion        int                `json:"api_version"`
	SchemaVersion     string             `json:"schema_version"`
	BootID            string             `json:"boot_id"`
	Revision          uint64             `json:"revision"`
	Backend           string             `json:"backend"`
	HardwareConnected bool               `json:"hardware_connected"`
	Settings          map[string]Setting `json:"settings"`
	Source            SourceState        `json:"source"`
	Health            Health             `json:"health"`
}
type Command struct {
	ID         string     `json:"id"`
	Field      string     `json:"field"`
	Value      any        `json:"value"`
	Status     string     `json:"status"`
	Evidence   string     `json:"evidence"`
	Error      string     `json:"error,omitempty"`
	AcceptedAt time.Time  `json:"accepted_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	raw        int
	deadline   time.Time
}
type Event struct {
	Type          string              `json:"type"`
	Snapshot      Snapshot            `json:"snapshot"`
	Command       *Command            `json:"command,omitempty"`
	SourceCommand *SourceCommand      `json:"source_command,omitempty"`
	HardwareAudio *HardwareAudioState `json:"hardware_audio,omitempty"`
}
type Options struct {
	QueueDepth            int
	SimulateSources       bool
	SourceSimulationDelay time.Duration
	SourceRunner          *source.Runner
}
type Engine struct {
	mu                 sync.Mutex
	backend            Backend
	sourceRunner       *source.Runner
	sourceSnapshot     source.Snapshot
	sourceReported     string
	sourceFresh        bool
	sourceObservedAt   time.Time
	sourceProvenance   string
	sourceCommands     map[string]SourceCommand
	sourceOrder        []string
	bootID             string
	revision           uint64
	settings           map[string]Setting
	commands           map[string]Command
	order              []string
	queue              chan string
	ctx                context.Context
	cancel             context.CancelFunc
	done               chan struct{}
	closed             bool
	subs               map[uint64]chan Event
	nextSub            uint64
	lastControlSuccess time.Time
	lastControlFailure time.Time
	controlFailures    uint64
	announcementAssets AnnouncementAssetSink
	policyHook         SoftwarePolicyHook
	systemHook         SystemActionHook
	admin              *adminState
	airplayPassword    string
	bluetoothPin       string
	toneOffsets        ToneOffsets
	hwAudio            HardwareAudioState
	channelAudio       ChannelAudioState
}

type persistedBluetoothPin struct {
	Enabled bool   `json:"enabled"`
	Pin     string `json:"pin"`
}

// BluetoothPinHook is optionally implemented by SoftwarePolicyHook adapters to
// configure static Bluetooth legacy PIN pairing without closing HCI_CHANNEL_USER.
type BluetoothPinHook interface {
	OnBluetoothPin(enabled bool, pin string)
}

// BluetoothPeerProvider is optionally implemented by SoftwarePolicyHook adapters to
// report the connected Bluetooth Classic peer and local controller BD_ADDR.
type BluetoothPeerProvider interface {
	BluetoothPeerState() (connected bool, peerName, peerAddr, localAddr string)
}

// PlaybackMetadata captures live AirPlay playback/client identity and active
// playback priority locks exposed on HardwareAudioState.
type PlaybackMetadata struct {
	AirPlayActive     bool
	AirPlayClientName string
	AirPlayTitle      string
	AirPlayArtist     string
	PriorityLevel     string
	PriorityOwner     string
	PriorityLabel     string
	PriorityExpiresAt int64
}

// PlaybackStateProvider is optionally implemented by SoftwarePolicyHook adapters
// to supply live AirPlay metadata and high-priority playback lock status.
type PlaybackStateProvider interface {
	PlaybackState() PlaybackMetadata
}

// PlaybackPriorityHook is optionally implemented by SoftwarePolicyHook adapters
// to set or clear high-priority playback locks.
type PlaybackPriorityHook interface {
	SetPlaybackPriority(priority, owner, label string, ttlSec int) error
	ClearPlaybackPriority(force bool) error
}

// HardwareVolumeHook is optionally implemented by SoftwarePolicyHook adapters to
// push hardware volume updates back to connected AVRCP Bluetooth peers.
type HardwareVolumeHook interface {
	OnHardwareVolume(pct int)
}

// SoftwarePolicyHook receives confirmed daemon-policy changes so attached
// runtime adapters (AirPlay auth config, announcement/AES67 PCM gain, and
// Bluetooth guest pairing) stay synchronized with Engine state.
type SoftwarePolicyHook interface {
	OnSoftwareVolume(field string, pct int)
	OnAirPlayAuth(enabled bool, configSnippet string)
	OnBluetoothGuestPairing(allow bool)
}

// SystemActionHook handles host lifecycle requests for software reset, OS reboot, and factory reset.
type SystemActionHook interface {
	OnSoftwareReset() error
	OnReboot() error
	OnFactoryReset() error
}

// AirPlayAvailabilityHook is optionally implemented by SoftwarePolicyHook
// adapters that manage an external shairport-sync receiver process.
type AirPlayAvailabilityHook interface {
	OnAirPlayAvailable(enabled bool)
}

// BluetoothAvailabilityHook is optionally implemented by SoftwarePolicyHook
// adapters that manage the local Linux Bluetooth HCI radio (hci0).
type BluetoothAvailabilityHook interface {
	OnBluetoothAvailable(enabled bool)
}

// AuxAvailabilityHook applies exclusive AUX routing to real receiver services.
// Receiver preferences remain saved while the effective permissions are off.
type AuxAvailabilityHook interface {
	OnAuxAvailable(enabled bool)
}

// DeviceNameHook propagates universal device renames across runtime services.
type DeviceNameHook interface {
	OnDeviceName(name string) error
}

// CastAvailabilityHook toggles Google Cast availability on real devices.
type CastAvailabilityHook interface {
	OnCastAvailable(enabled bool)
}

// SetSoftwarePolicyHook attaches a runtime policy observer and immediately
// synchronizes it with the engine's current software settings.
func (e *Engine) SetSoftwarePolicyHook(hook SoftwarePolicyHook) {
	e.mu.Lock()
	e.policyHook = hook
	volAuto, _ := e.settings["volume_automation"].Reported.(int)
	volMic, _ := e.settings["volume_aes67_mic"].Reported.(int)
	volPTT, _ := e.settings["volume_phone_ptt"].Reported.(int)
	apEnabled, apSnippet := e.renderAirPlayAuthLocked()
	btPairable := e.settings["bluetooth_pairable"].Reported == true
	btAvail := e.settings["bluetooth_available"].Reported == true
	btPinEnabled := e.settings["bluetooth_pin_enabled"].Reported == true
	btPin := e.bluetoothPin
	castAvail := e.settings["cast_available"].Reported == true
	auxEnabled := e.auxEnabledLocked()
	e.mu.Unlock()
	if hook != nil {
		hook.OnSoftwareVolume("volume_automation", volAuto)
		hook.OnSoftwareVolume("volume_aes67_mic", volMic)
		hook.OnSoftwareVolume("volume_phone_ptt", volPTT)
		hook.OnAirPlayAuth(apEnabled, apSnippet)
		hook.OnBluetoothGuestPairing(btPairable)
		if ph, ok := hook.(BluetoothPinHook); ok {
			ph.OnBluetoothPin(btPinEnabled, btPin)
		}
		if bh, ok := hook.(BluetoothAvailabilityHook); ok {
			bh.OnBluetoothAvailable(btAvail && !auxEnabled)
		}
		if ch, ok := hook.(CastAvailabilityHook); ok {
			ch.OnCastAvailable(castAvail && !auxEnabled)
		}
		if ah, ok := hook.(AuxAvailabilityHook); ok {
			ah.OnAuxAvailable(auxEnabled)
		}
	}
}

// IsSoftwareField reports whether field is a daemon-managed boolean receiver availability
// or system routing policy setting rather than an MCU register.
func IsSoftwareField(field string) bool {
	return softwareFields[field].Kind == "bool"
}

// IsSoftwareVolumeField reports whether field is a per-speaker intercom/automation volume (0-100%).
func IsSoftwareVolumeField(field string) bool {
	return softwareFields[field].Kind == "volume"
}

func display(field string, value int) any {
	if IsSoftwareField(field) || legacy.Fields()[field].Kind == "bool" {
		return value == 1
	}
	return value
}

func New(backend Backend, queueDepth int) (*Engine, error) {
	return NewWithOptions(backend, Options{QueueDepth: queueDepth})
}

func NewWithOptions(backend Backend, options Options) (*Engine, error) {
	queueDepth := options.QueueDepth
	if backend == nil || queueDepth < 1 || queueDepth > 64 {
		return nil, errors.New("invalid backend or queue depth")
	}
	if backend.Name() != "simulated" && backend.Name() != "uart" {
		return nil, errors.New("only the simulated or uart backend is enabled")
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	channelAudio := DefaultChannelAudioState()
	hwAudio := channelToHardwareState(channelAudio)
	if updater, ok := backend.(HardwareAudioUpdater); ok {
		hwAudio = updater.HardwareAudioStatus()
		channelAudio.Volume = hwAudio.Volume
		channelAudio.LeftVolume = hwAudio.LeftVolume
		channelAudio.RightVolume = hwAudio.RightVolume
		channelAudio.ChannelsLinked = hwAudio.ChannelsLinked
		channelAudio.OutputMode = hwAudio.OutputMode
		channelAudio.Muted = hwAudio.Muted
		channelAudio.Source = hwAudio.Source
	} else if hc, ok := backend.(HardwareAudioController); ok {
		s := hc.HardwareAudioStatus()
		channelAudio.Volume = s.Volume
		channelAudio.Muted = s.Muted
		channelAudio.Source = s.Source
		hwAudio = s
		hwAudio.LeftVolume = channelAudio.LeftVolume
		hwAudio.RightVolume = channelAudio.RightVolume
		hwAudio.ChannelsLinked = channelAudio.ChannelsLinked
		hwAudio.OutputMode = channelAudio.OutputMode
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{backend: backend, bootID: hex.EncodeToString(id), settings: map[string]Setting{}, commands: map[string]Command{},
		queue: make(chan string, queueDepth), ctx: ctx, cancel: cancel, done: make(chan struct{}), subs: map[uint64]chan Event{},
		hwAudio: hwAudio, channelAudio: channelAudio, admin: newAdminState()}
	e.toneOffsets = DefaultLoudnessOffsets()
	if backend.Name() == "uart" {
		e.toneOffsets = loadToneOffsets(loudnessEQPath)
		if toneBackend, ok := backend.(LoudnessEQBackend); ok {
			if err := toneBackend.SetLoudnessOffsets(e.toneOffsets); err != nil {
				fmt.Fprintf(os.Stderr, "restore loudness EQ failed, using defaults: %v\n", err)
				e.toneOffsets = DefaultLoudnessOffsets()
			}
		}
	}
	e.sourceCommands = map[string]SourceCommand{}
	e.sourceReported = "unknown"
	e.sourceProvenance = "not_observed"
	if options.SourceRunner != nil {
		e.sourceRunner = options.SourceRunner
		options.SourceRunner.SetObserver(e.onSourceChange)
		e.sourceSnapshot = options.SourceRunner.Snapshot()
		e.sourceProvenance = "hardware_playback"
	} else if options.SimulateSources {
		if options.SourceSimulationDelay < 0 || options.SourceSimulationDelay > time.Second {
			cancel()
			return nil, errors.New("invalid source simulation delay")
		}
		delay := options.SourceSimulationDelay
		if delay == 0 {
			delay = 20 * time.Millisecond
		}
		runner, err := source.NewObservedRunner(e.bootID, source.NewSimulated(delay), e.onSourceChange)
		if err != nil {
			cancel()
			return nil, err
		}
		e.sourceRunner = runner
		e.sourceSnapshot = runner.Snapshot()
		e.announcementAssets = newSimulatedAssets()
	} else {
		policy, err := source.New(e.bootID)
		if err != nil {
			cancel()
			return nil, err
		}
		e.sourceSnapshot = policy.Snapshot()
	}
	initial := backend.Initial()
	if len(initial) != len(legacy.Fields()) {
		cancel()
		return nil, errors.New("backend initial snapshot is incomplete")
	}
	var observedMap map[string]int
	if obs, ok := backend.(interface{ InitialObserved() map[string]int }); ok {
		observedMap = obs.InitialObserved()
	}
	initNow := time.Now().UTC()
	for field := range legacy.Fields() {
		value, ok := initial[field]
		if !ok {
			cancel()
			return nil, errors.New("missing initial setting")
		}
		if _, err := legacy.Encode(field, value); err != nil {
			cancel()
			return nil, err
		}
		if backend.Name() == "uart" {
			if obsVal, hasObs := observedMap[field]; hasObs {
				if _, err := legacy.Encode(field, obsVal); err == nil {
					v := display(field, obsVal)
					e.settings[field] = Setting{Desired: v, Reported: v, Fresh: true, ObservedAt: initNow, Provenance: "mcu_field_readback"}
					e.lastControlSuccess = initNow
					continue
				}
			}
			e.settings[field] = Setting{Provenance: "awaiting_mcu_readback"}
			continue
		}
		v := display(field, value)
		e.settings[field] = Setting{v, v, true, initNow, "simulated_initial_state"}
	}
	now := time.Now().UTC()
	airplayEnabled := true
	if backend.Name() == "uart" {
		if _, err := os.Stat("/system/chrome/rw/airplay_disabled"); err == nil {
			airplayEnabled = false
		}
	}
	castDefault := backend.Name() != "uart" || options.SimulateSources
	if backend.Name() == "uart" {
		if _, err := os.Stat("/system/chrome/rw/cast_enabled"); err == nil {
			castDefault = true
		}
	}
	spotifyDefault := backend.Name() != "uart" || options.SimulateSources
	e.settings["airplay_available"] = Setting{Desired: airplayEnabled, Reported: airplayEnabled, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	e.settings["airplay_auth_enabled"] = Setting{Desired: false, Reported: false, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	e.settings["airplay_password_set"] = Setting{Desired: false, Reported: false, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	e.settings["bluetooth_pairable"] = Setting{Desired: false, Reported: false, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	e.settings["bluetooth_pin_enabled"] = Setting{Desired: false, Reported: false, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	e.settings["bluetooth_pin_set"] = Setting{Desired: false, Reported: false, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	if backend.Name() == "uart" {
		if raw, err := os.ReadFile(btPinPersistPath); err == nil {
			var saved persistedBluetoothPin
			if json.Unmarshal(raw, &saved) == nil && validateBluetoothPIN(saved.Pin) == nil {
				e.bluetoothPin = saved.Pin
				e.settings["bluetooth_pin_set"] = Setting{Desired: true, Reported: true, Fresh: true, ObservedAt: now, Provenance: "daemon_secret_set"}
				if saved.Enabled {
					e.settings["bluetooth_pin_enabled"] = Setting{Desired: true, Reported: true, Fresh: true, ObservedAt: now, Provenance: "daemon_software_policy"}
				}
			}
		}
	}
	e.settings["cast_available"] = Setting{Desired: castDefault, Reported: castDefault, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	e.settings["spotify_available"] = Setting{Desired: spotifyDefault, Reported: spotifyDefault, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	e.settings["aux_exclusive"] = Setting{Desired: false, Reported: false, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	for _, vf := range []string{
		"volume_automation", "volume_aes67_mic", "volume_phone_ptt",
	} {
		level := 100
		if backend.Name() == "uart" {
			level = 35
		}
		e.settings[vf] = Setting{Desired: level, Reported: level, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	}
	e.settings["announcement_output"] = Setting{Desired: 1, Reported: 1, Fresh: true, ObservedAt: now, Provenance: "daemon_default"}
	if backend.Name() == "uart" {
		for field, value := range loadAnnouncementSettings(announcementSettingsPath) {
			e.settings[field] = Setting{Desired: value, Reported: value, Fresh: true, ObservedAt: now, Provenance: "daemon_audio_policy"}
		}
	}
	for field, value := range map[string]int{"loudness_bass": e.toneOffsets.Bass, "loudness_mid": e.toneOffsets.Mid, "loudness_treble": e.toneOffsets.Treble} {
		e.settings[field] = Setting{Desired: value, Reported: value, Fresh: true, ObservedAt: now, Provenance: "daemon_dsp_policy"}
	}
	go e.run()
	return e, nil
}

// SetAirPlayPassword validates and stores the write-only AirPlay 2 receiver password.
// The plaintext secret is never exposed in Snapshot() or SSE events.
func (e *Engine) SetAirPlayPassword(password string) error {
	if len(password) < 4 || len(password) > 64 {
		return errors.New("airplay password must be 4-64 characters")
	}
	for i := 0; i < len(password); i++ {
		c := password[i]
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' || c == ';' {
			return errors.New("airplay password contains unsupported characters")
		}
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return ErrClosed
	}
	e.airplayPassword = password
	now := time.Now().UTC()
	e.settings["airplay_password_set"] = Setting{Desired: true, Reported: true, Fresh: true, ObservedAt: now, Provenance: "daemon_secret_set"}
	hook := e.policyHook
	apEnabled, apSnippet := e.renderAirPlayAuthLocked()
	e.emitLocked("snapshot", nil)
	e.mu.Unlock()
	if hook != nil {
		hook.OnAirPlayAuth(apEnabled, apSnippet)
	}
	return nil
}

func validateBluetoothPIN(pin string) error {
	if len(pin) < 4 || len(pin) > 16 {
		return errors.New("bluetooth PIN must be 4-16 characters")
	}
	for i := 0; i < len(pin); i++ {
		c := pin[i]
		if c < 0x20 || c > 0x7e {
			return errors.New("bluetooth PIN must contain printable ASCII characters only")
		}
	}
	return nil
}

func persistBluetoothPin(enabled bool, pin string) {
	data, err := json.Marshal(persistedBluetoothPin{Enabled: enabled, Pin: pin})
	if err != nil {
		return
	}
	tmp := btPinPersistPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err == nil {
		_ = os.Rename(tmp, btPinPersistPath)
	}
}

// SetBluetoothPIN validates and stores the write-only Bluetooth pairing PIN.
// The plaintext secret is never exposed in Snapshot() or SSE events.
func (e *Engine) SetBluetoothPIN(pin string) error {
	if err := validateBluetoothPIN(pin); err != nil {
		return err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return ErrClosed
	}
	e.bluetoothPin = pin
	now := time.Now().UTC()
	e.settings["bluetooth_pin_set"] = Setting{Desired: true, Reported: true, Fresh: true, ObservedAt: now, Provenance: "daemon_secret_set"}
	pinEnabled := e.settings["bluetooth_pin_enabled"].Reported == true
	shouldPersist := e.backend.Name() == "uart"
	hook := e.policyHook
	e.emitLocked("snapshot", nil)
	e.mu.Unlock()
	if shouldPersist {
		persistBluetoothPin(pinEnabled, pin)
	}
	if ph, ok := hook.(BluetoothPinHook); ok {
		ph.OnBluetoothPin(pinEnabled, pin)
	}
	return nil
}

// RenderAirPlayAuthConfig returns whether AirPlay 2 password authentication is active
// and the corresponding shairport-sync general.password snippet when enabled.
func (e *Engine) RenderAirPlayAuthConfig() (bool, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.renderAirPlayAuthLocked()
}

func (e *Engine) renderAirPlayAuthLocked() (bool, string) {
	enabled := e.settings["airplay_auth_enabled"].Reported == true && e.airplayPassword != ""
	if !enabled {
		return false, ""
	}
	return true, fmt.Sprintf("password = %q;", e.airplayPassword)
}

type bluetoothMeta struct {
	service   string
	connected bool
	peerName  string
	peerAddr  string
	localAddr string
	playback  PlaybackMetadata
}

func (e *Engine) readBluetoothMeta() bluetoothMeta {
	e.mu.Lock()
	hook := e.policyHook
	e.mu.Unlock()
	var meta bluetoothMeta
	if source, ok := hook.(interface{ BluetoothServiceState() string }); ok {
		meta.service = source.BluetoothServiceState()
	}
	if peer, ok := hook.(BluetoothPeerProvider); ok {
		meta.connected, meta.peerName, meta.peerAddr, meta.localAddr = peer.BluetoothPeerState()
	}
	if pb, ok := hook.(PlaybackStateProvider); ok {
		meta.playback = pb.PlaybackState()
	}
	return meta
}

func stampBluetoothMeta(state *HardwareAudioState, meta bluetoothMeta) {
	state.BluetoothService = meta.service
	state.BluetoothConnected = meta.connected
	state.BluetoothPeerName = meta.peerName
	state.BluetoothPeerAddr = meta.peerAddr
	state.BluetoothLocalAddr = meta.localAddr
	state.AirPlayActive = meta.playback.AirPlayActive
	state.AirPlayClientName = meta.playback.AirPlayClientName
	state.AirPlayTitle = meta.playback.AirPlayTitle
	state.AirPlayArtist = meta.playback.AirPlayArtist
	state.PriorityLevel = meta.playback.PriorityLevel
	state.PriorityOwner = meta.playback.PriorityOwner
	state.PriorityLabel = meta.playback.PriorityLabel
	state.PriorityExpiresAt = meta.playback.PriorityExpiresAt
}

func channelToHardwareState(ch ChannelAudioState) HardwareAudioState {
	return HardwareAudioState{
		Volume:         ch.Volume,
		LeftVolume:     ch.LeftVolume,
		RightVolume:    ch.RightVolume,
		ChannelsLinked: ch.ChannelsLinked,
		OutputMode:     ch.OutputMode,
		Muted:          ch.Muted,
		Source:         ch.Source,
	}
}

func (e *Engine) simNightModeLocked() bool {
	if s, ok := e.settings["night_mode"]; ok && s.Reported == true {
		return true
	}
	return false
}

// HardwareAudioStatus returns the current hardware amplifier volume, channel trim,
// mute, and input source.
func (e *Engine) HardwareAudioStatus() HardwareAudioState {
	meta := e.readBluetoothMeta()
	if updater, ok := e.backend.(HardwareAudioUpdater); ok {
		state := updater.HardwareAudioStatus()
		stampBluetoothMeta(&state, meta)
		return state
	}
	if hc, ok := e.backend.(HardwareAudioController); ok {
		state := hc.HardwareAudioStatus()
		stampBluetoothMeta(&state, meta)
		e.mu.Lock()
		state.LeftVolume = e.channelAudio.LeftVolume
		state.RightVolume = e.channelAudio.RightVolume
		state.ChannelsLinked = e.channelAudio.ChannelsLinked
		state.OutputMode = e.channelAudio.OutputMode
		e.mu.Unlock()
		return state
	}
	e.mu.Lock()
	state := e.hwAudio
	e.mu.Unlock()
	stampBluetoothMeta(&state, meta)
	return state
}

// NotifyHardwareAudioChanged refreshes cached hardware audio state (such as
// bluetooth_service lifecycle transitions) and broadcasts an SSE hardware_audio event.
func (e *Engine) NotifyHardwareAudioChanged() {
	state := e.HardwareAudioStatus()
	if state.BluetoothConnected && state.OutputMode == 1 && !state.ChannelsLinked {
		link := true
		if _, err := e.UpdateHardwareAudio(HardwareAudioUpdate{ChannelsLinked: &link}); err == nil {
			return // The update has already broadcast the new state.
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	e.hwAudio = state
	e.emitLocked("hardware_audio", nil)
}

// SetHardwareAudio updates hardware amplifier volume (0-100), mute, and/or input source
// ("wifi", "bluetooth", "aux", or "optical").
func (e *Engine) SetHardwareAudio(volume *int, muted *bool, src *string) (HardwareAudioState, error) {
	return e.UpdateHardwareAudio(HardwareAudioUpdate{
		Volume: volume,
		Muted:  muted,
		Source: src,
	})
}

// WakeHardwareAudio ensures the physical MCU amplifier is awake (not in standby)
// before playback begins, without altering explicit user mute or source selection.
func (e *Engine) WakeHardwareAudio() error {
	if w, ok := e.backend.(HardwareAudioWaker); ok {
		return w.WakeAudioOutput()
	}
	return nil
}

// UpdateHardwareAudio updates hardware master volume, independent left/right channel trims,
// mute, and/or input source, persisting changes and pushing SSE + AVRCP updates.
func (e *Engine) UpdateHardwareAudio(req HardwareAudioUpdate) (HardwareAudioState, error) {
	if req.Source != nil && (*req.Source == "wifi" || *req.Source == "bluetooth") {
		e.mu.Lock()
		blocked := e.auxEnabledLocked()
		e.mu.Unlock()
		if blocked {
			return HardwareAudioState{}, errors.New("AUX is enabled; disable AUX before selecting AirPlay or Bluetooth")
		}
	}
	if req.Volume != nil && (*req.Volume < 0 || *req.Volume > 100) {
		return HardwareAudioState{}, errors.New("volume must be 0 to 100")
	}
	if req.LeftVolume != nil && (*req.LeftVolume < 0 || *req.LeftVolume > 100) {
		return HardwareAudioState{}, errors.New("left_volume must be 0 to 100")
	}
	if req.RightVolume != nil && (*req.RightVolume < 0 || *req.RightVolume > 100) {
		return HardwareAudioState{}, errors.New("right_volume must be 0 to 100")
	}
	if req.Source != nil {
		switch *req.Source {
		case "wifi", "bluetooth", "aux", "optical":
		default:
			return HardwareAudioState{}, errors.New("source must be wifi, bluetooth, aux, or optical")
		}
	}
	meta := e.readBluetoothMeta()
	if req.Source != nil && *req.Source != "wifi" && meta.playback.PriorityLevel == "high" && !req.BypassPriority {
		return HardwareAudioState{}, ErrHighPriorityActive
	}
	if meta.connected && (req.LeftVolume != nil || req.RightVolume != nil ||
		(req.ChannelsLinked != nil && !*req.ChannelsLinked)) && e.HardwareAudioStatus().OutputMode == 1 {
		return HardwareAudioState{}, errors.New("Bluetooth uses linked stereo; use Master volume")
	}
	if updater, ok := e.backend.(HardwareAudioUpdater); ok {
		if req.Source != nil && *req.Source == "bluetooth" && meta.service != "" && meta.service != "ready" {
			return HardwareAudioState{}, fmt.Errorf("Bluetooth audio service is %s", meta.service)
		}
		updated, err := updater.UpdateHardwareAudio(req)
		stampBluetoothMeta(&updated, meta)
		if err == nil {
			e.mu.Lock()
			e.hwAudio = updated
			hook := e.policyHook
			e.emitLocked("hardware_audio", nil)
			e.mu.Unlock()
			if req.Volume != nil && (updated.OutputMode != 1 || updated.ChannelsLinked) {
				if vh, ok := hook.(HardwareVolumeHook); ok {
					vh.OnHardwareVolume(updated.Volume)
				}
			}
		}
		return updated, err
	}
	if hc, ok := e.backend.(HardwareAudioController); ok {
		if req.Source != nil && *req.Source == "bluetooth" && meta.service != "" && meta.service != "ready" {
			return HardwareAudioState{}, fmt.Errorf("Bluetooth audio service is %s", meta.service)
		}
		updated, err := hc.SetHardwareAudio(req.Volume, req.Muted, req.Source)
		stampBluetoothMeta(&updated, meta)
		if err == nil {
			e.mu.Lock()
			nextCh, _ := e.channelAudio.Apply(req, e.simNightModeLocked())
			e.channelAudio = nextCh
			updated.Volume = nextCh.Volume
			updated.LeftVolume = nextCh.LeftVolume
			updated.RightVolume = nextCh.RightVolume
			updated.ChannelsLinked = nextCh.ChannelsLinked
			updated.OutputMode = nextCh.OutputMode
			e.hwAudio = updated
			hook := e.policyHook
			e.emitLocked("hardware_audio", nil)
			e.mu.Unlock()
			if req.Volume != nil && (updated.OutputMode != 1 || updated.ChannelsLinked) {
				if vh, ok := hook.(HardwareVolumeHook); ok {
					vh.OnHardwareVolume(updated.Volume)
				}
			}
		}
		return updated, err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return HardwareAudioState{}, ErrClosed
	}
	nextCh, _ := e.channelAudio.Apply(req, e.simNightModeLocked())
	e.channelAudio = nextCh
	nextHw := channelToHardwareState(nextCh)
	stampBluetoothMeta(&nextHw, meta)
	e.hwAudio = nextHw
	updated := e.hwAudio
	hook := e.policyHook
	e.emitLocked("hardware_audio", nil)
	e.mu.Unlock()
	if req.Volume != nil && (updated.OutputMode != 1 || updated.ChannelsLinked) {
		if vh, ok := hook.(HardwareVolumeHook); ok {
			vh.OnHardwareVolume(updated.Volume)
		}
	}
	return updated, nil
}

// SetSystemActionHook registers the host lifecycle handler for software reset and reboot.
func (e *Engine) SetSystemActionHook(hook SystemActionHook) {
	e.mu.Lock()
	e.systemHook = hook
	e.mu.Unlock()
}

// RequestSoftwareReset triggers a non-destructive software settings/service reset.
func (e *Engine) RequestSoftwareReset() error {
	e.mu.Lock()
	closed := e.closed
	hook := e.systemHook
	e.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if hook == nil {
		return nil
	}
	return hook.OnSoftwareReset()
}

// RequestReboot triggers a full OS reboot of the speaker.
func (e *Engine) RequestReboot() error {
	e.mu.Lock()
	closed := e.closed
	hook := e.systemHook
	e.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if hook == nil {
		return nil
	}
	return hook.OnReboot()
}

// RequestFactoryReset wipes mutable Wi-Fi, pairing, admin, and audio state and restores onboarding SoftAP.
func (e *Engine) RequestFactoryReset() error {
	e.mu.Lock()
	closed := e.closed
	hook := e.systemHook
	e.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if hook == nil {
		return nil
	}
	return hook.OnFactoryReset()
}

func (e *Engine) snapshotLocked() Snapshot {
	settings := make(map[string]Setting, len(e.settings))
	for k, v := range e.settings {
		settings[k] = v
	}
	appendEffectiveEQ(settings, e.toneOffsets)
	if e.auxEnabledLocked() {
		// Expose effective permissions without destroying the saved preferences.
		// These are daemon routing observations, not fabricated MCU readbacks.
		at := e.settings["aux_available"].ObservedAt
		for _, name := range []string{"airplay_available", "bluetooth_available", "bluetooth_pairable", "cast_available"} {
			s := settings[name]
			s.Reported, s.Fresh, s.ObservedAt, s.Provenance = false, true, at, "daemon_aux_exclusive"
			settings[name] = s
		}
	}
	policy := e.sourceSnapshot.Clone()
	var observedAt *time.Time
	if !e.sourceObservedAt.IsZero() {
		at := e.sourceObservedAt
		observedAt = &at
	}
	hwConnected := false
	if hc, ok := e.backend.(interface{ HardwareConnected() bool }); ok {
		hwConnected = hc.HardwareConnected()
	}
	arbitration := "awaiting_adapter"
	if e.sourceRunner != nil {
		if hwConnected {
			arbitration = "active"
		} else {
			arbitration = "simulated"
		}
	}
	return Snapshot{APIVersion: APIVersion, SchemaVersion: SchemaVersion, BootID: e.bootID, Revision: e.revision,
		Backend: e.backend.Name(), HardwareConnected: hwConnected, Settings: settings,
		Source: SourceState{Reported: e.sourceReported, Fresh: e.sourceFresh, ObservedAt: observedAt, Provenance: e.sourceProvenance, Arbitration: arbitration, Policy: &policy},
		Health: e.healthLocked(hwConnected)}
}
func (e *Engine) Snapshot() Snapshot { e.mu.Lock(); defer e.mu.Unlock(); return e.snapshotLocked() }
func (e *Engine) emitLocked(kind string, c *Command) {
	e.emitEventLocked(kind, c, nil)
}
func (e *Engine) emitEventLocked(kind string, c *Command, sourceCommand *SourceCommand) {
	e.revision++
	var hwPtr *HardwareAudioState
	if kind == "hardware_audio" || kind == "snapshot" {
		hwCopy := e.hwAudio
		hwPtr = &hwCopy
	}
	ev := Event{Type: kind, Snapshot: e.snapshotLocked(), Command: c, SourceCommand: sourceCommand, HardwareAudio: hwPtr}
	for id, ch := range e.subs {
		select {
		case ch <- ev:
		default:
			close(ch)
			delete(e.subs, id)
		}
	}
}

// SourceObserver returns an observer callback that notifies this engine of
// external playback/source policy transitions.
func (e *Engine) SourceObserver() func(source.Snapshot) {
	return e.onSourceChange
}

// CheckAdmission implements the policy admission contract for source receivers.
func (e *Engine) CheckAdmission(src source.Source) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.checkAdmissionLocked(src)
}

func (e *Engine) checkAdmissionLocked(src source.Source) error {
	// 1. Enforce AUX exclusivity: when locked to exclusive AUX, reject all wireless sources
	auxExclusive := e.settings["aux_exclusive"].Reported == true || e.auxEnabledLocked()
	if auxExclusive && src != source.AUX && src != source.Announcement {
		return errors.New("exclusive_aux_active: room is locked to exclusive analog AUX input")
	}

	// 2. Enforce hardware and software receiver permissions
	var reqField string
	switch src {
	case source.Bluetooth:
		reqField = "bluetooth_available"
	case source.AUX:
		reqField = "aux_available"
	case source.AirPlay:
		reqField = "airplay_available"
	case source.Cast:
		reqField = "cast_available"
	case source.Spotify:
		reqField = "spotify_available"
	}
	if reqField != "" {
		permission, exists := e.settings[reqField]
		if !exists || !permission.Fresh || permission.Reported != true {
			return errors.New("source_disabled: " + string(src) + " receiver is disabled or not fresh")
		}
	}
	return nil
}

func (e *Engine) auxEnabledLocked() bool {
	return e.settings["aux_available"].Reported == true
}

func (e *Engine) auxBlocksCommandLocked(field string, value int) bool {
	return value != 0 && e.auxEnabledLocked() &&
		(field == "airplay_available" || field == "bluetooth_available" || field == "bluetooth_pairable" || field == "cast_available")
}

func terminal(s string) bool { return s != "accepted" && s != "running" }
func (e *Engine) makeRoomLocked() bool {
	if len(e.commands) < 256 {
		return true
	}
	for i, id := range e.order {
		if terminal(e.commands[id].Status) {
			delete(e.commands, id)
			e.order = append(e.order[:i], e.order[i+1:]...)
			return true
		}
	}
	return false
}
func (e *Engine) Submit(id, field string, value int, ttl time.Duration) (Command, bool, error) {
	if !validID.MatchString(id) {
		return Command{}, false, errors.New("id must contain 1-64 letters, digits, underscores or hyphens")
	}
	if IsSoftwareField(field) {
		if value != 0 && value != 1 {
			return Command{}, false, errors.New("software field requires 0 or 1")
		}
	} else if IsSoftwareNumberField(field) {
		spec := softwareFields[field]
		if value < spec.Minimum || value > spec.Maximum {
			return Command{}, false, fmt.Errorf("%s must be %d to %d", field, spec.Minimum, spec.Maximum)
		}
	} else if _, err := legacy.Encode(field, value); err != nil {
		return Command{}, false, err
	}
	if ttl < 50*time.Millisecond || ttl > 5*time.Second {
		return Command{}, false, errors.New("timeout must be 50-5000 ms")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return Command{}, false, ErrClosed
	}
	if _, exists := e.sourceCommands[id]; exists {
		return Command{}, false, ErrConflict
	}
	if old, ok := e.commands[id]; ok {
		if old.Field != field || old.raw != value {
			return Command{}, false, ErrConflict
		}
		return old, true, nil
	}
	if e.auxBlocksCommandLocked(field, value) {
		return Command{}, false, errors.New("AUX is enabled; disable AUX before enabling AirPlay or Bluetooth")
	}
	if validator, ok := e.backend.(interface{ ValidateSetting(string, int) error }); ok {
		if err := validator.ValidateSetting(field, value); err != nil {
			return Command{}, false, err
		}
	}
	if len(e.queue) == cap(e.queue) || !e.makeRoomLocked() {
		return Command{}, false, ErrBusy
	}
	now := time.Now()
	evidence := "simulated_only"
	if e.backend.Name() == "uart" {
		evidence = "awaiting_result"
	}
	c := Command{ID: id, Field: field, Value: display(field, value), raw: value, Status: "accepted", Evidence: evidence, AcceptedAt: now.UTC(), ExpiresAt: now.Add(ttl).UTC(), deadline: now.Add(ttl)}
	e.commands[id] = c
	e.order = append(e.order, id)
	s := e.settings[field]
	s.Desired = c.Value
	e.settings[field] = s
	e.queue <- id
	e.emitLocked("command", &c)
	return c, false, nil
}
func (e *Engine) Command(id string) (Command, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.commands[id]
	return c, ok
}
func (e *Engine) Subscribe() (<-chan Event, func(), error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, nil, ErrClosed
	}
	if len(e.subs) >= 8 {
		return nil, nil, ErrBusy
	}
	e.nextSub++
	id := e.nextSub
	ch := make(chan Event, 32)
	e.subs[id] = ch
	hwCopy := e.hwAudio
	ch <- Event{Type: "snapshot", Snapshot: e.snapshotLocked(), HardwareAudio: &hwCopy}
	cancel := func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if existing, ok := e.subs[id]; ok {
			delete(e.subs, id)
			close(existing)
		}
	}
	return ch, cancel, nil
}
func (e *Engine) finishLocked(c Command, status, message string) {
	now := time.Now().UTC()
	c.Status = status
	c.Error = message
	c.FinishedAt = &now
	e.commands[c.ID] = c
	e.emitLocked("command", &c)
}
func (e *Engine) run() {
	defer close(e.done)
	for {
		select {
		case <-e.ctx.Done():
			return
		case id := <-e.queue:
			e.mu.Lock()
			if _, exists := e.sourceCommands[id]; exists {
				e.mu.Unlock()
				e.runSource(id)
				continue
			}
			c := e.commands[id]
			if e.closed {
				e.mu.Unlock()
				return
			}
			if !time.Now().Before(c.deadline) {
				e.finishLocked(c, "expired_before_dispatch", "deadline elapsed before hardware dispatch")
				e.mu.Unlock()
				continue
			}
			if e.auxBlocksCommandLocked(c.Field, c.raw) {
				e.finishLocked(c, "failed", "AUX is enabled; disable AUX before enabling AirPlay or Bluetooth")
				e.mu.Unlock()
				continue
			}
			c.Status = "running"
			e.commands[id] = c
			e.emitLocked("command", &c)

			if IsSoftwareNumberField(c.Field) {
				if e.backend.Name() == "uart" && announcementSetting(c.Field) {
					if err := saveAnnouncementSettings(announcementSettingsPath, e.settings, c.Field, c.raw); err != nil {
						e.finishLocked(c, "failed", "cannot save announcement settings: "+err.Error())
						e.mu.Unlock()
						continue
					}
				}
				if softwareFields[c.Field].Kind == "eq_offset" {
					next := e.toneOffsets.With(c.Field, c.raw)
					previous := e.toneOffsets
					e.mu.Unlock()
					var err error
					actuator, supported := e.backend.(LoudnessEQBackend)
					if supported {
						err = actuator.SetLoudnessOffsets(next)
					} else if e.backend.Name() == "uart" {
						err = errors.New("loudness EQ actuator unavailable")
					}
					if err == nil && e.backend.Name() == "uart" {
						err = saveToneOffsets(loudnessEQPath, next)
						if err != nil && supported {
							_ = actuator.SetLoudnessOffsets(previous)
						}
					}
					e.mu.Lock()
					if err != nil {
						s := e.settings[c.Field]
						s.Fresh = false
						e.settings[c.Field] = s
						e.finishLocked(c, "outcome_unknown", err.Error())
						e.mu.Unlock()
						continue
					}
					e.toneOffsets = next
				}
				finished := time.Now().UTC()
				s := e.settings[c.Field]
				s.Reported = c.raw
				s.Fresh = true
				s.ObservedAt = finished
				s.Provenance = "daemon_software_policy"
				e.settings[c.Field] = s
				e.lastControlSuccess = finished
				e.controlFailures = 0
				hook := e.policyHook
				if e.backend.Name() == "uart" {
					c.Evidence = "daemon_setting"
				}
				e.finishLocked(c, "confirmed", "")
				e.mu.Unlock()
				if hook != nil && IsSoftwareVolumeField(c.Field) {
					hook.OnSoftwareVolume(c.Field, c.raw)
				}
				continue
			}

			if IsSoftwareField(c.Field) {
				finished := time.Now().UTC()
				bVal := c.raw == 1

				var toPreempt source.Ticket
				shouldPreempt := false
				if e.sourceSnapshot.Active != nil {
					actSrc := e.sourceSnapshot.Active.Session.Source
					if c.Field == "airplay_available" && !bVal && actSrc == source.AirPlay {
						shouldPreempt = true
						toPreempt = e.sourceSnapshot.Active.Ticket
					} else if c.Field == "cast_available" && !bVal && actSrc == source.Cast {
						shouldPreempt = true
						toPreempt = e.sourceSnapshot.Active.Ticket
					} else if c.Field == "spotify_available" && !bVal && actSrc == source.Spotify {
						shouldPreempt = true
						toPreempt = e.sourceSnapshot.Active.Ticket
					} else if c.Field == "aux_exclusive" && bVal && actSrc != source.AUX && actSrc != source.Announcement {
						shouldPreempt = true
						toPreempt = e.sourceSnapshot.Active.Ticket
					}
				}

				runner := e.sourceRunner
				var releasePolicy source.Snapshot
				var releaseErr error
				if shouldPreempt && runner != nil {
					e.mu.Unlock()
					relDeadline := c.deadline
					if time.Until(relDeadline) < 500*time.Millisecond {
						relDeadline = time.Now().Add(1500 * time.Millisecond)
					}
					relCtx, relCancel := context.WithDeadline(e.ctx, relDeadline)
					releasePolicy, releaseErr = runner.Release(relCtx, toPreempt, relDeadline)
					relCancel()
					e.mu.Lock()

					if releasePolicy.Outcome == "outcome_unknown" && (releaseErr == nil || source.MayHaveEffect(releaseErr)) {
						e.finishLocked(c, "outcome_unknown", "software setting preemption uncertain; output ownership not verified")
						e.mu.Unlock()
						continue
					}
					if releaseErr != nil || releasePolicy.Outcome != "completed" {
						msg := "failed to release active source"
						if releaseErr != nil {
							msg = fmt.Sprintf("preemption release failed: %v", releaseErr)
						}
						e.finishLocked(c, "failed", msg)
						e.mu.Unlock()
						continue
					}
				}

				s := e.settings[c.Field]
				s.Desired = bVal
				s.Reported = bVal
				s.Fresh = true
				s.ObservedAt = finished
				s.Provenance = "daemon_software_policy"
				e.settings[c.Field] = s

				hook := e.policyHook
				apEnabled, apSnippet := e.renderAirPlayAuthLocked()
				btPin := e.bluetoothPin
				persistPin := c.Field == "bluetooth_pin_enabled" && e.backend.Name() == "uart"
				if e.backend.Name() == "uart" {
					c.Evidence = "daemon_setting"
				}
				e.finishLocked(c, "confirmed", "software setting applied and active session verifiably released")
				e.mu.Unlock()
				if persistPin {
					persistBluetoothPin(bVal, btPin)
				}
				if hook != nil {
					switch c.Field {
					case "airplay_available":
						if ah, ok := hook.(AirPlayAvailabilityHook); ok {
							ah.OnAirPlayAvailable(bVal)
						}
					case "cast_available":
						if ch, ok := hook.(CastAvailabilityHook); ok {
							ch.OnCastAvailable(bVal)
						}
					case "airplay_auth_enabled":
						hook.OnAirPlayAuth(apEnabled, apSnippet)
					case "bluetooth_pairable":
						hook.OnBluetoothGuestPairing(bVal)
					case "bluetooth_pin_enabled":
						if ph, ok := hook.(BluetoothPinHook); ok {
							ph.OnBluetoothPin(bVal, btPin)
						}
					}
				}
				continue
			}

			e.mu.Unlock()
			ctx, cancel := context.WithDeadline(e.ctx, c.deadline)
			result := e.backend.Apply(ctx, c.Field, c.raw)
			contextErr := ctx.Err()
			cancel()
			finished := time.Now().UTC()
			evaluated := evaluateResult(c, result, contextErr != nil, finished)
			if e.backend.Name() == "uart" && evaluated.observation != nil {
				evaluated.responded = true
				evaluated.provenance = "mcu_field_readback"
				if evaluated.observation.Value == c.raw {
					evaluated.fresh = true
					evaluated.status = "confirmed"
					evaluated.message = ""
				} else {
					evaluated.fresh = true
					evaluated.status = "failed"
					evaluated.message = "readback differs from requested value"
				}
			}
			e.mu.Lock()
			s := e.settings[c.Field]
			// Queued commands can have overlapping acceptance windows. Never let
			// a late adapter sample roll reported state back behind a newer one.
			if evaluated.observation != nil && evaluated.observation.ObservedAt.Before(s.ObservedAt) {
				evaluated.observation = nil
				evaluated.status, evaluated.message = "outcome_unknown", "observation predates current reported state"
				evaluated.fresh, evaluated.responded = false, false
			}
			if evaluated.attempted {
				if evaluated.responded {
					e.lastControlSuccess = finished
					e.controlFailures = 0
				} else {
					e.lastControlFailure = finished
					e.controlFailures++
				}
				s.Fresh = evaluated.fresh
			}
			if evaluated.observation != nil {
				s.Reported = display(c.Field, evaluated.observation.Value)
				s.ObservedAt = evaluated.observation.ObservedAt
				s.Provenance = evaluated.provenance
			}
			e.settings[c.Field] = s
			if e.backend.Name() == "uart" {
				c.Evidence = "no_observation"
				if evaluated.observation != nil {
					c.Evidence = evaluated.provenance
				}
			}
			e.finishLocked(c, evaluated.status, evaluated.message)
			hook := e.policyHook
			notifyOutput := false
			if c.Field == "output" && evaluated.status == "confirmed" && evaluated.observation != nil {
				if e.backend.Name() == "simulated" {
					e.channelAudio, _ = e.channelAudio.SwitchOutputMode(evaluated.observation.Value, e.simNightModeLocked())
					nextHw := channelToHardwareState(e.channelAudio)
					e.hwAudio = nextHw
					e.emitLocked("hardware_audio", nil)
				} else {
					notifyOutput = true
				}
			}
			e.mu.Unlock()
			if notifyOutput {
				e.NotifyHardwareAudioChanged()
			}
			if c.Field == "aux_available" && evaluated.status == "confirmed" {
				if ah, ok := hook.(AuxAvailabilityHook); ok {
					ah.OnAuxAvailable(c.raw != 0)
				}
			}
			if c.Field == "bluetooth_available" && evaluated.status == "confirmed" && hook != nil {
				if bh, ok := hook.(BluetoothAvailabilityHook); ok {
					bh.OnBluetoothAvailable(c.raw != 0)
				}
			}
		}
	}
}
func (e *Engine) Close() {
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		e.cancel()
		if e.sourceRunner != nil {
			e.sourceFresh = false
			e.sourceSnapshot.OutputKnown = false
			e.sourceSnapshot.Phase = "unknown"
			e.sourceSnapshot.Pending = nil
			e.sourceSnapshot.Attempted = false
			e.sourceSnapshot.Outcome = "controller_stopped"
			e.sourceSnapshot.Revision++
			e.emitEventLocked("source", nil, nil)
		}
	}
	e.mu.Unlock()
	<-e.done
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.commands {
		if c.Status == "accepted" {
			e.finishLocked(c, "expired_before_dispatch", "controller stopped before dispatch")
		}
	}
	for _, c := range e.sourceCommands {
		if c.Status == "accepted" {
			e.finishSourceLocked(c, "expired_before_dispatch", "controller stopped before source dispatch", nil)
		}
	}
	for id, ch := range e.subs {
		close(ch)
		delete(e.subs, id)
	}
}

// Simulated has no network, device or audio access.
type Simulated struct {
	mu       sync.Mutex
	Values   map[string]int
	Delay    time.Duration
	Calls    int
	Fail     bool
	Mismatch bool
}

func (s *Simulated) Name() string { return "simulated" }
func (s *Simulated) Initial() map[string]int {
	out := map[string]int{}
	for field := range legacy.Fields() {
		out[field] = 0
	}
	return out
}
func (s *Simulated) Apply(ctx context.Context, field string, value int) ApplyResult {
	if ctx.Err() != nil {
		return ApplyResult{Simulation: &SimulationResult{}}
	}
	s.mu.Lock()
	s.Calls++
	s.mu.Unlock()
	result := &SimulationResult{Attempted: true}
	timer := time.NewTimer(s.Delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ApplyResult{Simulation: result}
	case <-timer.C:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Fail || ctx.Err() != nil {
		return ApplyResult{Simulation: result}
	}
	if s.Values == nil {
		s.Values = s.Initial()
	}
	s.Values[field] = value
	readback := value
	if s.Mismatch {
		readback = s.Initial()[field]
	}
	result.Observation = &LogicalObservation{Value: readback, ObservedAt: time.Now().UTC()}
	return ApplyResult{Simulation: result}
}
func (s *Simulated) CallCount() int { s.mu.Lock(); defer s.mu.Unlock(); return s.Calls }

func (e *Engine) String() string {
	return fmt.Sprintf("speaker controller (%s, hardware=false)", e.backend.Name())
}

// SetDeviceName propagates a universal speaker rename through any attached DeviceNameHook.
func (e *Engine) SetDeviceName(name string) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return ErrClosed
	}
	hook := e.policyHook
	e.mu.Unlock()
	if hook != nil {
		if dh, ok := hook.(DeviceNameHook); ok {
			return dh.OnDeviceName(name)
		}
	}
	return nil
}

// SetPlaybackPriority sets a high-priority playback lock on the attached policy adapter.
func (e *Engine) SetPlaybackPriority(priority, owner, label string, ttlSec int) (HardwareAudioState, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return HardwareAudioState{}, ErrClosed
	}
	hook := e.policyHook
	e.mu.Unlock()
	if ph, ok := hook.(PlaybackPriorityHook); ok {
		if err := ph.SetPlaybackPriority(priority, owner, label, ttlSec); err != nil {
			return HardwareAudioState{}, err
		}
	}
	return e.HardwareAudioStatus(), nil
}

// ClearPlaybackPriority releases any active high-priority playback lock.
func (e *Engine) ClearPlaybackPriority(force bool) (HardwareAudioState, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return HardwareAudioState{}, ErrClosed
	}
	hook := e.policyHook
	e.mu.Unlock()
	if ph, ok := hook.(PlaybackPriorityHook); ok {
		if err := ph.ClearPlaybackPriority(force); err != nil {
			return HardwareAudioState{}, err
		}
	}
	return e.HardwareAudioStatus(), nil
}
