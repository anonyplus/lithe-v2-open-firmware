package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"speakerplatform/internal/pcm"
)

const (
	rate                = 44100
	boundaryToleranceNS = 12_000_000
	rateDeadbandNS      = 5_000_000
	maxCorrectionPPM    = 3500
	ppmScale            = 1_000_000
)

type xrunReport struct {
	Phase          string `json:"phase"`
	KernelState    string `json:"kernel_state"`
	LastDelay      uint64 `json:"last_delay_frames"`
	HeadroomNS     uint64 `json:"nominal_headroom_ns"`
	WriteGapNS     uint64 `json:"last_write_to_request_ns"`
	PositionAgeNS  uint64 `json:"last_position_to_request_ns"`
	WriteToReplyNS uint64 `json:"last_write_to_reply_ns"`
}

type driftReport struct {
	Mode           string `json:"mode,omitempty"`
	RateShift      string `json:"rate_shift_control"`
	AcceptedFrames uint64 `json:"accepted_frames"`
	BoundaryLateNS uint64 `json:"boundary_late_ns,omitempty"`
	MaxBoundaryNS  uint64 `json:"max_boundary_error_ns,omitempty"`
	DroppedFrames  uint64 `json:"dropped_frames,omitempty"`
	InsertedFrames uint64 `json:"inserted_frames,omitempty"`
	Released       bool   `json:"released"`
	Fenced         bool   `json:"fenced"`
}

type clockFaultReport struct {
	DeliberateStarvation xrunReport   `json:"deliberate_starvation"`
	Nominal              driftReport  `json:"nominal"`
	Slower               driftReport  `json:"slower"`
	SlowerCorrected      *driftReport `json:"slower_corrected,omitempty"`
	FasterCorrected      *driftReport `json:"faster_corrected,omitempty"`
	Excessive            *driftReport `json:"excessive,omitempty"`
}

func testClockFaults(ctx context.Context) (clockFaultReport, error) {
	var report clockFaultReport
	var err error
	defer func() {
		_ = exec.CommandContext(context.Background(), "/bin/alsa-capture", "--rate-shift", "100000").Run()
	}()
	report.DeliberateStarvation, err = measureStarvation(ctx)
	if err != nil {
		return report, err
	}
	report.Nominal, err = measureRateMode(ctx, "timed", "100000", 12*rate)
	if err != nil {
		return report, err
	}
	report.Slower, err = measureRateMode(ctx, "timed_uncorrected", "100250", 12*rate)
	if err != nil {
		return report, err
	}
	slowerCorrected, err := measureRateMode(ctx, "timed", "100250", 16*rate)
	if err != nil {
		return report, err
	}
	report.SlowerCorrected = &slowerCorrected
	fasterCorrected, err := measureRateMode(ctx, "timed", "99750", 16*rate)
	if err != nil {
		return report, err
	}
	report.FasterCorrected = &fasterCorrected
	excessive, err := measureRateMode(ctx, "timed", "101000", 12*rate)
	if err != nil {
		return report, err
	}
	report.Excessive = &excessive
	return report, nil
}

func measureStarvation(ctx context.Context) (xrunReport, error) {
	var r xrunReport
	a, token, err := timedAdapter(ctx)
	if err != nil {
		return r, err
	}
	defer stopAdapter(a)
	start, err := startDeadline(ctx)
	if err != nil {
		return r, err
	}
	const prefill, packet = 4096, 512
	if _, err = a.engine.WriteTimed(ctx, token, make([]byte, prefill*4), start); err != nil {
		return r, err
	}
	until := time.Now().Add(140 * time.Millisecond)
	for {
		if delay, err := statusDelay(); err == nil && delay > 0 {
			break
		}
		if time.Now().After(until) {
			return r, errors.New("timed starvation stream did not start")
		}
		time.Sleep(time.Millisecond)
	}
	next := start
	next.PlayTimeNS += prefill * uint64(time.Second) / rate
	if _, err = a.engine.WriteTimed(ctx, token, make([]byte, packet*4), next); err != nil {
		return r, err
	}
	time.Sleep(190 * time.Millisecond)
	next.PlayTimeNS = start.PlayTimeNS + (prefill+packet)*uint64(time.Second)/rate
	failed, err := a.engine.WriteTimed(ctx, token, make([]byte, packet*4), next)
	if !retiredWrite(a, failed, err) {
		return r, fmt.Errorf("timed starvation did not fence: %v (%s)", err, a.log.String())
	}
	for _, line := range strings.Split(a.log.String(), "\n") {
		var due, arrived, fault, lastWrite, position, reply uint64
		n, _ := fmt.Sscanf(line, "PCM_ALSA_XRUN phase=%s state=%s due_ns=%d arrived_ns=%d fault_ns=%d last_write_ns=%d last_position_ns=%d last_delay_frames=%d nominal_headroom_ns=%d last_reply_ns=%d",
			&r.Phase, &r.KernelState, &due, &arrived, &fault, &lastWrite, &position, &r.LastDelay, &r.HeadroomNS, &reply)
		if n != 10 || r.Phase != "before_write" || r.KernelState != "XRUN" ||
			due != next.PlayTimeNS || lastWrite == 0 || position == 0 || reply < lastWrite || reply > arrived ||
			arrived <= lastWrite || arrived <= position || fault < arrived || r.LastDelay == 0 ||
			r.HeadroomNS != r.LastDelay*uint64(time.Second)/rate || arrived-position <= r.HeadroomNS {
			continue
		}
		r.WriteGapNS, r.PositionAgeNS, r.WriteToReplyNS = arrived-lastWrite, arrived-position, reply-lastWrite
		return r, nil
	}
	return r, fmt.Errorf("timed starvation evidence missing: %s", a.log.String())
}

func retiredWrite(a *adapter, failed pcm.Snapshot, err error) bool {
	var exit *exec.ExitError
	closeErr := a.close()
	return err != nil && failed.Phase == "unknown" && !failed.OutputReleased &&
		errors.As(closeErr, &exit) && exit.ExitCode() == 10 && !strings.Contains(a.log.String(), "released=1")
}

func parseBoundaryRejection(log string, requested uint64) (uint64, bool) {
	for _, line := range strings.Split(log, "\n") {
		var req, predicted uint64
		if n, _ := fmt.Sscanf(line, "PCM_ALSA_BOUNDARY requested=%d predicted=%d", &req, &predicted); n == 2 &&
			req == requested && predicted > req {
			return predicted - req, true
		}
	}
	return 0, false
}

func parseTimingReceipt(log string) (maxErr, dropped, inserted uint64, ok bool) {
	for _, line := range strings.Split(log, "\n") {
		var startLate, obs, lastDelay, primed uint64
		n, err := fmt.Sscanf(line,
			"PCM_ALSA_TIMING start_late_ns=%d observations=%d max_boundary_error_ns=%d last_delay_frames=%d primed_frames=%d dropped_frames=%d inserted_frames=%d",
			&startLate, &obs, &maxErr, &lastDelay, &primed, &dropped, &inserted)
		if err == nil && n == 7 && obs > 0 {
			return maxErr, dropped, inserted, true
		}
	}
	return 0, 0, 0, false
}

func validateDriftOutcome(r driftReport, target uint64) error {
	switch {
	case r.RateShift == "100000" && r.Mode == "timed":
		if r.Fenced || !r.Released || r.AcceptedFrames < target || r.DroppedFrames != 0 || r.InsertedFrames != 0 || r.MaxBoundaryNS > rateDeadbandNS {
			return fmt.Errorf("nominal timed run failed invariants: %+v", r)
		}
	case r.RateShift == "100250" && r.Mode == "timed_uncorrected":
		if !r.Fenced || r.Released || r.AcceptedFrames < 2*rate || r.AcceptedFrames >= target || r.BoundaryLateNS <= boundaryToleranceNS || r.DroppedFrames != 0 || r.InsertedFrames != 0 {
			return fmt.Errorf("uncorrected slower clock did not fence as expected: %+v", r)
		}
	case r.RateShift == "100250" && r.Mode == "timed":
		if r.Fenced || !r.Released || r.AcceptedFrames < target || r.DroppedFrames == 0 || r.InsertedFrames != 0 ||
			r.MaxBoundaryNS > boundaryToleranceNS || r.DroppedFrames*ppmScale/r.AcceptedFrames > maxCorrectionPPM {
			return fmt.Errorf("rate-corrected slower clock failed invariants: %+v", r)
		}
	case r.RateShift == "99750" && r.Mode == "timed":
		if r.Fenced || !r.Released || r.AcceptedFrames < target || r.InsertedFrames == 0 || r.DroppedFrames != 0 ||
			r.MaxBoundaryNS > boundaryToleranceNS || r.InsertedFrames*ppmScale/r.AcceptedFrames > maxCorrectionPPM {
			return fmt.Errorf("rate-corrected faster clock failed invariants: %+v", r)
		}
	case r.RateShift == "101000" && r.Mode == "timed":
		if !r.Fenced || r.Released || r.AcceptedFrames < rate || r.AcceptedFrames >= target || r.BoundaryLateNS <= boundaryToleranceNS {
			return fmt.Errorf("excessive clock mismatch did not fence: %+v", r)
		}
	default:
		return fmt.Errorf("unsupported drift case mode=%q shift=%q", r.Mode, r.RateShift)
	}
	return nil
}

func measureRateMode(ctx context.Context, mode, shift string, target uint64) (driftReport, error) {
	r := driftReport{Mode: mode, RateShift: shift}
	if out, err := exec.CommandContext(ctx, "/bin/alsa-capture", "--rate-shift", shift).CombinedOutput(); err != nil {
		return r, fmt.Errorf("set virtual playback rate: %w (%s)", err, out)
	}
	a, token, err := timedAdapterMode(ctx, mode)
	if err != nil {
		return r, err
	}
	defer stopAdapter(a)
	start, err := startDeadline(ctx)
	if err != nil {
		return r, err
	}
	start.PlayTimeNS += 70_000_000
	anchor := time.Now()
	const prefill, packet = 4096, 512
	if _, err = a.engine.WriteTimed(ctx, token, make([]byte, prefill*4), start); err != nil {
		return r, err
	}
	block := make([]byte, packet*4)
	for frame := uint64(prefill); frame < target; frame += packet {
		offset := time.Duration(frame) * time.Second / rate
		// Keep a nominal 140 ms of data ahead, with every deadline
		// computed from the same source anchor and sample position.
		time.Sleep(time.Until(anchor.Add(offset + 10*time.Millisecond)))
		timing := pcm.Timing{Clock: start.Clock, PlayTimeNS: start.PlayTimeNS + uint64(offset)}
		state, err := a.engine.WriteTimed(ctx, token, block, timing)
		r.AcceptedFrames = state.AcceptedFrames
		if err == nil {
			continue
		}
		r.Fenced = retiredWrite(a, state, err)
		r.BoundaryLateNS, _ = parseBoundaryRejection(a.log.String(), timing.PlayTimeNS)
		if vErr := validateDriftOutcome(r, target); vErr != nil {
			return r, fmt.Errorf("unexpected timing fault at %d frames for rate %s (%s): %w (%v: %s)",
				frame, shift, mode, vErr, err, a.log.String())
		}
		return r, nil
	}
	if _, err = a.engine.EndProducer(ctx, token); err != nil {
		return r, err
	}
	final, err := a.engine.Release(ctx, token)
	r.Released = final.OutputReleased
	if err != nil || !r.Released {
		return r, fmt.Errorf("rate %s (%s) drain: %v", shift, mode, err)
	}
	if err := a.close(); err != nil {
		return r, err
	}
	var ok bool
	r.MaxBoundaryNS, r.DroppedFrames, r.InsertedFrames, ok = parseTimingReceipt(a.log.String())
	if !ok {
		return r, fmt.Errorf("timed ALSA rate receipt missing for %s (%s): %s", shift, mode, a.log.String())
	}
	if err := validateDriftOutcome(r, target); err != nil {
		return r, err
	}
	return r, nil
}
