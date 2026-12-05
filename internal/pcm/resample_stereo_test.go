package pcm

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestStereoResamplerKeepsClockAcrossPackets(t *testing.T) {
	for _, rates := range []struct{ input, output int }{
		{48000, 44100},
		{44100, 48000},
		{16000, 44100},
	} {
		var stereo []byte
		for i := 0; i <= rates.input; i++ {
			value := int16(i % 7000)
			stereo = binary.LittleEndian.AppendUint16(stereo, uint16(value))
			stereo = binary.LittleEndian.AppendUint16(stereo, uint16(-value))
		}
		var continuous, packetized StereoResampler
		want := continuous.Convert(stereo, rates.input, rates.output)
		var got []byte
		for offset := 0; offset < len(stereo); offset += 512 {
			end := min(len(stereo), offset+512)
			got = append(got, packetized.Convert(stereo[offset:end], rates.input, rates.output)...)
		}
		if len(got) != rates.output*4 || !bytes.Equal(got, want) {
			t.Fatalf("%d to %d: got %d frames, want %d with identical packet boundaries",
				rates.input, rates.output, len(got)/4, len(want)/4)
		}
		for i := 0; i < len(got); i += 4 {
			left := int16(binary.LittleEndian.Uint16(got[i:]))
			right := int16(binary.LittleEndian.Uint16(got[i+2:]))
			if left != -right {
				t.Fatalf("frame %d: stereo channels mixed", i/4)
			}
		}
	}
}
