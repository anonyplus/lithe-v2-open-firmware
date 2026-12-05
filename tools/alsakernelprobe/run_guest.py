"""Boot and verify a one-shot ARM ALSA guest from pinned packages.

The caller supplies a new private staging directory and removes it after use.
The QEMU process runs unprivileged, with no NIC or host devices.
"""
from pathlib import Path
import gzip
import hashlib
import json
import re
import stat
import subprocess
import sys


stage = Path(sys.argv[1]).resolve()
inputs = json.loads((stage/"guest-inputs.json").read_text())


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def cmd(*args, timeout=60):
    result = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)
    if result.returncode:
        raise RuntimeError(f"{args[0]} exited {result.returncode}: {result.stdout[-8000:].decode(errors='replace')}")
    return result.stdout.decode(errors="replace")


for value in inputs.values():
    path = stage / Path(value["file"]).name
    if sha(path) != value["sha256"]:
        raise RuntimeError(f"package digest mismatch: {path.name}")

kernel=stage/"kernel"
busybox=stage/"busybox"
guest=stage/"guest"
guest.mkdir()
for name, target in ((next(k for k in inputs if k.startswith("linux-image")),kernel),("busybox-static",busybox)):
    cmd("dpkg-deb","-x",str(stage/inputs[name]["file"]),str(target))
cmd("tar","--no-same-owner","-xf",str(stage/"guest.tar"),"-C",str(guest))
for d in ("dev","proc","sys","tmp","mod"):
    (guest/d).mkdir()
(guest/"tmp").chmod(0o1777)
bb=next(path for path in busybox.rglob("busybox") if path.is_file())
(guest/"bin/busybox").write_bytes(bb.read_bytes())
(guest/"bin/busybox").chmod(0o755)
(guest/"init").write_bytes((stage/"init").read_bytes())
(guest/"init").chmod(0o755)
module_hashes={}
for name in ("soundcore","snd","snd-timer","snd-pcm","snd-aloop"):
    paths=[p for p in kernel.rglob(name+".ko*") if p.is_file()]
    if not paths:
        if name=="snd-aloop":
            raise RuntimeError("kernel package has no loopback module")
        continue
    assert len(paths)==1
    path=paths[0]
    decompress={".xz":"xz",".zst":"zstd",".gz":"gzip"}.get(path.suffix)
    data=subprocess.check_output([decompress,"-dc",str(path)],timeout=12) if decompress else path.read_bytes()
    installed=guest/f"mod/{name}.ko"
    installed.write_bytes(data)
    module_hashes[name]=sha(installed)
kernel_file=next((kernel/"boot").glob("vmlinuz-*"))
kernel_file.chmod(0o644)
initrd=stage/"guest.cpio.gz"
# Small deterministic newc archive, with devtmpfs supplying device nodes.
with initrd.open("wb") as output, gzip.GzipFile(fileobj=output,mode="wb",mtime=0) as gz:
    paths=sorted(guest.rglob("*"))
    for inode,path in enumerate(paths+["console",None],1):
        if path == "console":
            name, data, mode, major, minor = b"dev/console\0", b"", stat.S_IFCHR|0o600, 5, 1
        else:
            name=(path.relative_to(guest).as_posix() if path else "TRAILER!!!").encode()+b"\0"
            data=path.read_bytes() if path and path.is_file() else b""
            mode=path.stat().st_mode if path else 0
            major, minor = 0, 0
        fields=(inode,mode,0,0,1,0,len(data),0,0,major,minor,len(name),0)
        header=b"070701"+b"".join(f"{field:08x}".encode() for field in fields)
        gz.write(header+name+b"\0"*(-len(header+name)%4))
        gz.write(data+b"\0"*(-len(data)%4))
qemu=["/usr/bin/qemu-system-arm","-machine","virt","-cpu","cortex-a15","-accel","tcg","-m","384","-smp","1",
      "-nodefaults","-no-user-config","-no-reboot","-nic","none","-display","none","-monitor","none","-serial","stdio",
      "-kernel",str(kernel_file),"-initrd",str(initrd),"-append","console=ttyAMA0 rdinit=/init panic=-1 quiet"]
guest_run=subprocess.run(["setpriv","--reuid","65534","--regid","65534","--clear-groups",*qemu],
                         cwd=stage,stdout=subprocess.PIPE,stderr=subprocess.STDOUT,timeout=110)
serial=guest_run.stdout.decode(errors="replace")
(stage/"serial.log").write_text(serial)
lines=serial.splitlines()
prefix="ALSA_KERNEL_RESULT "
report=next((line[len(prefix):] for line in lines if line.startswith(prefix)), None)
if guest_run.returncode or report is None or "ALSA_KERNEL_EXIT 0" not in lines:
    raise RuntimeError(serial[-8000:])
result={"guest_report":json.loads(report),"kernel_uname":re.search(r"ALSA_KERNEL_UNAME (.+)",serial)[1].strip(),
        "qemu_version":cmd(qemu[0],"--version").splitlines()[0],"kernel_sha256":sha(kernel_file),
        "initrd_sha256":sha(initrd),"module_sha256":module_hashes,"serial_sha256":sha(stage/"serial.log"),
        "guest_files_sha256":{str(path.relative_to(guest)):sha(path) for path in sorted(guest.rglob("*")) if path.is_file()},
        "network_enabled":False,"host_audio_mounted":False}
print(json.dumps(result),flush=True)
