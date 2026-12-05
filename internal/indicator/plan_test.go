package indicator

import (
	"testing"
	"time"
)

func TestChannelIdentificationAndAutomaticRelease(t *testing.T) {
	p := ChannelTest()
	cases := []struct {
		at   time.Duration
		want Output
	}{
		{0, Output{Levels: Levels{20, 0, 0}}},
		{750 * time.Millisecond, Output{}},
		{time.Second, Output{Levels: Levels{0, 20, 0}}},
		{2 * time.Second, Output{Levels: Levels{0, 0, 20}}},
		{3 * time.Second, Output{Release: true}},
		{24 * time.Hour, Output{Release: true}},
	}
	for _, tc := range cases {
		got, err := p.At(tc.at, false)
		if err != nil || got != tc.want {
			t.Fatalf("at %v: %+v, %v", tc.at, got, err)
		}
	}
	got, err := p.At(1100*time.Millisecond, true)
	if err != nil || !got.Release {
		t.Fatalf("cancel: %+v, %v", got, err)
	}
}

func TestColourRequiresObservedMappingAndQuietIsDark(t *testing.T) {
	for _, m := range []RGBMap{{0, 1, 2, false}, {0, 0, 2, true}, {-1, 1, 2, true}, {0, 1, 3, true}} {
		if _, err := StatusPlan(Ready, false, m); err == nil {
			t.Fatalf("accepted uncalibrated mapping %+v", m)
		}
	}
	m := RGBMap{2, 0, 1, true}
	p, err := StatusPlan(Fault, false, m)
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.At(2*time.Second, false)
	if err != nil || got.Levels != (Levels{0, 0, 20}) {
		t.Fatalf("fault colour: %+v %v", got, err)
	}
	p, err = StatusPlan(Fault, true, RGBMap{})
	if err != nil {
		t.Fatal(err)
	}
	got, err = p.At(24*time.Hour, false)
	if err != nil || got.Release || got.Levels != (Levels{}) {
		t.Fatalf("quiet: %+v %v", got, err)
	}
}

func TestObservedMappingDrivesTheMeasuredChannels(t *testing.T) {
	m := ObservedRGBMap()
	if !m.Observed || m.Red != 0 || m.Green != 1 || m.Blue != 2 {
		t.Fatalf("unexpected observed mapping %+v", m)
	}
	cases := []struct {
		status Status
		want   Levels
	}{
		{Starting, Levels{0, 0, 20}},
		{Ready, Levels{0, 8, 0}},
		{Playing, Levels{0, 20, 0}},
		{Fault, Levels{20, 0, 0}},
	}
	for _, tc := range cases {
		p, err := StatusPlan(tc.status, false, m)
		if err != nil {
			t.Fatalf("%s: %v", tc.status, err)
		}
		got, err := p.At(0, false)
		if err != nil || got.Levels != tc.want {
			t.Fatalf("%s: %+v %v", tc.status, got, err)
		}
	}
}

func TestMalformedPlansReleaseWithoutOutput(t *testing.T) {
	for _, p := range []Plan{{}, {Steps: []Step{{Levels{101, 0, 0}, time.Second}}}, {Steps: []Step{{Levels{}, 0}}}, {Steps: []Step{{Levels{}, 11 * time.Second}}}} {
		got, err := p.At(0, false)
		if err == nil || !got.Release {
			t.Fatalf("malformed plan: %+v %v", got, err)
		}
	}
	if _, err := StatusPlan("unknown", true, RGBMap{}); err == nil {
		t.Fatal("accepted unknown status")
	}
}
