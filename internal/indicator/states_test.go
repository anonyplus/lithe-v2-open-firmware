package indicator

import (
	"testing"
	"time"
)

func TestPaletteCoversEveryState(t *testing.T) {
	states := []State{
		StateBoot, StateSetup, StateWifiConnecting, StateIdle, StatePairing,
		StateAirPlay, StateBluetooth, StateCast, StateAux, StateAnnouncement,
		StateAdmin, StateUpdating, StateFault,
	}
	palette := Palette()
	if len(palette) != len(states) {
		t.Fatalf("palette has %d entries, want %d", len(palette), len(states))
	}
	for _, state := range states {
		colour, ok := palette[state]
		if !ok {
			t.Fatalf("%s missing from palette", state)
		}
		if colour.Label == "" {
			t.Fatalf("%s has no label", state)
		}
		if colour.On < time.Millisecond || colour.On > 10*time.Second {
			t.Fatalf("%s on-hold %v out of range", state, colour.On)
		}
		if colour.Off < 0 || colour.Off > 10*time.Second {
			t.Fatalf("%s off-hold %v out of range", state, colour.Off)
		}
		for _, level := range []uint8{colour.Red, colour.Green, colour.Blue} {
			if level > MaxLevel {
				t.Fatalf("%s level %d above maximum", state, level)
			}
		}
		if _, err := StatePlan(state, false, ObservedRGBMap()); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
	}
}

func TestStatePlanColours(t *testing.T) {
	m := ObservedRGBMap()
	cases := []struct {
		state State
		at    time.Duration
		want  Levels
	}{
		{StateBoot, 0, Levels{45, 18, 0}},
		{StateBoot, time.Second, Levels{}},
		{StateSetup, 0, Levels{55, 12, 0}},
		{StateSetup, 300 * time.Millisecond, Levels{}},
		{StateWifiConnecting, 0, Levels{0, 30, 6}},
		{StateWifiConnecting, 800 * time.Millisecond, Levels{}},
		{StateIdle, 0, Levels{11, 10, 1}},
		{StatePairing, 0, Levels{0, 0, 20}},
		{StatePairing, 300 * time.Millisecond, Levels{}},
		{StatePairing, 600 * time.Millisecond, Levels{0, 0, 20}},
		{StateAirPlay, 0, Levels{55, 50, 5}},
		{StateBluetooth, 0, Levels{0, 0, 15}},
		{StateCast, 0, Levels{0, 40, 8}},
		{StateAux, 0, Levels{0, 35, 0}},
		{StateAnnouncement, 0, Levels{55, 42, 0}},
		{StateAdmin, 0, Levels{55, 0, 18}},
		{StateAdmin, 1100 * time.Millisecond, Levels{55, 0, 18}},
		{StateUpdating, 0, Levels{55, 0, 8}},
		{StateUpdating, 300 * time.Millisecond, Levels{55, 0, 8}},
		{StateFault, 0, Levels{60, 0, 0}},
		{StateFault, 250 * time.Millisecond, Levels{}},
		{StateFault, 450 * time.Millisecond, Levels{60, 0, 0}},
		{StateFault, 1000 * time.Millisecond, Levels{}},
	}
	for _, tc := range cases {
		p, err := StatePlan(tc.state, false, m)
		if err != nil {
			t.Fatalf("%s: %v", tc.state, err)
		}
		got, err := p.At(tc.at, false)
		if err != nil || got.Levels != tc.want {
			t.Fatalf("%s at %v: %+v %v, want %+v", tc.state, tc.at, got, err, tc.want)
		}
	}
}

func TestStatePlanHonoursQuietAndObservedMapping(t *testing.T) {
	got, err := StatePlan(StateAirPlay, true, ObservedRGBMap())
	if err != nil {
		t.Fatalf("quiet: %v", err)
	}
	out, err := got.At(0, false)
	if err != nil || out.Levels != (Levels{}) {
		t.Fatalf("quiet output: %+v %v", out, err)
	}

	for _, mapping := range []RGBMap{{0, 1, 2, false}, {0, 0, 2, true}, {-1, 1, 2, true}, {0, 1, 3, true}} {
		if _, err := StatePlan(StateIdle, false, mapping); err == nil {
			t.Fatalf("accepted unobserved mapping %+v", mapping)
		}
	}
	if _, err := StatePlan(State("nonsense"), false, ObservedRGBMap()); err == nil {
		t.Fatal("accepted unknown state")
	}
}

func TestStateForSource(t *testing.T) {
	cases := map[string]State{
		"airplay":      StateAirPlay,
		"wifi":         StateAirPlay,
		"bluetooth":    StateBluetooth,
		"cast":         StateCast,
		"aux":          StateAux,
		"optical":      StateAux,
		"ptt":          StateAnnouncement,
		"announcement": StateAnnouncement,
	}
	for source, want := range cases {
		got, ok := StateForSource(source)
		if !ok || got != want {
			t.Fatalf("%s: %q %v, want %q", source, got, ok, want)
		}
	}
	if _, ok := StateForSource("spotify"); ok {
		t.Fatal("mapped an unmapped source")
	}
}
