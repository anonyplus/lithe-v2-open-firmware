#define _GNU_SOURCE
#include "device_alsa.h"

#include <alloca.h>
#include <errno.h>
#include <inttypes.h>
#include <poll.h>
#include <stdio.h>
#include <string.h>
#include <time.h>

#define PERIOD_FRAMES 512
#define BUFFER_FRAMES 8192
#define OPERATION_MS 750
#define PCM_NAME "speaker_output"
#define NS_PER_SEC UINT64_C(1000000000)
#define BOUNDARY_TOLERANCE_NS ALSA_BOUNDARY_TOLERANCE_NS

int alsa_output_init(struct alsa_output *out, const char *target, int timed) {
  if (timed < 0 || timed > 2) return -EINVAL;
  char config[256];
#ifdef PCM_ALSA_LAB
  if (timed) return -EINVAL;
  const char *path;
  if (!strcmp(target, "lab-file")) path = "/tmp/sps-alsa-capture.raw";
  else if (!strcmp(target, "lab-full")) path = "/dev/full";
  else return -EINVAL;
  int n = snprintf(config, sizeof(config),
      "pcm.%s { type file slave.pcm { type null } file \"%s\" format raw }",
      PCM_NAME, path);
  out->type = SND_PCM_TYPE_FILE;
#else
  unsigned card, device;
  char extra;
  if (sscanf(target, "hw:%2u,%2u%c", &card, &device, &extra) != 2 ||
      card > 31 || device > 31) return -EINVAL;
  char exact[16];
  snprintf(exact, sizeof(exact), "hw:%u,%u", card, device);
  if (strcmp(target, exact)) return -EINVAL;
  int n = snprintf(config, sizeof(config),
      "pcm.%s { type hw card %u device %u subdevice 0 }", PCM_NAME, card, device);
  out->type = SND_PCM_TYPE_HW;
#endif
  out->timed = timed != 0;
  alsa_rate_control_reset(&out->rate_control, timed == 1);
  if (n < 0 || (size_t)n >= sizeof(config)) return -EINVAL;
  snd_input_t *input = NULL;
  int rc = snd_input_buffer_open(&input, config, (ssize_t)n);
  if (rc < 0) return rc;
  rc = snd_config_top(&out->config);
  if (rc >= 0) rc = snd_config_load(out->config, input);
  snd_input_close(input);
  return rc;
}

static int acquire(struct alsa_output *out, snd_pcm_t **pcm) {
  int rc = snd_pcm_open_lconf(pcm, PCM_NAME, SND_PCM_STREAM_PLAYBACK, SND_PCM_NONBLOCK, out->config);
  if (rc < 0) return rc;
  if (snd_pcm_type(*pcm) != out->type) {
    snd_pcm_close(*pcm);
    *pcm = NULL;
    return -ENODEV;
  }
  return 0;
}

int alsa_output_idle(struct alsa_output *out) {
  if (out->pcm) return -EBUSY;
  snd_pcm_t *probe = NULL;
  int rc = acquire(out, &probe);
  return rc < 0 ? rc : snd_pcm_close(probe);
}

static snd_pcm_format_t sample_format(uint16_t encoding) {
  switch (encoding) {
  case 1: return SND_PCM_FORMAT_S16_LE;
  case 2: return SND_PCM_FORMAT_S24_3LE;
  case 3: return SND_PCM_FORMAT_S32_LE;
  default: return SND_PCM_FORMAT_UNKNOWN;
  }
}

static int configure(struct alsa_output *out, snd_pcm_t *pcm, unsigned rate,
                     unsigned channels, snd_pcm_format_t format) {
  snd_pcm_hw_params_t *hw;
  snd_pcm_sw_params_t *sw;
  snd_pcm_hw_params_alloca(&hw);
  snd_pcm_sw_params_alloca(&sw);
  snd_pcm_uframes_t period = PERIOD_FRAMES;
  snd_pcm_uframes_t buffer = rate / 2 < BUFFER_FRAMES ? rate / 2 : BUFFER_FRAMES;
  int rc;
  if ((rc = snd_pcm_hw_params_any(pcm, hw)) < 0 ||
      (rc = snd_pcm_hw_params_set_rate_resample(pcm, hw, 0)) < 0 ||
      (rc = snd_pcm_hw_params_set_access(pcm, hw, SND_PCM_ACCESS_RW_INTERLEAVED)) < 0 ||
      (rc = snd_pcm_hw_params_set_format(pcm, hw, format)) < 0 ||
      (rc = snd_pcm_hw_params_set_channels(pcm, hw, channels)) < 0 ||
      (rc = snd_pcm_hw_params_set_rate(pcm, hw, rate, 0)) < 0 ||
      (rc = snd_pcm_hw_params_set_period_size_near(pcm, hw, &period, NULL)) < 0 ||
      (rc = snd_pcm_hw_params_set_buffer_size_near(pcm, hw, &buffer)) < 0 ||
      (rc = snd_pcm_hw_params(pcm, hw)) < 0 ||
      (rc = snd_pcm_hw_params_get_period_size(hw, &period, NULL)) < 0 ||
      (rc = snd_pcm_hw_params_get_buffer_size(hw, &buffer)) < 0) return rc;
  if (!period || period > 4096 || buffer < 2 * period || buffer > 16384 || buffer > rate / 2) return -ERANGE;
  if ((rc = snd_pcm_sw_params_current(pcm, sw)) < 0) return rc;
  snd_pcm_uframes_t start = period;
  if (out->timed) {
    if ((rc = snd_pcm_sw_params_get_boundary(sw, &start)) < 0 ||
        (rc = snd_pcm_sw_params_set_tstamp_mode(pcm, sw, SND_PCM_TSTAMP_ENABLE)) < 0 ||
        (rc = snd_pcm_sw_params_set_tstamp_type(pcm, sw, SND_PCM_TSTAMP_TYPE_MONOTONIC_RAW)) < 0)
      return rc;
  }
  if ((rc = snd_pcm_sw_params_set_start_threshold(pcm, sw, start)) < 0 ||
      (rc = snd_pcm_sw_params_set_avail_min(pcm, sw, period)) < 0 ||
      (rc = snd_pcm_sw_params(pcm, sw)) < 0) return rc;
  out->period = period;
  out->buffer = buffer;
  return snd_pcm_prepare(pcm);
}

int alsa_output_open(struct alsa_output *out, uint32_t rate, uint16_t channels, uint16_t encoding) {
  if (out->pcm) return -EBUSY;
  snd_pcm_t *pcm = NULL;
  int rc = acquire(out, &pcm);
  if (rc < 0) return rc;
  rc = configure(out, pcm, rate, channels, sample_format(encoding));
  if (rc < 0) {
    snd_pcm_close(pcm);
    return rc;
  }
  out->pcm = pcm;
  out->width = channels * (uint32_t)(encoding + 1);
  out->rate = rate;
  out->started = 0;
  out->first_due_ns = 0;
  out->primed = 0;
  alsa_rate_control_reset(&out->rate_control, out->rate_control.enabled);
  out->start_late_ns = out->max_boundary_error_ns = out->samples = 0;
  out->last_timestamp_ns = out->last_delay = 0;
  out->last_write_ns = out->last_write_position_ns = out->last_write_delay = out->last_reply_ns = 0;
  return 0;
}

static int64_t monotonic_ms(void) {
  struct timespec now;
  if (clock_gettime(CLOCK_MONOTONIC, &now) != 0) return -1;
  return (int64_t)now.tv_sec * 1000 + now.tv_nsec / 1000000;
}

static int check_peer(int peer, int64_t deadline, int wait_ms) {
  int64_t now = monotonic_ms();
  if (now < 0 || now >= deadline) return -ETIMEDOUT;
  if (deadline - now < wait_ms) wait_ms = (int)(deadline - now);
  struct pollfd watch = { .fd = peer, .events = POLLIN };
  int rc = poll(&watch, 1, wait_ms);
  if (rc > 0) return -ECANCELED;
  if (rc < 0 && errno != EINTR) return -errno;
  return 0;
}

static int write_frames(struct alsa_output *out, int peer, const uint8_t *data,
                        uint32_t frames, int64_t deadline) {
  while (frames) {
    int rc = check_peer(peer, deadline, 0);
    if (rc < 0) return rc;
    snd_pcm_sframes_t accepted = snd_pcm_writei(out->pcm, data, frames);
    if (accepted == -EAGAIN || accepted == 0 || accepted == -EINTR) {
      rc = check_peer(peer, deadline, 10);
      if (rc < 0) return rc;
      continue;
    }
    if (accepted < 0) return (int)accepted;
    if ((uint64_t)accepted > frames) return -EIO;
    frames -= (uint32_t)accepted;
    data += (size_t)accepted * out->width;
  }
  return check_peer(peer, deadline, 0);
}

static uint64_t ns(const struct timespec *stamp) {
  if (stamp->tv_sec < 0 || stamp->tv_nsec < 0 || stamp->tv_nsec >= (long)NS_PER_SEC) return 0;
  return (uint64_t)stamp->tv_sec * NS_PER_SEC + (uint64_t)stamp->tv_nsec;
}

static uint64_t raw_now(void) {
  struct timespec stamp;
  return clock_gettime(CLOCK_MONOTONIC_RAW, &stamp) < 0 ? 0 : ns(&stamp);
}

static int read_timing(struct alsa_output *out, uint64_t *boundary, uint64_t *trigger) {
  snd_pcm_status_t *status;
  snd_pcm_status_alloca(&status);
  uint64_t before = raw_now();
  int rc = snd_pcm_status(out->pcm, status);
  uint64_t after = raw_now();
  if (rc < 0) return rc;
  if (snd_pcm_status_get_state(status) != SND_PCM_STATE_RUNNING) return -EPIPE;
  snd_htimestamp_t stamp, started;
  snd_pcm_status_get_htstamp(status, &stamp);
  snd_pcm_status_get_trigger_htstamp(status, &started);
  uint64_t timestamp = ns(&stamp);
  snd_pcm_sframes_t delay = snd_pcm_status_get_delay(status);
  *trigger = ns(&started);
  if (!before || !after || !*trigger || *trigger > after ||
      delay < 0 || (uint64_t)delay > out->buffer) return -EIO;
  if (!boundary) return 0;
  // ALSA may have a trigger timestamp before the first position update.
  if (!timestamp) return -EAGAIN;
  if (timestamp > after || after - timestamp > BOUNDARY_TOLERANCE_NS ||
      timestamp < *trigger || timestamp < out->last_timestamp_ns) {
    fprintf(stderr, "PCM_ALSA_CLOCK before=%" PRIu64 " status=%" PRIu64 " after=%" PRIu64
            " trigger=%" PRIu64 " delay=%ld\n", before, timestamp, after, *trigger, (long)delay);
    return -EIO;
  }
  *boundary = timestamp + (uint64_t)delay * NS_PER_SEC / out->rate;
  out->samples++;
  out->last_timestamp_ns = timestamp;
  out->last_delay = (uint64_t)delay;
  return 0;
}

static int wait_for_position(struct alsa_output *out, int peer, int64_t deadline, uint64_t *boundary) {
  int64_t now = monotonic_ms();
  if (now < 0) return -EIO;
  if (now + 20 < deadline) deadline = now + 20;
  uint64_t trigger;
  for (;;) {
    int rc = check_peer(peer, deadline, 0);
    if (rc < 0) return rc;
    rc = read_timing(out, boundary, &trigger);
    if (rc != -EAGAIN) return rc;
    rc = check_peer(peer, deadline, 1);
    if (rc < 0) return rc;
  }
}

static int start_at_deadline(struct alsa_output *out) {
  int rc = snd_pcm_start(out->pcm);
  if (rc < 0) return rc;
  uint64_t trigger;
  rc = read_timing(out, NULL, &trigger);
  if (rc < 0) return rc;
  if (trigger < out->first_due_ns ||
      trigger - out->first_due_ns > BOUNDARY_TOLERANCE_NS) return -ETIME;
  out->start_late_ns = trigger - out->first_due_ns;
  out->started = 1;
  return 0;
}

// While waiting for the next request, service a prepared stream's trigger.
// A readable socket before the deadline lets the next batch join the prefill.
static int wait_for_start(struct alsa_output *out, int peer, int finishing) {
  struct pollfd watch = { .fd = peer, .events = POLLIN };
  for (;;) {
    uint64_t now = raw_now();
    if (!now) return -EIO;
    uint64_t left = now < out->first_due_ns ? out->first_due_ns - now : 0;
    if (left > UINT64_C(10000000)) left = UINT64_C(10000000);
    struct timespec interval = { .tv_sec = 0, .tv_nsec = (long)left };
    int rc = ppoll(&watch, 1, &interval, NULL);
    if (rc < 0) {
      if (errno == EINTR) continue;
      return -errno;
    }
    if (watch.revents & (POLLERR | POLLHUP | POLLNVAL)) return -ECANCELED;
    if (finishing && watch.revents) return -ECANCELED;
    if (now >= out->first_due_ns) {
      if (now - out->first_due_ns > BOUNDARY_TOLERANCE_NS) return -ETIME;
      if (!finishing && out->primed < 2 * out->period) {
        fprintf(stderr, "PCM_ALSA_PREFILL insufficient_frames=%" PRIu32 " period=%lu\n",
                out->primed, (unsigned long)out->period);
        return -EPIPE;
      }
      return start_at_deadline(out);
    }
    if (watch.revents & POLLIN) return 0;
  }
}

int alsa_output_wait(struct alsa_output *out, int peer) {
  if (!out->pcm || !out->timed || !out->primed || out->started) return 0;
  return wait_for_start(out, peer, 0);
}

static int check_boundary(struct alsa_output *out, uint64_t boundary, uint64_t due) {
  uint64_t error = boundary > due ? boundary - due : due - boundary;
  if (error > BOUNDARY_TOLERANCE_NS) {
    fprintf(stderr, "PCM_ALSA_BOUNDARY requested=%" PRIu64 " predicted=%" PRIu64 "\n",
            due, boundary);
    return -ETIME;
  }
  if (error > out->max_boundary_error_ns) out->max_boundary_error_ns = error;
  return 0;
}

static int timed_write_fault(struct alsa_output *out, int rc, const char *phase,
                             uint64_t arrived, uint64_t due) {
  if (rc != -EPIPE) return rc;
  uint64_t now = raw_now();
  uint64_t queue_ns = out->last_write_delay * NS_PER_SEC / out->rate;
  fprintf(stderr, "PCM_ALSA_XRUN phase=%s state=%s due_ns=%" PRIu64
          " arrived_ns=%" PRIu64 " fault_ns=%" PRIu64 " last_write_ns=%" PRIu64
          " last_position_ns=%" PRIu64 " last_delay_frames=%" PRIu64
          " nominal_headroom_ns=%" PRIu64 " last_reply_ns=%" PRIu64 "\n",
          phase, snd_pcm_state_name(snd_pcm_state(out->pcm)), due, arrived, now,
          out->last_write_ns, out->last_write_position_ns, out->last_write_delay, queue_ns,
          out->last_reply_ns);
  return rc;
}

int alsa_output_write(struct alsa_output *out, int peer, const uint8_t *data,
                      uint32_t frames, uint16_t clock, uint64_t due) {
  if (!out->pcm) return -EBADFD;
  int64_t now = monotonic_ms();
  if (now < 0) return -EIO;
  int64_t deadline = now + OPERATION_MS;
  if (!out->timed) return write_frames(out, peer, data, frames, deadline);
  if (clock != 1 || !due) return -EINVAL;

  uint64_t boundary, trigger;
  if (out->started) {
    uint64_t arrived = raw_now();
    int rc = wait_for_position(out, peer, deadline, &boundary);
    if (rc < 0) return timed_write_fault(out, rc, "before_write", arrived, due);
    rc = check_boundary(out, boundary, due);
    if (rc < 0) return rc;
    int32_t delta = alsa_rate_control_step(&out->rate_control, boundary, due,
                                           out->rate, frames, (uint32_t)out->buffer);
    uint32_t write_count = delta < 0 ? frames - (uint32_t)(-delta) : frames;
    rc = write_frames(out, peer, data, write_count, deadline);
    if (rc < 0) return timed_write_fault(out, rc, "write", arrived, due);
    if (delta > 0) {
      if (out->width > 32) return -EINVAL;
      uint32_t insert = (uint32_t)delta;
      uint8_t pad[ALSA_RATE_MAX_STEP_FRAMES * 32];
      const uint8_t *last = data + (size_t)(frames - 1) * out->width;
      for (uint32_t i = 0; i < insert; i++) {
        memcpy(pad + (size_t)i * out->width, last, out->width);
      }
      rc = write_frames(out, peer, pad, insert, deadline);
      if (rc < 0) return timed_write_fault(out, rc, "write", arrived, due);
    }
    rc = read_timing(out, &boundary, &trigger);
    if (rc < 0) return timed_write_fault(out, rc, "after_write", arrived, due);
    rc = check_peer(peer, deadline, 0);
    if (rc < 0) return rc;
    out->last_write_ns = raw_now();
    out->last_write_position_ns = out->last_timestamp_ns;
    out->last_write_delay = out->last_delay;
    return 0;
  }

  uint64_t raw = raw_now();
  if (!raw || due <= raw || due - raw > UINT64_C(700000000) ||
      frames > out->buffer - out->primed) return -ETIME;
  if (!out->primed) out->first_due_ns = due;
  boundary = out->first_due_ns + (uint64_t)out->primed * NS_PER_SEC / out->rate;
  int rc = check_boundary(out, boundary, due);
  if (rc < 0) return rc;
  rc = write_frames(out, peer, data, frames, deadline);
  if (rc < 0) return rc;
  if (snd_pcm_state(out->pcm) != SND_PCM_STATE_PREPARED) return -EBADFD;
  out->primed += frames;
  return 0;
}

void alsa_output_note_reply(struct alsa_output *out) {
  if (out->timed && out->started) out->last_reply_ns = raw_now();
}

int alsa_output_release(struct alsa_output *out, int peer) {
  if (!out->pcm) return -EBADFD;
  int64_t now = monotonic_ms();
  if (now < 0) return -EIO;
  int64_t deadline = now + OPERATION_MS;
  int rc = check_peer(peer, deadline, 0);
  if (rc < 0) return rc;
  if (out->timed && out->primed && !out->started) {
    rc = wait_for_start(out, peer, 1);
    if (rc < 0) return rc;
  }
  rc = snd_pcm_drain(out->pcm);
  while (rc == -EAGAIN || rc == -EINTR) {
    rc = check_peer(peer, deadline, 10);
    if (rc < 0) return rc;
    if (snd_pcm_state(out->pcm) == SND_PCM_STATE_SETUP) break;
    rc = snd_pcm_drain(out->pcm);
  }
  if (rc < 0) return rc;
  if (snd_pcm_state(out->pcm) != SND_PCM_STATE_SETUP) return -EIO;
  rc = check_peer(peer, deadline, 0);
  if (rc < 0) return rc;
  rc = snd_pcm_close(out->pcm);
  out->pcm = NULL;
  if (rc < 0) return rc;
  rc = check_peer(peer, deadline, 0);
  if (rc == 0 && out->timed) {
    fprintf(stderr, "PCM_ALSA_TIMING start_late_ns=%" PRIu64 " observations=%" PRIu64
            " max_boundary_error_ns=%" PRIu64 " last_delay_frames=%" PRIu64
            " primed_frames=%" PRIu32 " dropped_frames=%" PRIu64
            " inserted_frames=%" PRIu64 "\n",
            out->start_late_ns, out->samples, out->max_boundary_error_ns,
            out->last_delay, out->primed, out->rate_control.dropped_frames,
            out->rate_control.inserted_frames);
  }
  return rc;
}

void alsa_output_close(struct alsa_output *out) {
  if (out->pcm) {
    snd_pcm_drop(out->pcm);
    snd_pcm_close(out->pcm);
    out->pcm = NULL;
  }
  if (out->config) snd_config_delete(out->config);
}
