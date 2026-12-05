"""Verify the NQPTP ABI candidate with the pinned old loader in the lab."""
import hashlib
import json
import os
from pathlib import Path
import re
import socket
import subprocess

build = Path("/tmp/nqptp-abi")
lib = build / "sysroot/usr/arm-linux-gnueabihf/lib"
candidate = build / "nqptp"
loader = lib / "ld-linux-armhf.so.3"
modern = Path("/opt/native/bin/nqptp")
qemu = ["/usr/bin/qemu-arm", "-cpu", "cortex-a9"]
legacy = [*qemu, str(loader), "--inhibit-cache", "--library-path", str(lib)]


def checked(*args):
    return subprocess.check_output(args, text=True, stderr=subprocess.STDOUT, timeout=10)


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def validate_namespace():
    if os.environ.get("NATIVE_AP2_PTP") == "1":
        from ptp_lab import validate_network
        secondary = os.environ.get("NATIVE_PTP_GROUP") == "1" and os.environ.get("NATIVE_PTP_SECONDARY") == "1"
        validate_network("192.0.2.4" if secondary else "192.0.2.2")
    elif sorted(name for _, name in socket.if_nameindex()) != ["lo"]:
        raise RuntimeError("the ABI probe requires an isolated namespace")


def audit():
    validate_namespace()

    headers = checked("arm-linux-gnueabihf-readelf", "-hAl", str(candidate))
    dynamic = checked("arm-linux-gnueabihf-readelf", "-dV", str(candidate))
    imports = sorted(
        set(re.findall(r"GLIBC_(\d+\.\d+(?:\.\d+)?)", dynamic)),
        key=lambda value: tuple(map(int, value.split("."))),
    )
    if not imports or tuple(map(int, imports[-1].split("."))) > (2, 27):
        raise RuntimeError("the executable exceeds the studied glibc ceiling")
    if not all(part in headers for part in ("ARM", "Tag_CPU_arch: v7", "Tag_ABI_VFP_args: VFP registers",
                                            "Requesting program interpreter: /lib/ld-linux-armhf.so.3")):
        raise RuntimeError("unexpected ARM target or ELF interpreter")
    if "(RUNPATH)" in dynamic or "(RPATH)" in dynamic:
        raise RuntimeError("the candidate must not carry a lab library search path")

    linked = checked(*legacy, "--list", str(candidate))
    resolved = dict(re.findall(r"^\s*(\S+)\s+=>\s+(/\S+)\s+\(", linked, re.M))
    needed = set(re.findall(r"Shared library: \[(.*?)\]", dynamic))
    if not needed <= resolved.keys() or not all(Path(path).resolve().is_relative_to(lib) for path in resolved.values()):
        raise RuntimeError("the loader did not use only the isolated glibc 2.27 libraries")
    version = checked(*legacy, str(candidate), "-V").strip()
    if "smi11" not in version:
        raise RuntimeError("unexpected NQPTP shared-memory interface version")

    incompatible = subprocess.run([*legacy, str(modern), "-V"], capture_output=True, text=True, timeout=10)
    if not incompatible.returncode or "GLIBC_2.34" not in incompatible.stderr or "not found" not in incompatible.stderr:
        raise RuntimeError("the old-loader negative control did not reject the modern binary")

    return {
        "candidate_sha256": sha(candidate),
        "candidate_bytes": candidate.stat().st_size,
        "arm_v7_hard_float": True,
        "interpreter": "/lib/ld-linux-armhf.so.3",
        "glibc_imports": imports,
        "needed": sorted(needed),
        "old_loader_sha256": sha(loader),
        "resolved_libraries_sha256": {name: sha(Path(path)) for name, path in sorted(resolved.items())},
        "version": version,
        "modern_control_sha256": sha(modern),
        "modern_control_rejected_for_glibc_2_34": True,
        "compiler": checked("arm-linux-gnueabihf-gcc", "--version").splitlines()[0],
        "emulator": checked(*qemu[:1], "--version").splitlines()[0],
    }


if __name__ == "__main__":
    print(json.dumps(audit(), indent=2))
