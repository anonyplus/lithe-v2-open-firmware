#!/usr/bin/env python3
"""Unit tests for the bounded read-only diagnostic client (no network access)."""

import unittest
from pathlib import Path

from tools.firmware.diag_read import BlockedCommand, check_read_only, clean_output


class TestReadOnlyGuard(unittest.TestCase):
    def test_allows_inventory_commands(self):
        for command in (
            "uname -a",
            "cat /proc/cmdline",
            "busybox head -8 /proc/meminfo",
            "ls -la /lsync/",
            "cat /proc/asound/cards",
            "busybox ps | busybox grep -i bluetooth",
            "ls -l /lib/libc.so.6",
        ):
            with self.subTest(command=command):
                check_read_only(command)

    def test_blocks_state_changes(self):
        for command in (
            "reboot",
            "busybox reboot",
            "mount -o rw,remount /",
            "insmod /tmp/x.ko",
            "killall telnet",
            "setprop ctl.start telnet",
            "flash_image boot /tmp/x.img",
            "nandwrite /dev/mtd/mtd0 /tmp/x",
            "rm -rf /lsync/data1",
            "cp /tmp/x /lsync/data1/x",
        ):
            with self.subTest(command=command):
                with self.assertRaises(BlockedCommand):
                    check_read_only(command)

    def test_blocks_shell_chaining_and_redirection(self):
        for command in (
            "cat /proc/mtd > /tmp/x",
            "cat /proc/mtd ; reboot",
            "cat /proc/mtd && reboot",
            "cat /proc/mtd || reboot",
            "echo $(reboot)",
            "cat `reboot`",
        ):
            with self.subTest(command=command):
                with self.assertRaises(BlockedCommand):
                    check_read_only(command)

    def test_blocks_secret_and_factory_reads(self):
        for command in (
            "cat /factory/client.key.bin",
            "busybox strings /lsync/factory/client.crt",
            "hexdump -C /factory/client.key.bin",
        ):
            with self.subTest(command=command):
                with self.assertRaises(BlockedCommand):
                    check_read_only(command)

    def test_allows_listing_factory_directory(self):
        check_read_only("ls -la /factory/")


class TestOutputCleaning(unittest.TestCase):
    def test_strips_echo_prompt_and_blank_lines(self):
        raw = b">uname -a\r\n>Linux audiocast 3.8.13-mrvl armv7l\r\n\r\n"
        self.assertEqual(
            clean_output("uname -a", raw), "Linux audiocast 3.8.13-mrvl armv7l"
        )

    def test_keeps_legitimate_angle_bracket_content(self):
        raw = b">cat /tmp/x\r\n> <value>\r\n"
        self.assertEqual(clean_output("cat /tmp/x", raw), " <value>")

    def test_empty_when_only_echo(self):
        self.assertEqual(clean_output("id", b">id\r\n"), "")


class TestCommandFile(unittest.TestCase):
    def test_commands_file_is_parseable_and_read_only(self):
        path = Path(__file__).with_name("diag_readonly_commands.txt")
        commands = [
            line.strip()
            for line in path.read_text(encoding="utf-8").splitlines()
            if line.strip() and not line.lstrip().startswith("#")
        ]
        self.assertTrue(commands)
        for command in commands:
            with self.subTest(command=command):
                check_read_only(command)


if __name__ == "__main__":
    unittest.main()
