/* Independent PCM protocol fixture: no audio/device/vendor API. Consumes
 * bounded samples and releases its null output. Not hardware drain evidence. */
#define _GNU_SOURCE
#include <errno.h>
#include <inttypes.h>
#include <poll.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>
#ifdef PCM_DEVICE_ALSA
#include "device_alsa.h"
#endif
#define HEADER 64u
#define TIMED_HEADER 80u
#define NS_PER_SEC UINT64_C(1000000000)
#define MAX_LEAD_NS UINT64_C(750000000)
#define MAX_LATE_NS (2 * NS_PER_SEC)
#define MAX_DATA 65536u
static uint16_t u16(const uint8_t *p){return (uint16_t)(p[0]|(uint16_t)p[1]<<8);}
static uint32_t u32(const uint8_t *p){return (uint32_t)u16(p)|(uint32_t)u16(p+2)<<16;}
static uint64_t u64(const uint8_t *p){return (uint64_t)u32(p)|(uint64_t)u32(p+4)<<32;}
static void put16(uint8_t *p,uint16_t v){p[0]=(uint8_t)v;p[1]=(uint8_t)(v>>8);}
static int read_exact(int fd,uint8_t *p,size_t size){
  size_t initial=size;
  while(size){ssize_t n=recv(fd,p,size,0);if(n==0)return size==initial?1:-2;if(n<0){if(errno==EINTR)continue;return -1;}p+=(size_t)n;size-=(size_t)n;}return 0;
}
static int write_exact(int fd,const uint8_t *p,size_t size){
  while(size){ssize_t n=send(fd,p,size,MSG_NOSIGNAL);if(n<0&&errno==EINTR)continue;if(n<=0)return -1;p+=(size_t)n;size-=(size_t)n;}return 0;
}
static uint32_t frame_bytes(const uint8_t *h){
  uint32_t rate=u32(h+40);uint16_t channels=u16(h+44),encoding=u16(h+46);
  if(channels<1||channels>8||encoding<1||encoding>3)return 0;
  switch(rate){case 8000:case 16000:case 22050:case 32000:case 44100:case 48000:case 88200:case 96000:case 176400:case 192000:break;default:return 0;}
  return channels*(uint32_t)(encoding+1);
}
#define MARKERS 3
#define MARKER_RUN 4

struct marker {
  uint64_t due, observed;
  unsigned run;
};

struct schedule {
  uint16_t clock;
  struct marker markers[MARKERS];
  uint64_t tail, packets, timed_frames, waited_packets, max_wait_ns, max_late_ns, late_over_1ms;
};

static int read_clock(uint16_t clock, uint64_t *now) {
  struct timespec ts;
  clockid_t id = clock == 1 ? CLOCK_MONOTONIC_RAW : CLOCK_MONOTONIC;
  if (clock_gettime(id, &ts) != 0 || ts.tv_sec < 0) return -1;
  *now = (uint64_t)ts.tv_sec * NS_PER_SEC + (uint64_t)ts.tv_nsec;
  return 0;
}

/* Relative waits can be used even when the requested clock cannot be used
 * with clock_nanosleep. Re-read that exact clock before accepting the batch.
 * A connected stream permits one request at a time, so any readability
 * (including EOF) while waiting retires this output without a receipt. */
static int wait_until(int fd, uint16_t clock, uint64_t due, uint64_t *lead, uint64_t *late) {
  uint64_t now;
  if (read_clock(clock, &now) != 0) return -1;
  *lead = due > now ? due - now : 0;
  if (*lead > MAX_LEAD_NS) return -1;
  struct pollfd peer = { .fd = fd, .events = POLLIN };
  while (now < due) {
    uint64_t left = due - now;
    if (left > MAX_LEAD_NS) return -1;
    struct timespec interval = { .tv_sec = 0, .tv_nsec = (long)left };
    int rc = ppoll(&peer, 1, &interval, NULL);
    if (rc > 0 || (rc < 0 && errno != EINTR)) return -1;
    if (read_clock(clock, &now) != 0) return -1;
  }
  *late = now - due;
  return *late <= MAX_LATE_NS ? 0 : -1;
}

static void trace_batch(struct schedule *s, const uint8_t *data, uint32_t frames,
                        uint32_t rate, uint64_t due, uint64_t late) {
  for (uint32_t i = 0; i < frames; i++, data += 4) {
    for (unsigned id = 0; id < MARKERS; id++) {
      struct marker *m = &s->markers[id];
      if (m->run == MARKER_RUN) continue;
      const uint16_t left = (uint16_t)(30101 + 101 * id);
      const uint16_t right = (uint16_t)(-30203 - 103 * (int)id);
      if (u16(data) != left || u16(data + 2) != right) {
        m->run = 0;
      } else {
        if (m->run++ == 0) {
          m->due = due + (uint64_t)i * NS_PER_SEC / rate;
          m->observed = m->due + late;
        }
      }
    }
  }
}

static int schedule_batch(struct schedule *s, int fd, uint16_t clock, uint64_t due,
                          uint32_t rate, uint32_t frames, const uint8_t *trace) {
  if (!clock) return 0;
  if (s->clock && s->clock != clock) return -1;
  uint64_t length = ((uint64_t)frames * NS_PER_SEC + rate - 1) / rate;
  if (UINT64_MAX - due < length) return -1;
  uint64_t lead, late;
  if (wait_until(fd, clock, due, &lead, &late) != 0) return -1;
  if (trace) trace_batch(s, trace, frames, rate, due, late);
  s->clock = clock;
  if (due + length > s->tail) s->tail = due + length;
  s->packets++;
  s->timed_frames += frames;
  if (lead) s->waited_packets++;
  if (lead > s->max_wait_ns) s->max_wait_ns = lead;
  if (late > s->max_late_ns) s->max_late_ns = late;
  if (late > UINT64_C(1000000)) s->late_over_1ms++;
  return 0;
}

static int schedule_release(const struct schedule *s, int fd) {
  uint64_t lead = 0, late = 0;
  if (s->clock && wait_until(fd, s->clock, s->tail, &lead, &late) != 0) return -1;
  fprintf(stderr, "PCM_TIMING clock=%u packets=%" PRIu64 " frames=%" PRIu64
          " waited=%" PRIu64 " max_wait_ns=%" PRIu64 " max_late_ns=%" PRIu64
          " late_over_1ms=%" PRIu64 " tail_wait_ns=%" PRIu64 "\n",
          (unsigned)s->clock, s->packets, s->timed_frames, s->waited_packets,
          s->max_wait_ns, s->max_late_ns, s->late_over_1ms, lead);
  return 0;
}

static int serve(int fd,const char *mode,void *device){
  (void)device;
  const int trace = strcmp(mode, "group_trace") == 0;
  const int scheduled = trace || !strcmp(mode, "scheduled") || !strcmp(mode, "device_timed");
  const size_t header = scheduled ? TIMED_HEADER : HEADER;
  uint8_t h[TIMED_HEADER],body[MAX_DATA],instance[16]={0},format[8]={0};
  struct schedule timing = {0};
  uint64_t last_sequence=0,generation=0,frames=0,hash=UINT64_C(14695981039346656037);
  int bound=0,active=0;
  for(;;){
#ifdef PCM_DEVICE_ALSA
    int timing_rc = alsa_output_wait(device, fd);
    if (timing_rc < 0) {
      fprintf(stderr, "PCM_DEVICE trigger: %s\n", snd_strerror(timing_rc));
      return 10;
    }
#endif
    int rc=read_exact(fd,h,HEADER);if(rc==1)return 0;if(rc!=0)return 2;
    uint16_t op=u16(h+6);uint64_t sequence=u64(h+8),next_generation=u64(h+16);
    uint64_t first=u64(h+48);uint32_t count=u32(h+56),bytes=u32(h+60),width=frame_bytes(h);
    if(memcmp(h,"PCM1",4)||u16(h+4)!=(scheduled ? 2 : 1)||op<1||op>4||!sequence||sequence<=last_sequence||bytes>MAX_DATA)return 3;
    uint16_t clock = 0;
    uint64_t due = 0;
    if (scheduled) {
      if (read_exact(fd, h + HEADER, TIMED_HEADER - HEADER) != 0) return 2;
      clock = u16(h + 64);
      due = u64(h + 72);
      if (u16(h + 66) || u32(h + 68) || clock > 2 ||
          ((clock == 0) != (due == 0)) || (clock && op != 3)) return 3;
    }
    if(op==3){if(!width||!count||count>4096||(uint64_t)count*width!=bytes)return 3;}
    else if(bytes||count)return 3;
    if(bytes&&read_exact(fd,body,bytes)!=0)return 2;
    if(!bound){memcpy(instance,h+24,16);bound=1;}
    uint16_t effect=4;
    if(memcmp(instance,h+24,16)==0){
      if(op==1){
        if(first||memcmp(h+40,(uint8_t[8]){0},8))return 3;
        effect=active?5:2;
#ifdef PCM_DEVICE_ALSA
        if (!active && alsa_output_idle(device) < 0) effect=5;
#endif
      }else if(op==2){
        if(!width||first||!next_generation)return 3;
        if (trace && (u32(h + 40) != 44100 || u16(h + 44) != 2 || u16(h + 46) != 1)) return 3;
        if(!active&&next_generation>generation){
#ifdef PCM_DEVICE_ALSA
          if (alsa_output_open(device, u32(h + 40), u16(h + 44), u16(h + 46)) < 0) return 10;
#endif
          active=1;generation=next_generation;frames=0;hash=UINT64_C(14695981039346656037);timing=(struct schedule){0};memcpy(format,h+40,8);effect=1;}
      }else if(active&&next_generation==generation&&memcmp(format,h+40,8)==0&&first==frames){
        if(op==3){
          if(UINT64_MAX-frames<count)return 3;
          if (!device && scheduled && schedule_batch(&timing, fd, clock, due, u32(h + 40), count, trace ? body : NULL) != 0) return 9;
#ifdef PCM_DEVICE_ALSA
          int write_rc = alsa_output_write(device, fd, body, count, clock, due);
          if (write_rc < 0) {
            fprintf(stderr, "PCM_DEVICE write: %s\n", snd_strerror(write_rc));
            return 10;
          }
#endif
          for(uint32_t i=0;i<bytes;i++){hash^=body[i];hash*=UINT64_C(1099511628211);}
          frames+=count;effect=1;
          if(strcmp(mode,"exit_after_write")==0)return 7;
          if(strcmp(mode,"truncate_reply")==0){memcpy(h,"PCMR",4);(void)write_exact(fd,h,31);return 8;}
        }else if(op==4){
          if(strcmp(mode,"reject_release")==0)effect=5;
          else{
            if (!device && scheduled && schedule_release(&timing, fd) != 0) return 9;
#ifdef PCM_DEVICE_ALSA
            if (alsa_output_release(device, fd) < 0) return 10;
            const char *receipt = "PCM_DEVICE";
#else
            const char *receipt = "PCM_FIXTURE";
#endif
            active=0;effect=3;fprintf(stderr,"%s frames=%" PRIu64 " hash=%016" PRIx64 " released=1\n",receipt,frames,hash);
            if (trace) {
              for (unsigned id = 0; id < MARKERS; id++) {
                struct marker m = timing.markers[id];
                if (m.run == MARKER_RUN)
                  fprintf(stderr, "PCM_MARKER id=%u due=%" PRIu64 " observed=%" PRIu64 "\n", id, m.due, m.observed);
              }
            }
          }
        }
      }
    }
    last_sequence=sequence;memcpy(h,"PCMR",4);put16(h+60,effect);put16(h+62,0);
    if(write_exact(fd,h,header)!=0)return 2;
#ifdef PCM_DEVICE_ALSA
    if (op == 3 && effect == 1) alsa_output_note_reply(device);
#endif
  }
}
int main(int argc,char **argv){
#ifdef PCM_DEVICE_ALSA
  int timed_mode = 0;
  if (argc == 4) {
    if (!strcmp(argv[3], "timed")) timed_mode = 1;
    else if (!strcmp(argv[3], "timed_uncorrected")) timed_mode = 2;
    else return 64;
  } else if (argc != 3) {
    return 64;
  }
  const char *mode = timed_mode ? "device_timed" : "normal";
#else
  if(argc<2||argc>3)return 64;
  const char *mode=argc==3?argv[2]:"normal";
  if (!strcmp(mode, "device_timed")) return 64;
#endif
  if(strcmp(mode,"normal")&&strcmp(mode,"exit_after_write")&&strcmp(mode,"reject_release")&&strcmp(mode,"truncate_reply")&&strcmp(mode,"scheduled")&&strcmp(mode,"group_trace")&&strcmp(mode,"device_timed"))return 64;
  struct sockaddr_un address;memset(&address,0,sizeof(address));address.sun_family=AF_UNIX;
  if(strlen(argv[1])>=sizeof(address.sun_path))return 64;
  memcpy(address.sun_path,argv[1],strlen(argv[1])+1);
  int fd=socket(AF_UNIX,SOCK_STREAM,0);if(fd<0)return 70;
  if(connect(fd,(const struct sockaddr *)&address,sizeof(address))!=0){close(fd);return 71;}
#ifdef PCM_DEVICE_ALSA
  struct alsa_output device = {0};
  int rc = alsa_output_init(&device, argv[2], timed_mode) < 0 ? 64 : serve(fd, mode, &device);
  alsa_output_close(&device);
#else
  int rc=serve(fd,mode,NULL);
#endif
  close(fd);
  return rc;
}
