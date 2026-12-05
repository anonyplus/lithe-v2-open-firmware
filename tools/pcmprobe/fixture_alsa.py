"""Exercise the real libasound file PCM under a closed lab namespace."""
import hashlib
import json
import re
import resource
import signal
from pathlib import Path
import socket
import struct
import subprocess
import tempfile

SYSROOT = Path("/tmp/nqptp-abi/sysroot")
LIB = SYSROOT / "usr/arm-linux-gnueabihf/lib"
LIBS = SYSROOT / "usr/lib/arm-linux-gnueabihf"
CAPTURE = Path("/tmp/sps-alsa-capture.raw")
PREFIX = ["/usr/bin/qemu-arm", "-cpu", "cortex-a9", str(LIB / "ld-linux-armhf.so.3"),
          "--inhibit-cache", "--library-path", f"{LIB}:{LIBS}"]
HEADER = struct.Struct("<4sHHQQ16sIHHQII")


def header(op, seq, generation, encoding, offset=0, frames=0, *, rate=44100):
    return HEADER.pack(b"PCM1", 1, op, seq, generation, b"\x11"*16,
                       rate if encoding else 0, 2 if encoding else 0,
                       encoding, offset, frames, frames*2*(encoding+1))


def receipt(connection, request, expected):
    response = connection.read(64)
    if response != b"PCMR"+request[4:60]+struct.pack("<HH", expected, 0):
        raise RuntimeError(f"expected PCM effect {expected}, received {response.hex()}")


def probe(mode, target, scenario, encoding=1, rate=44100, timed=False):
    with tempfile.TemporaryDirectory(prefix="alsa-probe-") as directory, socket.socket(socket.AF_UNIX) as listener:
        path = directory+"/output.sock"
        listener.bind(path)
        listener.listen(1)
        listener.settimeout(3)
        process = subprocess.Popen([*PREFIX, "/adapters/pcm-alsa-"+mode, path, target,
                                    *(["timed"] if timed else [])],
                                   stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        try:
            connection, _ = listener.accept()
            with connection, connection.makefile("rb") as stream:
                connection.settimeout(4)
                if scenario == "refuse_target":
                    assert stream.read(1) == b""
                else:
                    idle = header(1, 1, 0, 0)
                    connection.sendall(idle)
                    receipt(stream, idle, 5 if scenario == "absent_device" else 2)
                if scenario in ("capture", "failure", "cancel"):
                    opened = header(2, 2, 1, encoding, rate=rate)
                    connection.sendall(opened)
                    receipt(stream, opened, 1)
                    width = 2*(encoding+1)
                    data = bytes((n*17+3) % 251 for n in range(1536*width))
                    offset, sequence = 0, 3
                    for count in (73, 511, 952):
                        request = header(3, sequence, 1, encoding, offset, count, rate=rate)
                        connection.sendall(request+data[offset*width:(offset+count)*width])
                        if scenario == "cancel":
                            connection.shutdown(socket.SHUT_RDWR)
                            break
                        if scenario == "failure":
                            response = stream.peek(1)
                            if not response:
                                break
                        receipt(stream, request, 1)
                        offset += count
                        sequence += 1
                    if scenario == "capture":
                        released = header(4, sequence, 1, encoding, offset, rate=rate)
                        connection.sendall(released)
                        receipt(stream, released, 3)
                        assert CAPTURE.read_bytes() == data
                        opened = header(2, sequence+1, 2, encoding, rate=rate)
                        connection.sendall(opened)
                        receipt(stream, opened, 1)
                        released = header(4, sequence+2, 2, encoding, rate=rate)
                        connection.sendall(released)
                        receipt(stream, released, 3)
                    elif scenario == "failure" and offset == 1536:
                        connection.sendall(header(4, sequence, 1, encoding, offset, rate=rate))
                        assert stream.read(1) == b""
            _, logs = process.communicate(timeout=5)
            expected = {"capture": 0, "absent_device": 0, "refuse_target": 64, "failure": -signal.SIGABRT, "cancel": 10}
            assert process.returncode == expected[scenario], (scenario, process.returncode, logs)
            assert (b"PCM_DEVICE frames=" in logs) == (scenario == "capture")
            if scenario == "failure":
                # The pinned ALSA 1.1.3 file plugin aborts after its ENOSPC
                # drain assertion. No output release may escape that failure.
                assert b"No space left on device" in logs and b"snd_pcm_file_drain" in logs
            record = {"case": scenario, "target": target, "timed": timed, "exit_code": process.returncode,
                      "log_sha256": hashlib.sha256(logs).hexdigest()}
            if scenario == "capture":
                record.update(encoding=encoding, rate=rate, frames=1536, capture_sha256=hashlib.sha256(data).hexdigest())
            return record
        finally:
            if process.poll() is None:
                process.kill()
                process.wait(timeout=3)


def audit(mode):
    file = "/adapters/pcm-alsa-"+mode
    loaded = subprocess.check_output([*PREFIX, "--list", file], text=True, timeout=5)
    libraries = dict(re.findall(r"^\s*(\S+)\s+=>\s+(/\S+)\s+\(", loaded, re.M))
    assert "libasound.so.2" in libraries
    assert all(Path(path).resolve().is_relative_to(SYSROOT) for path in libraries.values())
    versions = subprocess.check_output(["arm-linux-gnueabihf-readelf", "-V", file], text=True, timeout=5)
    imports = sorted(set(re.findall(r"GLIBC_(\d+\.\d+(?:\.\d+)?)", versions)),
                     key=lambda item: tuple(map(int, item.split("."))))
    assert imports and tuple(map(int, imports[-1].split("."))) <= (2, 27)
    return {"glibc_imports": imports,
            "libraries_sha256": {name: hashlib.sha256(Path(path).read_bytes()).hexdigest()
                                 for name, path in libraries.items()}}


if __name__ == "__main__":
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    assert not Path("/dev/snd").exists()
    assert [name for _, name in socket.if_nameindex()] == ["lo"]
    checks = [probe("file", "lab-file", "capture", encoding) for encoding in (1, 2, 3)]
    checks += [probe("file", "lab-file", "capture", rate=8000),
               probe("hw", "hw:0,0", "absent_device"),
               probe("hw", "default", "refuse_target"),
               probe("file", "hw:0,0", "refuse_target"),
               probe("file", "lab-file", "refuse_target", timed=True),
               probe("file", "lab-file", "cancel"),
               probe("file", "lab-full", "failure")]
    print(json.dumps({"checks": checks, "abi": {mode: audit(mode) for mode in ("file", "hw")}}, indent=2))
