"""Inspect saved MCU diagnostic receive dumps without printing payloads.

These are firmware-reported hex dumps, not independently measured host-wire
frames. This offline tool opens no serial port or network connection.
"""

import argparse
from collections import Counter
import json
from pathlib import Path

import inspect_uart_capture as uart


MARKER = b"msg <- ["
MAX_DUMP_TEXT_BYTES = 4 * (uart.HEADER.size + uart.MAX_PAYLOAD_BYTES)


def inspect(data):
    if len(data) > uart.MAX_FILE_BYTES:
        raise ValueError("diagnostic capture exceeds the file limit")
    offset = 0
    rejected = 0
    incomplete = 0
    frames = []
    mailboxes = Counter()
    integrity_counts = Counter()
    settings_shapes = Counter()
    while True:
        start = data.find(MARKER, offset)
        if start < 0:
            break
        body_start = start + len(MARKER)
        next_start = data.find(MARKER, body_start)
        # Bound this scan by the next marker so repeated unterminated dumps
        # cannot repeatedly scan the entire remaining file.
        end = data.find(b"]", body_start,
                        next_start if next_start >= 0 else len(data))
        if next_start >= 0 and end < 0:
            incomplete += 1
            offset = next_start
            continue
        if end < 0:
            incomplete += 1
            break
        offset = end + 1
        if end - body_start > MAX_DUMP_TEXT_BYTES:
            rejected += 1
            continue
        tokens = data[body_start:end].split()
        if not tokens or any(len(token) != 2 for token in tokens):
            rejected += 1
            continue
        try:
            raw = bytes.fromhex(b" ".join(tokens).decode("ascii"))
        except (UnicodeDecodeError, ValueError):
            rejected += 1
            continue
        if len(raw) < uart.HEADER.size:
            rejected += 1
            continue
        remote, kind, mailbox, status, _, length = uart.HEADER.unpack_from(raw)
        if (remote != 0xAAAA or kind not in (1, 2)
                or length > uart.MAX_PAYLOAD_BYTES
                or len(raw) != uart.HEADER.size + length):
            rejected += 1
            continue
        result = uart.inspect(raw)
        classes = result["mailboxes"].get(mailbox, {})
        if (len(classes) != 1 or sum(classes.values()) != 1
                or result["rejected_headers_or_crc"] or result["skipped_bytes"]
                or result["incomplete_candidate_tail_bytes"]):
            rejected += 1
            continue
        integrity = next(iter(classes))
        frames.append({"text_byte_offset": start, "kind": kind,
                       "mailbox": mailbox, "status": status,
                       "payload_length": length, "integrity": integrity})
        mailboxes[mailbox] += 1
        integrity_counts[integrity] += 1
        settings_shapes.update(result["mailbox_112_shapes"])
    return {
        "schema_version": 1,
        "evidence_kind": "firmware_reported_receive_dumps",
        "independent_host_wire_capture": False,
        "capture_bytes": len(data),
        "accepted_dump_count": len(frames),
        "rejected_dump_count": rejected,
        "incomplete_dump_count": incomplete,
        "mailbox_counts": dict(sorted(mailboxes.items())),
        "integrity_counts": dict(integrity_counts),
        "mailbox_112_shapes": dict(settings_shapes),
        "frames": frames,
    }


def inspect_file(path):
    if not path.is_file():
        raise ValueError("expected a saved regular diagnostic file")
    with path.open("rb") as source:
        return inspect(source.read(uart.MAX_FILE_BYTES + 1))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("capture", type=Path)
    args = parser.parse_args()
    try:
        result = inspect_file(args.capture)
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
