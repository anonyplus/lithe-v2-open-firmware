package legacy

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestNativeReadbacksEveryFragmentBoundary(t *testing.T) {
	// Sanitized inner frames produced by the original MCU application in the
	// previous Renode run. No firmware, identity, pairing or network data.
	cases := []struct {
		name, wire string
		value      int
	}{
		{"treble", "000400090102", 2}, {"mid", "000400090312", -2},
		{"bass", "000400090503", 3}, {"preset_index", "0004000a0102", 2},
		{"loudness", "0004000b0101", 1}, {"night_mode", "0004000c0101", 1},
		{"output", "0004000f0101", 1}, {"bluetooth_available", "000400200100", 0},
		{"bluetooth_available", "000400200101", 1}, {"aux_available", "000400210101", 1},
	}
	for _, tc := range cases {
		frame, _ := hex.DecodeString(tc.wire)
		for split := 0; split <= len(frame); split++ {
			var d Decoder
			a, err := d.Feed(frame[:split])
			if err != nil {
				t.Fatal(err)
			}
			b, err := d.Feed(frame[split:])
			if err != nil {
				t.Fatal(err)
			}
			frames := append(a, b...)
			if len(frames) != 1 {
				t.Fatalf("%s split %d: %d frames", tc.name, split, len(frames))
			}
			got, err := ParseReadback(tc.name, frames[0])
			if err != nil || got != tc.value {
				t.Fatalf("%s got %d, %v", tc.name, got, err)
			}
		}
	}
}
func TestObservedGetterAndSetterContract(t *testing.T) {
	g, _ := Getter("treble")
	if !bytes.Equal(g, []byte{0, 3, 10, 9, 1}) {
		t.Fatalf("getter %x", g)
	}
	s, _ := Setter("mid", -2)
	if !bytes.Equal(s, []byte{0, 4, 255, 9, 4, 242}) {
		t.Fatalf("setter %x", s)
	}
	if _, err := ParseReadback("treble", g); err == nil {
		t.Fatal("request echo accepted as response")
	}
	frame, _ := hex.DecodeString("000400090302")
	if _, err := ParseReadback("treble", frame); err == nil {
		t.Fatal("wrong field accepted")
	}
}
func TestDecoderBoundsAndRecovery(t *testing.T) {
	var d Decoder
	for _, bad := range [][]byte{{0, 0}, {255, 255}, make([]byte, 4097)} {
		if _, err := d.Feed(bad); err == nil {
			t.Fatal("bad frame accepted")
		}
	}
	a, _ := hex.DecodeString("000400090102000400200101")
	frames, err := d.Feed(a)
	if err != nil || len(frames) != 2 {
		t.Fatalf("coalesced frames: %d %v", len(frames), err)
	}
	if _, err := Decode("treble", 0x07); err == nil {
		t.Fatal("invalid magnitude accepted")
	}
	if _, err := Decode("loudness", 2); err == nil {
		t.Fatal("invalid bool accepted")
	}
	if _, err := Setter("reset", 0); err == nil {
		t.Fatal("reset exposed")
	}
	if _, err := Setter("preset_index", 8); err == nil {
		t.Fatal("unknown preset writable")
	}
	if n, err := Decode("preset_index", 8); err != nil || n != 8 {
		t.Fatal("unknown observed preset was hidden")
	}
	if _, err := Setter("output", 3); err != nil {
		t.Fatal("stock output mode 3 rejected")
	}
	if _, err := Setter("output", 4); err == nil {
		t.Fatal("unsupported stock output mode 4 accepted")
	}
	if _, err := Setter("output", 5); err == nil {
		t.Fatal("invalid output mode 5 accepted")
	}
	if n, err := Decode("output", 3); err != nil || n != 3 {
		t.Fatal("output mode 3 decode failed")
	}
	if _, err := Decode("output", 4); err == nil {
		t.Fatal("invalid output mode 4 decode accepted")
	}
	if _, err := Decode("output", 5); err == nil {
		t.Fatal("invalid output mode 5 decode accepted")
	}
}
