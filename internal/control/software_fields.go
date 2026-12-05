package control

// SoftwareFieldSpec describes local policy only. Confirmation does not establish
// a receiver/radio/PCM effect; those integrations require separate evidence.
type SoftwareFieldSpec struct {
	Kind                   string `json:"kind"`
	Minimum                int    `json:"minimum"`
	Maximum                int    `json:"maximum"`
	Scope                  string `json:"scope"`
	PhysicalEffectVerified bool   `json:"physical_effect_verified"`
}

var softwareFields = map[string]SoftwareFieldSpec{
	"airplay_available":     {"bool", 0, 1, "daemon_policy", false},
	"airplay_auth_enabled":  {"bool", 0, 1, "daemon_policy", false},
	"bluetooth_pairable":    {"bool", 0, 1, "daemon_policy", false},
	"bluetooth_pin_enabled": {"bool", 0, 1, "daemon_policy", false},
	"cast_available":        {"bool", 0, 1, "daemon_policy", false},
	"spotify_available":     {"bool", 0, 1, "daemon_policy", false},
	"aux_exclusive":         {"bool", 0, 1, "daemon_policy", false},
	"volume_automation":     {"volume", 0, 100, "daemon_policy", false},
	"volume_aes67_mic":      {"volume", 0, 100, "daemon_policy", false},
	"volume_phone_ptt":      {"volume", 0, 100, "daemon_policy", false},
	"announcement_output":   {"output_mode", 0, 3, "daemon_dsp", false},
	"loudness_bass":         {"eq_offset", -6, 6, "daemon_dsp", false},
	"loudness_mid":          {"eq_offset", -6, 6, "daemon_dsp", false},
	"loudness_treble":       {"eq_offset", -6, 6, "daemon_dsp", false},
}

func IsSoftwareNumberField(field string) bool {
	kind := softwareFields[field].Kind
	return kind == "volume" || kind == "eq_offset" || kind == "output_mode"
}

func SoftwareFields() map[string]SoftwareFieldSpec {
	out := make(map[string]SoftwareFieldSpec, len(softwareFields))
	for name, spec := range softwareFields {
		out[name] = spec
	}
	return out
}
