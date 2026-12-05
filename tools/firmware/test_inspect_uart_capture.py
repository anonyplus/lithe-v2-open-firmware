"""Synthetic regressions for passive framing; no device payload fixtures."""

import binascii
import unittest

import inspect_uart_capture as uart


def frame(status=0, mailbox=112, payload=b"", kind=2):
    header = uart.HEADER.pack(0xAAAA, kind, mailbox, status, 0, len(payload))
    crc = binascii.crc_hqx(header[:6] + header[8:] + payload, 0)
    return header[:6] + crc.to_bytes(2, "big") + header[8:] + payload


class PassiveFramingTests(unittest.TestCase):
    def test_crc_valid_status_two_is_retained_without_semantics(self):
        result = uart.inspect(frame(status=2, mailbox=107, kind=1))
        self.assertEqual(result["mailboxes"], {
            107: {"crc_matched_unclassified_status": 1}})
        self.assertEqual(result["unclassified_statuses"], {2: 1})
        self.assertEqual(result["skipped_bytes"], 0)
        self.assertEqual(result["mailbox_112_shapes"], {})

    def test_unclassified_status_requires_a_matching_crc(self):
        valid = frame(status=2, mailbox=107, kind=1)
        zero_crc = valid[:6] + b"\x00\x00" + valid[8:]
        self.assertNotEqual(valid, zero_crc)
        result = uart.inspect(zero_crc)
        self.assertEqual(result["mailboxes"], {})
        self.assertEqual(result["unclassified_statuses"], {})
        self.assertEqual(result["rejected_headers_or_crc"], 1)

    def test_resynchronizes_after_corrupt_unclassified_frame(self):
        bad = bytearray(frame(status=2, mailbox=107, kind=1))
        bad[6] ^= 1
        result = uart.inspect(bytes(bad) + frame(mailbox=9, payload=b"x"))
        self.assertEqual(result["mailboxes"], {9: {"crc_matched": 1}})
        self.assertEqual(result["skipped_bytes"], len(bad))

    def test_settings_getter_shape_stays_status_zero_only(self):
        payload = b"\x00\x03\x0e\x09\x05"
        result = uart.inspect(frame(payload=payload) + frame(status=2, payload=payload))
        self.assertEqual(result["mailbox_112_shapes"], {"crc_matched_getter_shape": 1})
        self.assertEqual(result["unclassified_statuses"], {2: 1})

    def test_partial_header_remains_incomplete(self):
        result = uart.inspect(frame(status=2)[:8])
        self.assertEqual(result["incomplete_candidate_tail_bytes"], 8)
        self.assertEqual(result["mailboxes"], {})


if __name__ == "__main__":
    unittest.main()
