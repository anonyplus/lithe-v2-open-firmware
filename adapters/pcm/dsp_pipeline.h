#ifndef SPEAKER_PCM_DSP_PIPELINE_H
#define SPEAKER_PCM_DSP_PIPELINE_H

#include <stdint.h>
#include <stddef.h>

/* Channel Routing Modes */
typedef enum {
  DSP_ROUTE_STEREO_NORMAL   = 0, /* Master = L, Slave = R */
  DSP_ROUTE_STEREO_INVERTED = 1, /* Master = R, Slave = L (ceiling reverse wiring) */
  DSP_ROUTE_DUAL_MONO       = 2, /* Master = (L+R)/2, Slave = (L+R)/2 */
  DSP_ROUTE_SOLO_MASTER     = 3, /* Master = L, Slave = Muted */
  DSP_ROUTE_SOLO_SLAVE      = 4  /* Master = Muted, Slave = R */
} dsp_route_mode_t;

/* Ducking State for Intercom / Priority Paging */
typedef enum {
  DSP_DUCK_IDLE       = 0, /* Normal playback at 100% gain */
  DSP_DUCK_RAMPING_DOWN = 1, /* Ramping down to ducked level */
  DSP_DUCK_ACTIVE     = 2, /* Holding at ducked attenuation */
  DSP_DUCK_RAMPING_UP   = 3  /* Ramping back up to 100% */
} dsp_duck_state_t;

#define DSP_GAIN_UNITY   32768 /* 1.0 in 15-bit fixed point (Q15) */
#define DSP_GAIN_DUCKED   4096 /* ~0.125 (-18 dB) */

struct dsp_pipeline {
  dsp_route_mode_t route_mode;
  dsp_duck_state_t duck_state;
  uint16_t current_gain;  /* Q15 fixed-point (0 to 32768) */
  uint16_t target_gain;   /* Q15 fixed-point */
  uint32_t ramp_step;     /* Q15 increment/decrement per sample frame */
  uint32_t processed_frames;
  uint32_t clipped_samples;
};

static inline void dsp_pipeline_init(struct dsp_pipeline *dsp, dsp_route_mode_t mode) {
  if (!dsp) return;
  dsp->route_mode = mode;
  dsp->duck_state = DSP_DUCK_IDLE;
  dsp->current_gain = DSP_GAIN_UNITY;
  dsp->target_gain = DSP_GAIN_UNITY;
  dsp->ramp_step = 0;
  dsp->processed_frames = 0;
  dsp->clipped_samples = 0;
}

static inline void dsp_pipeline_set_route(struct dsp_pipeline *dsp, dsp_route_mode_t mode) {
  if (!dsp) return;
  dsp->route_mode = mode;
}

/* Initiate smooth ducking over ramp_frames (e.g. 2400 frames = 50ms @ 48kHz) */
static inline void dsp_pipeline_start_duck(struct dsp_pipeline *dsp, uint16_t duck_gain, uint32_t ramp_frames) {
  if (!dsp) return;
  if (ramp_frames == 0) ramp_frames = 1;
  dsp->target_gain = duck_gain;
  if (dsp->current_gain > duck_gain) {
    dsp->ramp_step = ((uint32_t)(dsp->current_gain - duck_gain) + ramp_frames - 1) / ramp_frames;
    if (dsp->ramp_step == 0) dsp->ramp_step = 1;
    dsp->duck_state = DSP_DUCK_RAMPING_DOWN;
  } else {
    dsp->current_gain = duck_gain;
    dsp->duck_state = DSP_DUCK_ACTIVE;
    dsp->ramp_step = 0;
  }
}

/* Initiate smooth restoration back to unity gain (1.0) over ramp_frames */
static inline void dsp_pipeline_restore_duck(struct dsp_pipeline *dsp, uint32_t ramp_frames) {
  if (!dsp) return;
  if (ramp_frames == 0) ramp_frames = 1;
  dsp->target_gain = DSP_GAIN_UNITY;
  if (dsp->current_gain < DSP_GAIN_UNITY) {
    dsp->ramp_step = ((uint32_t)(DSP_GAIN_UNITY - dsp->current_gain) + ramp_frames - 1) / ramp_frames;
    if (dsp->ramp_step == 0) dsp->ramp_step = 1;
    dsp->duck_state = DSP_DUCK_RAMPING_UP;
  } else {
    dsp->current_gain = DSP_GAIN_UNITY;
    dsp->duck_state = DSP_DUCK_IDLE;
    dsp->ramp_step = 0;
  }
}

static inline int16_t dsp_clamp_s16(int32_t val, uint32_t *clipped) {
  if (val > 32767) {
    if (clipped) (*clipped)++;
    return 32767;
  }
  if (val < -32768) {
    if (clipped) (*clipped)++;
    return -32768;
  }
  return (int16_t)val;
}

/* Process stereo interleaved S16LE buffer in place */
static inline void dsp_pipeline_process_s16(struct dsp_pipeline *dsp, int16_t *samples, size_t frames) {
  if (!dsp || !samples || frames == 0) return;

  dsp_route_mode_t mode = dsp->route_mode;
  uint32_t gain = dsp->current_gain;
  uint32_t target = dsp->target_gain;
  uint32_t step = dsp->ramp_step;
  dsp_duck_state_t state = dsp->duck_state;

  for (size_t i = 0; i < frames; i++) {
    int32_t l = samples[i * 2];
    int32_t r = samples[i * 2 + 1];

    /* 1. Channel Routing Matrix */
    int32_t routed_l, routed_r;
    switch (mode) {
      case DSP_ROUTE_STEREO_INVERTED:
        routed_l = r;
        routed_r = l;
        break;
      case DSP_ROUTE_DUAL_MONO:
        routed_l = (l + r) / 2;
        routed_r = routed_l;
        break;
      case DSP_ROUTE_SOLO_MASTER:
        routed_l = l;
        routed_r = 0;
        break;
      case DSP_ROUTE_SOLO_SLAVE:
        routed_l = 0;
        routed_r = r;
        break;
      case DSP_ROUTE_STEREO_NORMAL:
      default:
        routed_l = l;
        routed_r = r;
        break;
    }

    /* 2. Gain / Ducking Application (Q15 fixed point) */
    if (gain != DSP_GAIN_UNITY) {
      routed_l = (routed_l * (int32_t)gain) >> 15;
      routed_r = (routed_r * (int32_t)gain) >> 15;
    }

    samples[i * 2]     = dsp_clamp_s16(routed_l, &dsp->clipped_samples);
    samples[i * 2 + 1] = dsp_clamp_s16(routed_r, &dsp->clipped_samples);

    /* 3. Smooth Envelope Gain Stepping */
    if (state == DSP_DUCK_RAMPING_DOWN) {
      if (gain <= target + step) {
        gain = target;
        state = DSP_DUCK_ACTIVE;
        step = 0;
      } else {
        gain -= step;
      }
    } else if (state == DSP_DUCK_RAMPING_UP) {
      if (gain + step >= target) {
        gain = target;
        state = DSP_DUCK_IDLE;
        step = 0;
      } else {
        gain += step;
      }
    }
  }

  dsp->current_gain = (uint16_t)gain;
  dsp->ramp_step = step;
  dsp->duck_state = state;
  dsp->processed_frames += (uint32_t)frames;
}

#endif /* SPEAKER_PCM_DSP_PIPELINE_H */
