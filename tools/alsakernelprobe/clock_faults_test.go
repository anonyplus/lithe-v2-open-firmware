package main

import "testing"

func TestParseTimingReceiptAndBoundaryRejection(t *testing.T) {
	log := "PCM_ALSA_TIMING start_late_ns=652016 observations=1370 max_boundary_error_ns=5049112 last_delay_frames=5812 primed_frames=4096 dropped_frames=1718 inserted_frames=0\n" +
		"PCM_DEVICE frames=705600 hash=1a2b3c4d5e6f7788 released=1\n"
	maxErr, dropped, inserted, ok := parseTimingReceipt(log)
	if !ok || maxErr != 5049112 || dropped != 1718 || inserted != 0 {
		t.Fatalf("unexpected parsed timing receipt: ok=%v maxErr=%d dropped=%d inserted=%d", ok, maxErr, dropped, inserted)
	}

	faultLog := "PCM_ALSA_BOUNDARY requested=12345678900 predicted=12358100000\nPCM_DEVICE write: Timer expired\n"
	late, found := parseBoundaryRejection(faultLog, 12345678900)
	if !found || late != 12421100 {
		t.Fatalf("unexpected boundary rejection parse: found=%v late=%d", found, late)
	}
}

func TestValidateDriftOutcomeContracts(t *testing.T) {
	const target12s = 12 * rate
	const target16s = 16 * rate

	validCases := []struct {
		name   string
		report driftReport
		target uint64
	}{
		{
			name: "nominal_deadband_passthrough",
			report: driftReport{
				Mode:           "timed",
				RateShift:      "100000",
				AcceptedFrames: target12s + 208,
				MaxBoundaryNS:  1_850_071,
				DroppedFrames:  0,
				InsertedFrames: 0,
				Released:       true,
			},
			target: target12s,
		},
		{
			name: "slower_uncorrected_fenced",
			report: driftReport{
				Mode:           "timed_uncorrected",
				RateShift:      "100250",
				AcceptedFrames: 199_168,
				BoundaryLateNS: 13_531_225,
				Fenced:         true,
			},
			target: target12s,
		},
		{
			name: "slower_corrected_sustained",
			report: driftReport{
				Mode:           "timed",
				RateShift:      "100250",
				AcceptedFrames: target16s + 448,
				MaxBoundaryNS:  5_065_000,
				DroppedFrames:  1542,
				InsertedFrames: 0,
				Released:       true,
			},
			target: target16s,
		},
		{
			name: "faster_corrected_sustained",
			report: driftReport{
				Mode:           "timed",
				RateShift:      "99750",
				AcceptedFrames: target16s + 448,
				MaxBoundaryNS:  5_068_000,
				DroppedFrames:  0,
				InsertedFrames: 1550,
				Released:       true,
			},
			target: target16s,
		},
		{
			name: "excessive_mismatch_still_fenced",
			report: driftReport{
				Mode:           "timed",
				RateShift:      "101000",
				AcceptedFrames: 67_072,
				BoundaryLateNS: 12_240_000,
				Fenced:         true,
			},
			target: target12s,
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateDriftOutcome(tc.report, tc.target); err != nil {
				t.Fatalf("expected valid outcome, got error: %v", err)
			}
		})
	}

	invalidCases := []struct {
		name   string
		report driftReport
		target uint64
	}{
		{
			name: "nominal_modified_frames_rejected",
			report: driftReport{
				Mode:           "timed",
				RateShift:      "100000",
				AcceptedFrames: target12s,
				MaxBoundaryNS:  2_000_000,
				DroppedFrames:  1,
				Released:       true,
			},
			target: target12s,
		},
		{
			name: "slower_corrected_exceeding_ppm_bound_rejected",
			report: driftReport{
				Mode:           "timed",
				RateShift:      "100250",
				AcceptedFrames: target16s,
				MaxBoundaryNS:  5_100_000,
				DroppedFrames:  3000, // > 3500 ppm
				Released:       true,
			},
			target: target16s,
		},
		{
			name: "excessive_un-fenced_rejected",
			report: driftReport{
				Mode:           "timed",
				RateShift:      "101000",
				AcceptedFrames: target12s,
				Released:       true,
			},
			target: target12s,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateDriftOutcome(tc.report, tc.target); err == nil {
				t.Fatalf("expected invalid outcome to fail: %+v", tc.report)
			}
		})
	}
}
