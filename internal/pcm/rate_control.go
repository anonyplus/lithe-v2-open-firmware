package pcm

import (
	"errors"
	"fmt"
	"math/bits"
)

func mulDiv64(a, b, div uint64) uint64 {
	hi, lo := bits.Mul64(a, b)
	q, _ := bits.Div64(hi, lo, div)
	return q
}

const (
	// BoundaryToleranceNS is the maximum permitted absolute error (12 ms) between
	// the predicted ALSA playback boundary and the scheduled packet PlayTimeNS
	// before the timed ALSA adapter fences the stream.
	BoundaryToleranceNS uint64 = 12_000_000

	// RateDeadbandNS is the 5 ms deadband inside which no frame drop or
	// duplication is applied.
	RateDeadbandNS uint64 = 5_000_000

	// RateMaxPPM is the maximum sustained rate-correction budget (3500 ppm, or
	// 0.35%) earned per accepted frame.
	RateMaxPPM uint64 = 3500

	// RatePPMScale is the 1e6 parts-per-million denominator.
	RatePPMScale uint64 = 1_000_000

	// RateMaxStepFrames caps frame adjustment to at most 2 frames per write batch.
	RateMaxStepFrames uint32 = 2

	// RateMinBatchFrames is the minimum batch size eligible for rate adjustment.
	RateMinBatchFrames uint32 = 32
)

// ErrBoundaryExceeded indicates that the predicted ALSA playback boundary
// drifted more than BoundaryToleranceNS (12 ms) from the scheduled timestamp.
var ErrBoundaryExceeded = errors.New("predicted ALSA boundary exceeded 12 ms tolerance")

// RateControl implements the bounded, credit-limited frame drop/duplication
// algorithm from adapters/pcm/rate_control.h (struct alsa_rate_control).
type RateControl struct {
	Enabled         bool   `json:"enabled"`
	CreditPPM       uint64 `json:"credit_ppm"`
	DroppedFrames   uint64 `json:"dropped_frames"`
	InsertedFrames  uint64 `json:"inserted_frames"`
	CorrectionSteps uint64 `json:"correction_steps"`
}

// NewRateControl returns an initialized RateControl state.
func NewRateControl(enabled bool) RateControl {
	return RateControl{Enabled: enabled}
}

// Step computes the bounded frame adjustment (-2..+2 frames) for a running
// timed ALSA write batch after verifying |boundaryNS - dueNS| <= 12 ms.
// It matches alsa_rate_control_step in adapters/pcm/rate_control.h bit-for-bit.
func (rc *RateControl) Step(boundaryNS, dueNS uint64, rate, frames, maxFrames uint32) int32 {
	if rc == nil || !rc.Enabled || rate == 0 || frames < RateMinBatchFrames {
		return 0
	}
	maxCredit := uint64(RateMaxStepFrames) * RatePPMScale
	earned := uint64(frames) * RateMaxPPM
	if rc.CreditPPM+earned > maxCredit {
		rc.CreditPPM = maxCredit
	} else {
		rc.CreditPPM += earned
	}

	var errNS uint64
	if boundaryNS > dueNS {
		errNS = boundaryNS - dueNS
	} else {
		errNS = dueNS - boundaryNS
	}
	if errNS <= RateDeadbandNS {
		return 0
	}

	excessNS := errNS - RateDeadbandNS
	frameNS := uint64(1_000_000_000) / uint64(rate)
	if frameNS == 0 {
		return 0
	}
	needed := (excessNS + frameNS - 1) / frameNS
	if needed > uint64(RateMaxStepFrames) {
		needed = uint64(RateMaxStepFrames)
	}
	affordable := rc.CreditPPM / RatePPMScale
	if needed > affordable {
		needed = affordable
	}
	if needed == 0 {
		return 0
	}

	if boundaryNS > dueNS {
		if uint64(frames) <= needed {
			return 0
		}
		rc.CreditPPM -= needed * RatePPMScale
		rc.DroppedFrames += needed
		rc.CorrectionSteps++
		return -int32(needed)
	}

	if uint64(frames)+needed > uint64(maxFrames) {
		if maxFrames <= frames {
			return 0
		}
		needed = uint64(maxFrames - frames)
	}
	if needed == 0 {
		return 0
	}
	rc.CreditPPM -= needed * RatePPMScale
	rc.InsertedFrames += needed
	rc.CorrectionSteps++
	return int32(needed)
}

// RoomSoakConfig parameterizes a single room's clock behavior during a timed
// ALSA playback soak simulation.
type RoomSoakConfig struct {
	RoomID          string
	Rate            uint32
	PrefillFrames   uint32
	PacketFrames    uint32
	MaxBatchFrames  uint32
	TotalFrames     uint64
	RateShift       uint64 // 100000 = nominal; 100250 = +2500 ppm slower; 99750 = -2500 ppm faster
	JitterAmplitude uint64 // deterministic +/- jitter in nanoseconds applied to boundary observations
	Correction      bool
}

// RoomSoakResult summarizes a simulated timed ALSA playback run for one room.
type RoomSoakResult struct {
	RoomID            string      `json:"room_id"`
	RateShift         uint64      `json:"rate_shift"`
	CorrectionEnabled bool        `json:"correction_enabled"`
	AcceptedFrames    uint64      `json:"accepted_frames"`
	HardwareFrames    uint64      `json:"hardware_frames"`
	PacketsProcessed  uint64      `json:"packets_processed"`
	MaxBoundaryErrNS  uint64      `json:"max_boundary_error_ns"`
	Fenced            bool        `json:"fenced"`
	FenceFrame        uint64      `json:"fence_frame,omitempty"`
	FenceBoundaryErr  uint64      `json:"fence_boundary_error_ns,omitempty"`
	Controller        RateControl `json:"controller"`
}

// SimulateRoomSoak runs a deterministic packet-by-packet timed ALSA boundary
// and rate-correction simulation over cfg.TotalFrames.
func SimulateRoomSoak(cfg RoomSoakConfig) (RoomSoakResult, error) {
	if cfg.Rate == 0 || cfg.PacketFrames < RateMinBatchFrames || cfg.PrefillFrames < cfg.PacketFrames || cfg.RateShift == 0 {
		return RoomSoakResult{}, ErrInput
	}
	maxBatch := cfg.MaxBatchFrames
	if maxBatch < cfg.PacketFrames+RateMaxStepFrames {
		maxBatch = cfg.PacketFrames + RateMaxStepFrames
	}

	res := RoomSoakResult{
		RoomID:            cfg.RoomID,
		RateShift:         cfg.RateShift,
		CorrectionEnabled: cfg.Correction,
		Controller:        NewRateControl(cfg.Correction),
	}

	const startPlayTimeNS uint64 = 1_000_000_000
	res.AcceptedFrames = uint64(cfg.PrefillFrames)
	res.HardwareFrames = uint64(cfg.PrefillFrames)
	res.PacketsProcessed = 1

	for frame := uint64(cfg.PrefillFrames); frame < cfg.TotalFrames; frame += uint64(cfg.PacketFrames) {
		batch := cfg.PacketFrames
		if remaining := cfg.TotalFrames - frame; remaining < uint64(batch) {
			batch = uint32(remaining)
		}

		dueNS := startPlayTimeNS + mulDiv64(frame, 1_000_000_000, uint64(cfg.Rate))
		// Under snd-aloop rate_shift (where 100000 is nominal), each hardware
		// frame takes (1e9 / Rate) * (RateShift / 100000) nanoseconds.
		hwElapsedNS := mulDiv64(res.HardwareFrames, 1_000_000_000*cfg.RateShift, uint64(cfg.Rate)*100_000)
		boundaryNS := startPlayTimeNS + hwElapsedNS

		if cfg.JitterAmplitude > 0 {
			// Deterministic zero-mean triangular wave jitter across a 16-packet period
			phase := res.PacketsProcessed & 15
			var offset int64
			if phase < 8 {
				offset = int64(phase) - 4
			} else {
				offset = 12 - int64(phase)
			}
			jitter := (offset * int64(cfg.JitterAmplitude)) / 4
			if jitter >= 0 {
				boundaryNS += uint64(jitter)
			} else if boundaryNS > uint64(-jitter) {
				boundaryNS -= uint64(-jitter)
			}
		}

		var errNS uint64
		if boundaryNS > dueNS {
			errNS = boundaryNS - dueNS
		} else {
			errNS = dueNS - boundaryNS
		}
		if errNS > BoundaryToleranceNS {
			res.Fenced = true
			res.FenceFrame = frame
			res.FenceBoundaryErr = errNS
			return res, fmt.Errorf("%w at frame %d (error=%d ns)", ErrBoundaryExceeded, frame, errNS)
		}
		if errNS > res.MaxBoundaryErrNS {
			res.MaxBoundaryErrNS = errNS
		}

		adj := res.Controller.Step(boundaryNS, dueNS, cfg.Rate, batch, maxBatch)
		hwFrames := int64(batch) + int64(adj)
		if hwFrames < 0 {
			hwFrames = 0
		}
		res.AcceptedFrames += uint64(batch)
		res.HardwareFrames += uint64(hwFrames)
		res.PacketsProcessed++
	}
	return res, nil
}

// DynamicRoomMember configures one room's join/leave window and clock skew
// within a shared PTP multi-room group timeline.
type DynamicRoomMember struct {
	RoomID          string `json:"room_id"`
	RateShift       uint64 `json:"rate_shift"`
	JoinFrame       uint64 `json:"join_frame"`
	LeaveFrame      uint64 `json:"leave_frame"` // 0 means stay until TotalFrames
	JitterAmplitude uint64 `json:"jitter_amplitude"`
	Correction      bool   `json:"correction"`
}

// DynamicGroupConfig configures a multi-room dynamic join/leave simulation.
type DynamicGroupConfig struct {
	Rate          uint32
	PrefillFrames uint32
	PacketFrames  uint32
	TotalFrames   uint64
	Members       []DynamicRoomMember
}

// DynamicMemberResult records a single room's lifecycle and rate-correction
// metrics in a dynamic multi-room session.
type DynamicMemberResult struct {
	RoomID           string      `json:"room_id"`
	JoinFrame        uint64      `json:"join_frame"`
	LeaveFrame       uint64      `json:"leave_frame"`
	AcceptedFrames   uint64      `json:"accepted_frames"`
	HardwareFrames   uint64      `json:"hardware_frames"`
	PacketsProcessed uint64      `json:"packets_processed"`
	MaxBoundaryErrNS uint64      `json:"max_boundary_error_ns"`
	Released         bool        `json:"released"`
	Fenced           bool        `json:"fenced"`
	Controller       RateControl `json:"controller"`
}

// DynamicGroupResult summarizes a multi-room session with mid-stream room
// joins and leaves.
type DynamicGroupResult struct {
	TotalFrames       uint64                `json:"total_frames"`
	MaxPairwiseSkewNS uint64                `json:"max_pairwise_skew_ns"`
	Members           []DynamicMemberResult `json:"members"`
}

// SimulateDynamicGroup simulates a shared PTP multi-room playback timeline
// where rooms can join and leave at arbitrary packet boundaries without
// disturbing active rooms.
func SimulateDynamicGroup(cfg DynamicGroupConfig) (DynamicGroupResult, error) {
	if cfg.Rate == 0 || cfg.PacketFrames < RateMinBatchFrames || cfg.PrefillFrames < cfg.PacketFrames ||
		cfg.TotalFrames <= uint64(cfg.PrefillFrames) || len(cfg.Members) == 0 {
		return DynamicGroupResult{}, ErrInput
	}
	const startPlayTimeNS uint64 = 1_000_000_000
	maxBatch := cfg.PacketFrames + RateMaxStepFrames

	type memberState struct {
		spec       DynamicRoomMember
		leaveFrame uint64
		joinDueNS  uint64
		primed     bool
		res        DynamicMemberResult
	}

	states := make([]*memberState, len(cfg.Members))
	for i, m := range cfg.Members {
		if m.RateShift == 0 || m.JoinFrame%uint64(cfg.PacketFrames) != 0 {
			return DynamicGroupResult{}, ErrInput
		}
		leave := m.LeaveFrame
		if leave == 0 {
			leave = cfg.TotalFrames
		}
		if leave <= m.JoinFrame+uint64(cfg.PrefillFrames) || leave > cfg.TotalFrames {
			return DynamicGroupResult{}, ErrInput
		}
		states[i] = &memberState{
			spec:       m,
			leaveFrame: leave,
			joinDueNS:  startPlayTimeNS + mulDiv64(m.JoinFrame, 1_000_000_000, uint64(cfg.Rate)),
			res: DynamicMemberResult{
				RoomID:     m.RoomID,
				JoinFrame:  m.JoinFrame,
				LeaveFrame: leave,
				Controller: NewRateControl(m.Correction),
			},
		}
	}

	var out DynamicGroupResult
	out.TotalFrames = cfg.TotalFrames

	for frame := uint64(0); frame < cfg.TotalFrames; frame += uint64(cfg.PacketFrames) {
		batch := cfg.PacketFrames
		if rem := cfg.TotalFrames - frame; rem < uint64(batch) {
			batch = uint32(rem)
		}
		dueNS := startPlayTimeNS + mulDiv64(frame, 1_000_000_000, uint64(cfg.Rate))

		var (
			activeCount int
			minBoundary uint64
			maxBoundary uint64
		)

		for idx, st := range states {
			if frame < st.spec.JoinFrame || st.res.Released {
				continue
			}
			if frame >= st.leaveFrame {
				st.res.Released = true
				continue
			}
			if !st.primed {
				// Room joins at JoinFrame by prefilling PrefillFrames
				st.primed = true
				st.res.AcceptedFrames = uint64(cfg.PrefillFrames)
				st.res.HardwareFrames = uint64(cfg.PrefillFrames)
				st.res.PacketsProcessed = 1
				continue
			}
			if frame < st.spec.JoinFrame+uint64(cfg.PrefillFrames) {
				// Covered by initial prefill
				continue
			}

			hwElapsedNS := mulDiv64(st.res.HardwareFrames, 1_000_000_000*st.spec.RateShift, uint64(cfg.Rate)*100_000)
			boundaryNS := st.joinDueNS + hwElapsedNS
			if st.spec.JitterAmplitude > 0 {
				phase := (st.res.PacketsProcessed + uint64(idx*3)) & 15
				var offset int64
				if phase < 8 {
					offset = int64(phase) - 4
				} else {
					offset = 12 - int64(phase)
				}
				jitter := (offset * int64(st.spec.JitterAmplitude)) / 4
				if jitter >= 0 {
					boundaryNS += uint64(jitter)
				} else if boundaryNS > uint64(-jitter) {
					boundaryNS -= uint64(-jitter)
				}
			}

			var errNS uint64
			if boundaryNS > dueNS {
				errNS = boundaryNS - dueNS
			} else {
				errNS = dueNS - boundaryNS
			}
			if errNS > BoundaryToleranceNS {
				st.res.Fenced = true
				return out, fmt.Errorf("room %s %w at frame %d (error=%d ns)", st.spec.RoomID, ErrBoundaryExceeded, frame, errNS)
			}
			if errNS > st.res.MaxBoundaryErrNS {
				st.res.MaxBoundaryErrNS = errNS
			}

			if activeCount == 0 || boundaryNS < minBoundary {
				minBoundary = boundaryNS
			}
			if activeCount == 0 || boundaryNS > maxBoundary {
				maxBoundary = boundaryNS
			}
			activeCount++

			adj := st.res.Controller.Step(boundaryNS, dueNS, cfg.Rate, batch, maxBatch)
			hwFrames := int64(batch) + int64(adj)
			if hwFrames < 0 {
				hwFrames = 0
			}
			st.res.AcceptedFrames += uint64(batch)
			st.res.HardwareFrames += uint64(hwFrames)
			st.res.PacketsProcessed++
		}

		if activeCount >= 2 {
			skew := maxBoundary - minBoundary
			if skew > out.MaxPairwiseSkewNS {
				out.MaxPairwiseSkewNS = skew
			}
		}
	}

	out.Members = make([]DynamicMemberResult, len(states))
	for i, st := range states {
		if st.primed && !st.res.Fenced {
			st.res.Released = true
		}
		out.Members[i] = st.res
	}
	return out, nil
}
