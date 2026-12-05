#ifndef SPEAKER_PCM_DEVICE_ALSA_H
#define SPEAKER_PCM_DEVICE_ALSA_H

#include <alsa/asoundlib.h>
#include <stdint.h>

#include "rate_control.h"

struct alsa_output {
  snd_config_t *config;
  snd_pcm_t *pcm;
  snd_pcm_type_t type;
  uint32_t width, rate;
  snd_pcm_uframes_t period, buffer;
  int timed, started;
  struct alsa_rate_control rate_control;
  uint64_t start_late_ns, max_boundary_error_ns, samples;
  uint64_t last_timestamp_ns, last_delay;
  uint64_t first_due_ns;
  uint64_t last_write_ns, last_write_position_ns, last_write_delay, last_reply_ns;
  uint32_t primed;
};

int alsa_output_init(struct alsa_output *out, const char *target, int timed);
int alsa_output_idle(struct alsa_output *out);
int alsa_output_open(struct alsa_output *out, uint32_t rate, uint16_t channels, uint16_t encoding);
int alsa_output_write(struct alsa_output *out, int peer, const uint8_t *data, uint32_t frames,
                      uint16_t clock, uint64_t due);
void alsa_output_note_reply(struct alsa_output *out);
int alsa_output_wait(struct alsa_output *out, int peer);
int alsa_output_release(struct alsa_output *out, int peer);
void alsa_output_close(struct alsa_output *out);

#endif
