"""Validate a Night mode LED selector against the saved MCU application.

The overlay exists only in emulator memory. Requires unicorn 2.1.
"""
import argparse
import hashlib
import json
from pathlib import Path
import struct

from unicorn import Uc, UC_ARCH_ARM, UC_HOOK_CODE, UC_HOOK_MEM_WRITE, UC_MODE_MCLASS, UC_MODE_THUMB
from unicorn.arm_const import UC_ARM_REG_LR, UC_ARM_REG_PC, UC_ARM_REG_R0, UC_ARM_REG_SP

BASE = 0x08008000
APP_SHA256 = "fdb4b5b035b7f3db79b1e1fb43fa6d181809ae9a04344f0dfedb6850290b3c8f"
BOOT_BASE = 0x08000000
BOOT_SHA256 = "f88f44edce71be619e4846ff2a2dbb61177504acac5d58b9db94312963ae4f93"
SELECTOR = 0x0800C5FC
SELECTOR_POINTER = 0x0800BBC4
PATTERNS = 0x08011B1C
NIGHT_FLAG = 0x20001C0A
HOOK = 0x08014800
READY = 6
DARK = 4
STACK = 0x20003000
RETURN = 0x08014FF0


def thumb_bl(pc, target):
    """Encode Thumb-2 BL to an even address in the same instruction set."""
    offset = target - (pc + 4)
    if offset & 1 or not -(1 << 24) <= offset < (1 << 24):
        raise ValueError("Thumb BL target out of range")
    sign = (offset >> 24) & 1
    j1 = 1 ^ sign ^ ((offset >> 23) & 1)
    j2 = 1 ^ sign ^ ((offset >> 22) & 1)
    return struct.pack(
        "<HH",
        0xF000 | sign << 10 | ((offset >> 12) & 0x3FF),
        0xD000 | j1 << 13 | j2 << 11 | ((offset >> 1) & 0x7FF),
    )


def hook_code():
    # The normal selector and one-shot event engine both retain ownership.
    # The hook changes the normal result only while Wi-Fi is ready at night.
    return (
        struct.pack("<H", 0xB510)  # push {r4, lr}
        + thumb_bl(HOOK + 2, SELECTOR)
        + struct.pack(
            "<9HI",
            0x2800 | READY,  # cmp r0, #6
            0xD104,  # bne return
            0x4903,  # ldr r1, [pc, #12]
            0x7809,  # ldrb r1, [r1]
            0x2901,  # cmp r1, #1
            0xD100,  # bne return
            0x2000 | DARK,  # movs r0, #4
            0xBD10,  # return: pop {r4, pc}
            0xBF00,  # literal alignment
            NIGHT_FLAG,
        )
    )


def validate(image):
    if hashlib.sha256(image).hexdigest() != APP_SHA256:
        raise ValueError("MCU application fingerprint differs from the reviewed image")
    if struct.unpack_from("<I", image, SELECTOR_POINTER - BASE)[0] != SELECTOR | 1:
        raise ValueError("LED selector pointer differs")
    pattern = PATTERNS - BASE + 4 * DARK
    if image[pattern : pattern + 4] != bytes([4, 0, 0, 0]):
        raise ValueError("LED pattern 4 no longer points to the three-channel off callback")
    code = hook_code()
    if image[HOOK - BASE : HOOK - BASE + len(code)] != bytes([255]) * len(code):
        raise ValueError("emulated hook area overlaps existing bytes")

    machine = Uc(UC_ARCH_ARM, UC_MODE_THUMB | UC_MODE_MCLASS)
    machine.mem_map(BASE, len(image))
    machine.mem_write(BASE, image)
    machine.mem_write(HOOK, code)
    machine.mem_write(SELECTOR_POINTER, struct.pack("<I", HOOK | 1))
    machine.mem_map(0x20000000, 0x4000)
    selector_calls = []

    def original_selector(cpu, address, _size, _data):
        selector_calls.append(address)
        cpu.reg_write(UC_ARM_REG_R0, original)
        cpu.reg_write(UC_ARM_REG_PC, cpu.reg_read(UC_ARM_REG_LR))

    selector_stub = machine.hook_add(UC_HOOK_CODE, original_selector, begin=SELECTOR, end=SELECTOR)
    checks = 0
    entry = struct.unpack("<I", machine.mem_read(SELECTOR_POINTER, 4))[0]
    for flag in (0, 1, 2, 255):
        machine.mem_write(NIGHT_FLAG, bytes([flag]))
        for original in range(30):
            machine.reg_write(UC_ARM_REG_SP, STACK)
            machine.reg_write(UC_ARM_REG_LR, RETURN | 1)
            machine.emu_start(entry, RETURN, count=32)
            expected = DARK if flag == 1 and original == READY else original
            if (machine.reg_read(UC_ARM_REG_R0) != expected
                    or machine.reg_read(UC_ARM_REG_SP) != STACK
                    or machine.reg_read(UC_ARM_REG_PC) != RETURN):
                raise ValueError(f"LED selector failed for Night flag {flag}, status {original}")
            checks += 1
    if len(selector_calls) != checks:
        raise ValueError("hook did not call the original selector exactly once per check")
    machine.hook_del(selector_stub)

    # Seed the installed runtime structures and execute the actual selector,
    # initializer, event gate, and timer compare writers. GPIO/timer reads
    # and writes are modeled as memory, so this is not an electrical test.
    state = 0x20001B78
    runtime = 0x20001B60
    event = 0x2000017D
    timer_registers = (0x40000434, 0x4000083C, 0x40000438)
    writes = []
    machine.mem_map(0x40000000, 0x22000)
    # SystemCoreClock from the installed scatter-loaded data.
    machine.mem_write(0x200000B8, struct.pack("<I", 48_000_000))

    def ignore_transport(cpu, _address, _size, _data):
        cpu.reg_write(UC_ARM_REG_PC, cpu.reg_read(UC_ARM_REG_LR))

    def track_timer_write(_cpu, _access, address, size, value, _data):
        if address in timer_registers and size == 2:
            writes.append((address, value))

    def call(address):
        machine.reg_write(UC_ARM_REG_SP, STACK)
        machine.reg_write(UC_ARM_REG_LR, RETURN | 1)
        machine.emu_start(address | 1, RETURN, count=5_000)
        if machine.reg_read(UC_ARM_REG_PC) != RETURN or machine.reg_read(UC_ARM_REG_SP) != STACK:
            raise ValueError(f"LED firmware routine 0x{address:08x} failed to return, PC=0x{machine.reg_read(UC_ARM_REG_PC):08x}")
        return machine.reg_read(UC_ARM_REG_R0)

    machine.hook_add(UC_HOOK_MEM_WRITE, track_timer_write, begin=0x40000400, end=0x400008FF)
    machine.mem_write(state + 0xC2, bytes([1]))
    machine.mem_write(state + 0x0E, bytes([1]))
    machine.mem_write(event, bytes([255]))
    stock_cases = 0
    for network_status, stock in ((0, 5), (4, 10), (6, 10), (7, READY), (8, 10), (9, READY), (5, 22)):
        machine.mem_write(runtime + 3, bytes([network_status]))
        for flag in (0, 1):
            machine.mem_write(NIGHT_FLAG, bytes([flag]))
            if call(SELECTOR) != stock:
                raise ValueError(f"unexpected original pattern for network status {network_status}")
            expected = DARK if flag == 1 and stock == READY else stock
            if call(HOOK) != expected:
                raise ValueError(f"unexpected hook pattern for network status {network_status}")
            stock_cases += 1

    machine.mem_write(runtime + 3, bytes([7]))
    # Drive Night mode through the same binary setter used by speakerd.
    # Stub transport and print routines so the real setting write can run.
    for address in (0x08009AE0, 0x0800E93A):
        machine.hook_add(UC_HOOK_CODE, ignore_transport, begin=address, end=address)
    command = 0x20003080

    def expect_green(flag, expected_green):
        writes.clear()
        machine.mem_write(command, bytes([0, 4, 0, 0x0C, 2, flag]))
        machine.reg_write(UC_ARM_REG_R0, command)
        call(0x08009368)
        if machine.mem_read(NIGHT_FLAG, 1) != bytes([flag]):
            raise ValueError("installed Night mode setter did not update its flag")
        call(0x0800B834)
        expected = list(zip(timer_registers, (0, expected_green, 0)))
        if writes != expected:
            raise ValueError(f"Night flag {flag}: unexpected LED timer writes {writes}")

    # Reproduce the physical report on stock first, then exercise the overlay.
    for selector, expected_green in ((SELECTOR, 100), (HOOK, 0)):
        machine.mem_write(SELECTOR_POINTER, struct.pack("<I", selector | 1))
        machine.mem_write(NIGHT_FLAG, bytes([0]))
        call(0x0800BB9C)
        clock_enable = struct.unpack("<I", machine.mem_read(0x4002101C, 4))[0]
        timer_control = [struct.unpack("<I", machine.mem_read(timer, 4))[0]
                         for timer in (0x40000400, 0x40000800)]
        if clock_enable & 0x06 != 0x06 or any(not control & 1 for control in timer_control):
            raise ValueError("installed application failed to start both LED timers")
        expect_green(0, 100)
        expect_green(1, expected_green)
        expect_green(0, 100)
    return {
        "selector_cases_passed": checks,
        "original_selector_cases_passed": stock_cases,
        "stock_night_green_reproduced": True,
        "application_led_timers_initialized": True,
        "ready_dark_ready_timer_transition_passed": True,
        "image_sha256": APP_SHA256,
    }


def validate_boot_blink(image):
    if hashlib.sha256(image).hexdigest() != BOOT_SHA256:
        raise ValueError("MCU bootloader fingerprint differs from the reviewed image")
    machine = Uc(UC_ARCH_ARM, UC_MODE_THUMB | UC_MODE_MCLASS)
    machine.mem_map(BOOT_BASE, len(image))
    machine.mem_write(BOOT_BASE, image)
    machine.mem_map(0x20000000, 0x4000)
    machine.mem_map(0x40010000, 0x1000)
    writes = []

    def gpio_write(_cpu, _access, address, size, value, _data):
        writes.append((address, size, value))

    gpio_set = 0x40010C10
    gpio_clear = 0x40010C14
    machine.hook_add(UC_HOOK_MEM_WRITE, gpio_write, begin=gpio_set, end=gpio_clear)
    end = BOOT_BASE + len(image) - 4
    blink_start_tick = 0x20000018
    clock_tick = 0x20000008
    test_cases = (
        (0, gpio_set, 0),
        (500, gpio_set, 0),
        (501, gpio_clear, 0),
        (1000, gpio_clear, 0),
        (1001, None, 1001),
        (1002, gpio_set, 1001),
    )
    for tick, gpio_register, expected_start in test_cases:
        writes.clear()
        machine.mem_write(clock_tick, struct.pack("<I", tick))
        machine.reg_write(UC_ARM_REG_SP, STACK)
        machine.reg_write(UC_ARM_REG_LR, end | 1)
        machine.emu_start(0x08001E89, end, count=100)
        expected = [] if gpio_register is None else [
            (gpio_register, 4, 0x10),
            (gpio_register, 4, 0x100),
        ]
        saved_start = struct.unpack("<I", machine.mem_read(blink_start_tick, 4))[0]
        if writes != expected or saved_start != expected_start or machine.reg_read(UC_ARM_REG_PC) != end:
            raise ValueError(f"unexpected boot LED writes at tick {tick}: {writes}")
    return {"boot_blink_cases_passed": len(test_cases), "boot_sha256": BOOT_SHA256}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("installed_application", type=Path)
    parser.add_argument("--installed-boot", type=Path, help="also verify the bootloader GPIO blink")
    args = parser.parse_args()
    report = validate(args.installed_application.read_bytes())
    if args.installed_boot:
        report.update(validate_boot_blink(args.installed_boot.read_bytes()))
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
