"""Private loopback-only receiver+sender run; raw logs stay in the private result."""
from pathlib import Path
import asyncio,hashlib,json,os,signal,socket,struct,subprocess,time,wave
from ipaddress import IPv4Address
import pyatv
from pyatv.conf import AppleTV,ManualService
from pyatv.const import Protocol
from pyatv.settings import AirPlayVersion
from pyatv.storage.memory_storage import MemoryStorage

external_ptp=os.environ.get('NATIVE_AP2_PTP')=='1'
group=os.environ.get('NATIVE_PTP_GROUP')=='1'
secondary=group and os.environ.get('NATIVE_PTP_SECONDARY')=='1'
if external_ptp:
    from ptp_lab import validate_network
    validate_network('192.0.2.4' if secondary else '192.0.2.2')
else:
    assert sorted(name for _,name in socket.if_nameindex())==['lo']
root=Path('/tmp/sps-native');root.mkdir(mode=0o700,exist_ok=True)
Path('/run/dbus').mkdir(parents=True,exist_ok=True);Path('/run/avahi-daemon').mkdir(parents=True,exist_ok=True)
audio=root/'synthetic.wav'
with wave.open(str(audio),'wb') as file:
    file.setnchannels(2);file.setsampwidth(2);file.setframerate(44100)
    file.writeframes(b''.join(struct.pack('<hh',(i%251-125)*128,((i*7)%251-125)*64) for i in range(44100*2)))

async def send():
    config=AppleTV(IPv4Address('127.0.0.1'),'Native Isolated Media')
    config.add_service(ManualService('native-lab',Protocol.RAOP,5000,{'cn':'0','et':'0','ch':'2','ss':'16','sr':'44100','tp':'UDP','am':'ShairportSync'}))
    storage=MemoryStorage();settings=await storage.get_settings(config);settings.protocols.raop.protocol_version=AirPlayVersion.V1
    device=await pyatv.connect(config,asyncio.get_running_loop(),protocol=Protocol.RAOP,storage=storage)
    try:await asyncio.wait_for(device.stream.stream_file(str(audio)),30)
    finally:
        tasks=device.close()
        if tasks:await asyncio.gather(*tasks,return_exceptions=True)

record={'scope':'pyatv0.18 AirPlay Classic into AP2-capable pinned receiver; private native backend and C null output','airplay2_interoperability_verified':False,'speaker_contact':False,'audio_device_opened':False,'logs':{}}
qemu=['/usr/bin/qemu-arm','-cpu','cortex-a9']
legacy_timing=os.environ.get('NATIVE_NQPTP_GLIBC227')=='1'
timing_args=[*qemu,'/opt/native/bin/nqptp']
if legacy_timing:
    lib=Path('/tmp/nqptp-abi/sysroot/usr/arm-linux-gnueabihf/lib')
    timing_args=[*qemu,str(lib/'ld-linux-armhf.so.3'),'--inhibit-cache','--library-path',str(lib),
                 '/tmp/nqptp-abi/nqptp']
    record['timing_abi']='glibc_2.27'

processes=[];paths={};probe=None
try:
    avahi='/inputs/avahi-ptp.conf' if external_ptp else '/opt/lab/avahi.conf'
    if secondary:avahi='/inputs/avahi-ptp-peer.conf'
    for name,args in [('dbus',['dbus-daemon','--session','--address=unix:path=/run/dbus/system_bus_socket','--nofork','--nopidfile']),('avahi',['avahi-daemon','--no-drop-root','--no-chroot','--no-rlimits','-f',avahi]),('nqptp',[*timing_args,'-v'])]:
        path=root/(name+'.log');handle=path.open('w');p=subprocess.Popen(args,stdin=subprocess.DEVNULL,stdout=handle,stderr=subprocess.STDOUT);processes.append((name,p,handle));paths[name]=path;time.sleep(.4)
        if p.poll() is not None:raise RuntimeError(name+' failed startup')
    smi=Path('/dev/shm/nqptp-native-media')
    deadline=time.monotonic()+5
    # The pinned daemon creates the named SMI on the first client message.
    # Pre-create it with Shairport's loopback startup probe so Shairport cannot
    # map the new region before NQPTP has written its version.
    with socket.socket(socket.AF_INET,socket.SOCK_DGRAM) as control:
        while True:
            try:
                with smi.open('rb') as file:
                    version=file.read(2)
            except FileNotFoundError:
                version=b''
            if version==b'\x0b\x00':
                if legacy_timing:
                    record['timing_smi']=11
                break
            if (len(version)==2 and version!=b'\0\0') or p.poll() is not None or time.monotonic()>=deadline:
                raise RuntimeError('NQPTP SMI 11 did not initialize')
            if not version:
                control.sendto(b'/nqptp-native-media T\0',('127.0.0.1',9000))
            time.sleep(.05)
    probe_log=root/'probe.stderr';probe_error=probe_log.open('w');paths['probe_stderr']=probe_log
    managed=os.environ.get('NATIVE_MANAGED_STOP')=='1';death=os.environ.get('NATIVE_RECEIVER_DEATH')=='1'
    if external_ptp:
        record['scope']='external AirPlay 2 PTP sender lab, isolated receiver and C null output'
    if managed and death:raise RuntimeError('managed stop and receiver death are exclusive')
    record['scenario']='receiver_death' if death else ('managed_stop' if managed else 'normal')
    args=['/usr/bin/qemu-arm','-cpu','cortex-a9','/inputs/airplayprobe']
    if os.environ.get('NATIVE_SHAIRPORT_GLIBC227')=='1':
        args+=['-glibc227-receiver']
        record['receiver_abi']='glibc_2.27'
    if external_ptp:args+=['-ptp-lab']
    if os.environ.get('NATIVE_SCHEDULED_OUTPUT')=='1':args+=['-scheduled-output']
    if os.environ.get('NATIVE_STARTUP_SILENCE')=='1':args+=['-startup-silence']
    if group:args+=['-group-trace']
    if os.environ.get('NATIVE_ALSA_FILE')=='1':
        if Path('/dev/snd').exists():raise RuntimeError('ALSA file test requires no device mounts')
        args+=['-alsa-file']
    if managed:args+=['-stop-after-frames','22050']
    if death:args+=['-crash-after-frames','22050']
    probe=subprocess.Popen(args,stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=probe_error,text=True)
    deadline=time.monotonic()+40
    while not (root/'ready.json').exists():
        if probe.poll() is not None:
            output=probe.stdout.read();record['probe_output_before_ready']=output;raise RuntimeError('native Go probe failed before ready')
        if time.monotonic()>deadline:raise RuntimeError('native receiver readiness timeout')
        time.sleep(.1)
    if external_ptp:
        from ptp_lab import observe_clock
        record['ptp_clock']=observe_clock(probe,Path('/dev/shm/nqptp-native-media'))
    else:
        try:asyncio.run(send());record['sender_completed']=True
        except Exception as error:
            record['sender_error_type']=type(error).__name__
            if not (managed or death):raise
    stdout,_=probe.communicate(timeout=20);record['probe']=json.loads(stdout);record['probe_exit']=probe.returncode
    if probe.returncode:raise RuntimeError('native media probe failed')
finally:
    if probe is not None and probe.poll() is None:
        probe.terminate()
        try:probe.wait(timeout=5)
        except subprocess.TimeoutExpired:probe.kill();probe.wait(timeout=3)
    for name,p,handle in reversed(processes):
        forced=False
        if p.poll() is None:
            p.send_signal(signal.SIGTERM)
            try:p.wait(timeout=5)
            except subprocess.TimeoutExpired:forced=True;p.kill();p.wait(timeout=3)
        handle.close();record.setdefault('dependency_stops',{})[name]={'exit_code':p.returncode,'forced':forced}
    if 'probe_error' in locals():probe_error.close()
    paths['receiver']=root/'private-receiver.log'
    record['logs']={name:path.read_text(errors='replace')[-16000:] for name,path in paths.items() if path.exists()}
    print(json.dumps(record,indent=2),flush=True)
