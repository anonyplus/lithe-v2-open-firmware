#!/usr/bin/env python3
"""
NAND Flash OOB Acquisition Tool for Lithe Audio V2
Streams raw NAND pages (4096 bytes data + 128 bytes OOB = 4224 bytes/page)
via busybox nanddump over the local diagnostic socket.
"""

import sys
import os
import socket
import time
import hashlib
import json
from pathlib import Path

PAGE_DATA = 4096
PAGE_OOB = 128
PAGE_TOTAL = PAGE_DATA + PAGE_OOB  # 4224 bytes

PARTITIONS = [
    {"name": "mtd0",  "label": "block0",           "size": 0x00040000},
    {"name": "mtd1",  "label": "pre-bootloader",   "size": 0x00200000},
    {"name": "mtd2",  "label": "post-bootloader",  "size": 0x00200000},
    {"name": "mtd3",  "label": "postbootloaderB",  "size": 0x00200000},
    {"name": "mtd4",  "label": "factory_setting",  "size": 0x00500000},
    {"name": "mtd5",  "label": "tz_en",            "size": 0x00500000},
    {"name": "mtd6",  "label": "tz_en-B",          "size": 0x00100000},
    {"name": "mtd7",  "label": "bootimgs",         "size": 0x00a00000},
    {"name": "mtd8",  "label": "bootimgs_B",       "size": 0x00a00000},
    {"name": "mtd9",  "label": "rootfs",           "size": 0x03c00000},
    {"name": "mtd10", "label": "app",              "size": 0x0c800000},
    {"name": "mtd11", "label": "bsl",              "size": 0x00500000},
    {"name": "mtd12", "label": "fw_stat",          "size": 0x00200000},
    {"name": "mtd13", "label": "fenv",             "size": 0x00040000},
    {"name": "mtd14", "label": "cenv",             "size": 0x00040000},
    {"name": "mtd15", "label": "senv",             "size": 0x00040000},
    {"name": "mtd16", "label": "localstorage",     "size": 0x0cf00000},
]


def dump_partition(host: str, port: int, part: dict, out_dir: Path) -> dict:
    name = part["name"]
    label = part["label"]
    data_size = part["size"]
    pages = data_size // PAGE_DATA
    expected_bytes = pages * PAGE_TOTAL

    out_file = out_dir / f"{name}-{label}-raw-oob.img"
    print(f"[*] Dumping {name} ({label}): {data_size} bytes data -> {expected_bytes} bytes raw ({pages} pages)...")

    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.settimeout(10.0)
    s.connect((host, port))
    banner = b""
    while b"CONNECTED!!" not in banner:
        chunk = s.recv(64)
        if not chunk:
            break
        banner += chunk

    if b"CONNECTED!!" not in banner:
        s.close()
        raise RuntimeError(f"Unexpected banner from {host}: {banner}")

    cmd = f"busybox nanddump -f - /dev/mtd/{name}\r\n".encode()
    s.sendall(cmd)

    prefix = s.recv(1)
    if prefix != b">":
        # May receive initial byte
        pass

    sha256 = hashlib.sha256()
    received = 0
    start_time = time.time()

    with open(out_file, "wb") as f:
        while received < expected_bytes:
            chunk_size = min(65536, expected_bytes - received)
            chunk = s.recv(chunk_size)
            if not chunk:
                break
            f.write(chunk)
            sha256.update(chunk)
            received += len(chunk)
            if received % (10 * 1024 * 1024) < 65536:
                elapsed = time.time() - start_time
                mb = received / (1024 * 1024)
                rate = mb / elapsed if elapsed > 0 else 0
                pct = (received / expected_bytes) * 100
                print(f"    Progress: {mb:.1f} MB ({pct:.1f}%) at {rate:.2f} MB/s", end="\r", flush=True)

    s.close()
    elapsed = time.time() - start_time
    rate = (received / (1024 * 1024)) / elapsed if elapsed > 0 else 0
    print(f"\n[+] Completed {name}: {received} bytes in {elapsed:.1f}s ({rate:.2f} MB/s)")

    passed = (received == expected_bytes)
    return {
        "partition": name,
        "label": label,
        "file": out_file.name,
        "data_bytes": data_size,
        "raw_bytes": received,
        "expected_bytes": expected_bytes,
        "pages": pages,
        "sha256": sha256.hexdigest(),
        "elapsed_seconds": round(elapsed, 2),
        "passed": passed
    }


def main():
    if len(sys.argv) < 3:
        print("Usage: dump_oob.py <HOST_IP> <OUTPUT_DIR> [PARTITION_NAME]")
        sys.exit(1)

    host = sys.argv[1]
    out_dir = Path(sys.argv[2])
    out_dir.mkdir(parents=True, exist_ok=True)

    filter_name = sys.argv[3] if len(sys.argv) > 3 else None

    targets = [p for p in PARTITIONS if filter_name is None or p["name"] == filter_name]
    if not targets:
        print(f"Error: No partition matching '{filter_name}'")
        sys.exit(1)

    results = []
    for part in targets:
        time.sleep(0.5)  # Clean pause between commands
        res = dump_partition(host, 23, part, out_dir)
        results.append(res)

    manifest_path = out_dir / "oob-manifest.json"
    with open(manifest_path, "w") as f:
        json.dump(results, f, indent=2)
    print(f"\n[+] Manifest written to {manifest_path}")


if __name__ == "__main__":
    main()
