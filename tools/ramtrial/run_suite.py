"""Run local pre-RAM regression tests and build a non-installing ARM trial bundle.

No speaker access, firmware programming, service control or deployment occurs.
Runtime probes start only own simulated loopback executables on this computer.
"""
import argparse
from datetime import datetime, timezone
import hashlib
import importlib.metadata
import json
import os
from pathlib import Path
import queue
import secrets
import shutil
import socket
import subprocess
import sys
import threading

ROOT = Path(__file__).resolve().parents[2]
PACKAGES = ["./cmd/...", "./internal/...", "./clients/...", "./tools/..."]


def attached_trial(native, probe, run, env, *, force_crash=False):
    """Exercise attach mode against an exact own child with bounded startup/stop."""
    trial_env = env | {"SPEAKER_DEV_TOKEN": secrets.token_hex(32)}
    child = subprocess.Popen([str(native), "-listen", "127.0.0.1:0", "-bridge-mode", "stock-mcu"],
                             env=trial_env, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
    address = None
    try:
        lines = queue.Queue(maxsize=1)
        threading.Thread(target=lambda: lines.put(child.stdout.readline()), daemon=True).start()
        line = lines.get(timeout=5).strip()
        prefix = "simulated backend; hardware_connected=false; listening="
        if not line.startswith(prefix): raise RuntimeError("attached fixture did not identify as simulation")
        address = line[len(prefix):]
        name = "runtime-attached-before-crash" if force_crash else "runtime-attached"
        result = json.loads(run(name, [probe, "-attach", "http://" + address, "-bridge-mode", "stock-mcu"],
                                {"SPEAKER_DEV_TOKEN": trial_env["SPEAKER_DEV_TOKEN"]}, timeout=30))
        if result["physical_effects_tested"] is not False: raise RuntimeError("attached fixture claimed hardware")
        if force_crash:
            if child.poll() is not None:
                raise RuntimeError("simulated daemon exited before the deliberate failure")
            child.kill()
            if child.wait(timeout=3) == 0:
                raise RuntimeError("forcibly stopped daemon unexpectedly exited successfully")
    finally:
        child.terminate()
        try: child.wait(timeout=3)
        except subprocess.TimeoutExpired: child.kill();child.wait(timeout=3)
        child.stdout.close()
    if address:
        host, port = address.rsplit(":", 1)
        try:
            with socket.create_connection((host, int(port)), timeout=1):
                raise RuntimeError("attached fixture listener survived termination")
        except OSError: pass
    if force_crash:
        return {"simulated_api_verified_before_failure": True, "child_exit_code": child.returncode,
                "listener_closed": True, "physical_stock_recovery_tested": False}
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go", required=True, type=Path, help="validated Go toolchain executable")
    parser.add_argument("--shell", type=Path, help="POSIX shell for syntax/negative checks")
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()
    stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%S%fZ")
    out = (args.output or ROOT / "build" / ("ram-suite-" + stamp)).resolve()
    if not out.is_relative_to(ROOT / "build"):
        parser.error("output must stay inside this project's ignored build directory")
    out.mkdir(parents=True, exist_ok=False)
    env = os.environ.copy()
    for name in ("GOOS", "GOARCH", "GOARM", "CGO_ENABLED", "GOFLAGS"):
        env.pop(name, None)
    env["GOTOOLCHAIN"] = "local"
    steps = []

    def run(name, command, extra_env=None, timeout=240, expected=0):
        print("Checking " + name, flush=True)
        result = subprocess.run([str(a) for a in command], cwd=ROOT, env=env | (extra_env or {}),
                                capture_output=True, timeout=timeout)
        (out / (name + ".stdout")).write_bytes(result.stdout)
        (out / (name + ".stderr")).write_bytes(result.stderr)
        steps.append({"check": name, "exit_code": result.returncode, "passed": result.returncode == expected})
        if result.returncode != expected:
            raise RuntimeError(name + " failed; see private build logs")
        return result.stdout

    report = {"schema_version": 1, "utc": datetime.now(timezone.utc).isoformat(),
              "scope": "local regression, own-process simulation and ARM cross-build only",
              "speaker_ram_trial_executed": False, "physical_coexistence_proven": False,
              "persistent_installation_ready": False, "steps": steps, "local_suite_passed": False}
    try:
        report["python_test_dependencies"] = {name: importlib.metadata.version(name) for name in ("cryptography", "jsonschema")}
        report["go_version"] = run("go-version", [args.go, "version"]).decode().strip()
        events = run("go-tests", [args.go, "test", "-json", "-count=1", "-timeout=120s", *PACKAGES])
        records = [json.loads(line) for line in events.splitlines() if line]
        report["go_tests"] = {"tests_passed": sum(r["Action"] == "pass" and "Test" in r for r in records),
                              "packages_passed": sum(r["Action"] == "pass" and "Test" not in r for r in records),
                              "skipped_tests": [{"package": r["Package"], "test": r["Test"]} for r in records if r["Action"] == "skip" and "Test" in r]}
        run("go-vet", [args.go, "vet", *PACKAGES])
        run("firmware-tools", [sys.executable, "-m", "unittest", "discover", "-s", "tools/firmware", "-p", "test_*.py"])
        run("coexistence-tools", [sys.executable, "-m", "unittest", "discover", "-s", "tools/ramtrial", "-p", "test_*.py"])
        shell = args.shell or shutil.which("sh")
        if shell is None:
            raise RuntimeError("POSIX shell required for RAM-script checks")
        for name in ("stage1_ram_test", "ram_stock_snapshot"):
            run(name + "-syntax", [shell, "-n", "scripts/" + name + ".sh"])
        run("reject-live-handover", [shell, "scripts/stage1_ram_test.sh", "--live"], expected=2)
        run("reject-invalid-snapshot-pid", [shell, "scripts/ram_stock_snapshot.sh", "bad-pid"], expected=2)
        suffix = ".exe" if os.name == "nt" else ""
        native = out / ("speakerd" + suffix)
        probe = out / ("runtimeprobe" + suffix)
        run("build-native-daemon", [args.go, "build", "-trimpath", "-o", native, "./cmd/speakerd"])
        run("build-native-probe", [args.go, "build", "-trimpath", "-o", probe, "./tools/runtimeprobe"])
        report["executable_profiles"] = []
        for profile in ("none", "inner", "outer", "stock-mcu"):
            for sources in (False, True):
                name = "runtime-" + profile + ("-sources" if sources else "-management")
                command = [probe, "-speakerd", native, "-bridge-mode", profile]
                if sources: command.append("-simulate-sources")
                if os.name == "nt": command.append("-force-stop")
                result = json.loads(run(name, command, timeout=60))
                if result["hardware_connected"] is not False or result["settings_checks"]["writable_fields"] != 19:
                    raise RuntimeError("runtime profile omitted settings or claimed hardware")
                report["executable_profiles"].append(result)
        report["attached_client"] = attached_trial(native, probe, run, env)
        report["deliberate_daemon_failure"] = attached_trial(native, probe, run, env, force_crash=True)
        bundle = out / "armv7-trial"
        bundle.mkdir()
        target_env = {"GOOS": "linux", "GOARCH": "arm", "GOARM": "7", "CGO_ENABLED": "0"}
        for name, package in [("speakerd", "./cmd/speakerd"), ("benchlaunch", "./tools/benchlaunch"), ("runtimeprobe", "./tools/runtimeprobe")]:
            run("build-arm-" + name, [args.go, "build", "-trimpath", "-o", bundle / name, package], target_env)
        run("build-arm-launcher-tests",
            [args.go, "test", "-c", "-trimpath", "-o", bundle / "benchlaunch.test", "./tools/benchlaunch"], target_env)
        for name in ("stage1_ram_test.sh", "ram_stock_snapshot.sh"):
            data = (ROOT / "scripts" / name).read_bytes().replace(b"\r\n", b"\n")
            (bundle / name).write_bytes(data)
        artifacts = {p.name: {"bytes": p.stat().st_size, "sha256": hashlib.sha256(p.read_bytes()).hexdigest()} for p in bundle.iterdir()}
        manifest = {"scope": "temporary simulated Linux trial; no installer", "target": target_env, "artifacts": artifacts,
                    "physical_runtime_verified": False, "hardware_control_enabled": False}
        (bundle / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")
        report["arm_bundle"] = manifest
        report["local_suite_passed"] = True
        report["pending"] = ["speaker authenticated execution and independent stop", "Linux launcher lifecycle on current physical target",
                             "before/during/after same-unit process + service observations", "stock functional playback/radio/input tests",
                             "physical UART/audio ownership transfer", "LED actuator and observed colours",
                             "BlueZ integration, applied AirPlay auth configuration and intercom PCM gain wiring"]
    except Exception as exc:
        report["error"] = str(exc)
    finally:
        (out / "summary.json").write_text(json.dumps(report, indent=2) + "\n")
    print(json.dumps({"local_suite_passed": report["local_suite_passed"], "report": str(out / "summary.json"),
                      "speaker_ram_trial_executed": False, "physical_coexistence_proven": False}))
    return 0 if report["local_suite_passed"] else 1


if __name__ == "__main__": raise SystemExit(main())
