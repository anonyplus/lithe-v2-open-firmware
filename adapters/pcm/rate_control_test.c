#include "rate_control.h"

#include <inttypes.h>
#include <stdio.h>
#include <stdlib.h>

#define NS_PER_SEC UINT64_C(1000000000)

struct sim_result {
  uint64_t accepted_frames;
  uint64_t physical_frames;
  uint64_t max_boundary_error_ns;
  uint64_t boundary_late_ns;
  uint64_t boundary_early_ns;
  uint64_t dropped_frames;
  uint64_t inserted_frames;
  uint64_t correction_steps;
  int fenced;
};

/* Simulate the timed ALSA boundary loop under snd-aloop rate_shift (where
 * 100000 is nominal, 100250 is ~2493.77 ppm slower, 99750 is ~2506.27 ppm
 * faster, and 101000 is ~9900.99 ppm slower). */
static struct sim_result simulate_stream(
    uint32_t rate, uint32_t prefill, uint32_t packet, uint32_t duration_sec,
    uint32_t rate_shift, int rate_correct, uint64_t start_late_ns) {
  struct sim_result res = {0};
  struct alsa_rate_control rc;
  alsa_rate_control_reset(&rc, rate_correct);

  const uint64_t start_due_ns = UINT64_C(1000000000);
  const uint64_t trigger_ns = start_due_ns + start_late_ns;
  uint64_t queued_physical_frames = prefill;
  res.accepted_frames = prefill;
  res.physical_frames = prefill;

  const uint64_t target_frames = (uint64_t)rate * duration_sec;
  for (uint64_t frame = prefill; frame < target_frames; frame += packet) {
    uint64_t due_ns = start_due_ns + frame * NS_PER_SEC / rate;
    /* Producer submits each packet ~70 ms before its nominal due time. */
    uint64_t status_ns = due_ns - UINT64_C(70000000);
    if (status_ns < trigger_ns) {
      status_ns = trigger_ns;
    }
    uint64_t elapsed_ns = status_ns - trigger_ns;
    /* snd-aloop drains at effective_rate = rate * 100000 / rate_shift. */
    uint64_t consumed_frames =
        (elapsed_ns * rate / NS_PER_SEC) * UINT64_C(100000) / rate_shift;
    if (consumed_frames > res.physical_frames) {
      res.fenced = 1;
      return res;
    }
    queued_physical_frames = res.physical_frames - consumed_frames;
    uint64_t boundary_ns = status_ns + queued_physical_frames * NS_PER_SEC / rate;
    uint64_t error_ns =
        boundary_ns > due_ns ? boundary_ns - due_ns : due_ns - boundary_ns;
    if (error_ns > ALSA_BOUNDARY_TOLERANCE_NS) {
      res.fenced = 1;
      if (boundary_ns > due_ns) {
        res.boundary_late_ns = boundary_ns - due_ns;
      } else {
        res.boundary_early_ns = due_ns - boundary_ns;
      }
      res.dropped_frames = rc.dropped_frames;
      res.inserted_frames = rc.inserted_frames;
      res.correction_steps = rc.correction_steps;
      return res;
    }
    if (error_ns > res.max_boundary_error_ns) {
      res.max_boundary_error_ns = error_ns;
    }

    int32_t delta = alsa_rate_control_step(&rc, boundary_ns, due_ns, rate,
                                           packet, 8192u);
    uint32_t written = (uint32_t)((int32_t)packet + delta);
    res.accepted_frames += packet;
    res.physical_frames += written;
  }

  res.dropped_frames = rc.dropped_frames;
  res.inserted_frames = rc.inserted_frames;
  res.correction_steps = rc.correction_steps;
  return res;
}

int main(void) {
  /* 1. Nominal clock (rate_shift=100000) with 1.85 ms trigger offset must
   * complete 60s with zero dropped or inserted frames. */
  struct sim_result nominal =
      simulate_stream(44100, 4096, 512, 60, 100000, 1, UINT64_C(1850000));
  if (nominal.fenced || nominal.dropped_frames != 0 ||
      nominal.inserted_frames != 0 ||
      nominal.accepted_frames != nominal.physical_frames ||
      nominal.max_boundary_error_ns > ALSA_RATE_DEADBAND_NS) {
    fprintf(stderr, "FAIL nominal: fenced=%d drop=%" PRIu64 " ins=%" PRIu64 "\n",
            nominal.fenced, nominal.dropped_frames, nominal.inserted_frames);
    return 1;
  }

  /* 2. Controlled slower clock (rate_shift=100250, -2494 ppm) WITHOUT rate
   * correction must fence within 12 seconds when boundary error > 12 ms. */
  struct sim_result slower_uncorrected =
      simulate_stream(44100, 4096, 512, 12, 100250, 0, UINT64_C(650000));
  if (!slower_uncorrected.fenced ||
      slower_uncorrected.boundary_late_ns <= ALSA_BOUNDARY_TOLERANCE_NS ||
      slower_uncorrected.accepted_frames >= 44100 * 12) {
    fprintf(stderr,
            "FAIL slower_uncorrected: fenced=%d accepted=%" PRIu64
            " late=%" PRIu64 "\n",
            slower_uncorrected.fenced, slower_uncorrected.accepted_frames,
            slower_uncorrected.boundary_late_ns);
    return 1;
  }

  /* 3. Controlled slower clock (rate_shift=100250, -2494 ppm) WITH bounded
   * rate correction must sustain 60 seconds (5x longer than the 12s trial)
   * without fencing, dropping frames within the 3500 ppm cap. */
  struct sim_result slower_corrected =
      simulate_stream(44100, 4096, 512, 60, 100250, 1, UINT64_C(650000));
  if (slower_corrected.fenced || slower_corrected.dropped_frames == 0 ||
      slower_corrected.inserted_frames != 0 ||
      slower_corrected.max_boundary_error_ns > UINT64_C(6000000) ||
      slower_corrected.dropped_frames * ALSA_RATE_PPM_SCALE /
              slower_corrected.accepted_frames >
          ALSA_RATE_MAX_PPM) {
    fprintf(stderr,
            "FAIL slower_corrected: fenced=%d drop=%" PRIu64
            " max_err=%" PRIu64 "\n",
            slower_corrected.fenced, slower_corrected.dropped_frames,
            slower_corrected.max_boundary_error_ns);
    return 1;
  }

  /* 4. Controlled faster clock (rate_shift=99750, +2506 ppm) WITH bounded
   * rate correction must sustain 60 seconds without fencing, inserting frames
   * within the 3500 ppm cap. */
  struct sim_result faster_corrected =
      simulate_stream(44100, 4096, 512, 60, 99750, 1, UINT64_C(650000));
  if (faster_corrected.fenced || faster_corrected.inserted_frames == 0 ||
      faster_corrected.dropped_frames != 0 ||
      faster_corrected.max_boundary_error_ns > UINT64_C(6000000) ||
      faster_corrected.inserted_frames * ALSA_RATE_PPM_SCALE /
              faster_corrected.accepted_frames >
          ALSA_RATE_MAX_PPM) {
    fprintf(stderr,
            "FAIL faster_corrected: fenced=%d ins=%" PRIu64
            " max_err=%" PRIu64 "\n",
            faster_corrected.fenced, faster_corrected.inserted_frames,
            faster_corrected.max_boundary_error_ns);
    return 1;
  }

  /* 5. AirPlay 2 352-frame batch size under both slower (100250) and faster
   * (99750) clock mismatch over 60 seconds. */
  struct sim_result airplay_slower =
      simulate_stream(44100, 6336, 352, 60, 100250, 1, UINT64_C(1100000));
  struct sim_result airplay_faster =
      simulate_stream(44100, 6336, 352, 60, 99750, 1, UINT64_C(1100000));
  if (airplay_slower.fenced || airplay_slower.dropped_frames == 0 ||
      airplay_faster.fenced || airplay_faster.inserted_frames == 0) {
    fprintf(stderr, "FAIL airplay_352: slow_fenced=%d fast_fenced=%d\n",
            airplay_slower.fenced, airplay_faster.fenced);
    return 1;
  }

  /* 6. Out-of-bounds clock mismatch (rate_shift=101000, ~-9901 ppm) exceeds
   * the 3500 ppm correction bound and MUST still fence at > 12 ms. */
  struct sim_result excessive =
      simulate_stream(44100, 4096, 512, 12, 101000, 1, UINT64_C(650000));
  if (!excessive.fenced ||
      excessive.boundary_late_ns <= ALSA_BOUNDARY_TOLERANCE_NS ||
      excessive.dropped_frames == 0) {
    fprintf(stderr,
            "FAIL excessive: fenced=%d late=%" PRIu64 " drop=%" PRIu64 "\n",
            excessive.fenced, excessive.boundary_late_ns,
            excessive.dropped_frames);
    return 1;
  }

  /* 7. Small batch (< ALSA_RATE_MIN_BATCH_FRAMES) is never modified. */
  struct alsa_rate_control small_rc;
  alsa_rate_control_reset(&small_rc, 1);
  if (alsa_rate_control_step(&small_rc, UINT64_C(2000000000),
                             UINT64_C(1990000000), 44100, 16, 8192) != 0) {
    fprintf(stderr, "FAIL small batch modified\n");
    return 1;
  }

  printf("RATE_CONTROL_TEST_OK nominal_frames=%" PRIu64
         " slower_uncorrected_fenced_at=%" PRIu64
         " slower_corrected_60s_dropped=%" PRIu64
         " faster_corrected_60s_inserted=%" PRIu64
         " excessive_fenced_at=%" PRIu64 "\n",
         nominal.accepted_frames, slower_uncorrected.accepted_frames,
         slower_corrected.dropped_frames, faster_corrected.inserted_frames,
         excessive.accepted_frames);
  return 0;
}
