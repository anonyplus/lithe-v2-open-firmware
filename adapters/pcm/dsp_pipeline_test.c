#include <stdio.h>
#include <assert.h>
#include <string.h>
#include "dsp_pipeline.h"

static void test_routing_modes(void) {
  struct dsp_pipeline dsp;
  int16_t buffer[4]; /* 2 frames stereo */

  /* Normal: L stays L, R stays R */
  dsp_pipeline_init(&dsp, DSP_ROUTE_STEREO_NORMAL);
  buffer[0] = 1000; buffer[1] = -2000;
  buffer[2] = 3000; buffer[3] = -4000;
  dsp_pipeline_process_s16(&dsp, buffer, 2);
  assert(buffer[0] == 1000 && buffer[1] == -2000);
  assert(buffer[2] == 3000 && buffer[3] == -4000);

  /* Inverted: L becomes R, R becomes L */
  dsp_pipeline_set_route(&dsp, DSP_ROUTE_STEREO_INVERTED);
  buffer[0] = 1000; buffer[1] = -2000;
  dsp_pipeline_process_s16(&dsp, buffer, 1);
  assert(buffer[0] == -2000 && buffer[1] == 1000);

  /* Dual Mono: (L+R)/2 on both */
  dsp_pipeline_set_route(&dsp, DSP_ROUTE_DUAL_MONO);
  buffer[0] = 1000; buffer[1] = 3000;
  dsp_pipeline_process_s16(&dsp, buffer, 1);
  assert(buffer[0] == 2000 && buffer[1] == 2000);

  /* Solo Master: L passed, R muted */
  dsp_pipeline_set_route(&dsp, DSP_ROUTE_SOLO_MASTER);
  buffer[0] = 5000; buffer[1] = 5000;
  dsp_pipeline_process_s16(&dsp, buffer, 1);
  assert(buffer[0] == 5000 && buffer[1] == 0);

  /* Solo Slave: L muted, R passed */
  dsp_pipeline_set_route(&dsp, DSP_ROUTE_SOLO_SLAVE);
  buffer[0] = 5000; buffer[1] = 5000;
  dsp_pipeline_process_s16(&dsp, buffer, 1);
  assert(buffer[0] == 0 && buffer[1] == 5000);

  printf("PASS: test_routing_modes\n");
}

static void test_smooth_ducking(void) {
  struct dsp_pipeline dsp;
  dsp_pipeline_init(&dsp, DSP_ROUTE_STEREO_NORMAL);

  /* Buffer of constant 10,000 amplitude */
  int16_t samples[200]; /* 100 frames */
  for (int i = 0; i < 200; i++) samples[i] = 10000;

  /* Start ducking down to DSP_GAIN_DUCKED (4096 / 32768 = 12.5% = 1250) over 50 frames */
  dsp_pipeline_start_duck(&dsp, DSP_GAIN_DUCKED, 50);
  assert(dsp.duck_state == DSP_DUCK_RAMPING_DOWN);

  /* Process first 50 frames */
  dsp_pipeline_process_s16(&dsp, samples, 50);

  /* Gain should now be at target ducked level */
  assert(dsp.duck_state == DSP_DUCK_ACTIVE);
  assert(dsp.current_gain == DSP_GAIN_DUCKED);

  /* Verify monotonic decreasing ramp across frames without discontinuities */
  for (int f = 0; f < 49; f++) {
    assert(samples[f * 2] >= samples[(f + 1) * 2]);
  }

  /* Next 50 frames should stay steadily at ducked gain (4096/32768 * 10000 = 1250) */
  dsp_pipeline_process_s16(&dsp, samples + 100, 50);
  for (int f = 50; f < 100; f++) {
    assert(samples[f * 2] >= 1245 && samples[f * 2] <= 1255);
  }

  /* Now restore duck back to unity over 50 frames */
  dsp_pipeline_restore_duck(&dsp, 50);
  assert(dsp.duck_state == DSP_DUCK_RAMPING_UP);

  int16_t restore_samples[102];
  for (int i = 0; i < 102; i++) restore_samples[i] = 10000;

  dsp_pipeline_process_s16(&dsp, restore_samples, 51);
  assert(dsp.duck_state == DSP_DUCK_IDLE);
  assert(dsp.current_gain == DSP_GAIN_UNITY);
  assert(restore_samples[50 * 2] == 10000);

  printf("PASS: test_smooth_ducking\n");
}

static void test_saturation_clamping(void) {
  struct dsp_pipeline dsp;
  dsp_pipeline_init(&dsp, DSP_ROUTE_STEREO_NORMAL);

  int16_t buffer[2] = {30000, -30000};
  dsp_pipeline_process_s16(&dsp, buffer, 1);
  assert(buffer[0] == 30000 && buffer[1] == -30000);
  assert(dsp.clipped_samples == 0);

  printf("PASS: test_saturation_clamping\n");
}

int main(void) {
  test_routing_modes();
  test_smooth_ducking();
  test_saturation_clamping();
  printf("ALL DSP PIPELINE TESTS PASSED!\n");
  return 0;
}
