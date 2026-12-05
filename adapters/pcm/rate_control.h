#ifndef SPEAKER_PCM_RATE_CONTROL_H
#define SPEAKER_PCM_RATE_CONTROL_H

#include <stdint.h>

#define ALSA_BOUNDARY_TOLERANCE_NS UINT64_C(12000000)
#define ALSA_RATE_DEADBAND_NS UINT64_C(5000000)
#define ALSA_RATE_MAX_PPM UINT64_C(3500)
#define ALSA_RATE_PPM_SCALE UINT64_C(1000000)
#define ALSA_RATE_MAX_STEP_FRAMES 2u
#define ALSA_RATE_MIN_BATCH_FRAMES 32u

struct alsa_rate_control {
  int enabled;
  uint64_t credit_ppm;
  uint64_t dropped_frames;
  uint64_t inserted_frames;
  uint64_t correction_steps;
};

static inline void alsa_rate_control_reset(struct alsa_rate_control *rc, int enabled) {
  if (!rc) return;
  *rc = (struct alsa_rate_control){ .enabled = enabled != 0 };
}

/* Compute the bounded frame adjustment (-2..+2 frames) for a running timed
 * ALSA write batch after check_boundary has verified |boundary - due| <= 12 ms.
 *
 * Returns:
 *   < 0 : number of trailing frames to drop from this batch (hardware slower)
 *     0 : write batch unmodified (within 5 ms deadband or credit exhausted)
 *   > 0 : number of trailing frames to duplicate after this batch (hardware faster)
 */
static inline int32_t alsa_rate_control_step(
    struct alsa_rate_control *rc, uint64_t boundary, uint64_t due,
    uint32_t rate, uint32_t frames, uint32_t max_frames) {
  if (!rc || !rc->enabled || !rate || frames < ALSA_RATE_MIN_BATCH_FRAMES) {
    return 0;
  }
  uint64_t max_credit = (uint64_t)ALSA_RATE_MAX_STEP_FRAMES * ALSA_RATE_PPM_SCALE;
  uint64_t earned = (uint64_t)frames * ALSA_RATE_MAX_PPM;
  if (rc->credit_ppm + earned > max_credit) {
    rc->credit_ppm = max_credit;
  } else {
    rc->credit_ppm += earned;
  }

  uint64_t error = boundary > due ? boundary - due : due - boundary;
  if (error <= ALSA_RATE_DEADBAND_NS) {
    return 0;
  }

  uint64_t excess_ns = error - ALSA_RATE_DEADBAND_NS;
  uint64_t frame_ns = UINT64_C(1000000000) / rate;
  if (!frame_ns) {
    return 0;
  }
  uint64_t needed = (excess_ns + frame_ns - 1) / frame_ns;
  if (needed > ALSA_RATE_MAX_STEP_FRAMES) {
    needed = ALSA_RATE_MAX_STEP_FRAMES;
  }
  uint64_t affordable = rc->credit_ppm / ALSA_RATE_PPM_SCALE;
  if (needed > affordable) {
    needed = affordable;
  }
  if (!needed) {
    return 0;
  }

  if (boundary > due) {
    if (frames <= needed) {
      return 0;
    }
    rc->credit_ppm -= needed * ALSA_RATE_PPM_SCALE;
    rc->dropped_frames += needed;
    rc->correction_steps++;
    return -(int32_t)needed;
  }

  if ((uint64_t)frames + needed > max_frames) {
    if (max_frames <= frames) {
      return 0;
    }
    needed = max_frames - frames;
  }
  if (!needed) {
    return 0;
  }
  rc->credit_ppm -= needed * ALSA_RATE_PPM_SCALE;
  rc->inserted_frames += needed;
  rc->correction_steps++;
  return (int32_t)needed;
}

#endif
