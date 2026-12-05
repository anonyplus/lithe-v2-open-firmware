"""Verify saved acquisition file integrity without opening or changing a device.

Matching hashes do not establish complete acquisition or a tested restore.
This verifier never rewrites a manifest or repairs a file.
"""

import argparse
import hashlib
import json
from pathlib import Path
import re


MAX_METADATA_BYTES = 1024 * 1024
MAX_RECORDS = 256


def metadata(path):
    with path.open("rb") as source:
        data = source.read(MAX_METADATA_BYTES + 1)
    if len(data) > MAX_METADATA_BYTES:
        raise ValueError("acquisition metadata exceeds the size limit")
    return data.decode("utf-8-sig")


def local_file(directory, name):
    if (not isinstance(name, str) or name in ("", ".", "..")
            or any(c in name for c in ("/", "\\", ":", "\x00"))):
        raise ValueError("metadata must name files directly inside the backup")
    path = directory / name
    if path.resolve().parent != directory.resolve():
        raise ValueError("metadata file target escapes the backup")
    return path


def check_file(path, expected_hash, expected_bytes=None):
    if not isinstance(expected_hash, str) or not re.fullmatch(r"[0-9a-fA-F]{64}", expected_hash):
        raise ValueError("invalid recorded SHA-256")
    result = {"file": path.name, "present": path.is_file()}
    if not result["present"]:
        result["passed"] = False
        return result
    before = path.stat()
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(chunk)
    after = path.stat()
    stable = (before.st_size, before.st_mtime_ns, before.st_ino) == (
        after.st_size, after.st_mtime_ns, after.st_ino)
    result.update(bytes=after.st_size, sha256_matches=digest.hexdigest().lower() == expected_hash.lower(),
                  stable_during_read=stable)
    if expected_bytes is not None:
        result["length_matches"] = after.st_size == expected_bytes
    result["passed"] = stable and result["sha256_matches"] and result.get("length_matches", True)
    return result


def inspect(directory):
    directory = directory.resolve()
    manifest = json.loads(metadata(directory / "manifest.json"))
    if not isinstance(manifest, list) or not 1 <= len(manifest) <= MAX_RECORDS:
        raise ValueError("expected a bounded acquisition manifest list")
    results = []
    seen = set()
    for entry in manifest:
        if not isinstance(entry, dict):
            raise ValueError("invalid manifest record")
        path = local_file(directory, entry.get("file"))
        if path.name in seen:
            raise ValueError("duplicate manifest filename")
        seen.add(path.name)
        size = entry.get("bytes")
        if isinstance(size, bool) or not isinstance(size, int) or size < 0:
            raise ValueError("invalid recorded file length")
        # 'expected' and 'complete' are historical acquisition claims, not
        # facts established by a file-integrity check.
        results.append(check_file(path, entry.get("sha256"), size))
    sums = []
    sums_path = directory / "SHA256SUMS.txt"
    if sums_path.exists():
        sum_lines = [line for line in metadata(sums_path).splitlines() if line.strip()]
        if not 1 <= len(sum_lines) <= MAX_RECORDS:
            raise ValueError("invalid checksum record count")
        seen.clear()
        for line in sum_lines:
            match = re.fullmatch(r"([0-9a-fA-F]{64})\s+\*?(.+?)\s*", line)
            if not match:
                raise ValueError("malformed checksum record")
            path = local_file(directory, match[2])
            if path.name in seen:
                raise ValueError("duplicate checksum filename")
            seen.add(path.name)
            sums.append(check_file(path, match[1]))
    return {
        "schema_version": 1,
        "scope": "local acquisition file integrity only",
        "manifest_records": results,
        "checksum_records": sums,
        "integrity_passed": all(row["passed"] for row in results + sums),
        "proves_complete_acquisition": False,
        "proves_tested_restore": False,
        "files_or_manifests_modified": False,
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("backup", type=Path)
    args = parser.parse_args()
    try:
        result = inspect(args.backup)
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    print(json.dumps(result, indent=2))
    if not result["integrity_passed"]:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
