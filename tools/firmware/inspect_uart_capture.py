"""Summarize saved V2 UART byte exports, with the two directions kept separate."""

import argparse
import binascii
from collections import Counter
import json
from pathlib import Path
import struct


HEADER = struct.Struct(">HBHBHH")
SYNC = b"\xaa\xaa"
MAX_FILE_BYTES = 1024 * 1024
MAX_PAYLOAD_BYTES = 4096
SETTINGS_MAILBOX = 112


def inspect(data):
    offset = 0
    skipped = 0
    partial = 0
    rejected = 0
    mailboxes = {}
    settings_shapes = Counter()
    unclassified_statuses = Counter()
    while offset < len(data):
        start = data.find(SYNC, offset)
        if start == -1:
            skipped += len(data) - offset
            break
        skipped += start - offset
        remaining = len(data) - start
        if remaining < HEADER.size:
            partial = remaining
            break
        _, kind, mailbox, status, crc, length = HEADER.unpack_from(data, start)
        if kind not in (1, 2) or length > MAX_PAYLOAD_BYTES:
            rejected += 1
            offset = start + 1
            skipped += 1
            continue
        end = start + HEADER.size + length
        if end > len(data):
            partial = remaining
            break
        covered = data[start:start + 6] + data[start + 8:end]
        calculated = binascii.crc_hqx(covered, 0)
        if crc == calculated:
            if status in (0, 1):
                classification = "crc_matched"
            else:
                # Preserve checksum-valid physical frames without assigning
                # semantics to an unclassified status. This offline observer
                # does not widen the production bridge's accepted messages.
                classification = "crc_matched_unclassified_status"
                unclassified_statuses[status] += 1
        elif crc == 0 and status == 0:
            # Stock MCU envelopes can carry a zero CRC. Report the candidate
            # separately because a plausible header alone cannot verify it.
            classification = "zero_crc_unverified"
        else:
            rejected += 1
            offset = start + 1
            skipped += 1
            continue
        mailboxes.setdefault(mailbox, Counter())[classification] += 1
        if kind == 2 and mailbox == SETTINGS_MAILBOX and status == 0:
            payload = data[start + HEADER.size:end]
            if classification == "crc_matched" and length == 5 and payload[:2] == b"\x00\x03":
                if payload[2] == ((payload[3] + payload[4]) & 0xFF):
                    settings_shapes["crc_matched_getter_shape"] += 1
            elif crc == 0 and length == 6 and payload[:3] == b"\x00\x04\x00":
                # The archived MCU emits this shape for settings readbacks.
                # This does not establish a valid field or a matched request.
                settings_shapes["zero_crc_readback_shape"] += 1
        offset = end
    return {
        "bytes": len(data),
        "mailboxes": mailboxes,
        "mailbox_112_shapes": settings_shapes,
        "unclassified_statuses": unclassified_statuses,
        "rejected_headers_or_crc": rejected,
        "skipped_bytes": skipped,
        "incomplete_candidate_tail_bytes": partial,
    }


def inspect_file(path):
    if not path.is_file():
        raise ValueError(f"expected a saved regular file: {path}")
    with path.open("rb") as source:
        data = source.read(MAX_FILE_BYTES + 1)
    if len(data) > MAX_FILE_BYTES:
        raise ValueError(f"capture exceeds {MAX_FILE_BYTES} bytes: {path}")
    return inspect(data)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--host-to-mcu", type=Path)
    parser.add_argument("--mcu-to-host", type=Path)
    args = parser.parse_args()
    inputs = {direction: path for direction, path in vars(args).items() if path is not None}
    if not inputs:
        parser.error("supply at least one saved direction")
    try:
        summaries = {direction: inspect_file(path) for direction, path in inputs.items()}
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    print(json.dumps(summaries, indent=2))


if __name__ == "__main__":
    main()
