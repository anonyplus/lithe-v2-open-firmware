package bluetooth

import (
	"encoding/binary"
	"os"
	"testing"
)

func TestSBCMatchesReferencePCM(t *testing.T) {
	// Fixtures use two independent synthetic sine waves encoded and decoded
	// by FFmpeg. Each spans multiple frames to cover the synthesis history.
	for _, test := range []struct {
		name  string
		bands int
	}{{"sbc4", 4}, {"sbc8", 8}} {
		t.Run(test.name, func(t *testing.T) {
			read := func(ext string) []byte {
				t.Helper()
				data, err := os.ReadFile("testdata/" + test.name + ext)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			encoded, reference := read(".sbc"), read(".s16le")
			var decoder SBCDecoder
			var actual []byte
			for len(encoded) > 0 {
				pcm, header, err := decoder.DecodeFrame(encoded)
				if err != nil {
					t.Fatal(err)
				}
				if header.Subbands != test.bands {
					t.Fatalf("got %d subbands", header.Subbands)
				}
				actual = append(actual, pcm...)
				encoded = encoded[header.FrameLen:]
			}
			if len(actual) != len(reference) {
				t.Fatalf("decoded %d bytes, expected %d", len(actual), len(reference))
			}
			for i := 0; i < len(reference); i += 2 {
				a := int(int16(binary.LittleEndian.Uint16(actual[i:])))
				b := int(int16(binary.LittleEndian.Uint16(reference[i:])))
				if delta := a - b; delta > 8 || delta < -8 {
					t.Fatalf("sample %d: got %d, want %d (rounding tolerance 8)", i/2, a, b)
				}
			}
		})
	}
}
