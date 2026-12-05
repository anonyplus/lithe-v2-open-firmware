package control

import "math"

func clampPercent(pct int) int {
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// DigitalPlaybackLevel converts a 0-100% per-channel ratio into the WM8904
// "Digital Playback Volume" register value (0..96, or 0..84 when nightMode is true).
func DigitalPlaybackLevel(channelPct int, nightMode bool) int {
	baseMax := 96
	if nightMode {
		baseMax = 84
	}
	if channelPct <= 0 {
		return 0
	}
	if channelPct >= 100 {
		return baseMax
	}
	dB := 33.21928 * math.Log10(float64(channelPct)/100.0)
	reg := baseMax + int(math.Round(dB/0.75))
	if reg < 1 {
		return 1
	}
	if reg > baseMax {
		return baseMax
	}
	return reg
}

// HardwareGainPlan specifies the MCU master volume (0..100) and WM8904 digital
// L/R register levels (0..96) needed to realize linked, independent, mono, or
// single-channel output modes.
type HardwareGainPlan struct {
	MCUVolume int
	LeftReg   int
	RightReg  int
}

// ChannelAudioState holds the master, left/right channel, link, and saved
// stereo state for all 4 output modes (0=Mono, 1=Stereo, 2=Left, 3=Right).
type ChannelAudioState struct {
	Volume            int
	LeftVolume        int
	RightVolume       int
	ChannelsLinked    bool
	OutputMode        int
	Muted             bool
	Source            string
	SavedStereoLeft   int
	SavedStereoRight  int
	SavedStereoLinked bool
}

// DefaultChannelAudioState returns the default Linked Stereo state at 85%.
func DefaultChannelAudioState() ChannelAudioState {
	return ChannelAudioState{
		Volume:            85,
		LeftVolume:        85,
		RightVolume:       85,
		ChannelsLinked:    true,
		OutputMode:        1,
		Source:            "wifi",
		SavedStereoLeft:   85,
		SavedStereoRight:  85,
		SavedStereoLinked: true,
	}
}

// Apply updates s according to req and computes the target MCU/WM8904 gains.
func (s ChannelAudioState) Apply(req HardwareAudioUpdate, nightMode bool) (ChannelAudioState, HardwareGainPlan) {
	next := s
	if next.Source == "" {
		next.Source = "wifi"
	}
	if req.Muted != nil {
		next.Muted = *req.Muted
	}
	if req.Source != nil {
		next.Source = *req.Source
	}

	switch next.OutputMode {
	case 0: // Mono
		if req.Volume != nil {
			v := clampPercent(*req.Volume)
			next.Volume = v
			next.LeftVolume = v
			next.RightVolume = v
		}
	case 2: // Left only
		if req.Volume != nil {
			v := clampPercent(*req.Volume)
			next.Volume = v
			next.LeftVolume = v
			next.RightVolume = 0
		} else if req.LeftVolume != nil {
			v := clampPercent(*req.LeftVolume)
			next.Volume = v
			next.LeftVolume = v
			next.RightVolume = 0
		}
	case 3: // Right only
		if req.Volume != nil {
			v := clampPercent(*req.Volume)
			next.Volume = v
			next.LeftVolume = 0
			next.RightVolume = v
		} else if req.RightVolume != nil {
			v := clampPercent(*req.RightVolume)
			next.Volume = v
			next.LeftVolume = 0
			next.RightVolume = v
		}
	default: // Stereo (outputMode == 1)
		next.OutputMode = 1
		if req.ChannelsLinked != nil && *req.ChannelsLinked {
			avg := clampPercent((next.LeftVolume + next.RightVolume) / 2)
			if req.Volume != nil {
				avg = clampPercent(*req.Volume)
			}
			next.ChannelsLinked = true
			next.Volume = avg
			next.LeftVolume = avg
			next.RightVolume = avg
		} else if req.LeftVolume != nil || req.RightVolume != nil {
			next.ChannelsLinked = false
			if req.LeftVolume != nil {
				next.LeftVolume = clampPercent(*req.LeftVolume)
			}
			if req.RightVolume != nil {
				next.RightVolume = clampPercent(*req.RightVolume)
			}
			if req.Volume != nil {
				next.Volume = clampPercent(*req.Volume)
			} else {
				next.Volume = (next.LeftVolume + next.RightVolume) / 2
			}
		} else if req.ChannelsLinked != nil && !*req.ChannelsLinked {
			next.ChannelsLinked = false
			next.Volume = (next.LeftVolume + next.RightVolume) / 2
		} else if req.Volume != nil && next.ChannelsLinked {
			v := clampPercent(*req.Volume)
			next.Volume = v
			next.LeftVolume = v
			next.RightVolume = v
		}
		next.SavedStereoLeft = next.LeftVolume
		next.SavedStereoRight = next.RightVolume
		next.SavedStereoLinked = next.ChannelsLinked
	}

	return next, next.GainPlan(nightMode)
}

// SwitchOutputMode transitions between 0=Mono, 1=Stereo, 2=Left, 3=Right,
// saving stereo L/R/link state on exit and restoring it on return to Stereo.
func (s ChannelAudioState) SwitchOutputMode(newMode int, nightMode bool) (ChannelAudioState, HardwareGainPlan) {
	if newMode < 0 || newMode > 3 {
		newMode = 1
	}
	next := s
	if next.OutputMode == 1 && newMode != 1 {
		next.SavedStereoLeft = clampPercent(next.LeftVolume)
		next.SavedStereoRight = clampPercent(next.RightVolume)
		next.SavedStereoLinked = next.ChannelsLinked
	}
	next.OutputMode = newMode
	switch newMode {
	case 1:
		next.LeftVolume = clampPercent(next.SavedStereoLeft)
		next.RightVolume = clampPercent(next.SavedStereoRight)
		next.ChannelsLinked = next.SavedStereoLinked
		if next.ChannelsLinked {
			next.LeftVolume = clampPercent(next.LeftVolume)
			next.RightVolume = next.LeftVolume
			next.Volume = next.LeftVolume
		} else {
			next.Volume = (next.LeftVolume + next.RightVolume) / 2
		}
	case 2:
		if s.OutputMode == 1 && !s.ChannelsLinked {
			next.Volume = clampPercent(s.LeftVolume)
		}
		next.LeftVolume = clampPercent(next.Volume)
		next.RightVolume = 0
	case 3:
		if s.OutputMode == 1 && !s.ChannelsLinked {
			next.Volume = clampPercent(s.RightVolume)
		}
		next.LeftVolume = 0
		next.RightVolume = clampPercent(next.Volume)
	default: // 0 = Mono
		if s.OutputMode == 1 && !s.ChannelsLinked {
			next.Volume = (clampPercent(s.LeftVolume) + clampPercent(s.RightVolume)) / 2
		}
		next.LeftVolume = clampPercent(next.Volume)
		next.RightVolume = clampPercent(next.Volume)
	}
	return next, next.GainPlan(nightMode)
}

// GainPlan retains the requested levels while digital mute suppresses both
// channels. EQ refreshes and output-mode changes must not accidentally unmute.
func (s ChannelAudioState) GainPlan(nightMode bool) HardwareGainPlan {
	plan := ComputeHardwareGains(s.OutputMode, s.Volume, s.LeftVolume, s.RightVolume, s.ChannelsLinked, nightMode)
	if s.Muted {
		plan.LeftReg, plan.RightReg = 0, 0
	}
	return plan
}

func announcementChannels(regular ChannelAudioState, mode, volume int) ChannelAudioState {
	page := DefaultChannelAudioState()
	page.Muted = regular.Muted
	page, _ = page.SwitchOutputMode(mode, false)
	page, _ = page.Apply(HardwareAudioUpdate{Volume: &volume}, false)
	return page
}

// ComputeHardwareGains calculates MCU master volume and WM8904 L/R registers.
func ComputeHardwareGains(outputMode, masterVol, leftVol, rightVol int, channelsLinked, nightMode bool) HardwareGainPlan {
	var plan HardwareGainPlan
	switch outputMode {
	case 2: // Left only
		plan.MCUVolume = clampPercent(masterVol)
		if plan.MCUVolume > 0 {
			plan.LeftReg = 96
		}
		plan.RightReg = 0
	case 3: // Right only
		plan.MCUVolume = clampPercent(masterVol)
		plan.LeftReg = 0
		if plan.MCUVolume > 0 {
			plan.RightReg = 96
		}
	case 0: // Mono
		plan.MCUVolume = clampPercent(masterVol)
		if plan.MCUVolume > 0 {
			plan.LeftReg = 96
			plan.RightReg = 96
		}
	default: // Stereo
		if channelsLinked {
			plan.MCUVolume = clampPercent(masterVol)
			if plan.MCUVolume > 0 {
				plan.LeftReg = 96
				plan.RightReg = 96
			}
		} else {
			lv := clampPercent(leftVol)
			rv := clampPercent(rightVol)
			maxSide := lv
			if rv > maxSide {
				maxSide = rv
			}
			plan.MCUVolume = maxSide
			if maxSide > 0 {
				lPct := int(math.Round(float64(lv) * 100.0 / float64(maxSide)))
				rPct := int(math.Round(float64(rv) * 100.0 / float64(maxSide)))
				plan.LeftReg = DigitalPlaybackLevel(lPct, false)
				plan.RightReg = DigitalPlaybackLevel(rPct, false)
			}
		}
	}
	if nightMode {
		plan.MCUVolume = (plan.MCUVolume * 65) / 100
	}
	return plan
}

// ComputeDSPEQBands returns the 5-band WM8904 EQ values (0..24, 12=0dB),
// Digital Playback Boost ("0"=0dB, "1"=+6dB, "2"=+12dB), and DRC switch ("0"/"1").
func ComputeDSPEQBands(preset, bass, mid, treble int, loudness, nightMode bool) (bands [5]int, boostVal, drcVal string) {
	return ComputeDSPEQBandsWithOffsets(preset, bass, mid, treble, loudness, nightMode, DefaultLoudnessOffsets())
}

func ComputeDSPEQBandsWithOffsets(preset, bass, mid, treble int, loudness, nightMode bool, offsets ToneOffsets) (bands [5]int, boostVal, drcVal string) {
	switch preset {
	case 1: // Acoustic
		bands = [5]int{15, 14, 13, 14, 16}
	case 2: // Jazz
		bands = [5]int{15, 14, 11, 13, 15}
	case 3: // Pop
		bands = [5]int{16, 15, 14, 14, 15}
	case 4: // Hip Hop
		bands = [5]int{19, 17, 12, 13, 15}
	default: // Normal (+2/+1dB warm shelf for ceiling speaker fullness)
		bands = [5]int{
			12 + bass + 2,
			12 + bass/2 + 1,
			12 + mid,
			12 + (mid+treble)/2,
			12 + treble,
		}
	}
	drcVal = "0"
	boostVal = "1"
	if nightMode {
		for i := range bands {
			bands[i] -= 6
		}
		drcVal = "1"
		boostVal = "0"
	} else if loudness {
		adjustment := [5]int{offsets.Bass, (offsets.Bass + offsets.Mid) / 2, offsets.Mid, (offsets.Mid + offsets.Treble) / 2, offsets.Treble}
		for i := range bands {
			bands[i] += adjustment[i]
		}
		boostVal = "2"
	}
	for i, b := range bands {
		if b < 0 {
			bands[i] = 0
		} else if b > 24 {
			bands[i] = 24
		}
	}
	return bands, boostVal, drcVal
}
