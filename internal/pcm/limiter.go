package pcm

import (
	"encoding/binary"
	"math"
	"sync"
)

// DriverProtector applies DC blocking, soft-knee peak limiting (preventing
// tweeter-damaging square-wave clipping), and sustained-RMS thermal ducking
// (protecting voice coils during feedback howls or sustained overloads) to
// stereo S16LE PCM audio.
type DriverProtector struct {
	mu          sync.Mutex
	dcMean      [2]float64
	envSq       float64
	thermalGain float64
}

// NewDriverProtector returns an initialized DriverProtector.
func NewDriverProtector() *DriverProtector {
	return &DriverProtector{thermalGain: 1.0}
}

// Process applies in-place driver protection to a stereo S16LE PCM buffer and returns it.
// Normal low-DC signals below the soft-knee peak and thermal thresholds pass through
// bit-exact without coloration.
func (p *DriverProtector) Process(buf []byte) []byte {
	if len(buf) < 4 {
		return buf
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	const (
		dcMeanAlpha   = 0.0005  // ~45 ms DC estimator at 44.1 kHz
		dcEngageLevel = 500.0   // only subtract DC when sustained offset > 500 LSB
		peakKnee      = 24000.0 // begin soft-knee limiting above ~-2.7 dBFS
		peakCeiling   = 28500.0 // hard ceiling ~-1.2 dBFS (prevents clipping)
		rmsThreshold  = 21000.0 // sustained RMS threshold (~-3.8 dBFS)
		thermalMin    = 0.50    // max -6 dB sustained thermal duck
		envAlpha      = 0.0002  // ~110 ms RMS integration at 44.1 kHz
	)

	frames := len(buf) / 4
	for i := 0; i < frames; i++ {
		off := i * 4
		lIn := float64(int16(binary.LittleEndian.Uint16(buf[off : off+2])))
		rIn := float64(int16(binary.LittleEndian.Uint16(buf[off+2 : off+4])))

		// 1. Transparent DC fault guard per channel.
		p.dcMean[0] += (lIn - p.dcMean[0]) * dcMeanAlpha
		p.dcMean[1] += (rIn - p.dcMean[1]) * dcMeanAlpha
		lDC, rDC := lIn, rIn
		if math.Abs(p.dcMean[0]) > dcEngageLevel {
			lDC -= p.dcMean[0]
		}
		if math.Abs(p.dcMean[1]) > dcEngageLevel {
			rDC -= p.dcMean[1]
		}

		// 2. Sustained RMS thermal envelope & smooth ducking.
		pwr := 0.5 * (lDC*lDC + rDC*rDC)
		p.envSq += (pwr - p.envSq) * envAlpha
		rms := math.Sqrt(p.envSq)
		targetThermal := 1.0
		if rms > rmsThreshold {
			targetThermal = rmsThreshold / rms
			if targetThermal < thermalMin {
				targetThermal = thermalMin
			}
		}
		if targetThermal < p.thermalGain {
			p.thermalGain += (targetThermal - p.thermalGain) * 0.0005 // smooth ~45ms attack
		} else {
			p.thermalGain += (targetThermal - p.thermalGain) * 0.00005 // slow ~450ms release
		}

		// 3. Apply thermal gain + soft-knee peak limiter.
		lOut := softLimit(lDC*p.thermalGain, peakKnee, peakCeiling)
		rOut := softLimit(rDC*p.thermalGain, peakKnee, peakCeiling)

		binary.LittleEndian.PutUint16(buf[off:off+2], uint16(clampFloatToS16(lOut)))
		binary.LittleEndian.PutUint16(buf[off+2:off+4], uint16(clampFloatToS16(rOut)))
	}
	return buf
}

func softLimit(x, knee, ceiling float64) float64 {
	ax := math.Abs(x)
	if ax <= knee {
		return x
	}
	headroom := ceiling - knee
	compressed := knee + headroom*math.Tanh((ax-knee)/headroom)
	if x < 0 {
		return -compressed
	}
	return compressed
}

func clampFloatToS16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}
