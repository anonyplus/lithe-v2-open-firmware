"""One shared upstream PTP clock and two independently controlled streams."""
from contextlib import ExitStack
import hashlib
import json
from pathlib import Path
import subprocess
import time

from ptp_lab import validate_network
from send_ptp import DYNAMIC_GROUP, EXPECTED, INPUTS, SENDER, STATE


def stop(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=4)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=4)


def run():
    validate_network("192.0.2.3")
    if hashlib.sha256(SENDER.read_bytes()).hexdigest() != EXPECTED:
        raise RuntimeError("unexpected cliairplay binary")
    streams = {}
    with ExitStack() as stack:
        daemon_log = stack.enter_context((STATE / "ptp-daemon.log").open("w+"))
        daemon = subprocess.Popen([str(SENDER), "--ptp-daemon", "--if", "192.0.2.3"],
                                  stdout=daemon_log, stderr=subprocess.STDOUT)
        stack.callback(stop, daemon)
        deadline = time.monotonic() + 5
        while not Path("/dev/shm/cliairplay-ptp").is_file():
            if daemon.poll() is not None or time.monotonic() >= deadline:
                raise RuntimeError("shared PTP daemon failed to publish its clock")
            time.sleep(.05)
        for peer in ("2", "4"):
            if DYNAMIC_GROUP and peer == "4":
                primary = streams["2"][0]
                deadline = time.monotonic() + 20
                while not (STATE / "playing-2").is_file():
                    if primary.poll() is not None or time.monotonic() >= deadline:
                        raise RuntimeError("primary stream did not start before peer join")
                    time.sleep(.02)
            log = stack.enter_context((STATE / f"ptp-peer-{peer}.log").open("w+"))
            process = subprocess.Popen(["python3", str(INPUTS / "send_ptp.py"), peer], stdout=log, stderr=subprocess.STDOUT)
            stack.callback(stop, process)
            streams[peer] = process, log
        receipts = {}
        try:
            for peer, (process, log) in streams.items():
                code = process.wait(timeout=40)
                log.seek(0)
                body = log.read()
                receipt, _ = json.JSONDecoder().raw_decode(body)
                receipts[peer] = {"exit_code": code, **receipt}
        finally:
            stop(daemon)
            daemon_log.seek(0)
            print(json.dumps({"group": receipts, "daemon_exit": daemon.returncode,
                              "logs": daemon_log.read()[-8000:]}, indent=2), flush=True)
        return daemon.returncode == 0 and all(r["exit_code"] == 0 for r in receipts.values())


if __name__ == "__main__" and not run():
    raise SystemExit("shared clock or stream failed")
