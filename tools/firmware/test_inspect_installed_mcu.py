import unittest

import inspect_installed_mcu as mcu


class InstalledMcuTests(unittest.TestCase):
    def test_literal_zero_and_overlapping_back_reference(self):
        decoded, consumed = mcu.decode_data(bytes([0x22, 65, 0x19, 3]), 0, 6, 4)
        self.assertEqual(decoded, b"A\0\0A\0\0")
        self.assertEqual(consumed, 4)
        decoded, _ = mcu.decode_data(bytes([0x1a, 65, 1]), 0, 4, 3)
        self.assertEqual(decoded, b"AAAA")

    def test_invalid_streams_cannot_read_or_write_outside_bounds(self):
        for data, size in [(bytes([0x19, 1]), 3), (bytes([0x19, 0]), 3),
                           (bytes([0x23, 65]), 4), (bytes([0x23, 65, 66]), 3)]:
            with self.subTest(data=data):
                with self.assertRaises(ValueError):
                    mcu.decode_data(data, 0, size, len(data))

    def test_event_fifo_counterexample_and_unknown_image_rejection(self):
        result = mcu.queue_counterexample()
        self.assertEqual(result["accepted"], [1, 2, 3, 4, 5])
        self.assertEqual(result["dequeued"], [5, 2, 3, 4, 5])
        self.assertFalse(result["fifo_order_preserved"])
        for data in [b"", bytes(mcu.SIZE), bytes(mcu.SIZE + 1)]:
            with self.assertRaises(ValueError):
                mcu.inspect(data)


if __name__ == "__main__":
    unittest.main()
