"""Offline cross-artifact check for the native receiver media bridge.

Compares the independently authored C backend, the Go wire codec, the upstream
patch script and the lab configuration. Nothing is executed, no audio device is
opened and no receiver or speaker is contacted. Exit status is non-zero when any
check fails, so drift between the halves fails closed.
"""
from __future__ import annotations

import hashlib
import json
import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).resolve().parents[3]
FILES = {
    "adapter": ROOT / "adapters" / "shairport" / "audio_native.c",
    "wire": ROOT / "internal" / "airplay" / "wire.go",
    "peer": ROOT / "internal" / "airplay" / "peer.go",
    "probe": ROOT / "tools" / "airplayprobe" / "main.go",
    "media_probe": ROOT / "tools" / "receivers" / "media" / "probe_media.py",
    "patch": ROOT / "tools" / "receivers" / "media" / "patch_upstream.py",
    "config": ROOT / "tools" / "receivers" / "media" / "shairport-native.conf",
    "dockerfile": ROOT / "tools" / "receivers" / "media" / "Dockerfile",
}

PINNED_UPSTREAM = "0a34fbda83724cc06266aadcf7c88acc8fef4e7d"
CALLBACKS = ("get_configuration", "configure", "play", "stop", "flush", "prepare")
BOUND_CALL_SITES = 15

checks: list[dict] = []


def record(check_id: str, ok: bool, detail: str) -> None:
    checks.append({"id": check_id, "result": "pass" if ok else "fail", "detail": detail})


def read(name: str) -> str:
    return FILES[name].read_text(encoding="utf-8")


def go_writes(wire: str) -> dict[int, int]:
    body = wire.split("func encode(", 1)[1]
    writes: dict[int, int] = {0: 4}
    for width, start, end in re.findall(r"PutUint(16|32|64)\(b\[(\d+):(\d+)\]", body):
        writes[int(start)] = int(width) // 8
        if int(end) - int(start) != int(width) // 8:
            raise ValueError(f"unexpected Go slice b[{start}:{end}] for width {width}")
    for start, end in re.findall(r"copy\(b\[(\d+):(\d+)\]", body):
        writes[int(start)] = int(end) - int(start)
    if "copy(b, magic)" not in body:
        raise ValueError("Go encode lost its magic copy")
    return writes


def c_writes(adapter: str) -> dict[int, int]:
    body = adapter.split("static void header(", 1)[1].split("static int exchange(", 1)[0]
    writes: dict[int, int] = {}
    if not re.search(r'memcpy\(h,"SPSN",4\)', body):
        raise ValueError("C header lost the fixed request magic")
    writes[0] = 4
    for width, start in re.findall(r"put(16|32|64)\(h\+(\d+),", body):
        writes[int(start)] = int(width) // 8
    for start in re.findall(r"memcpy\(h\+(\d+),nonce,16\)", body):
        writes[int(start)] = 16
    return writes


def main(destination: pathlib.Path | None = None) -> int:
    adapter, wire, peer = read("adapter"), read("wire"), read("peer")
    probe, patch, config, dockerfile = read("probe"), read("patch"), read("config"), read("dockerfile")
    media_probe = read("media_probe")

    go_header = int(re.search(r"const HeaderBytes = (\d+)", wire).group(1))
    go_payload = int(re.search(r"const MaxPayload = (\d+)", wire).group(1))
    c_header = int(re.search(r"#define NATIVE_HEADER (\d+)u", adapter).group(1))
    c_payload = int(re.search(r"#define NATIVE_PAYLOAD (\d+)u", adapter).group(1))
    record("wire.header_bytes", go_header == c_header, f"go={go_header} c={c_header}")
    record("wire.payload_max", go_payload == c_payload, f"go={go_payload} c={c_payload}")

    go_ops = {n: int(v) for n, v in re.findall(r"^\s*(\w+)\s+Operation\s*=\s*(\d+)$", wire, re.M)}
    go_effect = {n: int(v) for n, v in re.findall(r"^\s*(\w+)\s+Effect\s*=\s*(\d+)$", wire, re.M)}
    blocks = re.findall(r"enum \{([^}]*)\}", adapter)
    if len(blocks) != 2:
        raise ValueError("expected exactly two native enums")
    c_ops = {n.upper(): int(v) for n, v in re.findall(r"N_(\w+)=(\d+)", blocks[0])}
    c_effect = {n.upper(): int(v) for n, v in re.findall(r"N_(\w+)=(\d+)", blocks[1])}
    normalize = lambda mapping: {k.lower().replace("_", ""): v for k, v in mapping.items()}
    record(
        "wire.operations",
        normalize(go_ops) == normalize(c_ops) and len(go_ops) == 7,
        f"go={sorted(go_ops.items())} c={sorted(c_ops.items())}",
    )
    record(
        "wire.effects",
        normalize(go_effect) == normalize(c_effect) and len(go_effect) == 3,
        f"go={sorted(go_effect.items())} c={sorted(c_effect.items())}",
    )

    expected = go_writes(wire)
    expected.pop(84, None)  # the acknowledgement effect is written by the reply path, not header()
    actual = c_writes(adapter)
    record(
        "wire.header_layout",
        expected == actual and len(actual) == 17,
        f"fields={len(actual)} mismatched={sorted(set(expected.items()) ^ set(actual.items()))}",
    )
    ack_offset = re.search(r"get16\(response\+(\d+)\)", adapter)
    ack_write = re.search(r"put16\(response\+(\d+),0\)", adapter)
    record(
        "wire.ack_effect_offset",
        bool(ack_offset and ack_write and int(ack_offset.group(1)) == 84 == int(ack_write.group(1))),
        "acknowledgement effect shares offset 84 with the Go reply encoder",
    )
    record(
        "wire.reserved_zero",
        'Uint16(b[84:86]) != 0' in wire
        and 'Uint16(b[86:88]) != 0' in wire
        and 'Uint64(b[88:96]) != 0' in wire
        and "memset(h,0,NATIVE_HEADER)" in adapter,
        "Go rejects any reserved request byte; C zero-fills the whole header first",
    )
    record(
        "wire.magic",
        '"SPSA"' in adapter
        and 'memcmp(response,"SPSA",4)' in adapter
        and 'string(b[:4]) != "SPSN"' in wire
        and 'encode(h, "SPSA", effect)' in peer
        and 'memcpy(response,"SPSN",4)' in adapter,
        "request magic SPSN and reply magic SPSA agree across both halves",
    )

    record("patch.pinned_commit", patch.count(PINNED_UPSTREAM) == 1, f"pinned={PINNED_UPSTREAM}")
    record(
        "patch.output_registration",
        "&audio_native," in patch
        and "shairport_sync_SOURCES = audio_native.c shairport.c" in patch
        and 'static audio_output *outputs[] = {' in patch,
        "native backend is inserted into the upstream output table and build",
    )
    callback_pattern = re.search(r"output->\((get_configuration\|configure\|play\|stop\|flush\|prepare)\)\\\(", patch)
    initializer = adapter.split("audio_output audio_native=", 1)[1]
    members = set(re.findall(r"\.(\w+)=", initializer))
    record(
        "patch.callback_binding",
        f"assert count=={BOUND_CALL_SITES},count" in patch
        and bool(callback_pattern)
        and set(callback_pattern.group(1).split("|")) == set(CALLBACKS)
        and set(CALLBACKS) <= members,
        f"call_sites={BOUND_CALL_SITES} callbacks={sorted(CALLBACKS)} adapter_members={sorted(members)}",
    )
    record(
        "patch.init_fail_closed",
        'die("native backend initialization failed' in patch
        and "speaker_native_init_status" in patch
        and "if(effect!=N_ACCEPTED)return EIO;" in adapter,
        "startup aborts when the native backend cannot handshake",
    )

    record(
        "config.backend_selected",
        'output_backend = "native"' in config
        and '.name="native"' in adapter
        and 'config_lookup_string(config.cfg,"native.socket",&path)' in adapter,
        "config selects the native backend and both sides agree on the native.socket key",
    )
    record(
        "config.format_matches",
        'output_format = "S16_LE"' in config
        and "output_rate = 44100" in config
        and "output_channels = 2" in config
        and "SPS_FORMAT_S16_LE" in adapter
        and "Encoding: pcm.S16LE" in probe
        and "Rate: 44100, Channels: 2" in probe,
        "lab format is S16LE/44100/2 in config, adapter and Go peer",
    )
    record(
        "config.socket_path_matches",
        'socket = "/tmp/sps-native/control.sock"' in config
        and 'directory := "/tmp/sps-native"' in probe
        and 'path := directory + "/control.sock"' in probe,
        "single private control socket path shared by config and probe",
    )

    record(
        "adapter.connection_binding",
        (adapter.count("calling_connection==owner_connection") + adapter.count("calling_connection!=owner_connection")) >= 3
        and "extern int terminate_conn(int connection_number);" in adapter
        and "extern void speaker_native_connection(unsigned int connection);" in patch
        and "speaker_native_connection((unsigned int)conn->connection_number)" in patch,
        "every media callback is bound to the owning upstream connection",
    )
    record(
        "adapter.no_audio_device",
        not re.search(r"snd_pcm|pulse|/dev/snd|ALSA", adapter),
        "adapter never opens a physical audio device",
    )
    record(
        "adapter.nonce_binding",
        'getenv("SPEAKER_NATIVE_NONCE")' in adapter
        and "strlen(identity)!=32" in adapter
        and '"SPEAKER_NATIVE_NONCE=" + nonce' in probe,
        "32-hex-character nonce is required by both sides",
    )
    record(
        "dockerfile.pinned_patch",
        "COPY audio_native.c /src/shairport-sync/audio_native.c" in dockerfile
        and "python3 /opt/lab/patch_upstream.py" in dockerfile
        and "--with-airplay-2" in dockerfile,
        "lab image builds the pinned tree with the patch before compilation",
    )

    flags = ("-stop-after-frames", "-crash-after-frames")
    record(
        "probe.scenarios_match",
        all(flag in probe and flag in media_probe for flag in flags)
        and "NATIVE_MANAGED_STOP" in media_probe
        and "NATIVE_RECEIVER_DEATH" in media_probe,
        "media probe drives the same managed-stop and forced-death flags the Go supervisor defines",
    )
    record(
        "probe.scenarios_are_exclusive",
        "are exclusive" in probe
        and '*stop > 0 && *crash > 0' in probe
        and "managed and death" in media_probe,
        "neither side permits a managed stop and a forced death in the same run",
    )

    report = {
        "scope": "offline cross-artifact check of the native receiver media bridge; no receiver, audio device or speaker involved",
        "files": [
            {
                "path": path.relative_to(ROOT).as_posix(),
                "bytes": path.stat().st_size,
                "sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
            }
            for path in FILES.values()
        ],
        "checks": checks,
        "failures": sum(1 for c in checks if c["result"] != "pass"),
    }
    text = json.dumps(report, indent=2) + "\n"
    if destination is None:
        sys.stdout.write(text)
    else:
        destination.write_text(text, encoding="utf-8")
        sys.stdout.write(f"{len(checks)} checks, {report['failures']} failures -> {destination}\n")
    return 1 if report["failures"] else 0


if __name__ == "__main__":
    if len(sys.argv) > 2:
        sys.stderr.write("usage: check_contract.py [report.json]\n")
        raise SystemExit(2)
    target = pathlib.Path(sys.argv[1]) if len(sys.argv) == 2 else None
    raise SystemExit(main(target))
