"""Compare private Linux snapshots; reports only counts/results, never raw PIDs."""
import argparse
import json
from pathlib import Path


def parse(text):
    rows = {}
    allowed = {"schema", "boot", "uptime", "fw_type", "stock", "owner", "visibility", "trial_requested", "trial_state", "trial", "trial_error", "trial_socket"}
    for line in text.splitlines():
        parts = line.split("\t")
        if not parts or parts[0] not in allowed or len(parts) < 2:
            raise ValueError("invalid snapshot row")
        rows.setdefault(parts[0], []).append(tuple(parts[1:]))
    for name in ("schema", "boot", "uptime", "fw_type", "visibility", "trial_requested", "trial_state"):
        if len(rows.get(name, [])) != 1 or len(rows[name][0]) != 1:
            raise ValueError("missing/duplicate snapshot header")
    if rows["schema"] != [("1",)]: raise ValueError("unknown snapshot schema")
    for name in ("stock", "owner", "trial", "trial_socket"):
        if any(len(row) != 3 for row in rows.get(name, [])):
            raise ValueError("malformed process/descriptor row")
    if not rows["boot"][0][0]: raise ValueError("missing boot identity")
    return rows


def compare(texts, expected_sha):
    if len(expected_sha) != 64 or any(c not in "0123456789abcdef" for c in expected_sha):
        raise ValueError("expected build SHA-256 required")
    samples = [parse(t) for t in texts]
    if len(samples) != 3: raise ValueError("three snapshots required")
    a, b, c = samples
    checks = {}
    checks["same_boot"] = a["boot"] == b["boot"] == c["boot"]
    checks["ordered_samples"] = float(a["uptime"][0][0]) < float(b["uptime"][0][0]) < float(c["uptime"][0][0])
    checks["verified_tmpfs"] = all(s["fw_type"] == [("tmpfs",)] for s in samples)
    checks["collector_visibility"] = all(s["visibility"] == [("complete",)] for s in samples)
    stock = [set(s.get("stock", [])) for s in samples]
    checks["stock_processes_preserved"] = bool(stock[0]) and stock[0] == stock[1] == stock[2]
    checks["stock_control_process_observed"] = any(row[0].startswith("luci") for row in stock[0])
    owners = [set(s.get("owner", [])) for s in samples]
    checks["hardware_owners_preserved"] = bool(owners[0]) and owners[0] == owners[1] == owners[2]
    checks["no_observed_trial_device_open"] = not any(s.get("trial_error") for s in samples)
    trial = b.get("trial", [])
    checks["pinned_trial_observed"] = (b["trial_state"] == [("present",)] and len(trial) == 1
        and len(trial[0]) == 3 and trial[0][1] == "/fw/stage1_test/speakerd" and trial[0][2] == expected_sha
        and b["trial_requested"] == [(trial[0][0],)] and c["trial_requested"] == b["trial_requested"])
    checks["trial_absent_after_expiry"] = c["trial_state"] == [("absent",)]
    sockets = b.get("trial_socket", [])
    checks["only_observed_loopback_sockets"] = bool(sockets) and all(len(r) == 3 and r[1].split(":")[0] in
        ("0100007F", "00000000000000000000000001000000") for r in sockets)
    return {"schema_version": 1, "scope": "sampled /proc inventory on the same speaker boot",
            "checks": checks, "observed_checks_passed": all(checks.values()),
            "full_functional_coexistence_proven": False,
            "limits": ["Snapshots can miss transient opens, writes or brief restarts.",
                       "Process/listener preservation does not prove acoustic playback or radio behaviour."]}


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("before", type=Path);p.add_argument("during", type=Path);p.add_argument("after", type=Path)
    p.add_argument("--sha256", required=True)
    args = p.parse_args()
    try: result = compare([f.read_text() for f in (args.before, args.during, args.after)], args.sha256)
    except (ValueError, OSError, IndexError) as exc: p.error(str(exc))
    print(json.dumps(result, indent=2))
    if not result["observed_checks_passed"]: raise SystemExit(1)


if __name__ == "__main__": main()
