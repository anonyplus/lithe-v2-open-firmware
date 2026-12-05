"""Compare two saved raw MCU main-flash readbacks. Never opens a device."""

import argparse
import hashlib
import json
from pathlib import Path

MAIN_FLASH_BASE = 0x08000000
APP_OFFSET = 0x8000
APP_SIZE = 50_832
APP_SHA256 = "692e10ef7d228eabef7e0b23c936037e4f54b7522e01a738f9bc39b74d5cb995"
SETTINGS_OFFSET = 0x3F800
PAGE_SIZE = 0x800


def read_dump(path: Path, expected_size: int) -> bytes:
    if not path.is_file():
        raise ValueError("readback must be a saved regular file")
    with path.open("rb") as file:
        data = file.read(expected_size + 1)
    if len(data) != expected_size:
        raise ValueError("readback length does not match the declared main-flash size")
    return data


def classify_region(data: bytes) -> str:
    if data == b"\xff" * len(data):
        return "all_ff"
    if data == b"\x00" * len(data):
        return "all_zero"
    return "nonblank"


def inspect(first: Path, second: Path, expected_size: int) -> dict:
    data = read_dump(first, expected_size)
    repeated = read_dump(second, expected_size)
    if first.samefile(second):
        raise ValueError("supply two separate files from separate acquisitions")
    if data != repeated:
        raise ValueError("readback bytes differ")
    if classify_region(data) != "nonblank":
        raise ValueError("entire readback is all zero or all FF")
    app = data[APP_OFFSET:APP_OFFSET + APP_SIZE]
    settings = data[SETTINGS_OFFSET:SETTINGS_OFFSET + PAGE_SIZE]
    return {
        "scope": "Offline equality and archived-span comparison of raw main flash",
        "assumed_base": f"0x{MAIN_FLASH_BASE:08x}",
        "declared_main_flash_bytes": expected_size,
        "readback_bytes_match": True,
        "pre_application_region": classify_region(data[:APP_OFFSET]),
        "archived_15482_application_span_matches": hashlib.sha256(app).hexdigest() == APP_SHA256,
        "archived_settings_page": f"0x{MAIN_FLASH_BASE + SETTINGS_OFFSET:08x}",
        "archived_settings_page_bytes": len(settings),
        "archived_settings_page_content_class": classify_region(settings),
        "exact_installed_chip_confirmed_by_tool": False,
        "option_bytes_checked": False,
        "restore_verified": False,
    }


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("first", type=Path)
    parser.add_argument("second", type=Path)
    parser.add_argument("--flash-size", type=int, choices=(262144, 524288), required=True,
                        help="main-flash bytes confirmed separately from the exact part")
    args = parser.parse_args()
    try:
        report = inspect(args.first, args.second, args.flash_size)
    except (OSError, ValueError) as exc:
        parser.exit(1, f"readback rejected: {exc}\n")
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
