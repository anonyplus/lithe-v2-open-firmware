#!/usr/bin/env python3
"""Offline disassembly and behavioral execution tests for build_led_patch.py.

Implements a deterministic Thumb-2 instruction interpreter over a 512 KiB flash
image + SRAM buffer, stubs the six stock ROM helpers called by the code cave,
and executes the actual emitted machine code bytes for every LED command and
tick transition.
"""
from __future__ import annotations

import struct
import sys
import tempfile
import unittest
from pathlib import Path

from capstone import CS_ARCH_ARM, CS_MODE_THUMB, Cs

sys.path.insert(0, str(Path(__file__).resolve().parent))
import build_led_patch as patcher


class MiniThumbCPU:
    """Executes the Thumb/Thumb-2 instruction subset emitted by ThumbAssembler."""

    def __init__(self, image: bytes) -> None:
        self.flash = image
        self.sram = bytearray(144 * 1024)
        self.regs = [0] * 16
        self.cpsr_n = False
        self.cpsr_z = False
        self.cpsr_c = False
        self.cpsr_v = False
        self.stack_top = 0x200033E8
        self.regs[13] = self.stack_top

        # Stock environment state tracked by stubs
        self.now_ms = 1000
        self.fault_active = 0
        self.boot_active = 0
        self.pwm_channels = [0, 0, 0]
        self.stock_led_calls = 0
        self.stock_bin_calls: list[tuple[int, int]] = []
        self.tx_frames: list[tuple[int, int, bytes]] = []
        self.usart2_sts = 0
        self.usart2_dat_reads = 0
        self.reset_calls = 0

    def _ptr(self, addr: int) -> tuple[bytearray | bytes, int]:
        if patcher.FLASH_BASE <= addr < patcher.FLASH_BASE + len(self.flash):
            return self.flash, addr - patcher.FLASH_BASE
        if 0x20000000 <= addr < 0x20000000 + len(self.sram):
            return self.sram, addr - 0x20000000
        raise KeyError(f"unmapped address 0x{addr:08x}")

    def read8(self, addr: int) -> int:
        mem, off = self._ptr(addr)
        return mem[off]

    def read16(self, addr: int) -> int:
        mem, off = self._ptr(addr)
        return struct.unpack_from("<H", mem, off)[0]

    def read32(self, addr: int) -> int:
        if addr == patcher.USART2_BASE:
            return self.usart2_sts & 0xFFFFFFFF
        if addr == patcher.USART2_BASE + 4:
            self.usart2_dat_reads += 1
            self.usart2_sts &= ~0x0F
            return 0
        mem, off = self._ptr(addr)
        return struct.unpack_from("<I", mem, off)[0]

    def write8(self, addr: int, val: int) -> None:
        mem, off = self._ptr(addr)
        assert isinstance(mem, bytearray)
        mem[off] = val & 0xFF

    def write16(self, addr: int, val: int) -> None:
        mem, off = self._ptr(addr)
        assert isinstance(mem, bytearray)
        struct.pack_into("<H", mem, off, val & 0xFFFF)

    def write32(self, addr: int, val: int) -> None:
        mem, off = self._ptr(addr)
        assert isinstance(mem, bytearray)
        struct.pack_into("<I", mem, off, val & 0xFFFFFFFF)

    def _set_nz(self, val: int) -> None:
        val &= 0xFFFFFFFF
        self.cpsr_n = (val & 0x80000000) != 0
        self.cpsr_z = val == 0

    def _sub_flags(self, a: int, b: int) -> int:
        ua = a & 0xFFFFFFFF
        ub = b & 0xFFFFFFFF
        res = (ua - ub) & 0xFFFFFFFF
        self._set_nz(res)
        self.cpsr_c = ua >= ub  # no borrow
        sa = ua if ua < 0x80000000 else ua - 0x100000000
        sb = ub if ub < 0x80000000 else ub - 0x100000000
        sr = res if res < 0x80000000 else res - 0x100000000
        self.cpsr_v = ((sa ^ sb) & (sa ^ sr)) < 0
        return res

    def _cond_ok(self, cond: int) -> bool:
        return {
            0: self.cpsr_z,
            1: not self.cpsr_z,
            2: self.cpsr_c,
            3: not self.cpsr_c,
            8: self.cpsr_c and not self.cpsr_z,
            9: (not self.cpsr_c) or self.cpsr_z,
            12: (not self.cpsr_z) and (self.cpsr_n == self.cpsr_v),
        }[cond]

    def _handle_stub(self, target: int) -> bool:
        if target == patcher.ADDR_SET_LED_CHANNEL:
            ch = self.regs[0] & 0xFF
            lvl = min(100, self.regs[1] & 0xFF)
            if ch in (0, 1, 2):
                self.pwm_channels[ch] = lvl
            return True
        if target == patcher.ADDR_TICK_NOW:
            self.regs[0] = self.now_ms & 0xFFFFFFFF
            return True
        if target == patcher.ADDR_TICK_ELAPSED:
            self.regs[0] = (self.now_ms - self.regs[0]) & 0xFFFFFFFF
            return True
        if target == patcher.ADDR_IS_FAULT_OR_RESET:
            self.regs[0] = 1 if self.fault_active else 0
            return True
        if target == patcher.ADDR_IS_BOOT_OR_NO_LIBRE:
            self.regs[0] = 1 if self.boot_active else 0
            return True
        if target == patcher.ADDR_SEND_MAILBOX + 4:
            kind = self.regs[0]
            mbox = self.regs[1]
            buf_addr = self.regs[2]
            total = self.regs[3]
            payload = bytes(self.read8(buf_addr + i) for i in range(total))
            self.tx_frames.append((kind, mbox, payload))
            # Unwind displaced push.w {r4, r5, r6, r7, r8, sb, lr}
            for r in (4, 5, 6, 7, 8, 9, 14):
                self.regs[r] = self.read32(self.regs[13])
                self.regs[13] += 4
            return True
        if target == patcher.ADDR_STOCK_LED_UPDATE:
            assert self.regs[0] == patcher.ADDR_STOCK_LED_STRUCT
            self.stock_led_calls += 1
            self.pwm_channels = [0, 100, 0]  # stock Wi-Fi green
            return True
        if target == patcher.ADDR_STOCK_BIN_HANDLER:
            self.stock_bin_calls.append((self.regs[0], self.regs[1]))
            return True
        if target == patcher.ADDR_NVIC_SYSTEM_RESET:
            self.reset_calls += 1
            return True
        return False

    @staticmethod
    def _decode_b_or_bl(hw1: int, hw2: int) -> tuple[str, int]:
        s = (hw1 >> 10) & 1
        imm10 = hw1 & 0x3FF
        j1 = (hw2 >> 13) & 1
        j2 = (hw2 >> 11) & 1
        imm11 = hw2 & 0x7FF
        i1 = (~(j1 ^ s)) & 1
        i2 = (~(j2 ^ s)) & 1
        raw = (s << 24) | (i1 << 23) | (i2 << 22) | (imm10 << 12) | (imm11 << 1)
        if s:
            raw -= 1 << 25
        op = "bl" if (hw2 & 0x4000) else "b.w"
        return op, raw

    def run(self, entry: int, r0: int = 0, r1: int = 0, max_steps: int = 500, stop_pc: int | None = None) -> None:
        sentinel = 0xFFFFFFFE
        self.regs[0] = r0 & 0xFFFFFFFF
        self.regs[1] = r1 & 0xFFFFFFFF
        self.regs[14] = sentinel
        pc = entry & ~1

        for _ in range(max_steps):
            if pc == sentinel or (stop_pc is not None and pc == (stop_pc & ~1)):
                assert self.regs[13] == self.stack_top, f"SP leak: {self.regs[13]:#x}"
                return
            if self._handle_stub(pc):
                pc = self.regs[14] & ~1
                continue

            hw1 = self.read16(pc)
            # 32-bit Thumb-2 branch (0xF000..0xF7FF)
            if 0xF000 <= hw1 <= 0xF7FF:
                hw2 = self.read16(pc + 2)
                op, rel = self._decode_b_or_bl(hw1, hw2)
                target = (pc + 4 + rel) & 0xFFFFFFFF
                if op == "bl":
                    self.regs[14] = (pc + 4) | 1
                pc = target
                continue

            # 32-bit Thumb-2 push.w {r4-r8, sb, lr} (0xE92D 0x43F0)
            if hw1 == 0xE92D:
                hw2 = self.read16(pc + 2)
                for r in range(15, -1, -1):
                    if hw2 & (1 << r):
                        self.regs[13] -= 4
                        self.write32(self.regs[13], self.regs[r])
                pc += 4
                continue

            # 16-bit Thumb instructions
            if hw1 == 0xBF00:  # nop
                pc += 2
            elif hw1 == 0x4770:  # bx lr
                pc = self.regs[14] & ~1
            elif (hw1 & 0xFE00) == 0xB400:  # push
                for r in range(8, -1, -1):
                    idx = 14 if r == 8 else r
                    if hw1 & (1 << r):
                        self.regs[13] -= 4
                        self.write32(self.regs[13], self.regs[idx])
                pc += 2
            elif (hw1 & 0xFE00) == 0xBC00:  # pop
                ret = None
                for r in range(9):
                    if hw1 & (1 << r):
                        val = self.read32(self.regs[13])
                        self.regs[13] += 4
                        if r == 8:
                            ret = val & ~1
                        else:
                            self.regs[r] = val
                pc = ret if ret is not None else pc + 2
            elif (hw1 & 0xF800) == 0x2000:  # movs rd, #imm8
                rd = (hw1 >> 8) & 7
                self.regs[rd] = hw1 & 0xFF
                self._set_nz(self.regs[rd])
                pc += 2
            elif (hw1 & 0xFF00) == 0x4600:  # mov rd, rm
                rd = ((hw1 >> 7) & 1) << 3 | (hw1 & 7)
                rm = (hw1 >> 3) & 0xF
                self.regs[rd] = self.regs[rm]
                pc += 2
            elif (hw1 & 0xF800) == 0x2800:  # cmp rn, #imm8
                rn = (hw1 >> 8) & 7
                self._sub_flags(self.regs[rn], hw1 & 0xFF)
                pc += 2
            elif (hw1 & 0xFFC0) == 0x4280:  # cmp rn, rm
                rn = hw1 & 7
                rm = (hw1 >> 3) & 7
                self._sub_flags(self.regs[rn], self.regs[rm])
                pc += 2
            elif (hw1 & 0xF800) == 0x0000:  # lsls rd, rm, #imm5
                rd, rm, imm5 = hw1 & 7, (hw1 >> 3) & 7, (hw1 >> 6) & 31
                self.regs[rd] = (self.regs[rm] << imm5) & 0xFFFFFFFF
                self._set_nz(self.regs[rd])
                pc += 2
            elif (hw1 & 0xF800) == 0x0800:  # lsrs rd, rm, #imm5
                rd, rm, imm5 = hw1 & 7, (hw1 >> 3) & 7, (hw1 >> 6) & 31
                sh = 32 if imm5 == 0 else imm5
                self.regs[rd] = (self.regs[rm] & 0xFFFFFFFF) >> sh
                self._set_nz(self.regs[rd])
                pc += 2
            elif (hw1 & 0xFFC0) == 0x4300:  # orrs rdn, rm
                rdn, rm = hw1 & 7, (hw1 >> 3) & 7
                self.regs[rdn] |= self.regs[rm]
                self._set_nz(self.regs[rdn])
                pc += 2
            elif (hw1 & 0xFE00) == 0x1A00:  # subs rd, rn, rm
                rd, rn, rm = hw1 & 7, (hw1 >> 3) & 7, (hw1 >> 6) & 7
                self.regs[rd] = self._sub_flags(self.regs[rn], self.regs[rm])
                pc += 2
            elif (hw1 & 0xF800) == 0x4800:  # ldr rt, [pc, #imm8*4]
                rt = (hw1 >> 8) & 7
                imm8 = hw1 & 0xFF
                lit_addr = ((pc + 4) & ~3) + imm8 * 4
                self.regs[rt] = self.read32(lit_addr)
                pc += 2
            elif (hw1 & 0xF800) == 0x6800:  # ldr rt, [rn, #imm5*4]
                rt, rn, imm5 = hw1 & 7, (hw1 >> 3) & 7, (hw1 >> 6) & 31
                self.regs[rt] = self.read32(self.regs[rn] + imm5 * 4)
                pc += 2
            elif (hw1 & 0xF800) == 0x6000:  # str rt, [rn, #imm5*4]
                rt, rn, imm5 = hw1 & 7, (hw1 >> 3) & 7, (hw1 >> 6) & 31
                self.write32(self.regs[rn] + imm5 * 4, self.regs[rt])
                pc += 2
            elif (hw1 & 0xF800) == 0x8800:  # ldrh rt, [rn, #imm5*2]
                rt, rn, imm5 = hw1 & 7, (hw1 >> 3) & 7, (hw1 >> 6) & 31
                self.regs[rt] = self.read16(self.regs[rn] + imm5 * 2)
                pc += 2
            elif (hw1 & 0xF800) == 0x8000:  # strh rt, [rn, #imm5*2]
                rt, rn, imm5 = hw1 & 7, (hw1 >> 3) & 7, (hw1 >> 6) & 31
                self.write16(self.regs[rn] + imm5 * 2, self.regs[rt])
                pc += 2
            elif (hw1 & 0xF800) == 0x7800:  # ldrb rt, [rn, #imm5]
                rt, rn, imm5 = hw1 & 7, (hw1 >> 3) & 7, (hw1 >> 6) & 31
                self.regs[rt] = self.read8(self.regs[rn] + imm5)
                pc += 2
            elif (hw1 & 0xF800) == 0x7000:  # strb rt, [rn, #imm5]
                rt, rn, imm5 = hw1 & 7, (hw1 >> 3) & 7, (hw1 >> 6) & 31
                self.write8(self.regs[rn] + imm5, self.regs[rt])
                pc += 2
            elif (hw1 & 0xF000) == 0xD000:  # b.cond
                cond = (hw1 >> 8) & 0xF
                imm8 = hw1 & 0xFF
                if imm8 & 0x80:
                    imm8 -= 256
                pc = (pc + 4 + imm8 * 2) if self._cond_ok(cond) else (pc + 2)
            elif (hw1 & 0xF800) == 0xE000:  # b imm11
                imm11 = hw1 & 0x7FF
                if imm11 & 0x400:
                    imm11 -= 2048
                pc = pc + 4 + imm11 * 2
            else:
                raise AssertionError(f"unsupported opcode 0x{hw1:04x} at 0x{pc:08x}")
        raise AssertionError("exceeded max_steps")


class TestLEDOverridePatch(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        dump = Path(patcher.DEFAULT_INPUT)
        if not dump.exists():
            raise unittest.SkipTest(f"missing local dump {dump}")
        cls.orig = dump.read_bytes()
        cls.patched, cls.receipt = patcher.apply_patch(cls.orig)

    def _send_uart_cmd(self, cpu: MiniThumbCPU, payload: bytes) -> bytes | None:
        req_addr = 0x20004000
        for i, b in enumerate(payload):
            cpu.write8(req_addr + i, b)
        cpu.tx_frames.clear()
        cpu.run(patcher.ADDR_UART_HOOK_SITE, r0=req_addr, r1=len(payload), stop_pc=patcher.ADDR_UART_HOOK_SITE + 4)
        if not cpu.tx_frames:
            return None
        kind, mbox, reply = cpu.tx_frames[-1]
        self.assertEqual((kind, mbox), (2, 0x70))
        return reply

    def test_regions_and_disassembly(self) -> None:
        self.assertEqual(len(self.patched), patcher.FLASH_SIZE)
        # Bootloader (0..32KiB) and settings + upper flash untouched
        self.assertEqual(self.patched[:0x8000], self.orig[:0x8000])
        s_off = patcher.SETTINGS_START - patcher.FLASH_BASE
        self.assertEqual(self.patched[s_off:], self.orig[s_off:])

        md = Cs(CS_ARCH_ARM, CS_MODE_THUMB)
        tick = list(md.disasm(self.patched[patcher.ADDR_LED_TICK_HOOK_SITE - patcher.FLASH_BASE : patcher.ADDR_LED_TICK_HOOK_SITE - patcher.FLASH_BASE + 4], patcher.ADDR_LED_TICK_HOOK_SITE))
        self.assertEqual(len(tick), 1)
        self.assertEqual(f"{tick[0].mnemonic} {tick[0].op_str}", f"b.w #0x{patcher.ADDR_CAVE_LED_TICK:x}")

        uart = list(md.disasm(self.patched[patcher.ADDR_UART_HOOK_SITE - patcher.FLASH_BASE : patcher.ADDR_UART_HOOK_SITE - patcher.FLASH_BASE + 4], patcher.ADDR_UART_HOOK_SITE))
        self.assertEqual(len(uart), 1)
        self.assertEqual(f"{uart[0].mnemonic} {uart[0].op_str}", f"bl #0x{patcher.ADDR_CAVE_UART_CMD:x}")

    def test_non_led_command_passes_through_to_stock(self) -> None:
        cpu = MiniThumbCPU(self.patched)
        # Normal output-mode command (0x0f) must route to stock FUN_08009368 without intercept
        payload = bytes.fromhex("0004000f0201")
        req_addr = 0x20004000
        for i, b in enumerate(payload):
            cpu.write8(req_addr + i, b)
        cpu.run(patcher.ADDR_UART_HOOK_SITE, r0=req_addr, r1=len(payload), stop_pc=patcher.ADDR_UART_HOOK_SITE + 4)
        self.assertEqual(cpu.stock_bin_calls, [(req_addr, len(payload))])
        self.assertEqual(cpu.tx_frames, [])

    def test_capability_set_lease_expiry_and_release(self) -> None:
        cpu = MiniThumbCPU(self.patched)
        # Cold boot: tick hook must run stock pattern without override even if SRAM uninitialized
        cpu.sram[0x3800:0x3810] = b"\xAA" * 16
        cpu.run(patcher.ADDR_LED_TICK_HOOK_SITE - 2)  # start at 0x0800B834 (ldr r0) -> b.w 0x08016000
        self.assertEqual(cpu.stock_led_calls, 1)
        self.assertEqual(cpu.pwm_channels, [0, 100, 0])

        # Capability query
        cap = self._send_uart_cmd(cpu, bytes.fromhex("0003003001"))
        self.assertEqual(cap, bytes.fromhex("00080030010103642710"))

        # Read while inactive -> owner=0, zeros
        rd0 = self._send_uart_cmd(cpu, bytes.fromhex("0003003004"))
        self.assertEqual(rd0, bytes.fromhex("0009003004000000000000"))

        # Set white AirPlay colour (28, 20, 20), seq=0x0007, lease=2000ms (0x07d0)
        cpu.now_ms = 5000
        set_rep = self._send_uart_cmd(cpu, bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 1, 0x00, 0x07, 0x07, 0xD0, 28, 20, 20]))
        self.assertEqual(set_rep, bytes([0x00, 0x08, 0x00, 0x30, 0x02, 1, 0x00, 0x07, 0x07, 0xD0]))
        self.assertEqual(cpu.pwm_channels, [28, 20, 20])

        # Advance 500ms -> tick maintains override and does not invoke stock LED selector
        cpu.now_ms = 5500
        prev_stock = cpu.stock_led_calls
        cpu.run(patcher.ADDR_LED_TICK_HOOK_SITE - 2)
        self.assertEqual(cpu.stock_led_calls, prev_stock)
        self.assertEqual(cpu.pwm_channels, [28, 20, 20])

        rd1 = self._send_uart_cmd(cpu, bytes.fromhex("0003003004"))
        self.assertEqual(rd1, bytes([0x00, 0x09, 0x00, 0x30, 0x04, 1, 28, 20, 20, 0x05, 0xDC]))  # 1500ms left

        # Advance past 2000ms lease -> tick expires override & restores stock Wi-Fi green
        cpu.now_ms = 7000
        cpu.run(patcher.ADDR_LED_TICK_HOOK_SITE - 2)
        self.assertEqual(cpu.stock_led_calls, prev_stock + 1)
        self.assertEqual(cpu.pwm_channels, [0, 100, 0])
        self.assertEqual(self._send_uart_cmd(cpu, bytes.fromhex("0003003004")), bytes.fromhex("0009003004000000000000"))

        # Set amber PTT (28, 16, 0), seq=8, lease=3000ms -> explicit Release
        self._send_uart_cmd(cpu, bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 1, 0x00, 0x08, 0x0B, 0xB8, 28, 16, 0]))
        self.assertEqual(cpu.pwm_channels, [28, 16, 0])
        rel_rep = self._send_uart_cmd(cpu, bytes([0x00, 0x05, 0x00, 0x30, 0x03, 0x00, 0x08]))
        self.assertEqual(rel_rep, bytes([0x00, 0x06, 0x00, 0x30, 0x03, 1, 0x00, 0x08]))
        self.assertEqual(cpu.pwm_channels, [0, 100, 0])

    def test_validation_and_boot_fault_precedence(self) -> None:
        cpu = MiniThumbCPU(self.patched)
        # Invalid version=2, lease=100 (<250), lease=20000 (>10000), level=101 (>100)
        bad_cases = [
            bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 2, 0x00, 0x01, 0x03, 0xE8, 10, 10, 10]),
            bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 1, 0x00, 0x02, 0x00, 0x64, 10, 10, 10]),
            bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 1, 0x00, 0x03, 0x4E, 0x20, 10, 10, 10]),
            bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 1, 0x00, 0x04, 0x03, 0xE8, 101, 0, 0]),
        ]
        for idx, req in enumerate(bad_cases, start=1):
            rep = self._send_uart_cmd(cpu, req)
            self.assertEqual(rep, bytes([0x00, 0x08, 0x00, 0x30, 0x02, 0, 0x00, idx, 0, 0]))

        # Boot active rejects Set and drives warm amber slow blink (45, 18, 0) on tick
        cpu.boot_active = 1
        rep = self._send_uart_cmd(cpu, bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 1, 0x00, 0x05, 0x03, 0xE8, 20, 20, 20]))
        self.assertEqual(rep[5], 0)
        cpu.now_ms = 0
        cpu.run(patcher.ADDR_LED_TICK_HOOK_SITE - 2)
        self.assertEqual(cpu.pwm_channels, [0, 0, 0])
        cpu.now_ms = 1024
        cpu.run(patcher.ADDR_LED_TICK_HOOK_SITE - 2)
        self.assertEqual(cpu.pwm_channels, [45, 18, 0])
        self.assertEqual(cpu.stock_led_calls, 0)

        cpu.boot_active = 0
        rep = self._send_uart_cmd(cpu, bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 1, 0x00, 0x06, 0x03, 0xE8, 20, 20, 20]))
        self.assertEqual(rep[5], 1)
        cpu.fault_active = 1
        cpu.run(patcher.ADDR_LED_TICK_HOOK_SITE - 2)
        self.assertEqual(cpu.stock_led_calls, 1)
        self.assertEqual(cpu.read8(patcher.LED_STATE_SRAM + 4), 0)

    def test_persistent_lease_usart2_clear_and_soft_reset(self) -> None:
        cpu = MiniThumbCPU(self.patched)
        # 1. Persistent lease (0xFFFF) never expires on tick, reports 0xFFFF in SUB_READ
        req = bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 1, 0x00, 0x09, 0xFF, 0xFF, 11, 10, 1])
        rep = self._send_uart_cmd(cpu, req)
        self.assertEqual(rep, bytes([0x00, 0x08, 0x00, 0x30, 0x02, 1, 0x00, 0x09, 0xFF, 0xFF]))
        self.assertEqual(cpu.pwm_channels, [11, 10, 1])

        cpu.now_ms += 3_600_000  # 1 hour later
        cpu.run(patcher.ADDR_LED_TICK_HOOK_SITE - 2)
        self.assertEqual(cpu.pwm_channels, [11, 10, 1])
        self.assertEqual(cpu.stock_led_calls, 0)

        read_rep = self._send_uart_cmd(cpu, bytes([0x00, 0x03, 0x00, 0x30, 0x04]))
        self.assertEqual(read_rep, bytes([0x00, 0x09, 0x00, 0x30, 0x04, 1, 11, 10, 1, 0xFF, 0xFF]))

        # 2. USART2 error flags (ORE=0x08) cleared by dummy DAT read; clean STS does not read DAT
        cpu.usart2_sts = 0x0020  # RXNE only, no error
        cpu.run(patcher.ADDR_LED_TICK_HOOK_SITE - 2)
        self.assertEqual(cpu.usart2_dat_reads, 0)

        cpu.usart2_sts = 0x0008  # ORE error set
        cpu.run(patcher.ADDR_LED_TICK_HOOK_SITE - 2)
        self.assertEqual(cpu.usart2_dat_reads, 1)
        self.assertEqual(cpu.usart2_sts & 0x0F, 0)

        # 3. Soft reset requires exact 9B magic "RST1"
        self._send_uart_cmd(cpu, bytes([0x00, 0x07, 0x00, 0x30, 0x05, 0x52, 0x53, 0x54, 0x30]))
        self.assertEqual(cpu.reset_calls, 0)
        self._send_uart_cmd(cpu, bytes([0x00, 0x07, 0x00, 0x30, 0x05, 0x52, 0x53, 0x54, 0x31]))
        self.assertEqual(cpu.reset_calls, 1)

    def test_quiet_tx_mailbox_filter(self) -> None:
        cpu = MiniThumbCPU(self.patched)

        def call_send(kind: int, mbox: int, payload: bytes) -> bool:
            buf_addr = 0x20004200
            for i, b in enumerate(payload):
                cpu.write8(buf_addr + i, b)
            cpu.tx_frames.clear()
            cpu.regs[2] = buf_addr
            cpu.regs[3] = len(payload)
            cpu.run(patcher.ADDR_SEND_MAILBOX, r0=kind, r1=mbox)
            return len(cpu.tx_frames) == 1

        # 1. Before enabling quiet_tx (uninitialized SRAM): everything passes through
        self.assertTrue(call_send(2, 0x00D1, b"EXTPAIR"))
        self.assertTrue(call_send(2, 0x0070, b'{"type":"set_mute","value":"0"}'))

        # 2. Enable quiet_tx = 1 via SUB_SET_QUIET_TX (0x06); ACK reply is whitelisted
        ack = self._send_uart_cmd(cpu, bytes([0x00, 0x04, 0x00, 0x30, 0x06, 0x01]))
        self.assertEqual(ack, bytes([0x00, 0x04, 0x00, 0x30, 0x06, 0x01]))
        self.assertEqual(cpu.read8(patcher.LED_STATE_SRAM + 16), 1)

        # 3. Routine / noisy frames are SUPPRESSED (0 UART bytes sent)
        self.assertFalse(call_send(2, 0x00D1, b"EXTPAIR"))
        self.assertFalse(call_send(2, 0x00E0, b"13"))
        self.assertFalse(call_send(2, 0x003F, b"UNMUTE"))
        self.assertFalse(call_send(2, 0x0040, b"45"))
        self.assertFalse(call_send(2, 0x0070, b'{"type":"set_mute","value":"0"}'))
        self.assertFalse(call_send(2, 0x0070, b'{"type":"set_volume_discreet","value":"45"}'))

        # LED SUB_SET (0x02) still updates PWM cleanly, but its ACK reply is suppressed!
        led_set = bytes([0x00, 0x0B, 0x00, 0x30, 0x02, 1, 0x00, 0x0A, 0xFF, 0xFF, 55, 50, 5])
        self.assertIsNone(self._send_uart_cmd(cpu, led_set))
        self.assertEqual(cpu.pwm_channels, [55, 50, 5])

        # 4. Whitelisted frames STILL transmit normally
        self.assertTrue(call_send(2, 0x008D, b""))                             # 3s reboot button
        self.assertTrue(call_send(2, 0x0096, b""))                             # 10s factory reset
        self.assertTrue(call_send(2, 0x0070, bytes([0, 4, 0, 9, 1, 2])))       # treble EQ readback
        self.assertIsNotNone(self._send_uart_cmd(cpu, bytes([0x00, 0x03, 0x00, 0x30, 0x01])))  # CAPABILITY
        self.assertIsNotNone(self._send_uart_cmd(cpu, bytes([0x00, 0x03, 0x00, 0x30, 0x04])))  # READ

        # 5. Disable quiet_tx = 0 restores normal TX
        ack0 = self._send_uart_cmd(cpu, bytes([0x00, 0x04, 0x00, 0x30, 0x06, 0x00]))
        self.assertEqual(ack0, bytes([0x00, 0x04, 0x00, 0x30, 0x06, 0x00]))
        self.assertTrue(call_send(2, 0x00D1, b"EXTPAIR"))

    def test_cli_out_dir_smoke(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            out_path = Path(td)
            patched, _ = patcher.apply_patch(self.orig)
            (out_path / "full.bin").write_bytes(patched)
            self.assertTrue((out_path / "full.bin").stat().st_size == patcher.FLASH_SIZE)


if __name__ == "__main__":
    unittest.main()
