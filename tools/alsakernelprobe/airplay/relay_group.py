"""Run two isolated ARM kernels and compare independently captured PCM markers."""
import hashlib
import json
import os
from pathlib import Path
import re
import selectors
import signal
import subprocess
import sys
import time

from send_ptp import DYNAMIC_GROUP, JOIN_SECONDS, PRIMARY_SECONDS

PEERS = ("2", "4")
DROP = ["setpriv", "--reuid=65534", "--regid=65534", "--clear-groups", "--no-new-privs"]


def check_media(stage, serials, starts):
    sender, _ = json.JSONDecoder().raw_decode((stage/"sender.log").read_text())
    assert sender["daemon_exit"] == 0 and set(sender["group"]) == set(PEERS)
    receipts = {}
    for peer in PEERS:
        group = sender["group"][peer]
        stream = group["sender"]
        assert group["exit_code"] == stream["exit_code"] == 0
        assert all(stream[k] for k in ("shared_daemon", "start_ack", "receiver_clock_matched",
                                      "encrypted_rtsp", "native_route_reported", "eof"))
        assert stream["requested_start_ms"] == stream["actual_start_ms"] == starts[peer]
        lines = serials[peer].decode(errors="replace").splitlines()
        assert "AP2_GUEST_EXIT 0" in lines
        prefix = "AP2_GUEST_RESULT "
        probe = next(json.loads(line[len(prefix):]) for line in lines if line.startswith(prefix))
        capture = probe["kernel_loopback"]
        assert capture["full_hash_matched"] and capture["exact_frames"] == probe["c_frames"]
        assert probe["c_frames"] == probe["peer"]["session_frames"] == probe["playback"]["pcm"]["accepted_frames"]
        assert probe["c_frame_hash"] == probe["peer"]["session_hash"]
        assert probe["receiver_still_responds"] and probe["playback"]["policy"]["output_known"]
        assert probe["playback"]["pcm"]["output_released"] and probe["playback"]["pcm"]["producer_ended"]
        markers = capture["markers"]
        assert [m["id"] for m in markers] == [0, 1, 2]
        assert all(m["clock"] == stream["timeline"] for m in markers)
        for a, b, step in zip(markers[:-1], markers[1:], (1_250_000_000, 1_500_000_000), strict=True):
            assert b["capture_frame"] - a["capture_frame"] == step * 44100 // 1_000_000_000
            assert abs((b["ptp_ns"] - a["ptp_ns"]) - step) <= 40_000_000
        receipts[peer] = {"timed_frames": probe["c_frames"], "capture": capture,
                          "serial_sha256": hashlib.sha256(serials[peer]).hexdigest(),
                          "same_timeline": stream["timeline"], "full_capture_and_release": True}
    left, right = (receipts[peer] for peer in PEERS)
    assert left["same_timeline"] == right["same_timeline"]
    matches = [{"id": a["id"], "capture_skew_ns": b["ptp_ns"]-a["ptp_ns"],
                "guest_raw_difference_ns": b["raw_ns"]-a["raw_ns"]}
               for a, b in zip(left["capture"]["markers"], right["capture"]["markers"], strict=True)]
    result = {"receivers": receipts, "markers": matches,
              "max_abs_capture_skew_ns": max(abs(m["capture_skew_ns"]) for m in matches),
              "capture_skew_change_ns": matches[-1]["capture_skew_ns"]-matches[0]["capture_skew_ns"]}
    if DYNAMIC_GROUP:
        primary, joined = (sender["group"][peer]["sender"] for peer in PEERS)
        assert starts["4"] - starts["2"] == JOIN_SECONDS * 1000
        assert (primary["observed_playing_ns"] < joined["observed_playing_ns"] <
                joined["observed_eof_ns"] < primary["observed_eof_ns"])
        assert left["timed_frames"] >= PRIMARY_SECONDS * 44100
        assert right["timed_frames"] >= 4 * 44100
        assert result["max_abs_capture_skew_ns"] <= 12_000_000
        result["dynamic_group"] = {
            "requested_starts_ms": starts,
            "join_after_primary_playing_ns": joined["observed_playing_ns"] - primary["observed_playing_ns"],
            "primary_continued_after_peer_eof_ns": primary["observed_eof_ns"] - joined["observed_eof_ns"],
        }
    else:
        result["common_start_ms"] = starts["2"]
    return result


def clock_for(state, peer, serial):
    timeline_file = state/f"sender-timeline-{peer}"
    clock = timeline_file.read_text().strip() if timeline_file.is_file() else ""
    if re.fullmatch("[0-9a-f]{16}", clock) and ("AP2_GUEST_CLOCK "+clock).encode() in serial:
        return clock
    return None


def publish_start(state, name, clock, start):
    temporary = state/(name + ".tmp")
    temporary.write_text(f"{clock} {start}\n")
    temporary.replace(state/name)


def run(stage, qemu):
    state = stage/"sender-state"
    state.mkdir()
    state.chmod(0o777)
    guests = {}
    serials = {peer: bytearray() for peer in PEERS}
    capture = selectors.DefaultSelector()
    sender = None
    starts = {}
    try:
        for peer in PEERS:
            arguments = [*qemu,
                         "-append", f"console=ttyAMA0 rdinit=/init panic=-1 quiet ipv6.disable=1 speaker_lab=group-{peer}",
                         "-netdev", f"tap,id=private,ifname=tap{peer},script=no,downscript=no",
                         "-device", f"virtio-net-device,netdev=private,mac=52:54:00:12:34:0{peer}"]
            process = subprocess.Popen([*DROP, *arguments], stdin=subprocess.DEVNULL,
                                       stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            guests[peer] = process
            capture.register(process.stdout, selectors.EVENT_READ, peer)
            time.sleep(.6)

        end = time.monotonic() + 88
        while time.monotonic() < end and capture.get_map():
            for key, _ in capture.select(.1):
                data = os.read(key.fileobj.fileno(), 4096)
                if not data:
                    capture.unregister(key.fileobj)
                    continue
                serials[key.data].extend(data)
                if len(serials[key.data]) > 128*1024:
                    raise RuntimeError("guest exceeded serial limit")
            if sender is None and all(b"AP2_GUEST_READY" in data for data in serials.values()):
                with (stage/"sender.log").open("wb") as log:
                    sender = subprocess.Popen([*DROP, sys.executable, stage/"send_ptp_group.py"], stdin=subprocess.DEVNULL,
                                              stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
            if sender is not None and len(starts) < len(PEERS):
                clocks = {peer: clock_for(state, peer, serials[peer]) for peer in PEERS}
                now = time.time_ns() // 1_000_000
                if DYNAMIC_GROUP:
                    if "2" not in starts and clocks["2"]:
                        starts["2"] = now + 1500
                        publish_start(state, "group-start-2", clocks["2"], starts["2"])
                    if "2" in starts and "4" not in starts and clocks["4"] and clocks["4"] == clocks["2"]:
                        starts["4"] = starts["2"] + JOIN_SECONDS * 1000
                        if starts["4"] <= now + 500:
                            raise RuntimeError("peer clock became ready too late for scheduled join")
                        publish_start(state, "group-start-4", clocks["4"], starts["4"])
                elif clocks["2"] and clocks["2"] == clocks["4"]:
                    starts = dict.fromkeys(PEERS, now + 1500)
                    publish_start(state, "group-start", clocks["2"], starts["2"])
                if sender.poll() is not None:
                    raise RuntimeError("group sender exited before the matched clock gate")
        if sender is None or len(starts) != len(PEERS) or any(p.wait(timeout=4) for p in guests.values()) or sender.wait(timeout=8):
            raise RuntimeError("dual guest or sender failed")
        return check_media(stage, serials, starts)
    finally:
        capture.close()
        if sender is not None:
            # The isolated group leader owns its daemon and stream children.
            try:
                os.killpg(sender.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            sender.wait(timeout=5)
        for peer, process in guests.items():
            if process.poll() is None:
                process.kill()
                process.wait(timeout=5)
            (stage/f"serial-{peer}.log").write_bytes(serials[peer])


if __name__ == "__main__":
    stage = Path(sys.argv[1])
    try:
        print(json.dumps(run(stage, sys.argv[2:])), flush=True)
    except Exception:
        for peer in PEERS:
            log = stage/f"serial-{peer}.log"
            if log.is_file():
                print(log.read_text(errors="replace")[-4600:], file=sys.stderr)
        sender = stage/"sender.log"
        if sender.is_file():
            print(sender.read_text(errors="replace")[-3600:], file=sys.stderr)
        raise
