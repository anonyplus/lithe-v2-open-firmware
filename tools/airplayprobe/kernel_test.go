package main

import (
	"bytes"
	"testing"
)

func TestCompareCaptureLimitsDrainTailEvidence(t *testing.T) {
	// Use a unique prefix so only the aligned media start can qualify.
	const frames = 20000
	reference := bytes.Repeat([]byte{8, 7, 6, 5}, frames)
	reference[0] = 9

	for _, test := range []struct {
		name       string
		clear      int
		middle     bool
		resume     int
		tailDamage bool
		full       bool
		exact      uint64
		zeroedTail uint64
	}{
		{name: "complete", full: true, exact: frames},
		{name: "one_period_cleared", clear: 512, exact: frames - 512, zeroedTail: 512},
		{name: "capture_resumes_after_clear", clear: 190, resume: 50, exact: frames - 190, zeroedTail: 140},
		{name: "nonzero_tail_damage", clear: 190, tailDamage: true, exact: frames - 190},
		{name: "excess", clear: 513, exact: frames - 513},
		{name: "middle_damage", clear: 80, middle: true, exact: 17000},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := append(make([]byte, 80), reference...)
			clear(data[len(data)-test.clear*4 : len(data)-test.resume*4])
			if test.tailDamage {
				data[len(data)-4] = 0xff
			}
			if test.middle {
				data[80+17000*4] ^= 0xff
			}
			var got kernelReceipt
			compareCapture(&got, data, reference)
			if !got.ExactPrefix || got.FullHashMatched != test.full || got.ExactFrames != test.exact || got.ClearedTailFrames != test.zeroedTail {
				t.Fatalf("unexpected capture comparison: %+v", got)
			}
		})
	}
}
