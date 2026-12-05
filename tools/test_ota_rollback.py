"""Exercise the shipped OTA worker and cold-boot rollback in a local fixture."""

import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


REPO = Path(__file__).resolve().parents[1]
PRIOR = b"#!/bin/sh\n# prior\n"
CANDIDATE = b"#!/bin/sh\n# candidate\n"

# The simulated processes and their executable bytes live under the fixture.
# Process and network operations never reach the host or a speaker.
BUSYBOX = r"""#!/usr/bin/env bash
set -eu
command=$1
shift
case "$command" in
pidof) cat pid ;;
readlink) printf './runtime/bin/speakerd\n' ;;
netstat) printf 'tcp 0 0 192.0.2.1:8443 0.0.0.0:* LISTEN %s/speakerd\n' "$(cat pid)" ;;
sha256sum)
    if [[ $1 == /proc/*/exe ]]; then sha256sum process.exe; else sha256sum "$@"; fi ;;
kill)
    echo "signal $*" >> trace
    cp runtime/bin/speakerd process.exe
    echo 41 > pid ;;
sync)
    content=$(sed -n '2s/^# //p' runtime/bin/speakerd)
    printf 'sync %s %s\n' "$content" "$(test -f ota_pending && echo pending || echo clear)" >> trace
    if [[ -f interrupt-after-swap && $content == candidate && -f ota_pending ]]; then
        exit 86
    fi ;;
sleep)
    if [[ -f updater-confirms && -f stage/result ]]; then
        read -r state digest owner < stage/result
        if [[ $state == awaiting_confirmation ]]; then printf '%s %s\n' "$digest" "$owner" > stage/confirm; fi
    fi ;;
*) "$command" "$@" ;;
esac
"""


class OTARecovery(unittest.TestCase):
    def setUp(self):
        bash = shutil.which("bash")
        if os.name == "nt":
            git_bash = Path(os.environ.get("ProgramFiles", r"C:\Program Files")) / "Git/bin/bash.exe"
            if git_bash.is_file():
                bash = str(git_bash)
        if not bash:
            self.skipTest("requires Bash")
        self.bash = bash
        self.cwd = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.stage = self.cwd / "stage"
        self.stage.mkdir()
        self.live = self.cwd / "runtime/bin/speakerd"
        self.live.parent.mkdir(parents=True)
        self.live.write_bytes(PRIOR)
        self.live.chmod(0o755)
        (self.stage / "speakerd").write_bytes(CANDIDATE)
        (self.cwd / "pid").write_text("40\n")
        (self.cwd / "busybox").write_text(BUSYBOX, encoding="utf-8", newline="\n")
        (self.cwd / "busybox").chmod(0o755)
        powershell = (REPO / "tools/ota-update.ps1").read_text(encoding="utf-8")
        worker = powershell.split("$worker = @'\n", 1)[1].split("\n'@", 1)[0]
        launcher = (REPO / "build/armv7-runtime/start_new_stack.sh").read_text(encoding="utf-8")
        boot = launcher.split("ota_marker=", 1)[1].split("# 1. Start key-only SSH", 1)[0]
        self.script("worker.sh", worker)
        self.script("boot.sh", 'set -eu\nR=./runtime\nota_marker=' + boot)
        self.digest = hashlib.sha256(CANDIDATE).hexdigest()

    def script(self, name, body):
        body = (body.replace("/bin/busybox", "./busybox")
                .replace("/system/chrome/rw/runtime", "./runtime")
                .replace("/system/chrome/rw/ota_pending", "./ota_pending")
                .replace("/tmp/lithe-ota.lock", "./ota.lock"))
        (self.cwd / name).write_text(body, encoding="utf-8", newline="\n")

    def run_shell(self, *args):
        return subprocess.run([self.bash, *args], cwd=self.cwd, capture_output=True,
                              text=True, timeout=240)

    def run_worker(self):
        return self.run_shell("worker.sh", "stage", "192.0.2.1", self.digest)

    def test_no_confirmation_restores_prior_executable(self):
        result = self.run_worker()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.live.read_bytes(), PRIOR)
        self.assertEqual((self.stage / "result").read_text().strip(), "rollback_binary_restored")
        self.assertFalse((self.cwd / "ota_pending").exists())
        self.assertIn("sync prior pending\nsync prior clear", (self.cwd / "trace").read_text())

    def test_confirmation_keeps_candidate_and_clears_marker(self):
        (self.cwd / "updater-confirms").touch()
        result = self.run_worker()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.live.read_bytes(), CANDIDATE)
        self.assertEqual((self.stage / "result").read_text().strip(), f"ready {self.digest}")
        self.assertFalse((self.cwd / "ota_pending").exists())

    def test_interruption_after_swap_leaves_a_boot_recoverable_trial(self):
        (self.cwd / "interrupt-after-swap").touch()
        result = self.run_worker()
        self.assertEqual(result.returncode, 86, result.stderr)
        self.assertEqual(self.live.read_bytes(), CANDIDATE)
        self.assertTrue((self.cwd / "ota_pending").exists())
        trace = (self.cwd / "trace").read_text().splitlines()
        self.assertLess(trace.index("sync prior pending"), trace.index("sync candidate pending"))
        (self.cwd / "interrupt-after-swap").unlink()
        result = self.run_shell("boot.sh")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.live.read_bytes(), PRIOR)
        self.assertFalse((self.cwd / "ota_pending").exists())
        self.assertTrue((self.cwd / "trace").read_text().endswith("sync prior pending\nsync prior clear\n"))

    def test_existing_pending_trial_protects_known_good_binary(self):
        (self.cwd / "ota_pending").write_text("other trial\n")
        backup = self.live.with_name("speakerd.last_good")
        backup.write_bytes(b"known good")
        self.assertNotEqual(self.run_worker().returncode, 0)
        self.assertEqual(backup.read_bytes(), b"known good")
        self.assertEqual(self.live.read_bytes(), PRIOR)
        self.assertEqual((self.stage / "result").read_text().strip(), "preflight_pending_update")


if __name__ == "__main__":
    unittest.main()
