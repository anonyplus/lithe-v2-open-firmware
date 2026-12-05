"""Exercise the actual C PCM v2 sink with Linux monotonic clocks."""
import hashlib
import json
import os
import socket
import struct
import subprocess
import sys
import tempfile
import time


HEADER = struct.Struct("<4sHHQQ16sIHHQIIHHIQ")
RATE = 8000
FRAMES = 480
SAMPLES = bytes(range(240)) * 8
CLOCKS = {1: time.CLOCK_MONOTONIC_RAW, 2: time.CLOCK_MONOTONIC}


def packet(op, seq, first=0, *, clock=0, due=0, reserved=0):
    frames = FRAMES if op == 3 else 0
    return HEADER.pack(b"PCM1", 2, op, seq, int(op != 1), b"\x11" * 16,
                       RATE if op != 1 else 0, 2 if op != 1 else 0,
                       int(op != 1), first, frames, frames * 4, clock, reserved, 0, due)


def reply(stream, request, effect):
    received = stream.read(HEADER.size)
    expected = b"PCMR" + request[4:60] + struct.pack("<HH", effect, 0) + request[64:]
    if received != expected:
        raise RuntimeError("wrong PCM v2 receipt")


def exercise(mode, command):
    with tempfile.TemporaryDirectory(prefix="pcm-timing-") as directory:
        path = directory + "/sink.sock"
        with socket.socket(socket.AF_UNIX) as listener:
            listener.bind(path)
            listener.listen(1)
            listener.settimeout(3)
            sink = subprocess.Popen([*command, path, "scheduled"], stdin=subprocess.DEVNULL,
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                client, _ = listener.accept()
                with client, client.makefile("rb") as stream:
                    client.settimeout(3)
                    for op, effect in ((1, 2), (2, 1)):
                        request = packet(op, op)
                        client.sendall(request)
                        reply(stream, request, effect)
                    clock = 2 if mode == "monotonic" else 1
                    now = lambda: time.clock_gettime_ns(CLOCKS[clock])
                    offset = {"too_far": 900_000_000, "too_late": -2_100_000_000,
                              "cancel": 500_000_000}.get(mode, 80_000_000)
                    due = now() + offset
                    request = packet(3, 3, clock=clock, due=due, reserved=int(mode == "reserved"))
                    client.sendall(request + SAMPLES)
                    if mode in ("raw", "monotonic", "clock_change"):
                        reply(stream, request, 1)
                        write_ack = now()
                        assert write_ack >= due
                        if mode == "clock_change":
                            client.sendall(packet(3, 4, FRAMES, clock=2,
                                                  due=time.clock_gettime_ns(CLOCKS[2])) + SAMPLES)
                            assert not stream.read(1)
                        else:
                            request = packet(4, 4, FRAMES)
                            client.sendall(request)
                            reply(stream, request, 3)
                            tail = due + FRAMES * 1_000_000_000 // RATE
                            release_ack = now()
                            assert release_ack >= tail
                    elif mode != "cancel":
                        try:
                            assert not stream.read(1)
                        except ConnectionResetError:
                            # A malformed header may be rejected before reading the payload.
                            pass
                _, logs = sink.communicate(timeout=3)
                expected = {"raw": 0, "monotonic": 0, "reserved": 3}.get(mode, 9)
                assert sink.returncode == expected, (mode, sink.returncode, logs)
                assert b"AddressSanitizer" not in logs and b"runtime error:" not in logs
                assert (b"released=1" in logs) == (expected == 0)
                record = {"case": mode, "exit_code": expected,
                          "log_sha256": hashlib.sha256(logs).hexdigest()}
                if expected == 0:
                    assert b"waited=1" in logs and b"frames=480" in logs
                    record.update(write_ack_late_ns=write_ack - due,
                                  release_ack_late_ns=release_ack - tail)
                return record
            finally:
                if sink.poll() is None:
                    sink.kill()
                    sink.wait(timeout=3)


if __name__ == "__main__":
    if len(sys.argv) < 2:
        raise SystemExit("usage: fixture_scheduled.py [emulator options] fixture")
    modes = ("raw", "monotonic", "too_far", "too_late", "reserved", "cancel", "clock_change")
    print(json.dumps({"checks": [exercise(mode, sys.argv[1:]) for mode in modes]}, indent=2))
