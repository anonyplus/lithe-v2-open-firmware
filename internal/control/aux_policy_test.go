package control

import (
	"testing"
	"time"

	"speakerplatform/internal/source"
)

func TestAuxSuspendsWirelessPermissionsAndRestoresPreferences(t *testing.T) {
	e := create(t, &Simulated{}, 8)
	for i, enabled := range []int{1, 0} {
		id := []string{"aux_on", "aux_off"}[i]
		if _, _, err := e.Submit(id, "aux_available", enabled, time.Second); err != nil {
			t.Fatal(err)
		}
		if c := waitFor(t, e, id); c.Status != "confirmed" {
			t.Fatalf("AUX command: %+v", c)
		}
		s := e.Snapshot()
		if enabled == 1 {
			if s.Settings["airplay_available"].Reported != false || s.Settings["airplay_available"].Desired != true {
				t.Fatalf("effective permission lost saved AirPlay preference: %+v", s.Settings["airplay_available"])
			}
			if s.Settings["cast_available"].Reported != false || s.Settings["cast_available"].Desired != true {
				t.Fatalf("effective permission lost saved Cast preference: %+v", s.Settings["cast_available"])
			}
			for _, src := range []source.Source{source.AirPlay, source.Bluetooth, source.Cast} {
				if err := e.CheckAdmission(src); err == nil {
					t.Fatalf("wireless admission allowed during AUX: %s", src)
				}
			}
			for _, field := range []string{"airplay_available", "bluetooth_available", "bluetooth_pairable", "cast_available"} {
				if _, _, err := e.Submit("blocked_"+field, field, 1, time.Second); err == nil {
					t.Fatalf("wireless enable allowed during AUX: %s", field)
				}
			}
			src := "wifi"
			if _, err := e.UpdateHardwareAudio(HardwareAudioUpdate{Source: &src}); err == nil {
				t.Fatal("direct hardware API bypassed AUX")
			}
		} else {
			if s.Settings["airplay_available"].Reported != true {
				t.Fatal("saved AirPlay preference was not restored")
			}
			if s.Settings["cast_available"].Reported != true {
				t.Fatal("saved Cast preference was not restored")
			}
		}
	}
}

type fakeCastHook struct {
	calls []bool
}

func (f *fakeCastHook) OnSoftwareVolume(string, int) {}
func (f *fakeCastHook) OnAirPlayAuth(bool, string)   {}
func (f *fakeCastHook) OnBluetoothGuestPairing(bool) {}
func (f *fakeCastHook) OnCastAvailable(enabled bool) {
	f.calls = append(f.calls, enabled)
}

func TestCastAvailabilityHookSynchronizesAndUpdates(t *testing.T) {
	e := create(t, &Simulated{}, 8)
	hook := &fakeCastHook{}
	e.SetSoftwarePolicyHook(hook)
	if len(hook.calls) != 1 || !hook.calls[0] {
		t.Fatalf("expected initial cast hook [true], got %v", hook.calls)
	}
	for i, val := range []int{0, 1} {
		id := []string{"cast_off", "cast_on"}[i]
		if _, _, err := e.Submit(id, "cast_available", val, time.Second); err != nil {
			t.Fatal(err)
		}
		if c := waitFor(t, e, id); c.Status != "confirmed" {
			t.Fatalf("cast command %s: %+v", id, c)
		}
	}
	want := []bool{true, false, true}
	if len(hook.calls) != len(want) {
		t.Fatalf("cast hook calls mismatch: got %v want %v", hook.calls, want)
	}
	for i := range want {
		if hook.calls[i] != want[i] {
			t.Fatalf("cast hook call %d = %v, want %v", i, hook.calls[i], want[i])
		}
	}
}
