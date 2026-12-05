"""Synthetic backup-integrity regressions; no private image fixtures."""

import hashlib
import json
from pathlib import Path
import tempfile
import unittest

import verify_acquisition_backup as backup


class BackupTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.content = b"synthetic saved bytes"
        (self.root / "one.img").write_bytes(self.content)
        self.entry = {"file": "one.img", "bytes": len(self.content),
                      "sha256": hashlib.sha256(self.content).hexdigest(),
                      "complete": True, "expected": 999999}
        self.write_manifest([self.entry])

    def write_manifest(self, rows):
        (self.root / "manifest.json").write_text(json.dumps(rows), encoding="utf-8")

    def test_matching_hash_does_not_certify_acquisition_or_restore(self):
        result = backup.inspect(self.root)
        self.assertTrue(result["integrity_passed"])
        self.assertFalse(result["proves_complete_acquisition"])
        self.assertFalse(result["proves_tested_restore"])

    def test_changed_same_length_file_fails_without_rewriting_manifest(self):
        prior = (self.root / "manifest.json").read_bytes()
        (self.root / "one.img").write_bytes(b"x" * len(self.content))
        result = backup.inspect(self.root)
        self.assertFalse(result["integrity_passed"])
        self.assertTrue(result["manifest_records"][0]["length_matches"])
        self.assertEqual((self.root / "manifest.json").read_bytes(), prior)

    def test_missing_file_and_wrong_checksum_record_fail(self):
        (self.root / "one.img").unlink()
        self.assertFalse(backup.inspect(self.root)["integrity_passed"])
        (self.root / "one.img").write_bytes(self.content)
        (self.root / "SHA256SUMS.txt").write_text("0" * 64 + "  one.img\n", encoding="utf-8")
        self.assertFalse(backup.inspect(self.root)["integrity_passed"])

    def test_rejects_traversal_absolute_paths_duplicates_and_invalid_hash(self):
        for name in ("../outside", "C:\\outside", "/outside"):
            with self.subTest(name=name):
                self.write_manifest([{**self.entry, "file": name}])
                with self.assertRaises(ValueError):
                    backup.inspect(self.root)
        self.write_manifest([self.entry, self.entry])
        with self.assertRaises(ValueError):
            backup.inspect(self.root)
        self.write_manifest([{**self.entry, "sha256": "not-a-digest"}])
        with self.assertRaises(ValueError):
            backup.inspect(self.root)

    def test_rejects_unbounded_or_malformed_metadata(self):
        (self.root / "manifest.json").write_bytes(b" " * (backup.MAX_METADATA_BYTES + 1))
        with self.assertRaises(ValueError):
            backup.inspect(self.root)
        self.write_manifest([self.entry])
        (self.root / "SHA256SUMS.txt").write_text("malformed\n", encoding="utf-8")
        with self.assertRaises(ValueError):
            backup.inspect(self.root)


if __name__ == "__main__":
    unittest.main()
