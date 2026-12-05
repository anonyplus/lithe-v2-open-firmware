package control

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoudnessOffsetsQuietPrecedenceAndNoBaseMutation(t *testing.T) {
	e := create(t, &Simulated{}, 8)
	set := func(id, field string, value int) {
		t.Helper()
		if _, _, err := e.Submit(id, field, value, time.Second); err != nil {
			t.Fatal(err)
		}
		if c := waitFor(t, e, id); c.Status != "confirmed" {
			t.Fatalf("%+v", c)
		}
	}
	set("custom_bass", "loudness_bass", 3)
	set("custom_mid", "loudness_mid", 5)
	set("custom_treble", "loudness_treble", 0)
	base := e.Snapshot()
	for n := 0; n < 2; n++ {
		set([]string{"loud_on", "loud_again"}[n], "loudness", 1)
		s := e.Snapshot()
		for name, want := range map[string]int{"eq_bass_effective": 5, "eq_mid_effective": 5, "eq_treble_effective": 0} {
			if s.Settings[name].Reported != want {
				t.Fatalf("%s=%+v, want %d", name, s.Settings[name], want)
			}
		}
		set([]string{"quiet_on", "quiet_again"}[n], "night_mode", 1)
		if s := e.Snapshot(); s.Settings["eq_mid_effective"].Reported != -6 {
			t.Fatal("Quiet did not take precedence")
		}
		set([]string{"quiet_off", "quiet_off_again"}[n], "night_mode", 0)
		if s := e.Snapshot(); s.Settings["eq_mid_effective"].Reported != 5 {
			t.Fatal("Loudness was not restored")
		}
		set([]string{"loud_off", "loud_off_again"}[n], "loudness", 0)
		for _, name := range []string{"bass", "mid", "treble", "eq_bass_effective", "eq_mid_effective", "eq_treble_effective"} {
			if e.Snapshot().Settings[name].Reported != base.Settings[name].Reported {
				t.Fatalf("mode cycle accumulated EQ on %s", name)
			}
		}
	}
	if _, _, err := e.Submit("invalid", "loudness_bass", 7, time.Second); err == nil {
		t.Fatal("out-of-range offset accepted")
	}
	if _, _, err := e.Submit("readonly", "eq_bass_effective", 0, time.Second); err == nil {
		t.Fatal("derived state accepted as a setter")
	}
}

func TestToneOffsetsPersistenceAndInvalidFileFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.json")
	want := ToneOffsets{3, 5, -2}
	if err := saveToneOffsets(path, want); err != nil {
		t.Fatal(err)
	}
	if got := loadToneOffsets(path); got != want {
		t.Fatalf("restored %+v, want %+v", got, want)
	}
	if err := os.WriteFile(path, []byte(`{"bass":99}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := loadToneOffsets(path); got != DefaultLoudnessOffsets() {
		t.Fatalf("invalid profile was used: %+v", got)
	}
}

func TestEffectiveEQDoesNotInventReadback(t *testing.T) {
	settings := map[string]Setting{"preset_index": {Reported: 0, Fresh: true}, "loudness": {Reported: true, Fresh: true}, "night_mode": {Reported: false, Fresh: true}}
	appendEffectiveEQ(settings, DefaultLoudnessOffsets())
	if _, ok := settings["eq_bass_effective"]; ok {
		t.Fatal("derived EQ despite absent base observations")
	}
}
