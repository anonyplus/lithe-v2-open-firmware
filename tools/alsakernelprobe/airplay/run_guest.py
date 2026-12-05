from pathlib import Path
import gzip
import hashlib
import json
import stat
import subprocess
import sys

stage=Path(sys.argv[1]).resolve()
scenario=sys.argv[2] if len(sys.argv)==3 else "natural"
if len(sys.argv)>3 or scenario not in {"natural","managed","crash","group","group-dynamic"}:
    raise SystemExit("unknown guest scenario")
group = scenario in {"group", "group-dynamic"}
packages=json.loads((stage/"guest-inputs.json").read_text())
kernel,user=stage/"kernel",stage/"user"
for name,extract in ((next(k for k in packages if k.startswith("linux-image")),kernel),("busybox-static",user)):
    path=stage/packages[name]["file"]
    assert hashlib.sha256(path.read_bytes()).hexdigest()==packages[name]["sha256"]
    subprocess.run(["dpkg-deb","-x",path,extract],check=True,timeout=25)
image=next((kernel/"boot").glob("vmlinuz-*"))
image.chmod(0o644)
bb=next(p for p in user.rglob("busybox") if p.is_file())
guest=stage/"guest"
guest.mkdir()
subprocess.run(["tar","--no-same-owner","-xf",stage/"guest.tar","-C",guest],check=True,timeout=10)
archive={p.relative_to(guest).as_posix():(p.read_bytes() if p.is_file() else b"",p.stat().st_mode)
         for p in guest.rglob("*")}
archive["bin/busybox"]=(bb.read_bytes(),stat.S_IFREG|0o755)
archive["bin/airplayprobe"]=((stage/"airplayprobe").read_bytes(),stat.S_IFREG|0o755)
archive["init"]=((stage/"init").read_bytes(),stat.S_IFREG|0o755)
def receiver_config(name):
    raw=(stage/name).read_bytes()
    selector=b'mdns_backend = "avahi";'
    assert raw.count(selector)==1
    raw=raw.replace(selector,b'mdns_backend = "tinysvcmdns";')
    if group:
        # Leave room in the 8192-frame ALSA ring for the next realtime packet.
        assert raw.count(b"general = {")==1
        raw=raw.replace(b"general = {",b"general = {\n  audio_backend_buffer_desired_length_in_seconds = 0.15;")
    return raw,stat.S_IFREG|0o644

archive["inputs/shairport-ptp.conf"]=receiver_config("shairport-ptp.conf")
if group:
    archive["inputs/shairport-ptp-peer.conf"]=receiver_config("shairport-ptp-peer.conf")
archive["etc/hosts"]=(b"127.0.0.1 localhost\n",stat.S_IFREG|0o644)
archive["etc/nsswitch.conf"]=(b"hosts: files\n",stat.S_IFREG|0o644)
module_dir=next(kernel.rglob("modules.order")).parent
module_paths={p.name.split(".ko")[0]:p for p in module_dir.rglob("*.ko*") if p.is_file()}
module_names=("virtio","virtio_ring","virtio_mmio","net_failover","failover","virtio_net",
              "soundcore","snd","snd-timer","snd-pcm","snd-aloop")
for name in module_names:
    if name not in module_paths:
        continue
    module=module_paths[name]
    tool={".xz":"xz",".zst":"zstd",".gz":"gzip"}.get(module.suffix)
    data=subprocess.check_output([tool,"-dc",module],timeout=10) if tool else module.read_bytes()
    archive[f"mod/{name}.ko"]=(data,stat.S_IFREG|0o644)
assert "mod/snd-aloop.ko" in archive
for d in ("dev","proc","sys","mod","tmp","etc","inputs"):
    archive[d]=(b"",stat.S_IFDIR|0o755)
archive["dev/console"]=(b"",stat.S_IFCHR|0o600)
archive["TRAILER!!!"]=(b"",0)
initrd=stage/"guest.cpio.gz"
with initrd.open("wb") as out,gzip.GzipFile(fileobj=out,mode="wb",mtime=0) as gz:
    for ino,name in enumerate(sorted(n for n in archive if n!="TRAILER!!!")+["TRAILER!!!"],1):
        data,mode=archive[name]
        filename=name.encode()+b"\0"
        major,minor=(5,1) if name=="dev/console" else (0,0)
        header=b"070701"+b"".join(f"{v:08x}".encode() for v in
            (ino,mode,0,0,1,0,len(data),0,0,major,minor,len(filename),0))
        gz.write(header+filename+b"\0"*(-len(header+filename)%4))
        gz.write(data+b"\0"*(-len(data)%4))
qemu=["/usr/bin/qemu-system-arm","-machine","virt","-cpu","cortex-a15","-accel","tcg","-m","384","-smp","2",
      "-nodefaults","-no-user-config","-no-reboot","-display","none","-monitor","none","-serial","stdio",
      "-kernel",str(image),"-initrd",str(initrd)]
isolated=r'''
set -eu
test "$(ip -o link | wc -l)" = 1
sysctl -qw net.ipv6.conf.all.disable_ipv6=1
sysctl -qw net.ipv4.ip_unprivileged_port_start=319
ip link set lo up
'''
route_guard=r'''
ip link set eth0 up
ip addr add 192.0.2.3/29 dev eth0
test "$(ip -o route | awk '{print $1}')" = 192.0.2.0/29
test -z "$(ip -6 route)"
exec "$@"
'''
namespace=["unshare","--net"]
if group:
    namespace+=["--mount","--propagation","private"]
    isolated+=r'''
mount -t tmpfs -o mode=1777,size=8m tmpfs /dev/shm
ip link add eth0 type bridge stp_state 0 mcast_snooping 0
for role in 2 4; do
    ip tuntap add dev "tap$role" mode tap user 65534
    ip link set "tap$role" master eth0
    ip link set "tap$role" up
done
test "$(ip -o link | wc -l)" = 4
export SPEAKER_PTP_GUEST=group
'''
    if scenario == "group-dynamic":
        isolated += "export SPEAKER_PTP_GROUP=dynamic\n"
    relay=[stage/"relay_group.py",stage,*qemu]
else:
    isolated+="ip tuntap add dev eth0 mode tap user 65534\nexport SPEAKER_PTP_GUEST=single\n"
    qemu+=["-append",f"console=ttyAMA0 rdinit=/init panic=-1 quiet ipv6.disable=1 speaker_lab={scenario}",
           "-netdev","tap,id=private,ifname=eth0,script=no,downscript=no","-device","virtio-net-device,netdev=private"]
    relay=[stage/"relay.py",stage,scenario,*qemu]
p=subprocess.run([*namespace,"--","sh","-ec",isolated+route_guard,"guest",sys.executable,*relay],
    timeout=108,stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
serial=p.stdout.decode(errors="replace")
if p.returncode:
    print(serial[-8500:],flush=True)
    raise SystemExit(1)
result=json.loads(serial)
result["kernel_sha256"]=hashlib.sha256(image.read_bytes()).hexdigest()
result["initrd_sha256"]=hashlib.sha256(initrd.read_bytes()).hexdigest()
result["guest_files_sha256"]={n:hashlib.sha256(b).hexdigest() for n,(b,_) in archive.items() if b}
result["network"]={"isolated_tap":True,"uplink":False,"ipv6":False}
print(json.dumps(result),flush=True)
