package control

import (
	"encoding/json"
	"fmt"
	"os"
)

type ToneOffsets struct {
	Bass   int `json:"bass"`
	Mid    int `json:"mid"`
	Treble int `json:"treble"`
}

func DefaultLoudnessOffsets() ToneOffsets { return ToneOffsets{6, 6, 6} }

func (o ToneOffsets) Validate() error {
	for _, value := range []int{o.Bass, o.Mid, o.Treble} {
		if value < -6 || value > 6 {
			return fmt.Errorf("loudness offset must be -6 to +6 dB")
		}
	}
	return nil
}

func (o ToneOffsets) With(field string, value int) ToneOffsets {
	switch field {
	case "loudness_bass":
		o.Bass = value
	case "loudness_mid":
		o.Mid = value
	case "loudness_treble":
		o.Treble = value
	}
	return o
}

type LoudnessEQBackend interface {
	SetLoudnessOffsets(ToneOffsets) error
}

const loudnessEQPath = "/system/chrome/rw/loudness-eq.json"

func loadToneOffsets(path string) ToneOffsets {
	o := DefaultLoudnessOffsets()
	if data, err := os.ReadFile(path); err == nil {
		var saved ToneOffsets
		if json.Unmarshal(data, &saved) == nil && saved.Validate() == nil {
			o = saved
		}
	}
	return o
}

func saveToneOffsets(path string, offsets ToneOffsets) error {
	if err := offsets.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(offsets)
	if err != nil {
		return err
	}
	if err = os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// appendEffectiveEQ exposes the same clamped EQ target used by the ALSA
// actuator. The MCU's saved base values remain unchanged by mode switches.
func appendEffectiveEQ(settings map[string]Setting, offsets ToneOffsets) {
	for _, field := range []string{"preset_index", "loudness", "night_mode"} {
		if !settings[field].Fresh {
			return
		}
	}
	preset, _ := settings["preset_index"].Reported.(int)
	if preset == 0 {
		for _, field := range []string{"bass", "mid", "treble"} {
			if !settings[field].Fresh {
				return
			}
		}
	}
	bass, _ := settings["bass"].Reported.(int)
	mid, _ := settings["mid"].Reported.(int)
	treble, _ := settings["treble"].Reported.(int)
	bands, _, _ := ComputeDSPEQBandsWithOffsets(preset, bass, mid, treble,
		settings["loudness"].Reported == true, settings["night_mode"].Reported == true, offsets)
	for i, field := range []string{"eq_bass_effective", "eq_mid_effective", "eq_treble_effective"} {
		at := settings["preset_index"].ObservedAt
		for _, s := range settings {
			if s.ObservedAt.After(at) {
				at = s.ObservedAt
			}
		}
		value := bands[[]int{0, 2, 4}[i]] - 12
		settings[field] = Setting{Reported: value, Desired: value, Fresh: true, ObservedAt: at, Provenance: "daemon_dsp_plan"}
	}
}
