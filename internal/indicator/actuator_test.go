package indicator

import (
	"testing"
	"time"
)

func TestOverrideValidate(t *testing.T) {
	ok := Override{Levels: Levels{10, 20, 30}, Lease: time.Second, Sequence: 7}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid override rejected: %v", err)
	}
	cases := []struct {
		name string
		o    Override
	}{
		{"zero lease", Override{Lease: 0}},
		{"short lease", Override{Lease: MinLease - time.Millisecond}},
		{"long lease", Override{Lease: MaxLease + time.Millisecond}},
		{"level too high", Override{Levels: Levels{0, 101, 0}, Lease: time.Second}},
	}
	for _, tc := range cases {
		if err := tc.o.Validate(); err == nil {
			t.Fatalf("%s: accepted", tc.name)
		}
	}
}

func TestCapabilitySupports(t *testing.T) {
	full := Capability{Version: "1", Channels: 3, MaxLevel: 100, MaxLease: 5 * time.Second}
	fits := Override{Levels: Levels{10, 20, 30}, Lease: time.Second}
	if !full.Supports(fits) {
		t.Fatal("supported override refused")
	}
	for _, bad := range []Capability{
		{},
		{Version: "1", Channels: 2, MaxLevel: 100, MaxLease: time.Second},
		{Version: "1", Channels: 3, MaxLevel: 0, MaxLease: time.Second},
		{Version: "1", Channels: 3, MaxLevel: 20, MaxLease: time.Second},
		{Version: "1", Channels: 3, MaxLevel: 100, MaxLease: 100 * time.Millisecond},
	} {
		if bad.Supports(fits) {
			t.Fatalf("capability %+v accepted an override it cannot serve", bad)
		}
	}
}
