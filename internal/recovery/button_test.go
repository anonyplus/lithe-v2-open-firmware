package recovery

import (
	"slices"
	"testing"
	"time"
)

type buttonTrace struct {
	button  Button
	actions []ButtonAction
}

func (trace *buttonTrace) sample(start, stop time.Duration, pressed bool) {
	for at := start; at < stop; at += 10 * time.Millisecond {
		if action := trace.button.Sample(at, pressed); action != NoAction {
			trace.actions = append(trace.actions, action)
		}
	}
}

func TestButtonHoldThresholds(t *testing.T) {
	tests := []struct {
		name string
		held time.Duration
		want []ButtonAction
	}{
		{"under five", 4990 * time.Millisecond, nil},
		{"exactly five", 5 * time.Second, []ButtonAction{RestartCurrent}},
		{"under ten", 9990 * time.Millisecond, []ButtonAction{RestartCurrent}},
		{"exactly ten", 10 * time.Second, []ButtonAction{BootStock}},
		{"long hold", 18 * time.Second, []ButtonAction{BootStock}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var trace buttonTrace
			start := time.Second
			end := start + test.held
			trace.sample(0, start, false)
			trace.sample(start, end, true)
			if len(trace.actions) != 0 {
				t.Fatalf("action before release: %v", trace.actions)
			}
			trace.sample(end, end+time.Second, false)
			if !slices.Equal(trace.actions, test.want) {
				t.Fatalf("actions = %v; want %v", trace.actions, test.want)
			}
		})
	}
}

func TestButtonReleaseBounceDoesNotDowngradeStockToRestart(t *testing.T) {
	var trace buttonTrace
	trace.sample(0, time.Second, false)
	trace.sample(time.Second, 10980*time.Millisecond, true)
	trace.sample(10980*time.Millisecond, 11*time.Second, false)
	trace.sample(11*time.Second, 11020*time.Millisecond, true)
	trace.sample(11020*time.Millisecond, 12*time.Second, false)
	if !slices.Equal(trace.actions, []ButtonAction{BootStock}) {
		t.Fatalf("actions = %v; want one stock boot", trace.actions)
	}
}

func TestButtonDiscardsUntrustedHold(t *testing.T) {
	tests := []struct {
		name  string
		trace func(*buttonTrace)
	}{
		{"held at startup", func(trace *buttonTrace) {
			trace.sample(0, 11*time.Second, true)
		}},
		{"missed samples", func(trace *buttonTrace) {
			trace.sample(0, time.Second, false)
			trace.sample(time.Second, 6*time.Second, true)
			trace.sample(7*time.Second, 11*time.Second, true)
		}},
		{"clock moved backwards", func(trace *buttonTrace) {
			trace.sample(0, time.Second, false)
			trace.sample(time.Second, 10*time.Second, true)
			trace.sample(9*time.Second, 11*time.Second, true)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var trace buttonTrace
			test.trace(&trace)
			trace.sample(11*time.Second, 12*time.Second, false)
			if len(trace.actions) != 0 {
				t.Fatalf("untrusted hold acted: %v", trace.actions)
			}
			trace.sample(12*time.Second, 22*time.Second, true)
			trace.sample(22*time.Second, 23*time.Second, false)
			if !slices.Equal(trace.actions, []ButtonAction{BootStock}) {
				t.Fatalf("did not rearm for a clean ten-second hold: %v", trace.actions)
			}
		})
	}
}
