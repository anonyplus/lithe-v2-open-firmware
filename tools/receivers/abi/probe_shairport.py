
"""Check the Shairport ARM runtime closure inside the isolated receiver lab."""
import json
from pathlib import Path
import re
from probe_nqptp import checked, qemu, sha, validate_namespace

build = Path("/tmp/shairport-abi")
sysroot = build / "sysroot"
cross = sysroot / "usr/arm-linux-gnueabihf/lib"
library_dirs = [
    cross,
    sysroot / "lib/arm-linux-gnueabihf",
    sysroot / "usr/lib/arm-linux-gnueabihf",
    sysroot / "opt/receiver-ffmpeg/lib",
]
candidate = build / "shairport-sync"
loader = cross / "ld-2.27.so"
legacy = [*qemu, str(loader), "--inhibit-cache", "--library-path", ":".join(map(str, library_dirs))]


def imports(path):
    versions = checked("arm-linux-gnueabihf-readelf", "-V", str(path))
    needs = versions.partition("Version needs section")[2]
    return sorted(
        set(re.findall(r"GLIBC_(\d+\.\d+(?:\.\d+)?)", needs)),
        key=lambda value: tuple(map(int, value.split("."))),
    )


def audit():
    validate_namespace()

    headers = checked("arm-linux-gnueabihf-readelf", "-hAl", str(candidate))
    if not all(part in headers for part in ("ARM", "Tag_CPU_arch: v7", "Tag_ABI_VFP_args: VFP registers",
                                            "Requesting program interpreter: /lib/ld-linux-armhf.so.3")):
        raise RuntimeError("unexpected ARM target or ELF interpreter")
    dynamic = checked("arm-linux-gnueabihf-readelf", "-d", str(candidate))
    if "(RUNPATH)" in dynamic or "(RPATH)" in dynamic:
        raise RuntimeError("the candidate must not carry a lab library search path")
    needed = set(re.findall(r"Shared library: \[(.*?)\]", dynamic))

    loaded = checked(*legacy, "--list", str(candidate))
    resolved = dict(re.findall(r"^\s*(\S+)\s+=>\s+(/\S+)\s+\(", loaded, re.M))
    if not needed <= resolved.keys() or not all(Path(path).resolve().is_relative_to(sysroot) for path in resolved.values()):
        raise RuntimeError("the loader resolved a dependency outside the glibc 2.27 sysroot")

    libraries = {}
    for name, file in [("shairport-sync", candidate), *sorted(resolved.items())]:
        path = Path(file)
        required = imports(path)
        if required and tuple(map(int, required[-1].split("."))) > (2, 27):
            raise RuntimeError(f"{name} imports GLIBC_{required[-1]}")
        libraries[name] = {"sha256": sha(path), "glibc_imports": required}
    version = checked(*legacy, str(candidate), "-V").strip()
    if not all(feature in version for feature in ("AirPlay2", "smi11", "Avahi", "soxr")):
        raise RuntimeError("the receiver is missing required build features")
    components = (build / "ffmpeg/config_components.h").read_text()
    decoders = ["AAC", "ALAC", "PCM_S16BE"]
    if not all(f"#define CONFIG_{decoder}_DECODER 1" in components for decoder in decoders):
        raise RuntimeError("the FFmpeg build is missing a required decoder")

    return {
        "version": version,
        "arm_v7_hard_float": True,
        "candidate_bytes": candidate.stat().st_size,
        "interpreter": "/lib/ld-linux-armhf.so.3",
        "loader_sha256": sha(loader),
        "ffmpeg_decoders": decoders,
        "needed": sorted(needed),
        "closure": libraries,
    }


if __name__ == "__main__":
    print(json.dumps(audit(), indent=2))
