"""Offline, version-pinned inspection of the 17 November installed MCU readback.

Reads a private file only; no serial/SWD/network, emulation, patching or flashing.
The report contains structural facts, not firmware bodies or device settings.
"""
import argparse
import hashlib
import json
from pathlib import Path
import struct

SIZE = 512 * 1024
SHA256 = "1f5ffcf6740955e5a2adf2050cf74f1645a4d049e13d878f37228ff404c74ea5"


def decode_data(data, start, length, source_end):
    """Decode the bounded literal/zero/back-reference scatter-load format."""
    if not (0 <= start <= source_end <= len(data) and 0 <= length <= 32768):
        raise ValueError("invalid initialized-data bounds")
    out = bytearray()
    pos = start

    def byte():
        nonlocal pos
        if pos >= source_end:
            raise ValueError("truncated initialized-data stream")
        value = data[pos]
        pos += 1
        return value

    def append(value):
        if len(out) >= length:
            raise ValueError("initialized-data output overrun")
        out.append(value)

    while len(out) < length:
        control = byte()
        literals = control & 7 or byte()
        count = control >> 4 or byte()
        if literals == 0:
            raise ValueError("zero literal count")
        for _ in range(literals - 1):
            append(byte())
        if control & 8:
            distance = byte()
            if distance == 0 or distance > len(out):
                raise ValueError("invalid initialized-data back reference")
            for _ in range(count + 2):
                append(out[-distance])
        else:
            for _ in range(count):
                append(0)
    return bytes(out), pos - start


def queue_counterexample():
    # Independent FIFO expectation: distinct accepted events must emerge in order.
    expected = [1, 2, 3, 4, 5]
    slots = [0] * 20
    for producer, value in enumerate(expected):
        slots[producer & (20 - 1)] = value
    observed = [slots[consumer & (20 - 1)] for consumer in range(len(expected))]
    return {"accepted": expected, "dequeued": observed, "fifo_order_preserved": observed == expected}


def inspect(data):
    if len(data) != SIZE or hashlib.sha256(data).hexdigest() != SHA256:
        raise ValueError("unknown MCU image; this address map applies only to the matched installed readback")
    start, dest, length, decoder = struct.unpack_from("<IIII", data, 0x1441c)
    if (start, dest, length, decoder) != (0x0801443c, 0x200000b8, 708, 0x080084a2):
        raise ValueError("scatter-load descriptor mismatch")
    initialized, consumed = decode_data(data, start - 0x08000000, length, 0x145c4)

    def string(pointer):
        if not 0x08014000 <= pointer < 0x0801441c:
            raise ValueError("diagnostic string outside pinned table")
        offset = pointer - 0x08000000
        end = data.index(0, offset, 0x1441c)
        return data[offset:end].decode("ascii")

    commands = []
    for ram in range(0x1c0, 0x359, 12):
        name, help_text, callback = struct.unpack_from("<III", initialized, ram - 0xb8)
        if not callback & 1 or not 0x08008000 < callback < 0x08011b00:
            raise ValueError("invalid diagnostic callback")
        commands.append({"name": string(name), "help": string(help_text), "entry": f"0x{callback & ~1:08x}"})
    normal_led = [{"selector": a, "pattern": b, "timing_ticks": c}
                  for a, b, c in struct.iter_unpack("<BBH", data[0x11b1c:0x11b94])]
    event_led = [{"selector": a, "pattern": b, "timing_ticks": c}
                 for a, b, c in struct.iter_unpack("<BBH", data[0x11b94:0x11bb4])]
    return {
        "schema_version": 1, "evidence_kind": "pinned_static_readback_analysis",
        "image_bytes": len(data), "image_sha256": SHA256,
        "hardware_writes": False, "vendor_instructions_executed": False,
        "vectors": {"boot": [f"0x{x:08x}" for x in struct.unpack_from("<II", data)],
                    "application": [f"0x{x:08x}" for x in struct.unpack_from("<II", data, 0x8000)]},
        "initialized_data": {"bytes": length, "compressed_bytes": consumed,
                             "sha256": hashlib.sha256(initialized).hexdigest()},
        "diagnostic_commands": commands,
        "led": {"engine": "0x0800b834", "output": "0x0800c5c0",
                "selector": "0x0800c5fc", "diagnostic_is_read_only": True,
                "channels": [
                    {"logical": 0, "compare_register": "0x40000434"},
                    {"logical": 1, "compare_register": "0x4000083c"},
                    {"logical": 2, "compare_register": "0x40000438"}],
                "level_limit": 100, "physical_rgb_order_verified": False,
                "arbitrary_rgb_wire_command_verified": False,
                "normal_table": normal_led, "event_table": event_led},
        "event_queue": {"initializer": "0x08009800", "capacity": 20,
                        "enqueue": "0x0800cfb6", "dequeue": "0x0800cf92",
                        "index_formula": "counter & (capacity - 1)",
                        "counterexample": queue_counterexample(),
                        "household_failure_cause_proven": False},
        "limits": ["Static discovery/decompilation is not complete semantic understanding.",
                   "Diagnostic table membership does not make a command safe to run.",
                   "PWM register addresses do not establish LED colours or board nets.",
                   "No live UART timing, electrical output, restore or replacement-runtime test occurred."],
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", type=Path)
    args = parser.parse_args()
    try:
        with args.image.open("rb") as source:
            result = inspect(source.read(SIZE + 1))
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
