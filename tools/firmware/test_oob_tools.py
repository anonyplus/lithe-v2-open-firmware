#!/usr/bin/env python3
"""
Unit tests for OOB acquisition and inspection tools.
"""

import unittest
import tempfile
from pathlib import Path
from tools.firmware.dump_oob import PAGE_DATA, PAGE_OOB, PAGE_TOTAL, PARTITIONS
from tools.firmware.inspect_oob_tags import inspect_raw_image


class TestOOBTools(unittest.TestCase):
    def test_geometry_constants(self):
        self.assertEqual(PAGE_DATA, 4096)
        self.assertEqual(PAGE_OOB, 128)
        self.assertEqual(PAGE_TOTAL, 4224)

    def test_partition_alignment(self):
        total_data = 0
        total_raw = 0
        for p in PARTITIONS:
            self.assertEqual(p["size"] % PAGE_DATA, 0)
            pages = p["size"] // PAGE_DATA
            raw_bytes = pages * PAGE_TOTAL
            self.assertEqual(raw_bytes % PAGE_TOTAL, 0)
            total_data += p["size"]
            total_raw += raw_bytes

        # Total 17 partitions sum to 512 MiB data and 528 MiB raw
        self.assertEqual(total_data, 536870912)
        self.assertEqual(total_raw, 553648128)

    def test_inspect_synthetic_image(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            test_file = Path(tmpdir) / "synthetic-raw-oob.img"
            # Write 2 blocks (128 pages)
            with open(test_file, "wb") as f:
                for p in range(128):
                    data = b"\xaa" * PAGE_DATA
                    if p == 64:  # Mark block 1 bad
                        oob = b"\x00\x00" + b"\xff" * (PAGE_OOB - 2)
                    elif p == 10:  # Tagged page
                        oob = b"\xff\xff\x55\x10" + b"\xff" * (PAGE_OOB - 4)
                    else:
                        oob = b"\xff" * PAGE_OOB
                    f.write(data + oob)

            report = inspect_raw_image(test_file)
            self.assertEqual(report["pages"], 128)
            self.assertEqual(report["non_ff_main_data_pages"], 128)
            self.assertEqual(report["all_ff_data_and_oob_pages"], 0)
            self.assertEqual(report["non_ff_oob_pages"], 2)
            self.assertEqual(report["first_page_oob_prefix_non_ff_blocks"], [1])
            self.assertIsNone(report["verified_bad_blocks"])
            self.assertFalse(report["bad_block_layout_verified"])
            self.assertFalse(report["yaffs_tags_decoded"])
            self.assertFalse(report["raw_ecc_disabled_proven"])
            self.assertFalse(report["bad_block_padding_excluded"])

    def test_rejects_empty_or_partial_page(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            image = Path(tmpdir) / "partial.img"
            for content in (b"", b"\xff" * (PAGE_TOTAL - 1), b"\xff" * (PAGE_TOTAL + 1)):
                image.write_bytes(content)
                with self.assertRaises(ValueError):
                    inspect_raw_image(image)

    def test_erased_oob_does_not_mean_erased_main_data(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            image = Path(tmpdir) / "programmed.img"
            image.write_bytes(b"\x00" * PAGE_DATA + b"\xff" * PAGE_OOB)
            report = inspect_raw_image(image)
            self.assertEqual(report["non_ff_oob_pages"], 0)
            self.assertEqual(report["non_ff_main_data_pages"], 1)
            self.assertEqual(report["all_ff_data_and_oob_pages"], 0)
            self.assertEqual(report["partial_block_pages"], 1)


if __name__ == "__main__":
    unittest.main()
