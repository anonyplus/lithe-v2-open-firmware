"""Synthetic diagnostic-input regressions; no proprietary capture fixtures."""

import unittest

import inspect_mcu_diagnostic as diagnostic
import inspect_uart_capture as uart
from test_inspect_uart_capture import frame


def dump(raw):
    return diagnostic.MARKER + raw.hex(" ").encode("ascii") + b" ]\r\n"


class DiagnosticTests(unittest.TestCase):
    def test_ignores_unlabelled_boot_hex_and_hides_payloads(self):
        raw = frame(mailbox=103, payload=b"private-example-payload")
        result = diagnostic.inspect(raw.hex(" ").encode() + dump(raw))
        self.assertEqual(result["accepted_dump_count"], 1)
        self.assertEqual(result["mailbox_counts"], {103: 1})
        self.assertNotIn("private-example-payload", str(result))
        self.assertNotIn(raw.hex(" "), str(result))
        self.assertFalse(result["independent_host_wire_capture"])

    def test_multiline_settings_and_unknown_status_keep_distinct_evidence(self):
        getter = frame(payload=b"\x00\x03\x0a\x09\x01")
        # Split only the body, preserving the literal diagnostic marker.
        text = diagnostic.MARKER + getter.hex(" ").replace(" ", "\r\n").encode() + b"]"
        result = diagnostic.inspect(text + dump(frame(status=2, mailbox=111)))
        self.assertEqual(result["accepted_dump_count"], 2)
        self.assertEqual(result["mailbox_112_shapes"], {"crc_matched_getter_shape": 1})
        self.assertEqual(result["integrity_counts"], {
            "crc_matched": 1, "crc_matched_unclassified_status": 1})

    def test_corruption_length_mismatch_and_embedded_frame_are_rejected(self):
        bad = bytearray(frame(mailbox=9))
        bad[6] ^= 1
        text = dump(bad) + dump(frame(payload=b"x")[:-1])
        text += dump(b"junk" + frame(mailbox=9)) + dump(frame(mailbox=64))
        result = diagnostic.inspect(text)
        self.assertEqual(result["rejected_dump_count"], 3)
        self.assertEqual(result["mailbox_counts"], {64: 1})

    def test_missing_bracket_resynchronizes_and_partial_tail_is_counted(self):
        text = diagnostic.MARKER + b"aa aa " + dump(frame(mailbox=9))
        text += diagnostic.MARKER + b"aa aa"
        result = diagnostic.inspect(text)
        self.assertEqual(result["incomplete_dump_count"], 2)
        self.assertEqual(result["accepted_dump_count"], 1)

    def test_nonhex_oversized_dump_and_oversized_file(self):
        text = diagnostic.MARKER + b"zz ]"
        text += diagnostic.MARKER + b"aa " * diagnostic.MAX_DUMP_TEXT_BYTES + b"]"
        result = diagnostic.inspect(text)
        self.assertEqual(result["rejected_dump_count"], 2)
        with self.assertRaises(ValueError):
            diagnostic.inspect(b"x" * (uart.MAX_FILE_BYTES + 1))

    def test_zero_crc_remains_unverified_and_unknown_zero_crc_is_rejected(self):
        first = frame(mailbox=9)
        second = frame(mailbox=111, status=2)
        first = first[:6] + b"\x00\x00" + first[8:]
        second = second[:6] + b"\x00\x00" + second[8:]
        result = diagnostic.inspect(dump(first) + dump(second))
        self.assertEqual(result["integrity_counts"], {"zero_crc_unverified": 1})
        self.assertEqual(result["rejected_dump_count"], 1)


if __name__ == "__main__":
    unittest.main()
