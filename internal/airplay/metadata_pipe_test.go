package airplay

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

func b64Item(typHex, codeHex, plain string) string {
	if plain == "" {
		return fmt.Sprintf("<item><type>%s</type><code>%s</code><length>0</length></item>\n", typHex, codeHex)
	}
	enc := base64.StdEncoding.EncodeToString([]byte(plain))
	return fmt.Sprintf("<item><type>%s</type><code>%s</code><length>%d</length>\n<data encoding=\"base64\">%s</data></item>\n",
		typHex, codeHex, len(plain), enc)
}

func TestMetadataTrackerLifecycleAndClientMapping(t *testing.T) {
	stream := strings.Join([]string{
		b64Item("73736e63", "70626567", ""),             // pbeg
		b64Item("73736e63", "736e7561", "cliairplay/1"), // snua
		b64Item("73736e63", "636c6970", "192.0.2.13"), // clip
		b64Item("636f7265", "6d696e6d", "Adhan"),        // minm
		b64Item("636f7265", "61736172", "Makkah"),       // asar
	}, "")

	var tracker MetadataTracker
	var updates []Metadata
	if err := tracker.FeedStream(strings.NewReader(stream), func(m Metadata) {
		updates = append(updates, m)
	}); err != nil {
		t.Fatalf("FeedStream failed: %v", err)
	}
	got := tracker.Snapshot()
	if !got.Active || got.ClientName != "Home Assistant / Music Assistant" || got.Title != "Adhan" || got.Artist != "Makkah" {
		t.Fatalf("unexpected active metadata: %+v (updates=%d)", got, len(updates))
	}

	if err := tracker.FeedStream(strings.NewReader(b64Item("73736e63", "70656e64", "")), nil); err != nil {
		t.Fatalf("FeedStream pend failed: %v", err)
	}
	after := tracker.Snapshot()
	if after.Active || after.Title != "" || after.Artist != "" || after.ClientName != "" {
		t.Fatalf("expected cleared metadata on pend, got %+v", after)
	}
}

func TestMetadataTrackerPrefersDeviceName(t *testing.T) {
	stream := strings.Join([]string{
		b64Item("73736e63", "70626567", ""),
		b64Item("73736e63", "736e616d", "User's Phone"),
		b64Item("73736e63", "636c6970", "192.0.2.99"),
		b64Item("636f7265", "6d696e6d", "Track One"),
	}, "")

	var tracker MetadataTracker
	if err := tracker.FeedStream(strings.NewReader(stream), nil); err != nil {
		t.Fatalf("FeedStream failed: %v", err)
	}
	got := tracker.Snapshot()
	if !got.Active || got.ClientName != "User's Phone" || got.Title != "Track One" {
		t.Fatalf("unexpected device name metadata: %+v", got)
	}
}

func TestParseAirPlayVolumeAndTracker(t *testing.T) {
	cases := []struct {
		raw       string
		wantOK    bool
		wantPct   int
		wantMuted bool
	}{
		{"-144.00,0.00,-30.00,0.00", true, 0, true},
		{"-30.00,0.00,-30.00,0.00", true, 0, true},
		{"-15.00,0.00,-30.00,0.00", true, 50, false},
		{"0.00,0.00,-30.00,0.00", true, 100, false},
		{"bad", false, 0, false},
		{"", false, 0, false},
	}
	for _, tc := range cases {
		_, pct, muted, ok := ParseAirPlayVolume(tc.raw)
		if ok != tc.wantOK || pct != tc.wantPct || muted != tc.wantMuted {
			t.Fatalf("ParseAirPlayVolume(%q) = (pct=%d, muted=%v, ok=%v), want (%d, %v, %v)",
				tc.raw, pct, muted, ok, tc.wantPct, tc.wantMuted, tc.wantOK)
		}
	}

	stream := strings.Join([]string{
		b64Item("73736e63", "70626567", ""),
		b64Item("73736e63", "736e7561", "AirPlay/745.10"),
		b64Item("73736e63", "70766f6c", "-15.00,0.00,-30.00,0.00"),
	}, "")
	var tracker MetadataTracker
	if err := tracker.FeedStream(strings.NewReader(stream), nil); err != nil {
		t.Fatalf("FeedStream failed: %v", err)
	}
	got := tracker.Snapshot()
	if !got.Active || !got.HasVolume || got.VolumePercent != 50 || got.Muted {
		t.Fatalf("unexpected pvol metadata: %+v", got)
	}

	if err := tracker.FeedStream(strings.NewReader(b64Item("73736e63", "70656e64", "")), nil); err != nil {
		t.Fatalf("FeedStream pend failed: %v", err)
	}
	if after := tracker.Snapshot(); after.HasVolume || after.Active {
		t.Fatalf("expected pvol cleared on pend, got %+v", after)
	}
}
