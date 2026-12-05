/* Independent capture peer for the disposable kernel ALSA loopback lab. */
#define _POSIX_C_SOURCE 200809L
#include <alsa/asoundlib.h>
#include <alloca.h>
#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <time.h>
#include <inttypes.h>

#define FRAMES 12288
#define RATE 44100u
#define PERIOD 512u
#define MARKERS 3u
#define NS_PER_SEC UINT64_C(1000000000)

struct marker {
  unsigned run, frame;
  uint64_t raw, timestamp_age;
};

static uint64_t clock_ns(const struct timespec *stamp) {
  return (uint64_t)stamp->tv_sec * NS_PER_SEC + (uint64_t)stamp->tv_nsec;
}

static int capture_timing(snd_pcm_t *pcm) {
  snd_pcm_sw_params_t *sw;
  snd_pcm_sw_params_alloca(&sw);
  int rc;
  if ((rc = snd_pcm_sw_params_current(pcm, sw)) < 0 ||
      (rc = snd_pcm_sw_params_set_tstamp_mode(pcm, sw, SND_PCM_TSTAMP_ENABLE)) < 0 ||
      (rc = snd_pcm_sw_params_set_tstamp_type(pcm, sw, SND_PCM_TSTAMP_TYPE_MONOTONIC_RAW)) < 0)
    return rc;
  return snd_pcm_sw_params(pcm, sw);
}

static void trace_markers(struct marker *markers, const uint8_t *data, unsigned first,
                          unsigned count, unsigned avail, uint64_t stamp, uint64_t age) {
  for (unsigned i = 0; i < count; i++) {
    uint16_t left = (uint16_t)(data[4*i] | (uint16_t)data[4*i+1] << 8);
    uint16_t right = (uint16_t)(data[4*i+2] | (uint16_t)data[4*i+3] << 8);
    for (unsigned id = 0; id < MARKERS; id++) {
      struct marker *m = &markers[id];
      if (m->run == 4) continue;
      if (left != (uint16_t)(30101 + 101*id) || right != (uint16_t)(-30203 - 103*(int)id)) {
        m->run = 0;
        continue;
      }
      if (!m->run) {
        uint64_t buffered_ns = (uint64_t)(avail-i) * NS_PER_SEC / RATE;
        m->raw = stamp > buffered_ns ? stamp-buffered_ns : 0;
        m->frame = first+i;
        m->timestamp_age = age;
      }
      if (++m->run == 4)
        fprintf(stderr, "CAPTURE_MARKER id=%u frame=%u raw=%" PRIu64 " timestamp_age_ns=%" PRIu64 "\n",
                id, m->frame, m->raw, m->timestamp_age);
    }
  }
}

static int capture(unsigned limit, int trace) {
  static const char config[] = "pcm.capture { type hw card 0 device 1 subdevice 0 }";
  snd_config_t *root = NULL;
  snd_input_t *input = NULL;
  snd_pcm_t *pcm = NULL;
  int rc = snd_config_top(&root);
  if (rc < 0) goto done;
  rc = snd_input_buffer_open(&input, config, sizeof(config)-1);
  if (rc < 0) goto done;
  rc = snd_config_load(root, input);
  if (rc < 0) goto done;
  rc = snd_pcm_open_lconf(&pcm, "capture", SND_PCM_STREAM_CAPTURE, SND_PCM_NONBLOCK, root);
  if (rc < 0) goto done;
  snd_pcm_hw_params_t *hw;
  snd_pcm_hw_params_alloca(&hw);
  snd_pcm_uframes_t period = PERIOD, buffer = 8192;
  if ((rc = snd_pcm_hw_params_any(pcm, hw)) < 0 ||
      (rc = snd_pcm_hw_params_set_access(pcm, hw, SND_PCM_ACCESS_RW_INTERLEAVED)) < 0 ||
      (rc = snd_pcm_hw_params_set_format(pcm, hw, SND_PCM_FORMAT_S16_LE)) < 0 ||
      (rc = snd_pcm_hw_params_set_channels(pcm, hw, 2)) < 0 ||
      (rc = snd_pcm_hw_params_set_rate(pcm, hw, RATE, 0)) < 0 ||
      (rc = snd_pcm_hw_params_set_period_size(pcm, hw, period, 0)) < 0 ||
      (rc = snd_pcm_hw_params_set_buffer_size(pcm, hw, buffer)) < 0 ||
      (rc = snd_pcm_hw_params(pcm, hw)) < 0 ||
      (trace && (rc = capture_timing(pcm)) < 0) ||
      (rc = snd_pcm_prepare(pcm)) < 0 ||
      (rc = snd_pcm_start(pcm)) < 0) goto done;
  fputs("CAPTURE_READY\n", stderr);
  uint8_t bytes[PERIOD*4];
  struct marker markers[MARKERS] = {0};
  unsigned frames = 0;
  while (frames < limit) {
    snd_pcm_uframes_t avail = PERIOD;
    uint64_t stamp = 0, age = 0;
    if (trace) {
      snd_htimestamp_t timestamp;
      struct timespec now;
      rc = snd_pcm_htimestamp(pcm, &avail, &timestamp);
      if (rc < 0) goto done;
      if (clock_gettime(CLOCK_MONOTONIC_RAW, &now) < 0 || avail > buffer) {
        rc = -EIO;
        goto done;
      }
      stamp = clock_ns(&timestamp);
      uint64_t observed = clock_ns(&now);
      if (stamp > observed) {
        rc = -EIO;
        goto done;
      }
      age = observed - stamp;
    }
    snd_pcm_sframes_t n = avail ? snd_pcm_readi(pcm, bytes, avail < PERIOD ? avail : PERIOD) : 0;
    if (n == -EAGAIN || n == -EINTR || n == 0) {
      rc = snd_pcm_wait(pcm, 50);
      if (rc < 0 && rc != -EINTR) goto done;
      continue;
    }
    if (n < 0) {
      rc = (int)n;
      goto done;
    }
    if (fwrite(bytes, 4, (size_t)n, stdout) != (size_t)n) {
      rc = -EIO;
      goto done;
    }
    if (trace) trace_markers(markers, bytes, frames, (unsigned)n, (unsigned)avail, stamp, age);
    frames += (unsigned)n;
  }
  rc = fflush(stdout) == 0 ? 0 : -EIO;
done:
  if (pcm) snd_pcm_close(pcm);
  if (input) snd_input_close(input);
  if (root) snd_config_delete(root);
  if (rc < 0) fprintf(stderr, "capture: %s\n", snd_strerror(rc));
  return rc < 0 ? 1 : 0;
}

// This control is specific to the disposable snd-aloop cable.
static int rate_shift(long value) {
  static const char config[] = "ctl.loopback { type hw card 0 }";
  snd_config_t *root = NULL;
  snd_input_t *input = NULL;
  snd_ctl_t *ctl = NULL;
  int rc = snd_config_top(&root);
  if (rc < 0) goto done;
  rc = snd_input_buffer_open(&input, config, sizeof(config)-1);
  if (rc < 0) goto done;
  rc = snd_config_load(root, input);
  if (rc < 0) goto done;
  rc = snd_ctl_open_lconf(&ctl, "loopback", 0, root);
  if (rc < 0) goto done;
  snd_ctl_card_info_t *info;
  snd_ctl_card_info_alloca(&info);
  rc = snd_ctl_card_info(ctl, info);
  if (rc < 0) goto done;
  if (strcmp(snd_ctl_card_info_get_driver(info), "Loopback")) {
    rc = -ENODEV;
    goto done;
  }
  snd_ctl_elem_value_t *element;
  snd_ctl_elem_value_alloca(&element);
  snd_ctl_elem_value_set_interface(element, SND_CTL_ELEM_IFACE_PCM);
  snd_ctl_elem_value_set_name(element, "PCM Rate Shift 100000");
  snd_ctl_elem_value_set_device(element, 1);
  snd_ctl_elem_value_set_subdevice(element, 0);
  snd_ctl_elem_value_set_integer(element, 0, value);
  rc = snd_ctl_elem_write(ctl, element);
  if (rc < 0) goto done;
  rc = snd_ctl_elem_read(ctl, element);
  if (rc < 0) goto done;
  if (snd_ctl_elem_value_get_integer(element, 0) != value) rc = -EIO;
done:
  if (ctl) snd_ctl_close(ctl);
  if (input) snd_input_close(input);
  if (root) snd_config_delete(root);
  if (rc < 0) fprintf(stderr, "loopback rate shift: %s\n", snd_strerror(rc));
  return rc < 0 ? 1 : 0;
}

int main(int argc, char **argv) {
  if (argc == 3 && !strcmp(argv[1], "--rate-shift")) {
    if (!strcmp(argv[2], "99750")) return rate_shift(99750);
    if (!strcmp(argv[2], "100000")) return rate_shift(100000);
    if (!strcmp(argv[2], "100250")) return rate_shift(100250);
    if (!strcmp(argv[2], "101000")) return rate_shift(101000);
    return 64;
  }
  if (argc == 2 && !strcmp(argv[1], "--clock")) {
    struct timespec stamp;
    if (clock_gettime(CLOCK_MONOTONIC_RAW, &stamp) < 0) return 1;
    printf("%" PRIu64 "\n", clock_ns(&stamp));
    return 0;
  }
  if (argc == 2 && (!strcmp(argv[1], "--stream") || !strcmp(argv[1], "--markers"))) {
    if (setvbuf(stdout, NULL, _IONBF, 0) != 0) return 1;
    return capture(RATE * 32u, !strcmp(argv[1], "--markers"));
  }
  if (argc != 1) return 64;
  return capture(FRAMES, 0);
}
