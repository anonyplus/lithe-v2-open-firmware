"""Verify console and LUCI device references in the archived 15482 V2 carrier."""

import argparse
import hashlib
import json
from pathlib import Path
import re
import struct


IMAGE_SHA256 = "6ee5aeaf2d82cbc7d5a00e00dd039432aa34f87063df27babf73d68ba2b1178b"
INIT_SHA256 = "51b6b8114f94db0a48a991396f4f19535ee9713df8c30565b969539ff1e5e8c3"
RC_SHA256 = "729f6f92c03f6153ecc7473b3e02bd4569615edf05a9dfc79c58fc34749c651b"
LUCI_SHA256 = "5d841d16071d1009b02cf505102f9d49c763887156a0d0d57e627af2ac6d51d3"


def verified(path, digest):
    data = path.read_bytes()
    if hashlib.sha256(data).hexdigest() != digest:
        raise ValueError(f"digest mismatch: {path.name}")
    return data


def elf_bytes(data, address, size):
    if data[:6] != b"\x7fELF\x01\x01" or struct.unpack_from("<H", data, 18)[0] != 40:
        raise ValueError("expected ELF32 little-endian ARM")
    phoff = struct.unpack_from("<I", data, 28)[0]
    stride, count = struct.unpack_from("<HH", data, 42)
    for i in range(count):
        kind, offset, virtual, _, file_size = struct.unpack_from("<5I", data, phoff + i * stride)
        relative = address - virtual
        if kind == 1 and 0 <= relative <= file_size - size:
            return data[offset + relative:offset + relative + size]
    raise ValueError(f"unmapped ELF address {address:#x}")


def string_at(data, address):
    return elf_bytes(data, address, 32).split(b"\0", 1)[0].decode("ascii")


def literal(data, address, pc):
    displacement = struct.unpack("<i", elf_bytes(data, address, 4))[0]
    return pc + displacement


def inspect(image_path, objects):
    if image_path.stat().st_size != 42_028_667:
        raise ValueError("expected the 42,028,667-byte V2 carrier")
    image = verified(image_path, IMAGE_SHA256)
    init = verified(objects / INIT_SHA256, INIT_SHA256)
    rc = verified(objects / RC_SHA256, RC_SHA256).decode("ascii")
    luci = verified(objects / LUCI_SHA256, LUCI_SHA256)
    cmdline = image[0x154:0x400].split(b"\0", 1)[0]
    boot = re.search(r"(?ms)^on boot[ \t]*\n(.*?)(?=^on |^service |\Z)", rc)[1]
    gadget_functions = re.search(
        r'(?m)^\s*write /sys/class/android_usb/android0/functions "([^"]+)"', rc
    )[1].split(",")
    fallback_slot = literal(init, 0x4470, 0x440C)
    fallback = struct.unpack("<I", elf_bytes(init, fallback_slot, 4))[0]
    return {
        "image_sha256": IMAGE_SHA256,
        "component_sha256": {"init": INIT_SHA256, "init_rc": RC_SHA256, "luci_service": LUCI_SHA256},
        "carrier_console_arguments": [v.decode("ascii") for v in re.findall(rb"\bconsole=([^\s]+)", cmdline)],
        "init_boot_starts_console": bool(re.search(r"(?m)^    start console\s*$", boot)),
        "init_console_runs_root_mksh": bool(re.search(r"(?m)^service console /bin/mksh -i\s*\n    console\s*\n    user root\s*$", rc)),
        "init_console_usb_host_device": string_at(init, literal(init, 0x4468, 0x43D0)),
        "init_console_initial_fallback": string_at(init, fallback),
        "init_console_open_error_fallback": string_at(init, literal(init, 0x4474, 0x4424)),
        "init_configured_gadget_functions": gadget_functions,
        "luci_console_gate_commands": [
            string_at(luci, literal(luci, 0x113E4, 0x11386)),
            string_at(luci, literal(luci, 0x113E8, 0x11390)),
        ],
        "luci_uart_open_order": [
            string_at(luci, literal(luci, 0x112A0, 0x1113A)),
            string_at(luci, literal(luci, 0x112A4, 0x11144)),
        ],
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image", type=Path)
    parser.add_argument("objects", type=Path, help="objects directory of the private replica vault")
    args = parser.parse_args()
    try:
        result = inspect(args.image, args.objects)
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
