package pcm

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestDriverProtectorBlocksDCAndLimitsPeaks(t *testing.T) {
	dp := NewDriverProtector()

	// 1. Feed 1 second of full-scale DC (+32767); DC blocker should decay it near zero.
	dcBuf := make([]byte, 44100*4)
	for i := 0; i < 44100; i++ {
		binary.LittleEndian.PutUint16(dcBuf[i*4:i*4+2], uint16(int16(32767)))
		binary.LittleEndian.PutUint16(dcBuf[i*4+2:i*4+4], uint16(int16(32767)))
	}
	dp.Process(dcBuf)
	lastSample := int16(binary.LittleEndian.Uint16(dcBuf[len(dcBuf)-4 : len(dcBuf)-2]))
	if math.Abs(float64(lastSample)) > 100 {
		t.Fatalf("expected DC blocker to attenuate constant DC near 0, got %d", lastSample)
	}

	// 2. Feed hot full-scale 1 kHz sine; peak must stay <= 28600 and thermal ducking must engage.
	dp2 := NewDriverProtector()
	sine := make([]byte, 44100*4)
	for i := 0; i < 44100; i++ {
		s := int16(32767 * math.Sin(2*math.Pi*1000*float64(i)/44100))
		binary.LittleEndian.PutUint16(sine[i*4:i*4+2], uint16(s))
		binary.LittleEndian.PutUint16(sine[i*4+2:i*4+4], uint16(s))
	}
	dp2.Process(sine)
	var maxPeak int16
	for i := 0; i < 44100; i++ {
		v := int16(binary.LittleEndian.Uint16(sine[i*4 : i*4+2]))
		if v < 0 {
			v = -v
		}
		if v > maxPeak {
			maxPeak = v
		}
	}
	if maxPeak > 28600 {
		t.Fatalf("expected soft-knee ceiling <= 28600, got %d", maxPeak)
	}
}
