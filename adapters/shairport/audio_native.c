/* Independently authored backend for the pinned Shairport Sync audio interface.
 * Private, bounded IPC only. No audio device, vendor API or clock correction.
 * Wire timing is preserved as evidence; the lab consumer is unscheduled/null. */
#define _GNU_SOURCE
#include "audio.h"
#include "common.h"
#include <errno.h>
#include <limits.h>
#include <inttypes.h>
#include <stdio.h>
#include <pthread.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

#define NATIVE_HEADER 96u
#define NATIVE_PAYLOAD 16384u
enum {N_HELLO=1,N_OPEN=2,N_READY=3,N_AUDIO=4,N_FLUSH=5,N_STOP=6,N_POLL=7};
enum {N_ACCEPTED=1,N_STOP_REQUESTED=2,N_REJECTED=3};
extern int terminate_conn(int connection_number);
static pthread_mutex_t lock=PTHREAD_MUTEX_INITIALIZER;
static _Thread_local uint32_t calling_connection;
static int fd=-1,retired=0,active=0,stop_worker_active=0,stop_requested=0;
static uint32_t owner_connection,rate,channels,encoding,frame_bytes;
static uint64_t sequence,session,frames;
static uint8_t nonce[16];
static pthread_t control_thread;
static int control_started=0,shutdown_requested=0;
static int trace_timing;
static unsigned trace_lines;
static uint64_t trace_last_ack, trace_last_due;

static uint64_t trace_now(void) {
#ifdef CLOCK_MONOTONIC_RAW
  struct timespec stamp;
  if (trace_timing && clock_gettime(CLOCK_MONOTONIC_RAW, &stamp) == 0)
    return (uint64_t)stamp.tv_sec * UINT64_C(1000000000) + (uint64_t)stamp.tv_nsec;
#endif
  return 0;
}

static void trace_batch(uint64_t entered, uint64_t locked, uint64_t sent,
                        uint64_t acknowledged, uint64_t due, uint32_t count, int effect) {
  if (!acknowledged || !entered || !locked || !sent) return;
  const uint64_t slow = UINT64_C(20000000);
  int late = (trace_last_ack && entered >= trace_last_ack && entered - trace_last_ack > slow) ||
             (locked >= entered && locked - entered > slow) ||
             (acknowledged >= sent && acknowledged - sent > slow);
  if (effect != N_ACCEPTED || (late && trace_lines < 48)) {
    fprintf(stderr, "PCM_NATIVE_TIMING due_ns=%" PRIu64 " frames=%" PRIu32
            " entered_ns=%" PRIu64 " locked_ns=%" PRIu64 " sent_ns=%" PRIu64
            " ack_ns=%" PRIu64 " previous_ack_ns=%" PRIu64 " previous_due_ns=%" PRIu64
            " effect=%d\n",
            due, count, entered, locked, sent, acknowledged, trace_last_ack, trace_last_due, effect);
    trace_lines++;
  }
  if (effect == N_ACCEPTED) {
    trace_last_ack = acknowledged;
    trace_last_due = due;
  }
}

void speaker_native_connection(unsigned int connection){calling_connection=connection;}
static uint16_t get16(const uint8_t *p){return (uint16_t)((uint16_t)p[0]|(uint16_t)p[1]<<8);}
static void put16(uint8_t *p,uint16_t v){p[0]=(uint8_t)v;p[1]=(uint8_t)(v>>8);}
static void put32(uint8_t *p,uint32_t v){put16(p,(uint16_t)v);put16(p+2,(uint16_t)(v>>16));}
static void put64(uint8_t *p,uint64_t v){put32(p,(uint32_t)v);put32(p+4,(uint32_t)(v>>32));}
static uint16_t native_clock(void){
#ifdef CLOCK_MONOTONIC_RAW
  return 1;
#else
  return 2;
#endif
}
static void retire(void){retired=1;active=0;if(fd>=0){close(fd);fd=-1;}}
static int transfer(uint8_t *buffer,size_t length,int writing){
  while(length){ssize_t n=writing?send(fd,buffer,length,MSG_NOSIGNAL):recv(fd,buffer,length,0);
    if(n<0&&errno==EINTR)continue;
    if(n<=0)return -1;
    buffer+=(size_t)n;length-=(size_t)n;
  }return 0;
}
static void header(uint8_t *h,uint16_t op,uint32_t count,uint32_t timestamp,uint64_t playtime,uint16_t type){
  memset(h,0,NATIVE_HEADER);memcpy(h,"SPSN",4);put16(h+4,1);put16(h+6,op);put64(h+8,++sequence);
  put64(h+16,session);memcpy(h+24,nonce,16);put32(h+40,rate);put16(h+44,(uint16_t)channels);put16(h+46,(uint16_t)encoding);
  put64(h+48,frames);put32(h+56,count);put32(h+60,count*frame_bytes);put32(h+64,timestamp);
  put16(h+68,type);put16(h+70,native_clock());put64(h+72,playtime);put32(h+80,owner_connection);
}
static int exchange(uint16_t op,const void *data,uint32_t count,uint32_t timestamp,uint64_t playtime,uint16_t type){
  if(retired||fd<0||sequence==UINT64_MAX||count>4096||count*(uint64_t)frame_bytes>NATIVE_PAYLOAD)return -1;
  uint8_t request[NATIVE_HEADER],response[NATIVE_HEADER];header(request,op,count,timestamp,playtime,type);
  if(transfer(request,NATIVE_HEADER,1)||((count!=0)&&transfer((uint8_t *)data,count*frame_bytes,1))||transfer(response,NATIVE_HEADER,0)){retire();return -1;}
  if(memcmp(response,"SPSA",4)){retire();return -1;}
  uint16_t effect=get16(response+84);put16(response+84,0);memcpy(response,"SPSN",4);
  if(memcmp(response,request,NATIVE_HEADER)||effect<N_ACCEPTED||effect>N_REJECTED){retire();return -1;}
  return effect;
}
static void guard_begin(int *previous){pthread_setcancelstate(PTHREAD_CANCEL_DISABLE,previous);pthread_mutex_lock(&lock);}
static void guard_end(int previous){pthread_mutex_unlock(&lock);pthread_setcancelstate(previous,NULL);}
static void *stop_worker(void *arg){
  uint32_t connection=*(uint32_t *)arg;free(arg);(void)terminate_conn((int)connection);
  pthread_mutex_lock(&lock);stop_worker_active=0;pthread_mutex_unlock(&lock);return NULL;
}
static int request_stop(void){
  if(stop_worker_active)return -1;
  uint32_t *connection=malloc(sizeof(*connection));if(connection==NULL)return -1;*connection=owner_connection;
  pthread_t worker;stop_worker_active=1;
  if(pthread_create(&worker,NULL,stop_worker,connection)!=0){stop_worker_active=0;free(connection);return -1;}
  pthread_detach(worker);return 0;
}
static void *control_worker(__attribute__((unused)) void *arg){
  for(;;){
    struct timespec interval={.tv_sec=0,.tv_nsec=100000000};nanosleep(&interval,NULL);
    int previous;guard_begin(&previous);int finished=shutdown_requested;
    if(!finished&&active&&!retired&&!stop_requested){
      int effect=exchange(N_POLL,NULL,0,0,0,0);
      if(effect==N_STOP_REQUESTED){if(request_stop()!=0)retire();else stop_requested=1;}
      else if(effect!=N_ACCEPTED)retire();
    }
    guard_end(previous);if(finished)return NULL;
  }
}
static int supported(unsigned int ch,unsigned int sample_rate,unsigned int format){
  if(ch<1||ch>8)return EINVAL;
  if(format!=SPS_FORMAT_S16_LE&&format!=SPS_FORMAT_S24_3LE&&format!=SPS_FORMAT_S32_LE)return EINVAL;
  switch(sample_rate){case 8000:case 16000:case 22050:case 32000:case 44100:case 48000:case 88200:case 96000:case 176400:case 192000:return 0;default:return EINVAL;}
}
static int init(int argc,__attribute__((unused)) char **argv){
  /* Pinned parse_options returns argc+1 without a backend "--" stanza. */
  if(argc>0||argc< -1||config.cfg==NULL)return EINVAL;
  const char *path=NULL,*identity=getenv("SPEAKER_NATIVE_NONCE");
  const char *trace = getenv("SPEAKER_NATIVE_TRACE_TIMING");
  trace_timing = trace && !strcmp(trace, "1");
  if(!identity||strlen(identity)!=32||!config_lookup_string(config.cfg,"native.socket",&path))return EINVAL;
  struct sockaddr_un address;memset(&address,0,sizeof(address));address.sun_family=AF_UNIX;
  if(strlen(path)>=sizeof(address.sun_path))return EINVAL;
  memcpy(address.sun_path,path,strlen(path)+1);
  for(unsigned int i=0;i<16;i++){unsigned int v=0;for(unsigned int j=0;j<2;j++){char c=identity[2*i+j];if(c>='0'&&c<='9')v=v*16+(unsigned int)(c-'0');else if(c>='a'&&c<='f')v=v*16+(unsigned int)(c-'a'+10);else return EINVAL;}nonce[i]=(uint8_t)v;}
  fd=socket(AF_UNIX,SOCK_STREAM|SOCK_CLOEXEC,0);if(fd<0)return errno;
  struct timeval timeout={.tv_sec=8,.tv_usec=0};
  if(setsockopt(fd,SOL_SOCKET,SO_RCVTIMEO,&timeout,sizeof(timeout))||setsockopt(fd,SOL_SOCKET,SO_SNDTIMEO,&timeout,sizeof(timeout))||connect(fd,(const struct sockaddr *)&address,sizeof(address))){int error=errno;retire();return error;}
  config.audio_backend_buffer_desired_length=0.10;config.audio_backend_latency_offset=0;
  parse_audio_options("native",(1<<SPS_FORMAT_S16_LE)|(1<<SPS_FORMAT_S24_3LE)|(1<<SPS_FORMAT_S32_LE),(1<<SPS_RATE_44100)|(1<<SPS_RATE_48000),(1<<2));
  int previous;guard_begin(&previous);int effect=exchange(N_HELLO,NULL,0,0,0,0);guard_end(previous);
  if(effect!=N_ACCEPTED)return EIO;
  if(pthread_create(&control_thread,NULL,control_worker,NULL)!=0){retire();return EIO;}control_started=1;return 0;
}
static void stop(void){
  int previous;guard_begin(&previous);
  if(active&&calling_connection==owner_connection){active=0;if(exchange(N_STOP,NULL,0,0,0,0)!=N_ACCEPTED)retire();}
  guard_end(previous);
}
static void deinit(void){int previous;guard_begin(&previous);shutdown_requested=1;retire();guard_end(previous);if(control_started){pthread_join(control_thread,NULL);control_started=0;}}
static int32_t get_configuration(unsigned int ch,unsigned int sample_rate,unsigned int format){return search_for_suitable_configuration(ch,sample_rate,format,supported);}
static int configure(int32_t encoded,char **channel_map){
  unsigned int ch=CHANNELS_FROM_ENCODED_FORMAT((uint32_t)encoded),sample_rate=RATE_FROM_ENCODED_FORMAT((uint32_t)encoded),format=FORMAT_FROM_ENCODED_FORMAT((uint32_t)encoded);
  if(channel_map!=NULL)*channel_map=NULL;
  if(!calling_connection||calling_connection>(uint32_t)INT_MAX||supported(ch,sample_rate,format))return EINVAL;
  uint32_t next_encoding=format==SPS_FORMAT_S16_LE?1:(format==SPS_FORMAT_S24_3LE?2:3);
  int previous;guard_begin(&previous);int result=EIO;
  if(retired)goto done;
  if(active){
    if(owner_connection!=calling_connection){result=EBUSY;goto done;}
    if(rate==sample_rate&&channels==ch&&encoding==next_encoding){result=0;goto done;}
    active=0;if(exchange(N_STOP,NULL,0,0,0,0)!=N_ACCEPTED)goto failed;
  }
  if(session==UINT64_MAX)goto failed;
  trace_last_ack = trace_last_due = 0;
  trace_lines = 0;
  session++;frames=0;stop_requested=0;owner_connection=calling_connection;rate=sample_rate;channels=ch;encoding=next_encoding;frame_bytes=ch*(next_encoding+1);
  if(exchange(N_OPEN,NULL,0,0,0,0)!=N_ACCEPTED||exchange(N_READY,NULL,0,0,0,0)!=N_ACCEPTED)goto failed;
  active=1;result=0;goto done;
failed:retire();
done:guard_end(previous);return result;
}
static int play(void *buffer,int count,int sample_type,uint32_t timestamp,uint64_t playtime){
  if(count<=0)return count==0?0:EINVAL;
  if(buffer==NULL||(sample_type!=play_samples_are_timed&&sample_type!=play_samples_are_untimed))return EINVAL;
  uint64_t entered = sample_type == play_samples_are_timed ? trace_now() : 0;
  int previous;guard_begin(&previous);int result=EIO;
  uint64_t locked = entered ? trace_now() : 0;
  if(!active||retired||calling_connection!=owner_connection)goto done;
  if(stop_requested){result=0;goto done;}
  if((sample_type==play_samples_are_timed&&playtime==0)||(sample_type==play_samples_are_untimed&&(timestamp!=0||playtime!=0)))goto failed;
  uint32_t sent=0;while(sent<(uint32_t)count){
    uint32_t batch=(uint32_t)count-sent,maximum=NATIVE_PAYLOAD/frame_bytes;if(maximum>4096)maximum=4096;if(batch>maximum)batch=maximum;
    if(UINT64_MAX-frames<batch)goto failed;
    uint64_t offset=(uint64_t)sent*UINT64_C(1000000000)/rate;if(sample_type==play_samples_are_timed&&UINT64_MAX-playtime<offset)goto failed;
    uint64_t due = sample_type == play_samples_are_timed ? playtime + offset : 0;
    uint64_t request = entered ? trace_now() : 0;
    int effect=exchange(N_AUDIO,(uint8_t *)buffer+(size_t)sent*frame_bytes,batch,sample_type==play_samples_are_timed?timestamp+sent:0,due,(uint16_t)sample_type);
    if (request) trace_batch(entered, locked, request, trace_now(), due, batch, effect);
    if(effect==N_STOP_REQUESTED){if(request_stop()!=0)goto failed;stop_requested=1;result=0;goto done;}
    if(effect!=N_ACCEPTED)goto failed;
    frames+=batch;sent+=batch;
  }
  result=0;goto done;
failed:retire();
done:guard_end(previous);return result;
}
static void flush(void){int previous;guard_begin(&previous);if(active&&calling_connection==owner_connection&&exchange(N_FLUSH,NULL,0,0,0,0)!=N_ACCEPTED)retire();guard_end(previous);}
static int is_running(void){int previous;guard_begin(&previous);int result=retired?EIO:0;guard_end(previous);return result;}

audio_output audio_native={.name="native",.help=NULL,.init=init,.deinit=deinit,.prepare=NULL,.get_configuration=get_configuration,.configure=configure,.play=play,.stop=stop,.is_running=is_running,.flush=flush,.delay=NULL,.stats=NULL,.volume=NULL,.parameters=NULL,.mute=NULL};
