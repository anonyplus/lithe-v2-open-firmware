"""Compare the same content markers at the two scheduled null sinks."""
import json
from pathlib import Path
import sys


def read_report(path):
    # Receiver logs may have the ABI audits after their first JSON object.
    report, _ = json.JSONDecoder().raw_decode(path.read_text(encoding="utf-8").lstrip())
    return report


def measure(directory):
    metadata = read_report(directory / "remote.json")
    if (metadata["network"]["expected_endpoint_count"] != 3 or not metadata["clock_relay_matched"]
            or not all(metadata["cleanup"].values())
            or any(metadata[key] != 0 for key in ("sender_exit", "receiver_exit", "receiver_peer_exit"))):
        raise ValueError("group execution or cleanup failed")

    sender = read_report(directory / "sender.log")
    if sender["daemon_exit"] != 0 or set(sender["group"]) != {"2", "4"}:
        raise ValueError("missing shared sender clock or stream receipts")
    streams = [sender["group"][peer]["sender"] for peer in ("2", "4")]
    for stream in streams:
        if (stream["exit_code"] != 0 or not stream["shared_daemon"]
                or not all(stream[key] for key in ("eof", "native_route_reported", "encrypted_rtsp",
                                                   "receiver_clock_matched", "start_ack"))):
            raise ValueError("a sender did not complete on the shared clock")
    instant = metadata["group_start_ms"]
    if any((s["requested_start_ms"], s["actual_start_ms"]) != (instant, instant) for s in streams):
        raise ValueError("streams did not acknowledge the same requested start")

    receivers = [read_report(directory / f"{role}.log") for role in ("receiver", "receiver_peer")]
    observations = []
    for stream, report in zip(streams, receivers, strict=True):
        clock = report["ptp_clock"]
        if clock["smi"] != 11 or clock["grandmaster"] != stream["timeline"] or clock["matched_advancing_samples"] < 3:
            raise ValueError("receiver did not observe the sender clock")
        probe = report["probe"]
        if (report["probe_exit"] != 0 or probe["scheduled"]["clock"] != 1
                or not probe["exact_synthetic_pattern"] or not probe["playback"]["pcm"]["output_released"]
                or not probe["receiver_still_responds"]
                or probe["c_frames"] != probe["peer"]["session_frames"]
                or probe["c_frame_hash"] != probe["peer"]["session_hash"]):
            raise ValueError("receiver timing or PCM receipt is incomplete")
        markers = probe["markers"]
        if [m["id"] for m in markers] != [0, 1, 2]:
            raise ValueError("missing or duplicate marker")
        if any(m["observed_ns"] < m["due_ns"] for m in markers):
            raise ValueError("fixture accepted a marker early")
        if any(a["due_ns"] >= b["due_ns"] for a, b in zip(markers, markers[1:])):
            raise ValueError("marker times are out of order")
        observations.append(markers)
    if streams[0]["timeline"] != streams[1]["timeline"]:
        raise ValueError("sender timelines differ")

    matches = []
    for a, b in zip(*observations, strict=True):
        matches.append({
            "id": a["id"],
            "scheduled_skew_ns": b["due_ns"] - a["due_ns"],
            "modeled_consumption_skew_ns": b["observed_ns"] - a["observed_ns"],
        })
    return {
        "scope": "same-host CLOCK_MONOTONIC_RAW; first sample of each content marker within a null-sink batch",
        "receivers": 2,
        "shared_sender_clock": True,
        "common_start_acknowledged": True,
        "matched_markers": matches,
        "max_abs_scheduled_skew_ns": max(abs(m["scheduled_skew_ns"]) for m in matches),
        "max_abs_modeled_consumption_skew_ns": max(abs(m["modeled_consumption_skew_ns"]) for m in matches),
        "change_in_modeled_skew_ns": matches[-1]["modeled_consumption_skew_ns"] - matches[0]["modeled_consumption_skew_ns"],
        "physical_skew_measured": False,
    }


if __name__ == "__main__":
    print(json.dumps(measure(Path(sys.argv[1])), indent=2))
