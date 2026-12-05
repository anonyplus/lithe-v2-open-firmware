"""Trusted upstream startup/RTSP/stop probe inside a network-none container only."""
from pathlib import Path
import hashlib,json,os,signal,socket,subprocess,time

ROOT=Path('/opt/native/bin')
QEMU=['/usr/bin/qemu-arm','-cpu','cortex-a9']
record={'scope':'open-source ARM receiver startup and local RTSP only; dummy audio',
        'speaker_contact':False,'audio_played':False,'apple_sender_interoperability_verified':False,
        'physical_timing_verified':False,'network_interfaces':sorted(name for _,name in socket.if_nameindex())}
if record['network_interfaces']!=['lo']:
    raise SystemExit('This probe requires an isolated network-none container')

def command(args):
    return subprocess.check_output(args,stderr=subprocess.STDOUT,text=True,timeout=15).strip()

def listening(port):
    try:
        with socket.create_connection(('127.0.0.1',port),timeout=.3):return True
    except OSError:return False

processes=[]
logs={}
try:
    Path('/run/dbus').mkdir(parents=True,exist_ok=True)
    Path('/run/avahi-daemon').mkdir(parents=True,exist_ok=True)
    for binary in ('nqptp','shairport-sync'):
        path=ROOT/binary
        record[binary]={'sha256':hashlib.sha256(path.read_bytes()).hexdigest(),
                        'version':command([*QEMU,str(path),'-V']),
                        'file':command(['file',str(path)])}
    assert 'AirPlay' in record['shairport-sync']['version'] or 'Airplay' in record['shairport-sync']['version']
    for name,args in [
        ('dbus',['dbus-daemon','--session','--address=unix:path=/run/dbus/system_bus_socket','--nofork','--nopidfile']),
        ('avahi',['avahi-daemon','--no-drop-root','--no-chroot','--no-rlimits','--debug','-f','/opt/lab/avahi.conf'])]:
        path=Path('/tmp')/(name+'.log');handle=path.open('w')
        p=subprocess.Popen(args,stdin=subprocess.DEVNULL,stdout=handle,stderr=subprocess.STDOUT)
        processes.append((name,p,handle));logs[name]=path
        time.sleep(.5)
        if p.poll() is not None:raise RuntimeError(name+' exited during startup')
    probe=subprocess.run([*QEMU,'/inputs/receiverprobe'],stdin=subprocess.DEVNULL,
                         capture_output=True,text=True,timeout=45)
    record['supervisor_probe']=json.loads(probe.stdout)
    record['sockets_after_receiver_stop']=command(['ss','-lntup'])
    if probe.returncode!=0:raise RuntimeError('supervised upstream probe failed')

finally:
    stopped={}
    for name,p,handle in reversed(processes):
        forced=False
        if p.poll() is None:
            p.send_signal(signal.SIGTERM)
            try:p.wait(timeout=5)
            except subprocess.TimeoutExpired:forced=True;p.kill();p.wait(timeout=3)
        handle.close()
        stopped[name]={'exit_code':p.returncode,'forced':forced}
    record['stopped']=stopped
    record['logs']={name:path.read_text(errors='replace')[-12000:] for name,path in logs.items()}
    for path in Path('/tmp').glob('*-supervisor.log'):
        record['logs'][path.stem]=path.read_text(errors='replace')[-12000:]
    print(json.dumps(record,indent=2),flush=True)
