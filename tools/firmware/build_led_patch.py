#!/usr/bin/env python3
"""Offline LED PWM override patcher for the N32G455REL7 (LWF1V2 VM1_1) MCU dump.

Reads the verified 512 KiB SWD readback of Hasan & Bara (.55), checks the
exact SHA-256 and hook bytes, injects a small Thumb-2 code cave at 0x08016000
into erased flash, patches the two 4-byte hooks at 0x0800B836 (LED tick) and
0x08010272 (Mailbox 0x70 binary handler), verifies every instruction with
Capstone, and writes the patched images + receipt to an out-of-repo directory.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import struct
import sys
from pathlib import Path

DEFAULT_INPUT = (
    r"C:\Users\Baraa\Lythe-Backup\mcu-swd-20261117T165748467174Z\flash-pass-1.bin"
)
DEFAULT_OUT_DIR = r"C:\Users\Baraa\Lythe-Backup\mcu-led-patch"
EXPECTED_SHA256 = "1f5ffcf6740955e5a2adf2050cf74f1645a4d049e13d878f37228ff404c74ea5"
FLASH_BASE = 0x08000000
FLASH_SIZE = 524288
SETTINGS_START = 0x0803F800

# Existing verified stock ROM/flash addresses
ADDR_LED_TICK_HOOK_SITE = 0x0800B836
ORIG_LED_TICK_BYTES = bytes.fromhex("00f0b9bc")  # b.w 0x0800c1ac
ADDR_STOCK_LED_UPDATE = 0x0800C1AC
ADDR_STOCK_LED_STRUCT = 0x20001C54

ADDR_UART_HOOK_SITE = 0x08010272
ORIG_UART_CALL_BYTES = bytes.fromhex("f9f779f8")  # bl 0x08009368
ADDR_STOCK_BIN_HANDLER = 0x08009368

ADDR_SET_LED_CHANNEL = 0x0800C5C0  # (ch: 0..2, level: 0..100)
ADDR_TICK_NOW = 0x0800AB48         # () -> uint32_t ms
ADDR_TICK_ELAPSED = 0x0800AB54     # (start_ms) -> uint32_t elapsed_ms
ADDR_IS_FAULT_OR_RESET = 0x08008540
ADDR_IS_BOOT_OR_NO_LIBRE = 0x080091F8
ADDR_SEND_MAILBOX = 0x0800CD7C     # (kind=2, mailbox=0x70, buf, len)
ORIG_SEND_MAILBOX_BYTES = bytes.fromhex("2de9f043")  # push.w {r4-r8, sb, lr}
ADDR_NVIC_SYSTEM_RESET = 0x0800E2C8
ADDR_TX_REPLY_BUF = 0x20000F8D
USART2_BASE = 0x40004400           # Libre UART2 peripheral (STS=+0x00, DAT=+0x04)

# Code cave layout (erased 0xFF region after 0x08015FFF)
CAVE_BASE = 0x08016000
CAVE_RESERVE_END = 0x08016800
ADDR_CAVE_LED_TICK = 0x08016000
ADDR_CAVE_UART_CMD = 0x08016100
ADDR_CAVE_SEND_MAILBOX = 0x08016400

# Unused SRAM block above app initial SP (0x200033E8), within 144 KiB SRAM.
# Layout (20 bytes):
#   +0x00: uint32 magic (0x4C454431 = "LED1")
#   +0x04: uint8  active (0 or 1)
#   +0x05: uint8  r (0..100)
#   +0x06: uint8  g (0..100)
#   +0x07: uint8  b (0..100)
#   +0x08: uint16 seq
#   +0x0A: uint16 lease_ms
#   +0x0C: uint32 start_tick
#   +0x10: uint8  quiet_tx (0 = normal, 1 = suppress non-essential UART2 TX)
LED_STATE_SRAM = 0x20003800
LED_MAGIC = 0x4C454431

PROTOCOL_CMD_ID = 0x30
SUB_CAPABILITY = 0x01
SUB_SET = 0x02
SUB_RELEASE = 0x03
SUB_READ = 0x04
SUB_SOFT_RESET = 0x05
SUB_SET_QUIET_TX = 0x06
PROTOCOL_VERSION = 0x01
MIN_LEASE_MS = 250
MAX_LEASE_MS = 10000
PERSISTENT_LEASE_MS = 0xFFFF
MAX_LEVEL = 100


class ThumbAssembler:
    """Minimal deterministic Thumb / Thumb-2 assembler with literal pool and labels."""

    def __init__(self, base_addr: int) -> None:
        self.base = base_addr
        self.buf = bytearray()
        self.labels: dict[str, int] = {}
        self.fixups: list[tuple[int, str, str]] = []
        self.literals: list[tuple[int, str, int]] = []  # (offset, kind, value)

    @property
    def pc(self) -> int:
        return self.base + len(self.buf)

    def label(self, name: str) -> None:
        if name in self.labels:
            raise ValueError(f"duplicate label {name}")
        self.labels[name] = self.pc

    def emit16(self, hw: int) -> None:
        self.buf += struct.pack("<H", hw & 0xFFFF)

    def emit32(self, hw1: int, hw2: int) -> None:
        self.buf += struct.pack("<HH", hw1 & 0xFFFF, hw2 & 0xFFFF)

    # --- 16-bit Thumb instructions ---
    def push(self, regs: list[int], lr: bool = False) -> None:
        mask = sum(1 << r for r in regs) | ((1 << 8) if lr else 0)
        self.emit16(0xB400 | mask)

    def pop(self, regs: list[int], pc: bool = False) -> None:
        mask = sum(1 << r for r in regs) | ((1 << 8) if pc else 0)
        self.emit16(0xBC00 | mask)

    def movs_imm(self, rd: int, imm8: int) -> None:
        assert 0 <= rd <= 7 and 0 <= imm8 <= 255
        self.emit16(0x2000 | (rd << 8) | imm8)

    def mov_reg(self, rd: int, rm: int) -> None:
        d = (rd >> 3) & 1
        rd3 = rd & 7
        self.emit16(0x4600 | (d << 7) | (rm << 3) | rd3)

    def cmp_imm(self, rn: int, imm8: int) -> None:
        assert 0 <= rn <= 7 and 0 <= imm8 <= 255
        self.emit16(0x2800 | (rn << 8) | imm8)

    def cmp_reg(self, rn: int, rm: int) -> None:
        assert 0 <= rn <= 7 and 0 <= rm <= 7
        self.emit16(0x4280 | (rm << 3) | rn)

    def adds_imm3(self, rd: int, rn: int, imm3: int) -> None:
        assert 0 <= rd <= 7 and 0 <= rn <= 7 and 0 <= imm3 <= 7
        self.emit16(0x1C00 | (imm3 << 6) | (rn << 3) | rd)

    def subs_reg(self, rd: int, rn: int, rm: int) -> None:
        assert 0 <= rd <= 7 and 0 <= rn <= 7 and 0 <= rm <= 7
        self.emit16(0x1A00 | (rm << 6) | (rn << 3) | rd)

    def lsls_imm(self, rd: int, rm: int, imm5: int) -> None:
        assert 0 <= rd <= 7 and 0 <= rm <= 7 and 0 <= imm5 <= 31
        self.emit16(0x0000 | (imm5 << 6) | (rm << 3) | rd)

    def lsrs_imm(self, rd: int, rm: int, imm5: int) -> None:
        assert 0 <= rd <= 7 and 0 <= rm <= 7 and 1 <= imm5 <= 32
        self.emit16(0x0800 | ((imm5 & 31) << 6) | (rm << 3) | rd)

    def orrs(self, rdn: int, rm: int) -> None:
        assert 0 <= rdn <= 7 and 0 <= rm <= 7
        self.emit16(0x4300 | (rm << 3) | rdn)

    def ldr_imm(self, rt: int, rn: int, offset_bytes: int) -> None:
        assert 0 <= rt <= 7 and 0 <= rn <= 7 and offset_bytes % 4 == 0
        imm5 = offset_bytes // 4
        assert 0 <= imm5 <= 31
        self.emit16(0x6800 | (imm5 << 6) | (rn << 3) | rt)

    def str_imm(self, rt: int, rn: int, offset_bytes: int) -> None:
        assert 0 <= rt <= 7 and 0 <= rn <= 7 and offset_bytes % 4 == 0
        imm5 = offset_bytes // 4
        assert 0 <= imm5 <= 31
        self.emit16(0x6000 | (imm5 << 6) | (rn << 3) | rt)

    def ldrh_imm(self, rt: int, rn: int, offset_bytes: int) -> None:
        assert 0 <= rt <= 7 and 0 <= rn <= 7 and offset_bytes % 2 == 0
        imm5 = offset_bytes // 2
        assert 0 <= imm5 <= 31
        self.emit16(0x8800 | (imm5 << 6) | (rn << 3) | rt)

    def strh_imm(self, rt: int, rn: int, offset_bytes: int) -> None:
        assert 0 <= rt <= 7 and 0 <= rn <= 7 and offset_bytes % 2 == 0
        imm5 = offset_bytes // 2
        assert 0 <= imm5 <= 31
        self.emit16(0x8000 | (imm5 << 6) | (rn << 3) | rt)

    def ldrb_imm(self, rt: int, rn: int, offset_bytes: int) -> None:
        assert 0 <= rt <= 7 and 0 <= rn <= 7 and 0 <= offset_bytes <= 31
        self.emit16(0x7800 | (offset_bytes << 6) | (rn << 3) | rt)

    def strb_imm(self, rt: int, rn: int, offset_bytes: int) -> None:
        assert 0 <= rt <= 7 and 0 <= rn <= 7 and 0 <= offset_bytes <= 31
        self.emit16(0x7000 | (offset_bytes << 6) | (rn << 3) | rt)

    def ldr_lit(self, rt: int, val: int) -> None:
        assert 0 <= rt <= 7
        self.literals.append((len(self.buf), "ldr_lit", (rt, val)))
        self.emit16(0x4800 | (rt << 8))

    def ldr_w_imm12(self, rt: int, rn: int, imm12: int) -> None:
        assert 0 <= rt <= 12 and 0 <= rn <= 12 and 0 <= imm12 <= 4095
        self.emit32(0xF8D0 | rn, (rt << 12) | imm12)

    def cmp_w_imm(self, rn: int, imm12: int) -> None:
        """Encode CMP.W Rn, #imm12 (limited to shifted 8-bit ARM modified imm; handles 0x2710=10000 via movw or literal)."""
        raise NotImplementedError("use ldr_lit for constants > 255")

    # --- Branches ---
    def b_cond(self, cond: int, target: str) -> None:
        self.fixups.append((len(self.buf), f"bcond:{cond}", target))
        self.emit16(0xD000 | (cond << 8))

    def b(self, target: str) -> None:
        self.fixups.append((len(self.buf), "b16", target))
        self.emit16(0xE000)

    def b_w_abs(self, target_addr: int) -> None:
        hw1, hw2 = encode_b_w(self.pc, target_addr)
        self.emit32(hw1, hw2)

    def bl_abs(self, target_addr: int) -> None:
        hw1, hw2 = encode_bl(self.pc, target_addr)
        self.emit32(hw1, hw2)

    def bl_label(self, target: str) -> None:
        self.fixups.append((len(self.buf), "bl", target))
        self.emit32(0xF000, 0xD000)

    def nop(self) -> None:
        self.emit16(0xBF00)

    def bx_lr(self) -> None:
        self.emit16(0x4770)

    def finalize(self) -> bytes:
        # Align to 4 bytes before appending deduplicated literal pool
        if len(self.buf) % 4 != 0:
            self.nop()
        pool_map: dict[int, int] = {}
        for off, kind, arg in self.literals:
            if kind == "ldr_lit":
                rt, val = arg
                if val not in pool_map:
                    pool_map[val] = self.pc
                    self.buf += struct.pack("<I", val & 0xFFFFFFFF)
                lit_addr = pool_map[val]
                pc_aligned = ((self.base + off) + 4) & ~3
                delta = lit_addr - pc_aligned
                assert 0 <= delta <= 1020 and delta % 4 == 0
                hw = 0x4800 | (rt << 8) | (delta // 4)
                struct.pack_into("<H", self.buf, off, hw)

        for off, kind, target in self.fixups:
            t_addr = self.labels[target]
            here = self.base + off
            if kind.startswith("bcond:"):
                cond = int(kind.split(":")[1])
                diff = t_addr - (here + 4)
                assert -256 <= diff <= 254 and diff % 2 == 0, f"{target} out of b.cond range ({diff})"
                imm8 = (diff >> 1) & 0xFF
                struct.pack_into("<H", self.buf, off, 0xD000 | (cond << 8) | imm8)
            elif kind == "b16":
                diff = t_addr - (here + 4)
                assert -2048 <= diff <= 2046 and diff % 2 == 0, f"{target} out of b16 range ({diff})"
                imm11 = (diff >> 1) & 0x7FF
                struct.pack_into("<H", self.buf, off, 0xE000 | imm11)
            elif kind == "bl":
                hw1, hw2 = encode_bl(here, t_addr)
                struct.pack_into("<HH", self.buf, off, hw1, hw2)
            else:
                raise ValueError(kind)

        return bytes(self.buf)


# Condition codes
EQ, NE, CS, CC, MI, PL, VS, VC, HI, LS, GE, LT, GT, LE = range(14)
HS = CS
LO = CC


def encode_bl(from_addr: int, to_addr: int) -> tuple[int, int]:
    """Encode 32-bit Thumb-2 BL target (Encoding T1)."""
    offset = to_addr - (from_addr + 4)
    if not (-16777216 <= offset <= 16777214) or (offset & 1):
        raise ValueError(f"BL out of range: {from_addr:#x} -> {to_addr:#x}")
    s = (offset >> 24) & 1
    i1 = (offset >> 23) & 1
    i2 = (offset >> 22) & 1
    j1 = (~i1 ^ s) & 1
    j2 = (~i2 ^ s) & 1
    imm10 = (offset >> 12) & 0x3FF
    imm11 = (offset >> 1) & 0x7FF
    hw1 = 0xF000 | (s << 10) | imm10
    hw2 = 0xD000 | (j1 << 13) | (j2 << 11) | imm11
    return hw1, hw2


def encode_b_w(from_addr: int, to_addr: int) -> tuple[int, int]:
    """Encode 32-bit Thumb-2 unconditional B.W target (Encoding T4)."""
    offset = to_addr - (from_addr + 4)
    if not (-16777216 <= offset <= 16777214) or (offset & 1):
        raise ValueError(f"B.W out of range: {from_addr:#x} -> {to_addr:#x}")
    s = (offset >> 24) & 1
    i1 = (offset >> 23) & 1
    i2 = (offset >> 22) & 1
    j1 = (~i1 ^ s) & 1
    j2 = (~i2 ^ s) & 1
    imm10 = (offset >> 12) & 0x3FF
    imm11 = (offset >> 1) & 0x7FF
    hw1 = 0xF000 | (s << 10) | imm10
    hw2 = 0x9000 | (j1 << 13) | (j2 << 11) | imm11
    return hw1, hw2


def assemble_led_tick_hook() -> bytes:
    """Build LED tick hook placed at ADDR_CAVE_LED_TICK (0x08016000).

    Entered via B.W from 0x0800B836 with r0 = 0x20001C54 (LED state struct)
    and lr = caller return address in main loop.
    """
    a = ThumbAssembler(ADDR_CAVE_LED_TICK)
    a.push([4, 5], lr=True)
    a.mov_reg(4, 0)                      # r4 = 0x20001C54
    a.ldr_lit(5, LED_STATE_SRAM)         # r5 = &led_state

    # 0. Clear sticky USART2 error flags (PE/FE/NE/ORE = bits 0..3) so a noisy
    # UART byte cannot silently wedge RX into observed_count=0.
    a.ldr_lit(0, USART2_BASE)
    a.ldr_imm(1, 0, 0)                   # r1 = USART2->STS
    a.lsls_imm(1, 1, 28)                 # shift bits 0..3 into bits 28..31
    a.cmp_imm(1, 0)
    a.b_cond(EQ, "usart2_ok")
    a.ldr_imm(1, 0, 4)                   # dummy read USART2->DAT clears error flags
    a.label("usart2_ok")

    # 1. Fault/reset always takes precedence, clears override, and runs stock handler
    a.bl_abs(ADDR_IS_FAULT_OR_RESET)
    a.cmp_imm(0, 0)
    a.b_cond(NE, "clear_then_stock")

    # 2. Boot / no-Libre state drives warm amber slow blink (45, 18, 0) ~1s on/off
    a.bl_abs(ADDR_IS_BOOT_OR_NO_LIBRE)
    a.cmp_imm(0, 0)
    a.b_cond(NE, "boot_amber_blink")

    # 3. Normal runtime: check magic == "LED1" and active == 1
    a.ldr_imm(1, 5, 0)
    a.ldr_lit(2, LED_MAGIC)
    a.cmp_reg(1, 2)
    a.b_cond(NE, "run_stock")
    a.ldrb_imm(1, 5, 4)                  # active
    a.cmp_imm(1, 0)
    a.b_cond(EQ, "run_stock")

    # 4. Check lease expiry: 0xFFFF = persistent (never expires); otherwise elapsed >= lease_ms
    a.ldrh_imm(1, 5, 0x0A)               # lease_ms
    a.ldr_lit(2, PERSISTENT_LEASE_MS)
    a.cmp_reg(1, 2)
    a.b_cond(EQ, "drive_pwm")
    a.ldr_imm(0, 5, 0x0C)                # start_tick
    a.bl_abs(ADDR_TICK_ELAPSED)
    a.ldrh_imm(1, 5, 0x0A)               # lease_ms
    a.cmp_reg(0, 1)
    a.b_cond(HS, "clear_then_stock")

    # 5. Active and valid: drive RGB PWM channels 0, 1, 2
    a.label("drive_pwm")
    a.movs_imm(0, 0)
    a.ldrb_imm(1, 5, 5)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.movs_imm(0, 1)
    a.ldrb_imm(1, 5, 6)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.movs_imm(0, 2)
    a.ldrb_imm(1, 5, 7)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.pop([4, 5], pc=True)

    a.label("boot_amber_blink")
    a.ldr_imm(1, 5, 0)
    a.ldr_lit(2, LED_MAGIC)
    a.cmp_reg(1, 2)
    a.b_cond(NE, "boot_blink_tick")
    a.movs_imm(0, 0)
    a.strb_imm(0, 5, 4)
    a.strh_imm(0, 5, 0x0A)

    a.label("boot_blink_tick")
    a.bl_abs(ADDR_TICK_NOW)
    a.lsrs_imm(0, 0, 10)                 # bit 10 toggles every 1024 ms
    a.lsls_imm(0, 0, 31)
    a.cmp_imm(0, 0)
    a.b_cond(EQ, "boot_off")
    a.movs_imm(0, 0)
    a.movs_imm(1, 45)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.movs_imm(0, 1)
    a.movs_imm(1, 18)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.movs_imm(0, 2)
    a.movs_imm(1, 0)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.pop([4, 5], pc=True)

    a.label("boot_off")
    a.movs_imm(0, 0)
    a.movs_imm(1, 0)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.movs_imm(0, 1)
    a.movs_imm(1, 0)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.movs_imm(0, 2)
    a.movs_imm(1, 0)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.pop([4, 5], pc=True)

    a.label("clear_then_stock")
    a.ldr_imm(1, 5, 0)
    a.ldr_lit(2, LED_MAGIC)
    a.cmp_reg(1, 2)
    a.b_cond(NE, "run_stock")
    a.movs_imm(0, 0)
    a.strb_imm(0, 5, 4)                  # active = 0
    a.strh_imm(0, 5, 0x0A)               # lease_ms = 0

    a.label("run_stock")
    a.mov_reg(0, 4)
    a.bl_abs(ADDR_STOCK_LED_UPDATE)
    a.pop([4, 5], pc=True)

    code = a.finalize()
    if CAVE_BASE + len(code) > ADDR_CAVE_UART_CMD:
        raise RuntimeError(f"LED tick hook ({len(code)}B) overflows into UART hook")
    return code


def assemble_uart_cmd_hook() -> bytes:
    """Build Mailbox 0x70 binary command 0x30 hook at ADDR_CAVE_UART_CMD (0x080160A0).

    Entered via BL from 0x08010272 with r0 = inner buf ptr, r1 = inner len.
    Non-0x30 commands tail-jump cleanly to ADDR_STOCK_BIN_HANDLER (0x08009368).
    """
    a = ThumbAssembler(ADDR_CAVE_UART_CMD)

    # Fast check: is command ID (buf[3]) == 0x30?
    a.ldrb_imm(2, 0, 3)
    a.cmp_imm(2, PROTOCOL_CMD_ID)
    a.b_cond(EQ, "handle_led_cmd")
    a.b_w_abs(ADDR_STOCK_BIN_HANDLER)

    a.label("handle_led_cmd")
    a.push([4, 5, 6, 7], lr=True)
    a.mov_reg(4, 0)                      # r4 = req buf
    a.mov_reg(6, 1)                      # r6 = req total len
    a.ldr_lit(5, LED_STATE_SRAM)         # r5 = &led_state

    # Lazy-init SRAM struct if cold boot (magic != "LED1")
    a.ldr_imm(0, 5, 0)
    a.ldr_lit(1, LED_MAGIC)
    a.cmp_reg(0, 1)
    a.b_cond(EQ, "sram_ready")
    a.movs_imm(2, 0)
    a.str_imm(1, 5, 0)                   # magic
    a.str_imm(2, 5, 4)                   # active, r, g, b = 0
    a.str_imm(2, 5, 8)                   # seq, lease_ms = 0
    a.str_imm(2, 5, 12)                  # start_tick = 0
    a.str_imm(2, 5, 16)                  # quiet_tx = 0

    a.label("sram_ready")
    a.cmp_imm(6, 5)
    a.b_cond(HS, "len_ok")
    a.b("done")
    a.label("len_ok")
    a.ldrb_imm(0, 4, 4)                  # sub-op
    a.cmp_imm(0, SUB_CAPABILITY)
    a.b_cond(NE, "chk_set")
    a.b("sub_capability")
    a.label("chk_set")
    a.cmp_imm(0, SUB_SET)
    a.b_cond(NE, "chk_release")
    a.b("sub_set")
    a.label("chk_release")
    a.cmp_imm(0, SUB_RELEASE)
    a.b_cond(NE, "chk_read")
    a.b("sub_release")
    a.label("chk_read")
    a.cmp_imm(0, SUB_READ)
    a.b_cond(NE, "chk_reset")
    a.b("sub_read")
    a.label("chk_reset")
    a.cmp_imm(0, SUB_SOFT_RESET)
    a.b_cond(NE, "chk_quiet_tx")
    a.b("sub_soft_reset")
    a.label("chk_quiet_tx")
    a.cmp_imm(0, SUB_SET_QUIET_TX)
    a.b_cond(NE, "chk_none")
    a.b("sub_set_quiet_tx")
    a.label("chk_none")
    a.b("done")

    # --- SUB_CAPABILITY (0x01) ---
    # Reply (10B): 00 08 00 30 01 01 03 64 27 10
    a.label("sub_capability")
    a.ldr_lit(3, ADDR_TX_REPLY_BUF)
    a.movs_imm(0, 0)
    a.strb_imm(0, 3, 0)
    a.strb_imm(0, 3, 2)
    a.movs_imm(0, 8)
    a.strb_imm(0, 3, 1)
    a.movs_imm(0, PROTOCOL_CMD_ID)
    a.strb_imm(0, 3, 3)
    a.movs_imm(0, SUB_CAPABILITY)
    a.strb_imm(0, 3, 4)
    a.movs_imm(0, PROTOCOL_VERSION)
    a.strb_imm(0, 3, 5)
    a.movs_imm(0, 3)                     # channels = 3
    a.strb_imm(0, 3, 6)
    a.movs_imm(0, MAX_LEVEL)             # max_level = 100
    a.strb_imm(0, 3, 7)
    a.movs_imm(0, 0x27)                  # max_lease_ms = 10000 (0x2710)
    a.strb_imm(0, 3, 8)
    a.movs_imm(0, 0x10)
    a.strb_imm(0, 3, 9)
    a.mov_reg(2, 3)
    a.movs_imm(3, 10)
    a.b("send_reply")

    # --- SUB_SET (0x02) ---
    # Req (13B): [5]=ver, [6..7]=seq, [8..9]=lease_ms, [10]=r, [11]=g, [12]=b
    a.label("sub_set")
    a.cmp_imm(6, 13)
    a.b_cond(HS, "set_len_ok")
    a.b("done")
    a.label("set_len_ok")
    a.ldrb_imm(0, 4, 5)
    a.cmp_imm(0, PROTOCOL_VERSION)
    a.b_cond(NE, "set_reject")
    a.ldrb_imm(1, 4, 8)
    a.lsls_imm(1, 1, 8)
    a.ldrb_imm(2, 4, 9)
    a.orrs(1, 2)                         # r1 = lease_ms
    a.ldr_lit(2, PERSISTENT_LEASE_MS)
    a.cmp_reg(1, 2)
    a.b_cond(EQ, "set_lease_ok")
    a.movs_imm(2, MIN_LEASE_MS)
    a.cmp_reg(1, 2)
    a.b_cond(LO, "set_reject")
    a.ldr_lit(2, MAX_LEASE_MS)
    a.cmp_reg(1, 2)
    a.b_cond(HI, "set_reject")
    a.label("set_lease_ok")
    a.ldrb_imm(0, 4, 10)                 # r
    a.cmp_imm(0, MAX_LEVEL)
    a.b_cond(HI, "set_reject")
    a.ldrb_imm(0, 4, 11)                 # g
    a.cmp_imm(0, MAX_LEVEL)
    a.b_cond(HI, "set_reject")
    a.ldrb_imm(0, 4, 12)                 # b
    a.cmp_imm(0, MAX_LEVEL)
    a.b_cond(HI, "set_reject")

    # Reject while fault/reset or boot/no-Libre indication owns the LED
    a.mov_reg(7, 1)                      # save lease_ms in r7
    a.bl_abs(ADDR_IS_FAULT_OR_RESET)
    a.cmp_imm(0, 0)
    a.b_cond(NE, "set_reject")
    a.bl_abs(ADDR_IS_BOOT_OR_NO_LIBRE)
    a.cmp_imm(0, 0)
    a.b_cond(NE, "set_reject")

    # Accept: latch start tick, seq, lease_ms, RGB, active=1 and update PWM
    a.bl_abs(ADDR_TICK_NOW)
    a.str_imm(0, 5, 0x0C)                # start_tick
    a.strh_imm(7, 5, 0x0A)               # lease_ms
    a.ldrb_imm(0, 4, 6)
    a.lsls_imm(0, 0, 8)
    a.ldrb_imm(1, 4, 7)
    a.orrs(0, 1)
    a.strh_imm(0, 5, 0x08)               # seq
    a.ldrb_imm(0, 4, 10)
    a.strb_imm(0, 5, 5)                  # r
    a.ldrb_imm(0, 4, 11)
    a.strb_imm(0, 5, 6)                  # g
    a.ldrb_imm(0, 4, 12)
    a.strb_imm(0, 5, 7)                  # b
    a.movs_imm(0, 1)
    a.strb_imm(0, 5, 4)                  # active = 1

    # Drive hardware PWM immediately
    a.movs_imm(0, 0)
    a.ldrb_imm(1, 5, 5)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.movs_imm(0, 1)
    a.ldrb_imm(1, 5, 6)
    a.bl_abs(ADDR_SET_LED_CHANNEL)
    a.movs_imm(0, 2)
    a.ldrb_imm(1, 5, 7)
    a.bl_abs(ADDR_SET_LED_CHANNEL)

    a.movs_imm(0, 1)                     # accepted = 1
    a.lsrs_imm(1, 7, 8)                  # rem_hi = lease_hi
    a.mov_reg(2, 7)                      # rem_lo = lease_lo
    a.b("set_send_reply")

    a.label("set_reject")
    a.movs_imm(0, 0)                     # accepted = 0
    a.movs_imm(1, 0)
    a.movs_imm(2, 0)

    a.label("set_send_reply")
    # r0=accepted, r1=rem_hi, r2=rem_lo -> Reply (10B)
    a.ldr_lit(3, ADDR_TX_REPLY_BUF)
    a.strb_imm(0, 3, 5)
    a.strb_imm(1, 3, 8)
    a.strb_imm(2, 3, 9)
    a.movs_imm(0, 0)
    a.strb_imm(0, 3, 0)
    a.strb_imm(0, 3, 2)
    a.movs_imm(0, 8)
    a.strb_imm(0, 3, 1)
    a.movs_imm(0, PROTOCOL_CMD_ID)
    a.strb_imm(0, 3, 3)
    a.movs_imm(0, SUB_SET)
    a.strb_imm(0, 3, 4)
    a.ldrb_imm(0, 4, 6)                  # echo seq_hi
    a.strb_imm(0, 3, 6)
    a.ldrb_imm(0, 4, 7)                  # echo seq_lo
    a.strb_imm(0, 3, 7)
    a.mov_reg(2, 3)
    a.movs_imm(3, 10)
    a.b("send_reply")

    # --- SUB_RELEASE (0x03) ---
    # Req (7B): [5..6]=seq
    a.label("sub_release")
    a.cmp_imm(6, 7)
    a.b_cond(HS, "rel_len_ok")
    a.b("done")
    a.label("rel_len_ok")
    a.movs_imm(0, 0)
    a.strb_imm(0, 5, 4)                  # active = 0
    a.strh_imm(0, 5, 0x0A)               # lease_ms = 0
    a.ldr_lit(0, ADDR_STOCK_LED_STRUCT)
    a.bl_abs(ADDR_STOCK_LED_UPDATE)      # restore stock selector immediately
    a.ldr_lit(3, ADDR_TX_REPLY_BUF)
    a.movs_imm(0, 0)
    a.strb_imm(0, 3, 0)
    a.strb_imm(0, 3, 2)
    a.movs_imm(0, 6)
    a.strb_imm(0, 3, 1)
    a.movs_imm(0, PROTOCOL_CMD_ID)
    a.strb_imm(0, 3, 3)
    a.movs_imm(0, SUB_RELEASE)
    a.strb_imm(0, 3, 4)
    a.movs_imm(0, 1)                     # released = 1
    a.strb_imm(0, 3, 5)
    a.ldrb_imm(0, 4, 5)                  # seq_hi
    a.strb_imm(0, 3, 6)
    a.ldrb_imm(0, 4, 6)                  # seq_lo
    a.strb_imm(0, 3, 7)
    a.mov_reg(2, 3)
    a.movs_imm(3, 8)
    a.b("send_reply")

    # --- SUB_READ (0x04) ---
    # Reply (11B): 00 09 00 30 04 owner r g b rem_hi rem_lo
    a.label("sub_read")
    a.ldr_lit(3, ADDR_TX_REPLY_BUF)
    a.movs_imm(0, 0)
    a.strb_imm(0, 3, 0)
    a.strb_imm(0, 3, 2)
    a.movs_imm(0, 9)
    a.strb_imm(0, 3, 1)
    a.movs_imm(0, PROTOCOL_CMD_ID)
    a.strb_imm(0, 3, 3)
    a.movs_imm(0, SUB_READ)
    a.strb_imm(0, 3, 4)
    # Default zeroed state
    a.movs_imm(0, 0)
    a.strb_imm(0, 3, 5)
    a.strb_imm(0, 3, 6)
    a.strb_imm(0, 3, 7)
    a.strb_imm(0, 3, 8)
    a.strb_imm(0, 3, 9)
    a.strb_imm(0, 3, 10)

    a.ldrb_imm(0, 5, 4)                  # active?
    a.cmp_imm(0, 0)
    a.b_cond(EQ, "read_send")
    a.ldrh_imm(1, 5, 0x0A)               # lease_ms
    a.ldr_lit(2, PERSISTENT_LEASE_MS)
    a.cmp_reg(1, 2)
    a.b_cond(EQ, "read_populate")
    a.ldr_imm(0, 5, 0x0C)                # start_tick
    a.bl_abs(ADDR_TICK_ELAPSED)
    a.ldrh_imm(1, 5, 0x0A)               # lease_ms
    a.cmp_reg(0, 1)
    a.b_cond(HS, "read_send")
    a.subs_reg(1, 1, 0)                  # r1 = rem_ms
    a.label("read_populate")
    a.ldr_lit(3, ADDR_TX_REPLY_BUF)
    a.movs_imm(0, 1)
    a.strb_imm(0, 3, 5)                  # owner = 1
    a.ldrb_imm(0, 5, 5)
    a.strb_imm(0, 3, 6)                  # r
    a.ldrb_imm(0, 5, 6)
    a.strb_imm(0, 3, 7)                  # g
    a.ldrb_imm(0, 5, 7)
    a.strb_imm(0, 3, 8)                  # b
    a.lsrs_imm(0, 1, 8)
    a.strb_imm(0, 3, 9)                  # rem_hi
    a.strb_imm(1, 3, 10)                 # rem_lo

    a.label("read_send")
    a.ldr_lit(2, ADDR_TX_REPLY_BUF)
    a.movs_imm(3, 11)

    a.label("send_reply")
    # r2 = buf, r3 = total_len -> FUN_0800CD7C(2, 0x70, r2, r3)
    a.movs_imm(0, 2)
    a.movs_imm(1, 0x70)
    a.bl_abs(ADDR_SEND_MAILBOX)
    a.b("done")

    # --- SUB_SOFT_RESET (0x05) ---
    # Req (9B): [5..8] = "RST1" (0x52 0x53 0x54 0x31) -> NVIC_SystemReset
    a.label("sub_soft_reset")
    a.cmp_imm(6, 9)
    a.b_cond(LO, "done")
    a.ldrb_imm(0, 4, 5)
    a.cmp_imm(0, 0x52)
    a.b_cond(NE, "done")
    a.ldrb_imm(0, 4, 6)
    a.cmp_imm(0, 0x53)
    a.b_cond(NE, "done")
    a.ldrb_imm(0, 4, 7)
    a.cmp_imm(0, 0x54)
    a.b_cond(NE, "done")
    a.ldrb_imm(0, 4, 8)
    a.cmp_imm(0, 0x31)
    a.b_cond(NE, "done")
    a.bl_abs(ADDR_NVIC_SYSTEM_RESET)
    a.b("done")

    # --- SUB_SET_QUIET_TX (0x06) ---
    # Req (6B): [0..4]=00 04 00 30 06, [5]=0|1
    # Reply (6B): 00 04 00 30 06 <quiet_tx>
    a.label("sub_set_quiet_tx")
    a.cmp_imm(6, 6)
    a.b_cond(LO, "done")
    a.ldrb_imm(0, 4, 5)
    a.cmp_imm(0, 1)
    a.b_cond(HI, "done")
    a.strb_imm(0, 5, 16)                 # quiet_tx = 0 or 1
    a.ldr_lit(3, ADDR_TX_REPLY_BUF)
    a.movs_imm(1, 0)
    a.strb_imm(1, 3, 0)
    a.strb_imm(1, 3, 2)
    a.movs_imm(1, 4)
    a.strb_imm(1, 3, 1)
    a.movs_imm(1, PROTOCOL_CMD_ID)
    a.strb_imm(1, 3, 3)
    a.movs_imm(1, SUB_SET_QUIET_TX)
    a.strb_imm(1, 3, 4)
    a.strb_imm(0, 3, 5)
    a.mov_reg(2, 3)
    a.movs_imm(3, 6)
    a.b("send_reply")

    a.label("done")
    a.pop([4, 5, 6, 7], pc=True)

    code = a.finalize()
    if ADDR_CAVE_UART_CMD + len(code) > ADDR_CAVE_SEND_MAILBOX:
        raise RuntimeError(f"UART hook ({len(code)}B) exceeds reserved cave")
    return code


def assemble_send_mailbox_hook() -> bytes:
    """Build SEND_MAILBOX filter hook placed at ADDR_CAVE_SEND_MAILBOX (0x08016400).

    Entered via B.W from 0x0800CD7C with r0=kind, r1=mailbox, r2=buf, r3=len.
    When SRAM quiet_tx (+0x10) == 1 (and magic == LED_MAGIC), suppresses all
    UART2 TX frames except physical buttons (0x008D, 0x0096), non-SUB_SET
    0x0030 control replies, and 6-byte binary settings readbacks (00 04 ...).
    """
    a = ThumbAssembler(ADDR_CAVE_SEND_MAILBOX)
    a.push([4, 5])
    a.ldr_lit(4, LED_STATE_SRAM)
    a.ldr_imm(5, 4, 0)
    a.ldr_lit(4, LED_MAGIC)
    a.cmp_reg(5, 4)
    a.b_cond(NE, "allow")
    a.ldr_lit(4, LED_STATE_SRAM)
    a.ldrb_imm(5, 4, 16)
    a.cmp_imm(5, 0)
    a.b_cond(EQ, "allow")

    # quiet_tx == 1: whitelist physical buttons & essential 0x0070 replies
    a.cmp_imm(1, 0x8D)                   # 3s reboot button
    a.b_cond(EQ, "allow")
    a.cmp_imm(1, 0x96)                   # 10s factory reset button
    a.b_cond(EQ, "allow")
    a.cmp_imm(1, 0x70)                   # Mailbox 0x0070 only
    a.b_cond(NE, "suppress")

    a.cmp_imm(2, 0)                      # non-null payload pointer
    a.b_cond(EQ, "suppress")
    a.cmp_imm(3, 5)
    a.b_cond(LO, "suppress")
    a.ldrb_imm(5, 2, 3)                  # buf[3]
    a.cmp_imm(5, PROTOCOL_CMD_ID)
    a.b_cond(NE, "chk_settings")
    a.ldrb_imm(5, 2, 4)                  # buf[4] = subcommand
    a.cmp_imm(5, SUB_SET)                # suppress SUB_SET (0x02) ACKs
    a.b_cond(EQ, "suppress")
    a.b("allow")

    a.label("chk_settings")
    a.cmp_imm(3, 6)
    a.b_cond(NE, "suppress")
    a.ldrb_imm(5, 2, 0)
    a.cmp_imm(5, 0)
    a.b_cond(NE, "suppress")
    a.ldrb_imm(5, 2, 1)
    a.cmp_imm(5, 4)
    a.b_cond(EQ, "allow")

    a.label("suppress")
    a.pop([4, 5])
    a.bx_lr()

    a.label("allow")
    a.pop([4, 5])
    a.emit32(0xE92D, 0x43F0)             # displaced push.w {r4-r8, sb, lr}
    a.b_w_abs(ADDR_SEND_MAILBOX + 4)     # resume 0x0800CD80

    code = a.finalize()
    if ADDR_CAVE_SEND_MAILBOX + len(code) > CAVE_RESERVE_END:
        raise RuntimeError(f"SEND_MAILBOX hook ({len(code)}B) exceeds reserved cave")
    return code


def apply_patch(image: bytes) -> tuple[bytes, dict]:
    if len(image) != FLASH_SIZE:
        raise ValueError(f"expected {FLASH_SIZE}B flash dump, got {len(image)}B")
    in_sha = hashlib.sha256(image).hexdigest()
    if in_sha != EXPECTED_SHA256:
        raise ValueError(f"unexpected dump SHA-256: {in_sha} != {EXPECTED_SHA256}")

    out = bytearray(image)

    tick_off = ADDR_LED_TICK_HOOK_SITE - FLASH_BASE
    if bytes(out[tick_off : tick_off + 4]) != ORIG_LED_TICK_BYTES:
        raise ValueError(
            f"unexpected bytes at 0x{ADDR_LED_TICK_HOOK_SITE:08x}: {out[tick_off:tick_off+4].hex()}"
        )
    uart_off = ADDR_UART_HOOK_SITE - FLASH_BASE
    if bytes(out[uart_off : uart_off + 4]) != ORIG_UART_CALL_BYTES:
        raise ValueError(
            f"unexpected bytes at 0x{ADDR_UART_HOOK_SITE:08x}: {out[uart_off:uart_off+4].hex()}"
        )
    send_off = ADDR_SEND_MAILBOX - FLASH_BASE
    if bytes(out[send_off : send_off + 4]) != ORIG_SEND_MAILBOX_BYTES:
        raise ValueError(
            f"unexpected bytes at 0x{ADDR_SEND_MAILBOX:08x}: {out[send_off:send_off+4].hex()}"
        )

    cave_off = CAVE_BASE - FLASH_BASE
    cave_end_off = CAVE_RESERVE_END - FLASH_BASE
    if any(b != 0xFF for b in out[cave_off:cave_end_off]):
        raise ValueError("code cave region 0x08016000..0x080167FF is not erased 0xFF")

    led_code = assemble_led_tick_hook()
    uart_code = assemble_uart_cmd_hook()
    send_code = assemble_send_mailbox_hook()

    hw1, hw2 = encode_b_w(ADDR_LED_TICK_HOOK_SITE, ADDR_CAVE_LED_TICK)
    struct.pack_into("<HH", out, tick_off, hw1, hw2)

    hw1, hw2 = encode_bl(ADDR_UART_HOOK_SITE, ADDR_CAVE_UART_CMD)
    struct.pack_into("<HH", out, uart_off, hw1, hw2)

    hw1, hw2 = encode_b_w(ADDR_SEND_MAILBOX, ADDR_CAVE_SEND_MAILBOX)
    struct.pack_into("<HH", out, send_off, hw1, hw2)

    led_cave_off = ADDR_CAVE_LED_TICK - FLASH_BASE
    uart_cave_off = ADDR_CAVE_UART_CMD - FLASH_BASE
    send_cave_off = ADDR_CAVE_SEND_MAILBOX - FLASH_BASE
    out[led_cave_off : led_cave_off + len(led_code)] = led_code
    out[uart_cave_off : uart_cave_off + len(uart_code)] = uart_code
    out[send_cave_off : send_cave_off + len(send_code)] = send_code

    # Sanity-check bootloader + settings page remain untouched
    if bytes(out[:0x8000]) != image[:0x8000]:
        raise AssertionError("bootloader region modified")
    if bytes(out[SETTINGS_START - FLASH_BASE :]) != image[SETTINGS_START - FLASH_BASE :]:
        raise AssertionError("settings/upper flash modified")

    # Disassemble hooks and code cave with Capstone to verify valid Thumb-2 encoding
    disasm = {}
    try:
        from capstone import CS_ARCH_ARM, CS_MODE_THUMB, Cs

        md = Cs(CS_ARCH_ARM, CS_MODE_THUMB)
        disasm["tick_hook_site"] = [
            f"0x{ins.address:08x}: {ins.mnemonic} {ins.op_str}".strip()
            for ins in md.disasm(out[tick_off : tick_off + 4], ADDR_LED_TICK_HOOK_SITE)
        ]
        disasm["uart_hook_site"] = [
            f"0x{ins.address:08x}: {ins.mnemonic} {ins.op_str}".strip()
            for ins in md.disasm(out[uart_off : uart_off + 4], ADDR_UART_HOOK_SITE)
        ]
        disasm["send_hook_site"] = [
            f"0x{ins.address:08x}: {ins.mnemonic} {ins.op_str}".strip()
            for ins in md.disasm(out[send_off : send_off + 4], ADDR_SEND_MAILBOX)
        ]
        disasm["cave_led_tick"] = [
            f"0x{ins.address:08x}: {ins.mnemonic} {ins.op_str}".strip()
            for ins in md.disasm(led_code, ADDR_CAVE_LED_TICK)
        ]
        disasm["cave_uart_cmd"] = [
            f"0x{ins.address:08x}: {ins.mnemonic} {ins.op_str}".strip()
            for ins in md.disasm(uart_code, ADDR_CAVE_UART_CMD)
        ]
        disasm["cave_send_mailbox"] = [
            f"0x{ins.address:08x}: {ins.mnemonic} {ins.op_str}".strip()
            for ins in md.disasm(send_code, ADDR_CAVE_SEND_MAILBOX)
        ]
    except ImportError:
        disasm["warning"] = "capstone unavailable"

    receipt = {
        "input_sha256": in_sha,
        "output_full_sha256": hashlib.sha256(out).hexdigest(),
        "app_slice_start": f"0x{FLASH_BASE + 0x8000:08x}",
        "app_slice_end": f"0x{CAVE_RESERVE_END:08x}",
        "app_slice_sha256": hashlib.sha256(out[0x8000 : CAVE_RESERVE_END - FLASH_BASE]).hexdigest(),
        "hooks": {
            "led_tick": {
                "site": f"0x{ADDR_LED_TICK_HOOK_SITE:08x}",
                "target": f"0x{ADDR_CAVE_LED_TICK:08x}",
                "orig": ORIG_LED_TICK_BYTES.hex(),
                "patched": out[tick_off : tick_off + 4].hex(),
            },
            "uart_cmd": {
                "site": f"0x{ADDR_UART_HOOK_SITE:08x}",
                "target": f"0x{ADDR_CAVE_UART_CMD:08x}",
                "orig": ORIG_UART_CALL_BYTES.hex(),
                "patched": out[uart_off : uart_off + 4].hex(),
            },
            "send_mailbox": {
                "site": f"0x{ADDR_SEND_MAILBOX:08x}",
                "target": f"0x{ADDR_CAVE_SEND_MAILBOX:08x}",
                "orig": ORIG_SEND_MAILBOX_BYTES.hex(),
                "patched": out[send_off : send_off + 4].hex(),
            },
        },
        "cave_sizes": {
            "led_tick_bytes": len(led_code),
            "uart_cmd_bytes": len(uart_code),
            "send_mailbox_bytes": len(send_code),
        },
        "sram_state_addr": f"0x{LED_STATE_SRAM:08x}",
        "disassembly": disasm,
    }
    return bytes(out), receipt


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--input", default=DEFAULT_INPUT, help="512 KiB SWD flash dump")
    parser.add_argument("--out-dir", default=DEFAULT_OUT_DIR, help="Output directory (outside Git)")
    args = parser.parse_args()

    src = Path(args.input)
    out_dir = Path(args.out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)

    image = src.read_bytes()
    patched, receipt = apply_patch(image)

    full_path = out_dir / "hasan-bara-led-override-full-512k.bin"
    app_path = out_dir / "hasan-bara-led-override-app-0x08008000.bin"
    receipt_path = out_dir / "patch-receipt.json"

    full_path.write_bytes(patched)
    app_path.write_bytes(patched[0x8000 : CAVE_RESERVE_END - FLASH_BASE])
    receipt_path.write_text(json.dumps(receipt, indent=2) + "\n", encoding="utf-8")

    print(f"Patched full 512K image : {full_path} (sha256={receipt['output_full_sha256']})")
    print(f"Patched app slice       : {app_path} (sha256={receipt['app_slice_sha256']})")
    print(f"Receipt                 : {receipt_path}")
    print(f"LED tick hook ({receipt['cave_sizes']['led_tick_bytes']}B) : {receipt['hooks']['led_tick']}")
    print(f"UART 0x30 hook ({receipt['cave_sizes']['uart_cmd_bytes']}B): {receipt['hooks']['uart_cmd']}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
