"""Correlate a timed ALSA XRUN with its receiver callback in one guest log."""
import json
from pathlib import Path
import sys


def fields(line, marker):
    tail = line.partition(marker + " ")[2]
    if not tail:
        return {}
    values = {}
    for field in tail.split():
        key, value = field.split("=", 1)
        values[key] = int(value) if value.lstrip("-").isdigit() else value
    return values


def correlate(path):
    lines = path.read_text(encoding="utf-8", errors="replace").splitlines()
    faults = [fields(line, "PCM_ALSA_XRUN") for line in lines if "PCM_ALSA_XRUN " in line]
    if not faults:
        return None
    if len(faults) != 1:
        raise ValueError("expected one timed ALSA owner fault")
    fault = faults[0]
    callbacks = [fields(line, "PCM_NATIVE_TIMING") for line in lines if line.startswith("PCM_NATIVE_TIMING ")]
    matching = [row for row in callbacks if row["due_ns"] == fault["due_ns"] and row["effect"] != 1]
    if not matching or any(row != matching[0] for row in matching):
        raise ValueError("XRUN is missing an unambiguous receiver callback")
    callback = matching[0]
    ordered = [fault["last_write_ns"], callback["previous_ack_ns"], callback["entered_ns"],
               callback["locked_ns"], callback["sent_ns"], fault["arrived_ns"],
               fault["fault_ns"], callback["ack_ns"]]
    if not ordered[0] or ordered != sorted(ordered) or not 0 < callback["previous_due_ns"] < fault["due_ns"]:
        raise ValueError("callback and ALSA times do not form a single causal sequence")
    result = {
        "fault": fault,
        "receiver": callback,
        "last_write_to_previous_ack_ns": ordered[1] - ordered[0],
        "previous_ack_to_callback_ns": ordered[2] - ordered[1],
        "callback_lock_wait_ns": ordered[3] - ordered[2],
        "lock_to_exchange_ns": ordered[4] - ordered[3],
        "exchange_to_pcm_request_ns": ordered[5] - ordered[4],
        "pcm_request_to_fault_ns": ordered[6] - ordered[5],
        "pcm_fault_to_exchange_return_ns": ordered[7] - ordered[6],
        "previous_due_to_due_ns": fault["due_ns"] - callback["previous_due_ns"],
    }
    previous = [row for row in callbacks if row["due_ns"] == callback["previous_due_ns"]
                and row["ack_ns"] == callback["previous_ack_ns"] and row["effect"] == 1]
    if previous:
        result["previous_receiver"] = previous[0]
    go_rows = [fields(line, "AP2_GO_TIMING") for line in lines if line.startswith("AP2_GO_TIMING ")]
    go = next((row for row in go_rows if row["due_ns"] == callback["previous_due_ns"]), None)
    if go is not None and fault.get("last_reply_ns"):
        # Opposite sides can return from a socket syscall in either order.
        # Preserve completion order differences as signed values.
        if not (go["before_write_ns"] <= fault["last_write_ns"] <= go["after_write_ns"] <=
                go["before_ack_ns"] <= callback["previous_ack_ns"]):
            raise ValueError("previous Go stages do not match the accepted ALSA write")
        result["previous_go"] = go
        result["pcm_write_to_reply_completion_ns"] = fault["last_reply_ns"] - fault["last_write_ns"]
        result["pcm_reply_completion_to_go_write_return_ns"] = go["after_write_ns"] - fault["last_reply_ns"]
        result["go_write_return_to_ack_start_ns"] = go["before_ack_ns"] - go["after_write_ns"]
        result["go_ack_duration_ns"] = go["after_ack_ns"] - go["before_ack_ns"]
        result["go_ack_start_to_receiver_return_ns"] = callback["previous_ack_ns"] - go["before_ack_ns"]
    return result


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit("usage: measure_callback_gap.py SERIAL_LOG")
    print(json.dumps(correlate(Path(sys.argv[1])), indent=2))
