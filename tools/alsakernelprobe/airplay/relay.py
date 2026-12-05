from pathlib import Path
import hashlib
import json
import os
import re
import selectors
import subprocess
import sys
import time

stage=Path(sys.argv[1]).resolve()
scenario=sys.argv[2]
state=stage/"sender-state"
state.mkdir(mode=0o777)
state.chmod(0o777)
drop=["setpriv","--reuid=65534","--regid=65534","--clear-groups","--no-new-privs"]
qemu=subprocess.Popen([*drop,*sys.argv[3:]],stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
capture=selectors.DefaultSelector()
capture.register(qemu.stdout,selectors.EVENT_READ)
serial=bytearray()
sender=None
relay=False
try:
    end=time.monotonic()+82
    while time.monotonic()<end and capture.get_map():
        for key,_ in capture.select(.1):
            data=os.read(key.fileobj.fileno(),4096)
            if not data:
                capture.unregister(key.fileobj)
                break
            serial.extend(data)
            if len(serial)>128*1024:
                raise RuntimeError("guest exceeded serial limit")
        if sender is None and b"AP2_GUEST_READY" in serial:
            with (stage/"sender.log").open("wb") as log:
                sender=subprocess.Popen([*drop,sys.executable,stage/"send_ptp.py"],stdin=subprocess.DEVNULL,stdout=log,stderr=subprocess.STDOUT)
        timeline=state/"sender-timeline"
        if sender is not None and not relay and timeline.exists():
            clock=timeline.read_text().strip()
            if re.fullmatch("[0-9a-f]{16}",clock) and ("AP2_GUEST_CLOCK "+clock).encode() in serial:
                marker=state/"receiver-clock-ready.tmp"
                marker.write_text(clock+"\n")
                marker.replace(state/"receiver-clock-ready")
                relay=True
    guest_exit=qemu.wait(timeout=3)
    sender_exit=sender.wait(timeout=4) if sender else None
finally:
    capture.close()
    for proc in (sender,qemu):
        if proc and proc.poll() is None:
            proc.kill()
            proc.wait(timeout=3)
    (stage/"serial.log").write_bytes(serial)
lines=serial.decode(errors="replace").splitlines()
prefix="AP2_GUEST_RESULT "
probe=next((json.loads(line[len(prefix):]) for line in lines if line.startswith(prefix)),None)
sender_result={}
if (stage/"sender.log").is_file():
    sender_text=(stage/"sender.log").read_text(errors="replace")
    if sender_text.startswith("{"):
        sender_result=json.JSONDecoder().raw_decode(sender_text)[0]["sender"]
cut=f"AP2_GUEST_CUT {scenario}" in lines
natural=scenario=="natural" and sender_exit==0 and sender_result.get("eof")
interrupted=(scenario in {"managed","crash"} and sender_exit in {0,1} and cut and
             sender_result.get("start_ack") and not sender_result.get("eof") and probe and
             ((scenario=="managed" and probe.get("managed_stop")) or
              (scenario=="crash" and probe.get("receiver_crash") and probe.get("owned_recovery"))))
report={"scenario":scenario,"controlled_cut":cut,"qemu_exit":guest_exit,"sender_exit":sender_exit,"clock_relay":relay,
        "guest_exit_0":"AP2_GUEST_EXIT 0" in lines,"probe":probe,"sender":sender_result,
        "serial_sha256":hashlib.sha256(serial).hexdigest()}
(stage/"guest-result.json").write_text(json.dumps(report))
print(json.dumps(report),flush=True)
if not (guest_exit==0 and (natural or interrupted) and report["guest_exit_0"] and relay and probe):
    print("\n".join(lines[-34:]),file=sys.stderr)
    if (stage/"sender.log").is_file():
        print((stage/"sender.log").read_text(errors="replace")[-2500:],file=sys.stderr)
    raise SystemExit(1)
