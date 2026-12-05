package pcm

import (
	"errors"
	"sync"
)

// RouteMode defines stereo and mono channel assignment.
type RouteMode uint8

const (
	RouteStereoNormal   RouteMode = 0 // Master = L, Slave = R
	RouteStereoInverted RouteMode = 1 // Master = R, Slave = L (ceiling inversion)
	RouteDualMono       RouteMode = 2 // Master = (L+R)/2, Slave = (L+R)/2
	RouteSoloMaster     RouteMode = 3 // Master = L, Slave = Muted
	RouteSoloSlave      RouteMode = 4 // Master = Muted, Slave = R
)

// DuckState defines smooth priority paging attenuation.
type DuckState uint8

const (
	DuckIdle        DuckState = 0
	DuckRampingDown DuckState = 1
	DuckActive      DuckState = 2
	DuckRampingUp   DuckState = 3
)

const (
	GainUnity  uint16 = 32768 // 1.0 in Q15 fixed-point
	GainDucked uint16 = 4096  // ~0.125 (-18 dB)
	GainMuted  uint16 = 0     // 0.0 (-inf dB, temporary stream mute)
)

var (
	ErrMatrixInput = errors.New("invalid channel matrix configuration")
)

// Pipeline manages real-time channel routing and click-free ducking.
type Pipeline struct {
	mu          sync.Mutex
	Mode        RouteMode
	State       DuckState
	CurrentGain uint16
	TargetGain  uint16
	RampStep    uint32
	Clipped     uint64
}

// NewPipeline initializes a channel matrix pipeline.
func NewPipeline(mode RouteMode) *Pipeline {
	return &Pipeline{
		Mode:        mode,
		State:       DuckIdle,
		CurrentGain: GainUnity,
		TargetGain:  GainUnity,
	}
}

// SetMode configures the channel routing mode under synchronization.
func (p *Pipeline) SetMode(mode RouteMode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Mode = mode
}

// RouteMode returns the configured channel routing mode under synchronization.
func (p *Pipeline) RouteMode() RouteMode {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Mode
}

// StartDuck initiates smooth attenuation over rampFrames.
func (p *Pipeline) StartDuck(duckGain uint16, rampFrames uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rampFrames == 0 {
		rampFrames = 1
	}
	p.TargetGain = duckGain
	if p.CurrentGain > duckGain {
		p.RampStep = (uint32(p.CurrentGain-duckGain) + rampFrames - 1) / rampFrames
		if p.RampStep == 0 {
			p.RampStep = 1
		}
		p.State = DuckRampingDown
	} else {
		p.CurrentGain = duckGain
		p.State = DuckActive
		p.RampStep = 0
	}
}

// RestoreDuck initiates smooth return to unity gain (1.0) over rampFrames.
func (p *Pipeline) RestoreDuck(rampFrames uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if rampFrames == 0 {
		rampFrames = 1
	}
	p.TargetGain = GainUnity
	if p.CurrentGain < GainUnity {
		p.RampStep = (uint32(GainUnity-p.CurrentGain) + rampFrames - 1) / rampFrames
		if p.RampStep == 0 {
			p.RampStep = 1
		}
		p.State = DuckRampingUp
	} else {
		p.CurrentGain = GainUnity
		p.State = DuckIdle
		p.RampStep = 0
	}
}

// ClippedCount returns total clipped sample count under synchronization.
func (p *Pipeline) ClippedCount() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Clipped
}

func clampS16(val int32, clipped *uint64) int16 {
	if val > 32767 {
		if clipped != nil {
			*clipped++
		}
		return 32767
	}
	if val < -32768 {
		if clipped != nil {
			*clipped++
		}
		return -32768
	}
	return int16(val)
}

// ProcessS16 processes interleaved stereo S16LE samples in place.
func (p *Pipeline) ProcessS16(samples []int16) {
	frames := len(samples) / 2
	if frames == 0 {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	mode := p.Mode
	gain := uint32(p.CurrentGain)
	target := uint32(p.TargetGain)
	step := p.RampStep
	state := p.State

	for i := 0; i < frames; i++ {
		l := int32(samples[i*2])
		r := int32(samples[i*2+1])

		// 1. Channel Routing Matrix
		var routedL, routedR int32
		switch mode {
		case RouteStereoInverted:
			routedL = r
			routedR = l
		case RouteDualMono:
			routedL = (l + r) / 2
			routedR = routedL
		case RouteSoloMaster:
			routedL = l
			routedR = 0
		case RouteSoloSlave:
			routedL = 0
			routedR = r
		case RouteStereoNormal:
			fallthrough
		default:
			routedL = l
			routedR = r
		}

		// 2. Gain / Ducking Application (Q15 fixed point)
		if gain != uint32(GainUnity) {
			routedL = (routedL * int32(gain)) >> 15
			routedR = (routedR * int32(gain)) >> 15
		}

		samples[i*2] = clampS16(routedL, &p.Clipped)
		samples[i*2+1] = clampS16(routedR, &p.Clipped)

		// 3. Smooth Envelope Gain Stepping
		if state == DuckRampingDown {
			if gain <= target+step {
				gain = target
				state = DuckActive
				step = 0
			} else {
				gain -= step
			}
		} else if state == DuckRampingUp {
			if gain+step >= target {
				gain = target
				state = DuckIdle
				step = 0
			} else {
				gain += step
			}
		}
	}

	p.CurrentGain = uint16(gain)
	p.RampStep = step
	p.State = state
}
