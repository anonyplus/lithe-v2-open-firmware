// Package indicator builds hardware-independent LED plans. It opens no device
// and supplies no stock-MCU opcode: a verified, expiring actuator is still needed.
package indicator

import (
	"errors"
	"time"
)

type Levels [3]uint8 // Logical MCU channels; colour order requires observation.

type Step struct {
	Levels Levels
	Hold   time.Duration
}

type Plan struct {
	Steps  []Step
	Repeat bool
}

type Output struct {
	Levels  Levels
	Release bool // Return ownership to the normal status selector.
}

// At is driven by an external clock. Expiry/cancellation releases the override,
// rather than leaving the final test colour latched. A Linux-side timer alone
// cannot guarantee release after a host crash; that also needs an MCU lease.
func (p Plan) At(elapsed time.Duration, cancelled bool) (Output, error) {
	if elapsed < 0 || len(p.Steps) == 0 || len(p.Steps) > 16 {
		return Output{Release: true}, errors.New("invalid indicator plan")
	}
	total := time.Duration(0)
	for _, step := range p.Steps {
		if step.Hold < time.Millisecond || step.Hold > 10*time.Second {
			return Output{Release: true}, errors.New("invalid indicator hold")
		}
		for _, level := range step.Levels {
			if level > 100 {
				return Output{Release: true}, errors.New("indicator level exceeds 100")
			}
		}
		total += step.Hold
	}
	if cancelled || (!p.Repeat && elapsed >= total) {
		return Output{Release: true}, nil
	}
	elapsed %= total
	for _, step := range p.Steps {
		if elapsed < step.Hold {
			return Output{Levels: step.Levels}, nil
		}
		elapsed -= step.Hold
	}
	return Output{Release: true}, errors.New("invalid indicator phase")
}

// ChannelTest is a three-second identification sequence at 20% drive. It does
// not assert that the channels are RGB or that requested duty equals light output.
func ChannelTest() Plan {
	return Plan{Steps: []Step{
		{Levels{20, 0, 0}, 750 * time.Millisecond}, {Levels{}, 250 * time.Millisecond},
		{Levels{0, 20, 0}, 750 * time.Millisecond}, {Levels{}, 250 * time.Millisecond},
		{Levels{0, 0, 20}, 750 * time.Millisecond}, {Levels{}, 250 * time.Millisecond},
	}}
}

type Status string

const (
	Starting   Status = "starting"
	Connecting Status = "connecting"
	Ready      Status = "ready"
	Playing    Status = "playing"
	Fault      Status = "fault"
)

// RGBMap must come from a physical colour observation of the actual unit.
// Indices alone do not constitute calibration or verified hardware capability.
type RGBMap struct {
	Red, Green, Blue int
	Observed         bool
}

// ObservedRGBMap is the channel order measured on the installed MCU on
// 17 November 2026: logical channel 0 is red (GPIOB4), 1 is green (GPIOB8) and
// 2 is blue (GPIOB5). Each bit was forced with the core halted and the colour
// reported by eye. It records the physical channel order only; it does not
// establish a host command that can drive those channels, and equal requested
// levels do not produce equal light (the red die is markedly dimmer).
func ObservedRGBMap() RGBMap {
	return RGBMap{Red: 0, Green: 1, Blue: 2, Observed: true}
}

// Valid reports whether the mapping names all three channels exactly once and
// carries an observation. An unobserved map must never reach a plan.
func (m RGBMap) Valid() bool {
	if !m.Observed {
		return false
	}
	for _, index := range []int{m.Red, m.Green, m.Blue} {
		if index < 0 || index > 2 {
			return false
		}
	}
	if m.Red == m.Green || m.Red == m.Blue || m.Green == m.Blue {
		return false
	}
	return true
}

func StatusPlan(status Status, quiet bool, mapping RGBMap) (Plan, error) {
	switch status {
	case Starting, Connecting, Ready, Playing, Fault:
	default:
		return Plan{}, errors.New("unknown indicator status")
	}
	if quiet {
		return Plan{Steps: []Step{{Levels{}, time.Second}}, Repeat: true}, nil
	}
	if !mapping.Observed || mapping.Red < 0 || mapping.Red > 2 || mapping.Green < 0 || mapping.Green > 2 || mapping.Blue < 0 || mapping.Blue > 2 || mapping.Red == mapping.Green || mapping.Red == mapping.Blue || mapping.Green == mapping.Blue {
		return Plan{}, errors.New("observed RGB mapping required")
	}
	var levels Levels
	var on, off time.Duration
	switch status {
	case Starting:
		levels[mapping.Blue], on, off = 20, time.Second, time.Second
	case Connecting:
		levels[mapping.Blue], on, off = 20, 250*time.Millisecond, 750*time.Millisecond
	case Ready:
		levels[mapping.Green], on = 8, time.Second
	case Playing:
		levels[mapping.Green], on = 20, time.Second
	case Fault:
		levels[mapping.Red], on, off = 20, 500*time.Millisecond, 1500*time.Millisecond
	}
	p := Plan{Steps: []Step{{levels, on}}, Repeat: true}
	if off > 0 {
		p.Steps = append(p.Steps, Step{Levels{}, off})
	}
	return p, nil
}

// SourcePlan returns the steady RGB indicator plan for an active audio source:
//   - airplay / wifi: White (red boosted slightly to match dimmer red die)
//   - bluetooth:      Blue
//   - cast:           Cyan (Green + Blue)
//   - aux / optical:  Green
//   - ptt / intercom: Amber (Red + Green)
func SourcePlan(src string, quiet bool, mapping RGBMap) (Plan, error) {
	if quiet {
		return Plan{Steps: []Step{{Levels{}, time.Second}}, Repeat: true}, nil
	}
	if !mapping.Observed || mapping.Red < 0 || mapping.Red > 2 || mapping.Green < 0 || mapping.Green > 2 || mapping.Blue < 0 || mapping.Blue > 2 || mapping.Red == mapping.Green || mapping.Red == mapping.Blue || mapping.Green == mapping.Blue {
		return Plan{}, errors.New("observed RGB mapping required")
	}
	var levels Levels
	switch src {
	case "airplay", "wifi":
		levels[mapping.Red] = 28
		levels[mapping.Green] = 20
		levels[mapping.Blue] = 20
	case "bluetooth":
		levels[mapping.Blue] = 25
	case "cast", "google_cast":
		levels[mapping.Green] = 20
		levels[mapping.Blue] = 22
	case "aux", "optical":
		levels[mapping.Green] = 22
	case "ptt", "announcement", "aes67":
		levels[mapping.Red] = 28
		levels[mapping.Green] = 16
	default:
		return Plan{}, errors.New("unknown audio source for indicator")
	}
	return Plan{Steps: []Step{{levels, time.Second}}, Repeat: true}, nil
}
