//go:build linux

package control

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"speakerplatform/internal/bridge"
	"speakerplatform/internal/legacy"
)

// UARTBridge implements control.Backend over a sole-owner physical Linux UART
// device (e.g., /dev/ttyS0 at 115200 8N1) connected to the V2 MCU.
type UARTBridge struct {
	mu                   sync.Mutex
	alsaMu               sync.Mutex
	port                 *bridge.UARTPort
	generation           atomic.Uint64
	initial              map[string]int
	observed             map[string]int
	ch                   ChannelAudioState
	loudnessOffsets      ToneOffsets
	announcement         *ChannelAudioState
	onAnnouncementVolume func(int)
	lastWakeAt           time.Time
	lastWakeSource       string
	lastWakeVol          int
	lastWakeMuted        bool
	closed               atomic.Bool
}

// SetAnnouncementVolumeCallback registers a hook invoked when live hardware volume
// changes occur during an active announcement or Push-to-Talk session.
func (b *UARTBridge) SetAnnouncementVolumeCallback(fn func(int)) {
	b.mu.Lock()
	b.onAnnouncementVolume = fn
	b.mu.Unlock()
}

const (
	wifiReadySolidGreen = "1#1,1#2,0#3,0#4,0"
	wifiBlinkOnboarding = "1#1,0#2,0#3,0#4,0"
)

func ifaceHasIPv4(name string) bool {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return false
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && ip.To4() != nil && !ip.IsLoopback() {
			return true
		}
	}
	return false
}

// OpenUARTBridge opens path exclusively, configures 115200 8N1 raw mode,
// drains stale bytes, and sends the host-ready, Wi-Fi-ready, wakeup, and
// audio unmute outer frames (`Kind=2` / OuterKindCommand) expected by the V2 MCU.
func OpenUARTBridge(path string) (*UARTBridge, error) {
	port, err := bridge.OpenUART(path)
	if err != nil {
		return nil, err
	}
	port.Drain()
	ledPayload := []byte(wifiBlinkOnboarding)
	if ifaceHasIPv4("wlan0") {
		ledPayload = []byte(wifiReadySolidGreen)
	}
	wakeSequence := []struct {
		mailbox uint16
		status  byte
		payload []byte
		wait    time.Duration
	}{
		{0xAAAA, 0, []byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 40 * time.Millisecond},
		{0x0009, 1, nil, 40 * time.Millisecond},
		{0x007C, 0, ledPayload, 40 * time.Millisecond},
		// Wait 2400ms so STM32 clears FUN_0800b294's 2000ms gate before volume writes.
		{0x00E0, 0, []byte("13"), 2400 * time.Millisecond},
	}
	var firstErr error
	for _, step := range wakeSequence {
		if writeErr := port.WriteAll(encodeOuterCommand(step.mailbox, step.status, step.payload), 250*time.Millisecond); writeErr != nil && firstErr == nil {
			firstErr = fmt.Errorf("mailbox 0x%04x: %w", step.mailbox, writeErr)
		}
		time.Sleep(step.wait)
	}
	port.Drain()
	const hwAudioPersistPath = "/system/chrome/rw/hw-audio.json"
	type persistedHWAudio struct {
		Volume            *int   `json:"volume"`
		LeftVolume        *int   `json:"left_volume"`
		RightVolume       *int   `json:"right_volume"`
		ChannelsLinked    *bool  `json:"channels_linked,omitempty"`
		OutputMode        *int   `json:"output_mode,omitempty"`
		SavedStereoLeft   *int   `json:"saved_stereo_left,omitempty"`
		SavedStereoRight  *int   `json:"saved_stereo_right,omitempty"`
		SavedStereoLinked *bool  `json:"saved_stereo_linked,omitempty"`
		Muted             bool   `json:"muted"`
		Source            string `json:"source"`
	}
	ch := DefaultChannelAudioState()
	if raw, err := os.ReadFile(hwAudioPersistPath); err == nil {
		var saved persistedHWAudio
		if json.Unmarshal(raw, &saved) == nil {
			if saved.Volume != nil {
				ch.Volume = clampPercent(*saved.Volume)
			}
			if saved.LeftVolume != nil {
				ch.LeftVolume = clampPercent(*saved.LeftVolume)
			} else if saved.Volume != nil {
				ch.LeftVolume = ch.Volume
			}
			if saved.RightVolume != nil {
				ch.RightVolume = clampPercent(*saved.RightVolume)
			} else if saved.Volume != nil {
				ch.RightVolume = ch.Volume
			}
			if saved.ChannelsLinked != nil {
				ch.ChannelsLinked = *saved.ChannelsLinked
			} else {
				ch.ChannelsLinked = ch.LeftVolume == ch.RightVolume
			}
			if saved.SavedStereoLeft != nil {
				ch.SavedStereoLeft = clampPercent(*saved.SavedStereoLeft)
			} else {
				ch.SavedStereoLeft = ch.LeftVolume
			}
			if saved.SavedStereoRight != nil {
				ch.SavedStereoRight = clampPercent(*saved.SavedStereoRight)
			} else {
				ch.SavedStereoRight = ch.RightVolume
			}
			if saved.SavedStereoLinked != nil {
				ch.SavedStereoLinked = *saved.SavedStereoLinked
			} else {
				ch.SavedStereoLinked = ch.ChannelsLinked
			}
			ch.Muted = saved.Muted
		}
	}
	initMuteJSON, initMuteRaw := "0", "UNMUTE"
	if ch.Muted {
		initMuteJSON, initMuteRaw = "1", "MUTE"
	}
	initVolStr := fmt.Sprintf("%d", ch.Volume)
	audioInitSequence := []struct {
		mailbox uint16
		status  byte
		payload []byte
		wait    time.Duration
	}{
		{0x0070, 0, []byte(`{"type":"set_source","value":"1"}`), 120 * time.Millisecond},
		{0x00E6, 0, []byte("PCM44100,16"), 80 * time.Millisecond},
		{0x0033, 0, []byte("1"), 80 * time.Millisecond},
		{0x003F, 0, []byte(initMuteRaw), 80 * time.Millisecond},
		{0x0070, 0, []byte(fmt.Sprintf(`{"type":"set_mute","value":"%s"}`, initMuteJSON)), 80 * time.Millisecond},
		{0x0070, 0, []byte(fmt.Sprintf(`{"type":"set_volume_discreet","value":"%s"}`, initVolStr)), 120 * time.Millisecond},
		{0x0040, 0, []byte(initVolStr), 100 * time.Millisecond},
	}
	for _, step := range audioInitSequence {
		if writeErr := port.WriteAll(encodeOuterCommand(step.mailbox, step.status, step.payload), 250*time.Millisecond); writeErr != nil && firstErr == nil {
			firstErr = fmt.Errorf("mailbox 0x%04x: %w", step.mailbox, writeErr)
		}
		time.Sleep(step.wait)
	}
	port.Drain()
	fmt.Fprintf(os.Stderr, "uart init sequence complete led=%s first_err=%v\n", string(ledPayload), firstErr)
	initial, observed := queryInitialSettings(port)
	if outVal, ok := observed["output"]; ok && outVal >= 0 && outVal <= 3 {
		ch.OutputMode = outVal
	}
	fmt.Fprintf(os.Stderr, "uart initial readback=%v observed_count=%d\n", initial, len(observed))
	ub := &UARTBridge{
		port:            port,
		initial:         initial,
		observed:        observed,
		ch:              ch,
		loudnessOffsets: DefaultLoudnessOffsets(),
	}
	bootPlan := ch.GainPlan(initial["night_mode"] != 0)
	if !ch.Muted && bootPlan.MCUVolume != ch.Volume {
		ub.applyEffectiveMCUVolume()
	}
	ub.mu.Lock()
	ub.recordWakeStateLocked(ch.Source, bootPlan.MCUVolume, ch.Muted)
	ub.mu.Unlock()
	ub.syncHardwareDSPProfile()
	// Source setup and readbacks run after the initial Wi-Fi message.
	// Refresh the connected state once the MCU has finished those steps.
	if ifaceHasIPv4("wlan0") {
		if err := port.WriteAll(encodeOuterCommand(0x007C, 0, []byte(wifiReadySolidGreen)), 250*time.Millisecond); err != nil {
			fmt.Fprintf(os.Stderr, "uart ready indication failed: %v\n", err)
		} else {
			fmt.Fprintln(os.Stderr, "uart connected indication sent after startup")
		}
	}
	go ub.monitorUnsolicitedEvents()
	return ub, nil
}

func queryInitialSettings(port *bridge.UARTPort) (map[string]int, map[string]int) {
	out := make(map[string]int, len(legacy.Fields()))
	observed := make(map[string]int, len(legacy.Fields()))
	for field := range legacy.Fields() {
		out[field] = 0
	}
	order := []string{
		"treble", "mid", "bass", "preset_index", "loudness",
		"night_mode", "balance", "output", "bluetooth_available", "aux_available",
	}
	for _, field := range order {
		if val, ok := querySingleInitialSetting(port, field); ok {
			out[field] = val
			observed[field] = val
		}
		port.Drain()
	}
	return out, observed
}

func querySingleInitialSetting(port *bridge.UARTPort, field string) (int, bool) {
	getter, err := legacy.OuterGetter(field)
	if err != nil {
		return 0, false
	}
	session, err := legacy.NewStockMCUSession(1)
	if err != nil {
		return 0, false
	}
	now := time.Now()
	deadline := now.Add(200 * time.Millisecond)
	ticket, err := session.Begin(field, deadline, now)
	if err != nil {
		return 0, false
	}
	defer session.Abandon(ticket)
	if err := port.WriteAll(getter, 200*time.Millisecond); err != nil {
		return 0, false
	}
	stream := port.NewExchangeStream()
	defer stream.Close()
	_ = stream.SetDeadline(deadline)
	var buf [64]byte
	for time.Now().Before(deadline) {
		n, readErr := stream.Read(buf[:])
		if n > 0 {
			candidate, feedErr := session.Feed(ticket, buf[:n], time.Now())
			if feedErr != nil {
				return 0, false
			}
			if candidate != nil {
				return candidate.Value, true
			}
		}
		if readErr != nil {
			break
		}
	}
	return 0, false
}

func encodeOuterCommand(mailbox uint16, status byte, payload []byte) []byte {
	hdr := make([]byte, 10+len(payload))
	binary.BigEndian.PutUint16(hdr[0:2], legacy.OuterRemoteID)
	hdr[2] = legacy.OuterKindCommand
	binary.BigEndian.PutUint16(hdr[3:5], mailbox)
	hdr[5] = status
	binary.BigEndian.PutUint16(hdr[8:10], uint16(len(payload)))
	copy(hdr[10:], payload)
	crcInput := make([]byte, 0, 8+len(payload))
	crcInput = append(crcInput, hdr[0:6]...)
	crcInput = append(crcInput, hdr[8:10]...)
	crcInput = append(crcInput, payload...)
	binary.BigEndian.PutUint16(hdr[6:8], legacy.CRC16XMODEM(crcInput))
	return hdr
}

func (b *UARTBridge) Name() string { return "uart" }

func (b *UARTBridge) HardwareConnected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.port != nil
}

func (b *UARTBridge) Initial() map[string]int {
	out := make(map[string]int, len(legacy.Fields()))
	for field := range legacy.Fields() {
		out[field] = 0
	}
	for field, val := range b.initial {
		out[field] = val
	}
	return out
}

// InitialObserved returns a copy of only those fields that yielded a verified
// hardware readback on UART startup.
func (b *UARTBridge) InitialObserved() map[string]int {
	out := make(map[string]int, len(b.observed))
	for field, val := range b.observed {
		out[field] = val
	}
	return out
}

func (b *UARTBridge) HardwareAudioStatus() HardwareAudioState {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := channelToHardwareState(b.effectiveChannelsLocked())
	st.BluetoothRadioReady = bluetoothRadioReady()
	if sig, ok := ReadWifiSignal("wlan0"); ok {
		rssi, pct, noise, qual := sig.RSSIDbm, sig.SignalPct, sig.NoiseDbm, sig.LinkQuality
		st.WifiRSSIDbm = &rssi
		st.WifiSignalPct = &pct
		st.WifiNoiseDbm = &noise
		st.WifiLinkQuality = &qual
	}
	return st
}

func (b *UARTBridge) SetHardwareAudio(volume *int, muted *bool, source *string) (HardwareAudioState, error) {
	return b.UpdateHardwareAudio(HardwareAudioUpdate{
		Volume: volume,
		Muted:  muted,
		Source: source,
	})
}

func (b *UARTBridge) persistChannelAudioLocked() {
	type persistedHWAudio struct {
		Volume            int    `json:"volume"`
		LeftVolume        int    `json:"left_volume"`
		RightVolume       int    `json:"right_volume"`
		ChannelsLinked    bool   `json:"channels_linked"`
		OutputMode        int    `json:"output_mode"`
		SavedStereoLeft   int    `json:"saved_stereo_left"`
		SavedStereoRight  int    `json:"saved_stereo_right"`
		SavedStereoLinked bool   `json:"saved_stereo_linked"`
		Muted             bool   `json:"muted"`
		Source            string `json:"source"`
	}
	if data, err := json.Marshal(persistedHWAudio{
		Volume:            b.ch.Volume,
		LeftVolume:        b.ch.LeftVolume,
		RightVolume:       b.ch.RightVolume,
		ChannelsLinked:    b.ch.ChannelsLinked,
		OutputMode:        b.ch.OutputMode,
		SavedStereoLeft:   b.ch.SavedStereoLeft,
		SavedStereoRight:  b.ch.SavedStereoRight,
		SavedStereoLinked: b.ch.SavedStereoLinked,
		Muted:             b.ch.Muted,
		Source:            b.ch.Source,
	}); err == nil {
		const persistPath = "/system/chrome/rw/hw-audio.json"
		if err := os.WriteFile(persistPath+".tmp", data, 0600); err == nil {
			_ = os.Rename(persistPath+".tmp", persistPath)
		}
	}
}

func (b *UARTBridge) writeMCUWakeLocked() error {
	if err := b.port.WriteAll(encodeOuterCommand(0x00E0, 0, []byte("13")), 250*time.Millisecond); err != nil {
		return err
	}
	// APP_SystemWakeUp runs after a 100ms timer delay in the STM32 firmware.
	time.Sleep(250 * time.Millisecond)
	return nil
}

func (b *UARTBridge) writeMCUMuteLocked(muted bool) error {
	jsonVal, rawVal := "0", "UNMUTE"
	if muted {
		jsonVal, rawVal = "1", "MUTE"
	}
	if err := b.port.WriteAll(encodeOuterCommand(0x0070, 0, []byte(fmt.Sprintf(`{"type":"set_mute","value":"%s"}`, jsonVal))), 250*time.Millisecond); err != nil {
		return err
	}
	time.Sleep(40 * time.Millisecond)
	if err := b.port.WriteAll(encodeOuterCommand(0x003F, 0, []byte(rawVal)), 250*time.Millisecond); err != nil {
		return err
	}
	time.Sleep(40 * time.Millisecond)
	return nil
}

// WakeAudioOutput sends the idempotent MCU wake and play-state commands and
// restores the persisted volume or explicit mute before playback starts.
func (b *UARTBridge) WakeAudioOutput() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.port == nil || b.closed.Load() {
		return os.ErrClosed
	}
	return b.wakeAudioOutputLocked()
}

func (b *UARTBridge) recordWakeStateLocked(source string, mcuVol int, muted bool) {
	b.lastWakeAt = time.Now()
	b.lastWakeSource = source
	b.lastWakeVol = mcuVol
	b.lastWakeMuted = muted
}

// TotalUARTRXBytes returns the cumulative UART RX bytes observed across the
// current Linux OS boot.
func (b *UARTBridge) TotalUARTRXBytes() int64 {
	b.mu.Lock()
	port := b.port
	b.mu.Unlock()
	if port == nil {
		return 0
	}
	return port.TotalRXBytes()
}

func (b *UARTBridge) wakeAudioOutputLocked() error {
	ch := b.effectiveChannelsLocked()
	plan := ch.GainPlan(b.initial["night_mode"] != 0)
	if !b.lastWakeAt.IsZero() &&
		time.Since(b.lastWakeAt) < 5*time.Minute &&
		b.lastWakeSource == ch.Source &&
		b.lastWakeVol == plan.MCUVolume &&
		b.lastWakeMuted == ch.Muted {
		fmt.Fprintf(os.Stderr, "%s uart wake audio output skipped (already awake vol=%d muted=%t total_rx=%d)\n",
			time.Now().Format("2006/01/02 15:04:05"), plan.MCUVolume, ch.Muted, b.port.TotalRXBytes())
		return nil
	}
	if err := b.writeMCUWakeLocked(); err != nil {
		return err
	}
	for _, step := range []struct {
		mailbox uint16
		payload []byte
	}{
		{0x00E6, []byte("PCM44100,16")},
		{0x0033, []byte("1")},
	} {
		if err := b.port.WriteAll(encodeOuterCommand(step.mailbox, 0, step.payload), 250*time.Millisecond); err != nil {
			return err
		}
		time.Sleep(40 * time.Millisecond)
	}
	// APP_SystemWakeUp unmutes the hardware during wake, so explicitly assert
	// mute when muted, or refresh UNMUTE + MCU volume when unmuted.
	if err := b.writeMCUMuteLocked(ch.Muted); err != nil {
		return err
	}
	if !ch.Muted {
		if err := b.writeMCUVolumeLocked(plan.MCUVolume); err != nil {
			return err
		}
	}
	b.port.Drain()
	b.recordWakeStateLocked(ch.Source, plan.MCUVolume, ch.Muted)
	fmt.Fprintf(os.Stderr, "%s uart wake audio output complete vol=%d muted=%t total_rx=%d\n",
		time.Now().Format("2006/01/02 15:04:05"), plan.MCUVolume, ch.Muted, b.port.TotalRXBytes())
	return nil
}

func (b *UARTBridge) writeMCUVolumeLocked(effVol int) error {
	if err := b.port.WriteAll(encodeOuterCommand(0x0070, 0, []byte(fmt.Sprintf(`{"type":"set_volume_discreet","value":"%d"}`, effVol))), 250*time.Millisecond); err != nil {
		return err
	}
	time.Sleep(40 * time.Millisecond)
	if err := b.port.WriteAll(encodeOuterCommand(0x0040, 0, []byte(fmt.Sprintf("%d", effVol))), 250*time.Millisecond); err != nil {
		return err
	}
	time.Sleep(40 * time.Millisecond)
	return nil
}

func (b *UARTBridge) writeMCUSourceLocked(source string) error {
	code := "1"
	switch source {
	case "bluetooth":
		code = "2"
	case "aux", "optical":
		code = "3"
	}
	if err := b.port.WriteAll(encodeOuterCommand(0x0070, 0, []byte(fmt.Sprintf(`{"type":"set_source","value":"%s"}`, code))), 250*time.Millisecond); err != nil {
		return err
	}
	time.Sleep(80 * time.Millisecond)
	return nil
}

func (b *UARTBridge) UpdateHardwareAudio(req HardwareAudioUpdate) (HardwareAudioState, error) {
	b.mu.Lock()
	if b.port == nil || b.closed.Load() {
		b.mu.Unlock()
		return HardwareAudioState{}, os.ErrClosed
	}
	if b.announcement != nil {
		// Update only the temporary announcement/PTT profile so regular playback
		// settings (b.ch) remain untouched and restore automatically when PTT ends.
		if req.Source != nil || (req.Muted != nil && *req.Muted != b.announcement.Muted) {
			b.mu.Unlock()
			return HardwareAudioState{}, fmt.Errorf("input and mute changes are unavailable during an announcement")
		}
		nightMode := b.initial["night_mode"] != 0
		needVol := req.Volume != nil || req.LeftVolume != nil || req.RightVolume != nil || req.ChannelsLinked != nil
		prevAnn := b.announcement.GainPlan(nightMode)
		nextAnn, annPlan := b.announcement.Apply(req, nightMode)
		*b.announcement = nextAnn
		if needVol && (annPlan.MCUVolume != prevAnn.MCUVolume || req.Volume != nil) {
			if err := b.writeMCUVolumeLocked(annPlan.MCUVolume); err != nil {
				b.mu.Unlock()
				return HardwareAudioState{}, err
			}
			b.port.Drain()
		}
		state := channelToHardwareState(*b.announcement)
		state.BluetoothRadioReady = bluetoothRadioReady()
		cb := b.onAnnouncementVolume
		newVol := nextAnn.Volume
		b.mu.Unlock()
		if annPlan.LeftReg != prevAnn.LeftReg || annPlan.RightReg != prevAnn.RightReg {
			if err := b.applyDigitalGainPlan(nextAnn.LeftVolume, nextAnn.RightVolume, nightMode, annPlan); err != nil {
				return state, err
			}
		}
		if cb != nil && needVol {
			go cb(newVol)
		}
		return state, nil
	}
	if req.Source != nil {
		switch *req.Source {
		case "wifi", "aux", "optical":
		case "bluetooth":
			if err := b.ValidateSetting("bluetooth_available", 1); err != nil {
				b.mu.Unlock()
				return HardwareAudioState{}, err
			}
		default:
			b.mu.Unlock()
			return HardwareAudioState{}, fmt.Errorf("unsupported source %q", *req.Source)
		}
	}
	wroteUART := false
	sourceChanged := req.Source != nil && *req.Source != b.ch.Source
	unmuting := req.Muted != nil && !*req.Muted && b.ch.Muted
	if sourceChanged || unmuting {
		if err := b.writeMCUWakeLocked(); err != nil {
			b.mu.Unlock()
			return HardwareAudioState{}, err
		}
		wroteUART = true
	}
	if sourceChanged {
		if err := b.writeMCUSourceLocked(*req.Source); err != nil {
			b.mu.Unlock()
			return HardwareAudioState{}, err
		}
		wroteUART = true
	}
	if req.Muted != nil && *req.Muted != b.ch.Muted {
		if err := b.writeMCUMuteLocked(*req.Muted); err != nil {
			b.mu.Unlock()
			return HardwareAudioState{}, err
		}
		wroteUART = true
	}
	nightMode := b.initial["night_mode"] != 0
	prevMuted := b.ch.Muted
	prevGain := b.ch.GainPlan(nightMode)
	nextCh, plan := b.ch.Apply(req, nightMode)
	needMCUVol := req.Volume != nil || req.LeftVolume != nil || req.RightVolume != nil || req.ChannelsLinked != nil || unmuting
	if !nextCh.Muted && needMCUVol && (plan.MCUVolume != prevGain.MCUVolume || unmuting || sourceChanged) {
		if err := b.writeMCUVolumeLocked(plan.MCUVolume); err != nil {
			b.mu.Unlock()
			return HardwareAudioState{}, err
		}
		wroteUART = true
	}
	changed := nextCh != b.ch
	b.ch = nextCh
	if wroteUART {
		b.port.Drain()
		b.recordWakeStateLocked(b.ch.Source, plan.MCUVolume, b.ch.Muted)
	}
	if changed {
		b.persistChannelAudioLocked()
	}
	state := channelToHardwareState(b.ch)
	state.BluetoothRadioReady = bluetoothRadioReady()
	b.mu.Unlock()
	if nextCh.Muted {
		if !prevMuted {
			zeroPlan := plan
			zeroPlan.LeftReg = 0
			zeroPlan.RightReg = 0
			if err := b.applyDigitalGainPlan(state.LeftVolume, state.RightVolume, nightMode, zeroPlan); err != nil {
				return state, err
			}
		}
	} else if prevMuted || plan.LeftReg != prevGain.LeftReg || plan.RightReg != prevGain.RightReg {
		if err := b.applyDigitalGainPlan(state.LeftVolume, state.RightVolume, nightMode, plan); err != nil {
			return state, err
		}
	}
	return state, nil
}

func (b *UARTBridge) applyEffectiveMCUVolume() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.port == nil || b.closed.Load() {
		return
	}
	plan := b.effectiveChannelsLocked().GainPlan(b.initial["night_mode"] != 0)
	_ = b.writeMCUVolumeLocked(plan.MCUVolume)
	b.port.Drain()
}

func runAmixerCset(name, value string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/amixer", "-c", "0", "cset", "name="+name, value)
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH=/lib:/system/lib")
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s=%s: %w (%s)", name, value, err, output)
	}
	return nil
}

func (b *UARTBridge) applyDigitalGainPlan(leftVol, rightVol int, nightMode bool, plan HardwareGainPlan) error {
	b.alsaMu.Lock()
	defer b.alsaMu.Unlock()
	val := fmt.Sprintf("%d,%d", plan.LeftReg, plan.RightReg)
	if err := runAmixerCset("Digital Playback Volume", val); err != nil {
		fmt.Fprintf(os.Stderr, "alsa channel volume update failed (%s): %v\n", val, err)
		return err
	}
	fmt.Fprintf(os.Stderr, "alsa channel volume updated L=%d%% R=%d%% night=%t mcu=%d reg=%s\n", leftVol, rightVol, nightMode, plan.MCUVolume, val)
	return nil
}

func (b *UARTBridge) syncHardwareDSPProfile() error {
	b.mu.Lock()
	preset := b.initial["preset_index"]
	bass := b.initial["bass"]
	mid := b.initial["mid"]
	treble := b.initial["treble"]
	loudness := b.initial["loudness"]
	nightMode := b.initial["night_mode"]
	ch := b.effectiveChannelsLocked()
	offsets := b.loudnessOffsets
	b.mu.Unlock()

	bands, boostVal, drcVal := ComputeDSPEQBandsWithOffsets(preset, bass, mid, treble, loudness != 0, nightMode != 0, offsets)
	plan := ch.GainPlan(nightMode != 0)
	digVol := fmt.Sprintf("%d,%d", plan.LeftReg, plan.RightReg)

	b.alsaMu.Lock()
	defer b.alsaMu.Unlock()
	// Local mixer commands are separate from MCU readback. Log an ALSA
	// failure even when the MCU accepted the requested setting.
	for idx, band := range bands {
		if err := runAmixerCset(fmt.Sprintf("EQ%d Volume", idx+1), fmt.Sprint(band)); err != nil {
			fmt.Fprintf(os.Stderr, "alsa dsp update failed: %v\n", err)
			return err
		}
	}
	for _, control := range []struct{ name, value string }{
		{"Headphone Volume", "63,63"},
		{"Line Output Volume", "63,63"},
		{"Digital Playback Volume", digVol},
		{"Digital Playback Boost Volume", boostVal},
		{"EQ Switch", "on"},
		{"DRC Path", "DAC"},
		{"DRC Switch", drcVal},
	} {
		if err := runAmixerCset(control.name, control.value); err != nil {
			fmt.Fprintf(os.Stderr, "alsa dsp update failed: %v\n", err)
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "alsa dsp synced preset=%d loudness=%d night=%d mode=%d digvol=%s eq=%v drc=%s boost=%s\n", preset, loudness, nightMode, ch.OutputMode, digVol, bands, drcVal, boostVal)
	return nil
}

func bluetoothDriverAvailable() bool {
	if _, err := os.Stat("/sys/class/bluetooth/hci0"); err == nil {
		return true
	}
	_, err := os.Stat("/lib/modules/3.8.13-mrvl/kernel/arch/arm/mach-berlin/modules/bt_sd8887/bt8xxx.ko")
	return err == nil
}

func bluetoothRadioReady() *bool {
	ready := bluetoothDriverAvailable()
	return &ready
}

func (b *UARTBridge) ValidateSetting(field string, value int) error {
	if field == "bluetooth_available" && value == 1 && !bluetoothDriverAvailable() {
		return fmt.Errorf("Bluetooth unavailable: speaker radio hci0 and bt8xxx.ko are missing")
	}
	return nil
}

func (b *UARTBridge) Apply(ctx context.Context, field string, value int) ApplyResult {
	b.mu.Lock()
	if b.port == nil {
		b.mu.Unlock()
		return ApplyResult{}
	}
	if b.announcement != nil && (field == "output" || field == "aux_available") {
		b.mu.Unlock()
		return ApplyResult{}
	}
	gen := b.generation.Add(1)
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(time.Second)
	}
	exchange, err := bridge.NewStockMCU(gen, field, value, deadline)
	if err != nil {
		b.mu.Unlock()
		return ApplyResult{}
	}
	b.port.Drain()
	result := exchange.Run(ctx, b.port.NewExchangeStream())
	if result.Observation != nil {
		b.initial[field] = result.Observation.Value
		b.observed[field] = result.Observation.Value
		if field == "output" {
			b.ch, _ = b.ch.SwitchOutputMode(result.Observation.Value, b.initial["night_mode"] != 0)
			b.persistChannelAudioLocked()
		}
	}
	b.mu.Unlock()
	if result.Observation != nil {
		switch field {
		case "preset_index", "bass", "mid", "treble", "loudness", "night_mode":
			b.syncHardwareDSPProfile()
			if field == "night_mode" {
				b.applyEffectiveMCUVolume()
			}
		case "output":
			b.applyEffectiveMCUVolume()
			b.syncHardwareDSPProfile()
		}
	}
	fmt.Fprintf(os.Stderr, "uart apply %s=%d code=%s evidence=%s written=%d/%d\n", field, value, result.Code, result.Evidence, result.Dispatch.WrittenBytes, result.Dispatch.ExpectedBytes)
	return ApplyResult{Bridge: &result}
}

func (b *UARTBridge) effectiveChannelsLocked() ChannelAudioState {
	if b.announcement != nil {
		return *b.announcement
	}
	return b.ch
}

// PrepareAnnouncement installs an in-memory output profile. The regular
// channel state is never overwritten or persisted by the announcement.
func (b *UARTBridge) PrepareAnnouncement(ctx context.Context, mode, volume int) (func() error, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.port == nil || b.closed.Load() || b.announcement != nil {
		return nil, fmt.Errorf("announcement output is unavailable")
	}
	page := announcementChannels(b.ch, mode, volume)
	changeSource := page.Source != b.ch.Source
	changeMode := page.OutputMode != b.ch.OutputMode
	restoreLocked := func() error {
		if b.announcement != &page {
			return nil
		}
		if b.port == nil || b.closed.Load() {
			return os.ErrClosed
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := b.applyAnnouncementChannelsLocked(restoreCtx, b.ch, changeSource, changeMode); err != nil {
			return err
		}
		b.announcement = nil
		return nil
	}
	restore := func() error {
		b.mu.Lock()
		defer b.mu.Unlock()
		return restoreLocked()
	}
	b.announcement = &page
	if err := b.applyAnnouncementChannelsLocked(ctx, page, changeSource, changeMode); err != nil {
		if restoreErr := restoreLocked(); restoreErr != nil {
			return restore, fmt.Errorf("announcement output: %v; restore: %w", err, restoreErr)
		}
		return nil, err
	}
	return restore, nil
}

func (b *UARTBridge) applyAnnouncementChannelsLocked(ctx context.Context, channels ChannelAudioState, setSource, setMode bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.writeMCUWakeLocked(); err != nil {
		return err
	}
	if err := b.port.WriteAll(encodeOuterCommand(0x0033, 0, []byte("1")), 250*time.Millisecond); err != nil {
		return err
	}
	time.Sleep(40 * time.Millisecond)
	if err := b.writeMCUMuteLocked(channels.Muted); err != nil {
		return err
	}
	if setSource {
		if err := b.writeMCUSourceLocked(channels.Source); err != nil {
			return err
		}
	}
	if setMode {
		deadline, ok := ctx.Deadline()
		if !ok {
			deadline = time.Now().Add(time.Second)
		}
		exchange, err := bridge.NewStockMCU(b.generation.Add(1), "output", channels.OutputMode, deadline)
		if err != nil {
			return err
		}
		b.port.Drain()
		result := exchange.Run(ctx, b.port.NewExchangeStream())
		if result.Observation == nil || result.Observation.Value != channels.OutputMode {
			return fmt.Errorf("announcement output mode was not confirmed")
		}
	}
	night := b.initial["night_mode"] != 0
	plan := channels.GainPlan(night)
	if err := b.writeMCUVolumeLocked(plan.MCUVolume); err != nil {
		return err
	}
	b.port.Drain()
	return b.applyDigitalGainPlan(channels.LeftVolume, channels.RightVolume, night, plan)
}

func (b *UARTBridge) Close() error {
	b.closed.Store(true)
	b.mu.Lock()
	port := b.port
	b.port = nil
	b.mu.Unlock()
	if port != nil {
		return port.Close()
	}
	return nil
}

func (b *UARTBridge) monitorUnsolicitedEvents() {
	var pending []byte
	var lastButtonAt time.Time
	startedAt := time.Now()
	for !b.closed.Load() {
		time.Sleep(200 * time.Millisecond)
		if b.closed.Load() {
			return
		}
		b.mu.Lock()
		var chunk []byte
		if b.port != nil {
			chunk = b.port.ReadAvailable()
		}
		b.mu.Unlock()
		if len(chunk) == 0 {
			continue
		}
		pending = append(pending, chunk...)
		if len(pending) > 512 {
			pending = append([]byte(nil), pending[len(pending)-512:]...)
		}
		for len(pending) >= 2 {
			mailbox, payload, rest, ok, needMore := parseUnsolicitedOuterFrame(pending)
			pending = rest
			if needMore {
				break
			}
			if !ok {
				continue
			}
			fmt.Fprintf(os.Stderr, "%s uart unsolicited mailbox=0x%04x len=%d payload=%x\n", time.Now().Format("2006/01/02 15:04:05"), mailbox, len(payload), payload)
			if time.Since(startedAt) < 10*time.Second || time.Since(lastButtonAt) < 15*time.Second {
				continue
			}
			if mailbox == 0x0096 && len(payload) == 0 {
				lastButtonAt = time.Now()
				fmt.Fprintln(os.Stderr, "uart 10s factory reset button event (0x0096); restoring golden runtime and setup AP")
				go b.handleFactoryResetGolden()
			} else if mailbox == 0x008D && len(payload) == 0 {
				lastButtonAt = time.Now()
				fmt.Fprintln(os.Stderr, "uart 3s reboot button event (0x008D); rebooting speaker OS")
				go b.handlePhysicalReboot()
			}
		}
	}
}

func (b *UARTBridge) clearNightModeBestEffort() {
	offFrame, err := legacy.OuterSetter("night_mode", 0)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.port == nil || b.closed.Load() {
		return
	}
	_ = b.port.WriteAll(offFrame, 250*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	b.port.Drain()
	b.initial["night_mode"] = 0
}

func (b *UARTBridge) handleFactoryResetGolden() {
	b.clearNightModeBestEffort()
	script := "/system/chrome/rw/golden/restore-golden.sh"
	if _, err := os.Stat(script); err != nil {
		script = "/system/chrome/rw/runtime/restore-golden.sh"
	}
	if _, err := os.Stat(script); err == nil {
		if out, err := exec.Command("/bin/busybox", "sh", script, "factory").CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "golden factory reset failed: %v (%s)\n", err, out)
		}
		os.Exit(0)
	}
	// Fallback if restore-golden.sh is unavailable: clear mutable state directly and trigger setup AP.
	for _, path := range []string{
		"/system/chrome/rw/wpa.conf",
		"/data/wifi/wpa.conf",
		"/data/wifi/wpa_supplicant.conf",
		"/system/chrome/rw/setup-failure",
		"/system/chrome/rw/ota_pending",
		"/system/chrome/rw/airplay_disabled",
		"/system/chrome/rw/cast_enabled",
		"/system/chrome/rw/loudness-eq.json",
		"/system/chrome/rw/hw-audio.json",
		"/system/chrome/rw/bt-keys.json",
		"/system/chrome/rw/bt-keys.json.meta",
		"/system/chrome/rw/bt-pin.json",
		"/system/chrome/rw/device_name",
		"/system/chrome/rw/ssh_disabled",
		"/system/chrome/rw/admin-auth.json",
		"/system/chrome/rw/speakerd-pairing.json",
		"/system/chrome/rw/speakerd-pairing.json.lock",
		"/system/chrome/rw/speakerd-pairing.json.pin",
		"/system/chrome/rw/runtime/network-queue/pending",
		"/dev/lithe-network/setup-requested",
		"/dev/lithe-network/ap-ticks",
	} {
		_ = os.Remove(path)
	}
	_ = exec.Command("/bin/busybox", "sync").Run()
	_ = exec.Command("/bin/busybox", "sh", "/system/chrome/rw/runtime/network-manager.sh", "boot").Run()
	_ = exec.Command("/bin/busybox", "killall", "cast_shell", "shairport-sync").Run()
	os.Exit(0)
}

func (b *UARTBridge) handlePhysicalReboot() {
	b.clearNightModeBestEffort()
	_ = exec.Command("/bin/busybox", "sync").Run()
	if err := exec.Command("/system/bin/reboot").Run(); err != nil {
		_ = exec.Command("/bin/busybox", "reboot", "-f").Run()
	}
}

// SetLoudnessOffsets changes the Linux DSP overlay without overwriting MCU base EQ.
func (b *UARTBridge) SetLoudnessOffsets(offsets ToneOffsets) error {
	if err := offsets.Validate(); err != nil {
		return err
	}
	b.mu.Lock()
	previous := b.loudnessOffsets
	if previous == offsets {
		b.mu.Unlock()
		return nil
	}
	b.loudnessOffsets = offsets
	b.mu.Unlock()
	if err := b.syncHardwareDSPProfile(); err != nil {
		b.mu.Lock()
		b.loudnessOffsets = previous
		b.mu.Unlock()
		_ = b.syncHardwareDSPProfile()
		return err
	}
	return nil
}
