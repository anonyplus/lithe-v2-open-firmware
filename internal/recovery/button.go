package recovery

import "time"

const (
	RestartHold      = 5 * time.Second
	StockHold        = 10 * time.Second
	ButtonDebounce   = 40 * time.Millisecond
	MaximumSampleGap = 200 * time.Millisecond
)

type ButtonAction uint8

const (
	NoAction ButtonAction = iota
	RestartCurrent
	BootStock
)

type Button struct {
	haveSample  bool
	lastSample  time.Duration
	rawPressed  bool
	rawSince    time.Duration
	stableKnown bool
	pressed     bool
	armed       bool
	pressSince  time.Duration
}

func (button *Button) Sample(at time.Duration, pressed bool) ButtonAction {
	if at < 0 {
		*button = Button{}
		return NoAction
	}
	if !button.haveSample || at < button.lastSample || at-button.lastSample > MaximumSampleGap {
		*button = Button{haveSample: true, lastSample: at, rawPressed: pressed, rawSince: at}
		return NoAction
	}
	button.lastSample = at
	if pressed != button.rawPressed {
		button.rawPressed = pressed
		button.rawSince = at
		return NoAction
	}
	if at-button.rawSince < ButtonDebounce {
		return NoAction
	}
	if !button.stableKnown {
		button.stableKnown = true
		button.pressed = pressed
		button.armed = !pressed
		return NoAction
	}
	if pressed == button.pressed {
		return NoAction
	}
	button.pressed = pressed
	if pressed {
		button.pressSince = button.rawSince
		return NoAction
	}
	if !button.armed {
		button.armed = true
		return NoAction
	}
	held := button.rawSince - button.pressSince
	switch {
	case held >= StockHold:
		return BootStock
	case held >= RestartHold:
		return RestartCurrent
	default:
		return NoAction
	}
}
