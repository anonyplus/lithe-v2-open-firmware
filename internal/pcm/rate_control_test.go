package pcm

import (
	"errors"
	"testing"
)

func TestRateControlStepDeadbandAndCreditBounds(t *testing.T) {
	rc := NewRateControl(true)
	const rate = 44100

	// 1. Inside 5 ms deadband -> 0 adjustment, but credit accumulates
	adj := rc.Step(1_004_900_000, 1_000_000_000, rate, 512, 514)
	if adj != 0 {
		t.Fatalf("expected 0 adjustment within deadband, got %d", adj)
	}
	if rc.CreditPPM != 512*RateMaxPPM {
		t.Fatalf("unexpected credit after first batch: %d", rc.CreditPPM)
	}

	// 2. Second 512-frame batch caps credit at 2 * 1_000_000 = 2_000_000
	// Boundary is 6 ms late (> 5 ms deadband by 1 ms -> ~45 frames needed, capped at 2)
	adj = rc.Step(1_006_000_000, 1_000_000_000, rate, 512, 514)
	if adj != -2 {
		t.Fatalf("expected -2 frame drop when boundary > due, got %d", adj)
	}
	if rc.DroppedFrames != 2 || rc.InsertedFrames != 0 || rc.CreditPPM != 0 {
		t.Fatalf("unexpected controller state after drop: %+v", rc)
	}

	// 3. Replenish credit over two batches and test hardware-faster duplication (+2)
	_ = rc.Step(1_000_000_000, 1_000_000_000, rate, 512, 514)
	adj = rc.Step(1_000_000_000, 1_006_000_000, rate, 512, 514)
	if adj != 2 {
		t.Fatalf("expected +2 frame insertion when boundary < due, got %d", adj)
	}
	if rc.InsertedFrames != 2 || rc.CorrectionSteps != 2 {
		t.Fatalf("unexpected controller state after insertion: %+v", rc)
	}
}

func TestTwoRoomThirtyMinuteClockDriftSoakAndFaultFencing(t *testing.T) {
	const (
		rate               = 44100
		thirtyMinuteFrames = 30 * 60 * rate // 79,380,000 frames (1,800 seconds)
		prefill            = 4096
		packet             = 512
		jitterNS           = 500_000 // +/- 0.5 ms callback observation jitter
	)

	// Room A: hardware clock 2500 ppm slower (rate_shift = 100250) with rate correction
	roomA, err := SimulateRoomSoak(RoomSoakConfig{
		RoomID:          "kitchen-a1",
		Rate:            rate,
		PrefillFrames:   prefill,
		PacketFrames:    packet,
		MaxBatchFrames:  packet + 2,
		TotalFrames:     thirtyMinuteFrames,
		RateShift:       100250,
		JitterAmplitude: jitterNS,
		Correction:      true,
	})
	if err != nil {
		t.Fatalf("Room A (+2500 ppm slower) unexpectedly fenced during 30-min soak: %v (%+v)", err, roomA)
	}
	if roomA.Fenced || roomA.AcceptedFrames != thirtyMinuteFrames || roomA.Controller.InsertedFrames != 0 {
		t.Fatalf("Room A soak invariant failed: %+v", roomA)
	}
	if roomA.MaxBoundaryErrNS > 6_000_000 {
		t.Fatalf("Room A max boundary error %d ns exceeded 6 ms bound", roomA.MaxBoundaryErrNS)
	}
	droppedPPM := (roomA.Controller.DroppedFrames * RatePPMScale) / roomA.AcceptedFrames
	if droppedPPM < 2400 || droppedPPM > 2600 || droppedPPM > RateMaxPPM {
		t.Fatalf("Room A dropped PPM %d outside expected ~2500 ppm window (%+v)", droppedPPM, roomA.Controller)
	}

	// Room B: hardware clock 2500 ppm faster (rate_shift = 99750) with rate correction
	roomB, err := SimulateRoomSoak(RoomSoakConfig{
		RoomID:          "study-b2",
		Rate:            rate,
		PrefillFrames:   prefill,
		PacketFrames:    packet,
		MaxBatchFrames:  packet + 2,
		TotalFrames:     thirtyMinuteFrames,
		RateShift:       99750,
		JitterAmplitude: jitterNS,
		Correction:      true,
	})
	if err != nil {
		t.Fatalf("Room B (-2500 ppm faster) unexpectedly fenced during 30-min soak: %v (%+v)", err, roomB)
	}
	if roomB.Fenced || roomB.AcceptedFrames != thirtyMinuteFrames || roomB.Controller.DroppedFrames != 0 {
		t.Fatalf("Room B soak invariant failed: %+v", roomB)
	}
	if roomB.MaxBoundaryErrNS > 6_000_000 {
		t.Fatalf("Room B max boundary error %d ns exceeded 6 ms bound", roomB.MaxBoundaryErrNS)
	}
	insertedPPM := (roomB.Controller.InsertedFrames * RatePPMScale) / roomB.AcceptedFrames
	if insertedPPM < 2400 || insertedPPM > 2600 || insertedPPM > RateMaxPPM {
		t.Fatalf("Room B inserted PPM %d outside expected ~2500 ppm window (%+v)", insertedPPM, roomB.Controller)
	}

	// Worst-case inter-room skew across the 30-minute run is bounded by the sum
	// of the two rooms' maximum boundary errors.
	worstCaseInterRoomSkewNS := roomA.MaxBoundaryErrNS + roomB.MaxBoundaryErrNS
	if worstCaseInterRoomSkewNS > BoundaryToleranceNS {
		t.Fatalf("worst-case inter-room skew %d ns exceeded 12 ms tolerance", worstCaseInterRoomSkewNS)
	}

	// Uncorrected +2500 ppm slower clock must fence once drift exceeds 12 ms (~4.8 seconds)
	uncorrected, err := SimulateRoomSoak(RoomSoakConfig{
		RoomID:         "uncorrected-slower",
		Rate:           rate,
		PrefillFrames:  prefill,
		PacketFrames:   packet,
		MaxBatchFrames: packet + 2,
		TotalFrames:    15 * rate,
		RateShift:      100250,
		Correction:     false,
	})
	if !errors.Is(err, ErrBoundaryExceeded) || !uncorrected.Fenced || uncorrected.FenceBoundaryErr <= BoundaryToleranceNS {
		t.Fatalf("expected uncorrected +2500 ppm clock to fence, got err=%v res=%+v", err, uncorrected)
	}

	// Out-of-spec +10000 ppm (1%) clock mismatch exceeds 3500 ppm correction budget and must fence
	excessive, err := SimulateRoomSoak(RoomSoakConfig{
		RoomID:         "excessive-10000ppm",
		Rate:           rate,
		PrefillFrames:  prefill,
		PacketFrames:   packet,
		MaxBatchFrames: packet + 2,
		TotalFrames:    15 * rate,
		RateShift:      101000,
		Correction:     true,
	})
	if !errors.Is(err, ErrBoundaryExceeded) || !excessive.Fenced || excessive.FenceBoundaryErr <= BoundaryToleranceNS {
		t.Fatalf("expected +10000 ppm clock mismatch to fence despite rate correction, got err=%v res=%+v", err, excessive)
	}
}

func TestDynamicMultiRoomGroupJoinAndLeaveContinuity(t *testing.T) {
	const (
		rate       = 44100
		prefill    = 4096
		packet     = 512
		total      = 60 * 512 * 86 // ~60 seconds (2,641,920 frames, exact multiple of 512)
		joinLate   = 15 * 512 * 86 // ~15 seconds into the stream (660,480 frames)
		leaveEarly = 40 * 512 * 86 // ~40 seconds into the stream (1,761,280 frames)
	)

	res, err := SimulateDynamicGroup(DynamicGroupConfig{
		Rate:          rate,
		PrefillFrames: prefill,
		PacketFrames:  packet,
		TotalFrames:   total,
		Members: []DynamicRoomMember{
			{
				RoomID:          "living-room-1",
				RateShift:       100250, // +2500 ppm slower, stays entire 60s
				JoinFrame:       0,
				LeaveFrame:      total,
				JitterAmplitude: 400_000,
				Correction:      true,
			},
			{
				RoomID:          "kitchen-2",
				RateShift:       99750, // -2500 ppm faster, leaves mid-stream at ~40s
				JoinFrame:       0,
				LeaveFrame:      leaveEarly,
				JitterAmplitude: 400_000,
				Correction:      true,
			},
			{
				RoomID:          "study-6",
				RateShift:       100180, // +1800 ppm slower, joins mid-stream at ~15s and stays to 60s
				JoinFrame:       joinLate,
				LeaveFrame:      total,
				JitterAmplitude: 400_000,
				Correction:      true,
			},
		},
	})
	if err != nil {
		t.Fatalf("SimulateDynamicGroup failed: %v", err)
	}
	if len(res.Members) != 3 {
		t.Fatalf("expected 3 member results, got %d", len(res.Members))
	}
	if res.MaxPairwiseSkewNS > BoundaryToleranceNS {
		t.Fatalf("pairwise skew %d ns exceeded 12 ms tolerance across dynamic join/leave", res.MaxPairwiseSkewNS)
	}

	living := res.Members[0]
	kitchen := res.Members[1]
	study := res.Members[2]

	if !living.Released || living.Fenced || living.AcceptedFrames != total || living.Controller.DroppedFrames == 0 {
		t.Fatalf("unexpected living-room-1 result: %+v", living)
	}
	if !kitchen.Released || kitchen.Fenced || kitchen.AcceptedFrames != leaveEarly || kitchen.Controller.InsertedFrames == 0 {
		t.Fatalf("unexpected kitchen-2 early-leave result: %+v", kitchen)
	}
	if !study.Released || study.Fenced || study.AcceptedFrames != (total-joinLate) || study.Controller.DroppedFrames == 0 {
		t.Fatalf("unexpected study-6 mid-stream join result: %+v", study)
	}
}
