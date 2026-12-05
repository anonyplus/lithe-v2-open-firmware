package indicator

import (
	"errors"
	"time"
)

// State is the speaker condition that owns the status LED. It is deliberately
// separate from Status: Status is the legacy plan set (starting, connecting,
// ready, playing, fault), while State covers the product states a user can
// name, including provisioning, Bluetooth pairing, updating and each source.
type State string

const (
	StateBoot           State = "boot"
	StateSetup          State = "setup"
	StateWifiConnecting State = "wifi_connecting"
	StateIdle           State = "idle"
	StatePairing        State = "pairing"
	StateAirPlay        State = "airplay"
	StateBluetooth      State = "bluetooth"
	StateCast           State = "cast"
	StateAux            State = "aux"
	StateAnnouncement   State = "announcement"
	StateAdmin          State = "admin"
	StateUpdating       State = "updating"
	StateFault          State = "fault"
)

// StateColour is the agreed palette entry for one state. Levels are requested
// drive 0..100 per logical channel; red carries a higher request than green and
// blue because the red die is markedly dimmer at equal drive. Off == 0 means
// the colour is steady.
//
// These are requests, not calibration, and nothing here changes a real LED:
// the installed MCU application has no command that accepts them.
type StateColour struct {
	Red, Green, Blue uint8
	On, Off          time.Duration
	DoubleFlash      bool
	Label            string
}

// Palette is the single source of truth for the status colour scheme. Values
// are calibrated for the real N32G455 TIM3/TIM4 RGB channels (ch0=Red,
// ch1=Green, ch2=Blue) so blue does not overpower red/green.
func Palette() map[State]StateColour {
	return map[State]StateColour{
		StateBoot:           {Red: 45, Green: 18, On: time.Second, Off: time.Second, Label: "slow warm amber blink"},
		StateSetup:          {Red: 55, Green: 12, On: 300 * time.Millisecond, Off: 300 * time.Millisecond, Label: "fast orange blink"},
		StateWifiConnecting: {Green: 30, Blue: 6, On: 800 * time.Millisecond, Off: 800 * time.Millisecond, Label: "slow cyan blink"},
		StateIdle:           {Red: 11, Green: 10, Blue: 1, On: time.Second, Label: "steady dim white"},
		StatePairing:        {Blue: 20, On: 250 * time.Millisecond, Off: 250 * time.Millisecond, Label: "fast blue blink"},
		StateAirPlay:        {Red: 55, Green: 50, Blue: 5, On: time.Second, Label: "steady calibrated white"},
		StateBluetooth:      {Blue: 15, On: time.Second, Label: "steady blue"},
		StateCast:           {Green: 40, Blue: 8, On: time.Second, Label: "steady cyan"},
		StateAux:            {Green: 35, On: time.Second, Label: "steady green"},
		StateAnnouncement:   {Red: 55, Green: 42, On: time.Second, Label: "steady yellow"},
		StateAdmin:          {Red: 55, Blue: 18, On: time.Second, Label: "steady magenta admin mode"},
		StateUpdating:       {Red: 55, Blue: 8, On: 250 * time.Millisecond, Off: 250 * time.Millisecond, Label: "fast purple blink"},
		StateFault:          {Red: 60, On: 200 * time.Millisecond, Off: time.Second, DoubleFlash: true, Label: "red double-flash"},
	}
}

// StateForSource maps a playing source name to the state it shows. It is the
// bridge between the source coordinator's vocabulary and the palette.
func StateForSource(src string) (State, bool) {
	switch src {
	case "airplay", "wifi":
		return StateAirPlay, true
	case "bluetooth":
		return StateBluetooth, true
	case "cast", "google_cast":
		return StateCast, true
	case "aux", "optical":
		return StateAux, true
	case "ptt", "announcement", "aes67":
		return StateAnnouncement, true
	default:
		return "", false
	}
}

// StatePlan renders a state as a plan. Quiet mode stays dark without removing
// the state, so a user who disabled the LED is not forced into colour.
func StatePlan(state State, quiet bool, mapping RGBMap) (Plan, error) {
	if quiet {
		return Plan{Steps: []Step{{Levels{}, time.Second}}, Repeat: true}, nil
	}
	if !mapping.Valid() {
		return Plan{}, errors.New("observed RGB mapping required")
	}
	colour, ok := Palette()[state]
	if !ok {
		return Plan{}, errors.New("unknown indicator state")
	}
	var levels Levels
	levels[mapping.Red] = colour.Red
	levels[mapping.Green] = colour.Green
	levels[mapping.Blue] = colour.Blue
	if colour.DoubleFlash {
		return Plan{
			Steps: []Step{
				{Levels: levels, Hold: colour.On},
				{Hold: colour.On},
				{Levels: levels, Hold: colour.On},
				{Hold: colour.Off},
			},
			Repeat: true,
		}, nil
	}
	p := Plan{Steps: []Step{{Levels: levels, Hold: colour.On}}, Repeat: true}
	if colour.Off > 0 {
		p.Steps = append(p.Steps, Step{Hold: colour.Off})
	}
	return p, nil
}
