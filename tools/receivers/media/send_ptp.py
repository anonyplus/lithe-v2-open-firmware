"""Drive one native AirPlay 2 PTP realtime stream in the private sender namespace."""
import asyncio
import hashlib
import json
import os
from pathlib import Path
import re
import struct
import sys
import time

from ptp_lab import validate_network

GUEST = os.environ.get("SPEAKER_PTP_GUEST") in {"single", "group"}
DYNAMIC_GROUP = os.environ.get("SPEAKER_PTP_GROUP") == "dynamic"
JOIN_SECONDS = 4
PRIMARY_SECONDS = 11
MARKER_FRAMES = (11025, 66150, 132300)
INPUTS = Path(__file__).resolve().parent if GUEST else Path("/inputs")
STATE = INPUTS / "sender-state" if GUEST else Path("/tmp")
SENDER = INPUTS / "cliairplay"
EXPECTED = "affa85c5b3edff370f7c08f921d6a3095444acbc10579a3d12713e3b1ebe0425"


def command(path, message):
    fd = os.open(path, os.O_WRONLY | os.O_NONBLOCK)
    try:
        os.write(fd, message.encode())
    finally:
        os.close(fd)


async def send(peer=None):
    if peer not in (None, "2", "4"):
        raise RuntimeError("unexpected group receiver")
    target = "192.0.2." + (peer or "2")
    suffix = "-" + peer if peer else ""
    shared = ["--ptp-shared"] if peer else []
    validate_network("192.0.2.3")
    if hashlib.sha256(SENDER.read_bytes()).hexdigest() != EXPECTED:
        raise RuntimeError("unexpected cliairplay binary")
    cmdpipe = STATE / ("sender"+suffix+".cmd")
    os.mkfifo(cmdpipe, 0o600)
    audio = STATE / ("synthetic"+suffix+".pcm")
    offset = 44100 * JOIN_SECONDS if DYNAMIC_GROUP and peer == "4" else 0
    duration = PRIMARY_SECONDS if DYNAMIC_GROUP and peer == "2" else 4
    samples = bytearray(b"".join(struct.pack("<hh", (i % 251 - 125) * 128,
                                            ((i * 7) % 251 - 125) * 64)
                               for i in range(offset, offset + 44100 * duration)))
    if peer:
        for id, marker_frame in enumerate(MARKER_FRAMES):
            group_offset = JOIN_SECONDS * 44100 if DYNAMIC_GROUP else 0
            frame = marker_frame + group_offset - offset
            marker = struct.pack("<hh", 30101 + 101 * id, -30203 - 103 * id)
            samples[frame*4:(frame+8)*4] = marker * 8
    audio.write_bytes(samples)
    with audio.open("rb") as pcm:
        sender = await asyncio.create_subprocess_exec(
            str(SENDER), "--protocol", "airplay2", "--ap2-native", "--ptp", *shared, "--if", "192.0.2.3",
            "--port", "5000", "--volume", "100", "--cmdpipe", str(cmdpipe),
            target, stdin=pcm, stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.STDOUT,
            env={**os.environ, "CLIAIRPLAY_BUFFERED": "0"},
        )
    report = {"sender_sha256": EXPECTED, "ptp_ready": False, "start_ack": False,
              "audio_buffered": False, "native_route_reported": False, "eof": False,
              "encrypted_rtsp": False, "receiver_clock_matched": False}
    if peer:
        report["shared_daemon"] = False
    tail = []
    commands_sent = False
    try:
        async with asyncio.timeout(35):
            timeline = None
            start_file = f"group-start-{peer}" if DYNAMIC_GROUP else "group-start"
            receiver_clock = STATE / (start_file if peer else "receiver-clock-ready")
            sender_ready = STATE / ("sender-timeline"+suffix)
            while True:
                try:
                    line = await asyncio.wait_for(sender.stdout.readline(), .2)
                except TimeoutError:
                    line = None
                if line == b"":
                    break
                if line is not None:
                    text = line.decode(errors="replace").rstrip()
                    tail = (tail + [text])[-80:]
                    if "[STATUS] route protocol=airplay2 flow=native timing=ptp buffered=0" in text:
                        report["native_route_reported"] = True
                    if "[AP2] Channel encrypted" in text:
                        report["encrypted_rtsp"] = True
                    if "[STATUS] clock_ready mode=ptp state=ready " in text:
                        report["ptp_ready"] = True
                    if "[STATUS] audio buffered_ms=" in text:
                        report["audio_buffered"] = True
                    if "[AP2] PTP session SETUP " in text:
                        match = re.search(r"timelineID=([0-9a-f]{16})", text)
                        if match:
                            timeline = match[1]
                            report["timeline"] = timeline
                            if not peer:
                                sender_ready.write_text(timeline+"\n")
                    if peer and "[PTP] Attached shared daemon clock" in text:
                        report["shared_daemon"] = True
                    if peer and timeline and report["audio_buffered"] and report["shared_daemon"] and not sender_ready.exists():
                        sender_ready.write_text(timeline+"\n")
                    if "[STATUS] started" in text:
                        report["start_ack"] = True
                        if peer:
                            ack = re.fullmatch(r"\[STATUS\] started requested_unix_ms=(\d+) at_unix_ms=(\d+)", text)
                            if not ack:
                                raise RuntimeError("invalid group start acknowledgement")
                            report["requested_start_ms"], report["actual_start_ms"] = map(int, ack.groups())
                    if (DYNAMIC_GROUP and text.startswith("[STATUS] playing ") and
                            report["start_ack"] and "observed_playing_ns" not in report):
                        report["observed_playing_ns"] = time.monotonic_ns()
                        (STATE / f"playing-{peer}").touch()
                    if text == "[STATUS] eof" and not report["eof"]:
                        report["eof"] = True
                        if DYNAMIC_GROUP:
                            report["observed_eof_ns"] = time.monotonic_ns()
                        command(cmdpipe, "ACTION=DISCONNECT\n")
                if not commands_sent and timeline and report["audio_buffered"] and receiver_clock.exists():
                    mark = receiver_clock.read_text().split()
                    if len(mark) != (2 if peer else 1) or mark[0] != timeline:
                        raise RuntimeError("receiver clock relay did not match sender timeline")
                    report["receiver_clock_matched"] = True
                    instant = int(mark[1]) if peer else time.time_ns() // 1_000_000 + 750
                    command(cmdpipe, f"START_UNIX_MS={instant}\nACTION=START\n")
                    commands_sent = True
            report["exit_code"] = await sender.wait()
            return report
    finally:
        if sender.returncode is None:
            sender.kill()
            await sender.wait()
        print(json.dumps({"sender": report, "logs": tail}, indent=2), flush=True)


if __name__ == "__main__":
    result = asyncio.run(send(sys.argv[1] if len(sys.argv) == 2 else None))
    if result["exit_code"] or not all(result[k] for k in ("receiver_clock_matched", "start_ack", "native_route_reported", "encrypted_rtsp", "eof")):
        raise SystemExit("native PTP sender did not complete")
