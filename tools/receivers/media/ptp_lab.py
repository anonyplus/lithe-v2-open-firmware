"""Fail-closed helpers for the two-container PTP media probe."""
import json
import os
from pathlib import Path
import socket
import struct
import subprocess
import time


def validate_network(address):
    names = sorted(name for _, name in socket.if_nameindex())
    links = json.loads(subprocess.check_output(["ip", "-j", "address", "show", "dev", "eth0"], timeout=5))
    addresses = [(item["local"], item["prefixlen"]) for item in links[0]["addr_info"]]
    routes = json.loads(subprocess.check_output(["ip", "-j", "route", "show"], timeout=5))
    routes6 = json.loads(subprocess.check_output(["ip", "-j", "-6", "route", "show"], timeout=5))
    expected_names = ["eth0", "lo"]
    if os.environ.get("SPEAKER_PTP_GUEST") == "group":
        expected_names += ["tap2", "tap4"]
        network = json.loads(subprocess.check_output(["ip", "-j", "-d", "link", "show"], timeout=5))
        devices = {link["ifname"]: link for link in network}
        bridge = devices.get("eth0", {}).get("linkinfo", {})
        if bridge.get("info_kind") != "bridge" or any(
                devices.get(tap, {}).get("master") != "eth0"
                or devices.get(tap, {}).get("linkinfo", {}).get("info_kind") != "tun"
                for tap in ("tap2", "tap4")):
            raise RuntimeError("unexpected private guest bridge")
    if (names != expected_names or addresses != [(address, 29)] or routes6
            or [(r.get("dst"), r.get("dev")) for r in routes] != [("192.0.2.0/29", "eth0")]):
        raise RuntimeError("unexpected network interfaces, addresses or routes")


def observe_clock(probe, path):
    """Read matched, changing SMI 11 records while Shairport runs."""
    previous = None
    samples = 0
    marker = Path("/tmp/sps-native/ptp-ready")
    temporary = marker.with_suffix(".tmp")
    deadline = time.monotonic() + 55
    while probe.poll() is None and time.monotonic() < deadline:
        try:
            data = path.read_bytes()
        except FileNotFoundError:
            data = b""
        if len(data) == 88 and struct.unpack_from("<H", data)[0] == 11:
            primary = struct.unpack_from("<5Q", data, 8)
            secondary = struct.unpack_from("<5Q", data, 48)
            clock, local, *_ = primary
            if primary == secondary and clock and local:
                if previous is None or clock != previous[0]:
                    samples = 0
                    previous = None
                    marker.unlink(missing_ok=True)
                if previous is None or local > previous[1]:
                    samples += 1
                    previous = clock, local
                    if samples == 3:
                        temporary.write_text(f"{clock:016x}\n")
                        temporary.replace(marker)
        time.sleep(.025)
    return {"smi": 11 if samples else None, "matched_advancing_samples": samples,
            "grandmaster": f"{previous[0]:016x}" if previous else None}
