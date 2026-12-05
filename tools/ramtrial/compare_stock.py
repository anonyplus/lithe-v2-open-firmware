"""Compare before/during/after stock observations without claiming full coexistence."""
import argparse
from datetime import datetime
import json
from pathlib import Path
from stock_probe import PATHS


def compare(samples):
    if len(samples) != 3:
        raise ValueError("three observations required")
    first = samples[0]
    fingerprint = first.get("target_fingerprint", "")
    if len(fingerprint) != 64 or any(c not in "0123456789abcdef" for c in fingerprint):
        raise ValueError("missing target fingerprint")
    if any(s.get("schema_version") != 1 or s.get("target_fingerprint") != first.get("target_fingerprint") for s in samples):
        raise ValueError("observations are not from one target/profile")
    times = [datetime.fromisoformat(s["utc"]) for s in samples]
    if not times[0] < times[1] < times[2]:
        raise ValueError("observations must have distinct increasing timestamps")
    checks = []
    for path in PATHS:
        values = [s.get("descriptors", {}).get(path, {}) for s in samples]
        observed = all(v.get("status") == "observed" and v.get("bytes", 0) > 0 and len(v.get("sha256", "")) == 64 for v in values)
        checks.append({"check": path, "result": "pass" if observed and values[0] == values[1] == values[2] else "fail"})
    for name in ("airplay_listener", "cast_listener"):
        values = [s.get("listeners", {}).get(name) for s in samples]
        # Three unreachable checks must never become a positive availability result.
        checks.append({"check": name, "result": "pass" if values == ["reachable"] * 3 else "unverified" if values == ["unreachable"] * 3 else "fail"})
    return {"schema_version": 1, "scope": "stock descriptors and listener observations across one trial interval",
            "checks": checks, "observed_checks_passed": all(c["result"] == "pass" for c in checks),
            "full_functional_coexistence_proven": False,
            "remaining": ["same-unit trial/process identity and cleanup", "actual AirPlay/Cast/Spotify playback and handover",
                          "Bluetooth/AUX/optical/buttons/LED observations", "settings/identity persistence and MCU/audio ownership"]}


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("before", type=Path)
    p.add_argument("during", type=Path)
    p.add_argument("after", type=Path)
    args = p.parse_args()
    try:
        result = compare([json.loads(f.read_text(encoding="utf-8-sig")) for f in (args.before, args.during, args.after)])
    except (ValueError, KeyError, OSError) as exc:
        p.error(str(exc))
    print(json.dumps(result, indent=2))
    if not result["observed_checks_passed"]:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
