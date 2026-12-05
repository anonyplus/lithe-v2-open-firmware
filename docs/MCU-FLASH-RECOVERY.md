# V2 MCU identification and recovery boundaries

## Installed marking reported on 7 November 2026

The owner read `N32G455` and `REL7` from U200 on Living Room 01.
Nations lists N32G455REL7 as a 10 mm × 10 mm LQFP64 device. This
supports the earlier archived SDK-family match and resolves the part
selection by owner transcription. Installed flash contents, firmware match,
protection state and recovery remain unverified. The prior negative
R243/R244 continuity reports do not establish the actual UART tap.
The8 November capacity review of datasheet table1-1 identifies the RE variant
as512KiB main flash. The firmware-addressed256KiB window below is not the
full device specification. Installed capacity still needs independent debug
identification; a full main-flash acquisition for the reported REL7 part
must include the upper256KiB as well. See [full acquisition routes](FULL-DEVICE-ACQUISITION.md).
[Nations N32G455 datasheet](https://www.nationstech.com/uploads/Microcontrollers/N32G455xx_V3.5.0/2-Datasheet/EN_DS_N32G455_Series_Datasheet_V2.6.0.pdf)

The owner subsequently measured 0.33 Ω from J202 SWCLK to lead 49
and SWDIO to lead 46 after resolving a faulty probe. This verifies the
reported header clock/data routes. No debug session or readback has occurred.

## Evidence from the 15482 update

The [complete U200 pin reference](N32G455REL7-PIN-REFERENCE.md) now documents
the manufacturer's small deep pin-1 index at bottom-left with text upright,
distinct from the larger shallow package marks and the yellow paint.

The pinned 50,832-byte MCU payload is linked at 0x08008000. Its exclusive
end is 0x08014690. The carrier provides no bytes for the preceding 32 KiB
main-flash region or the unit's settings page. The SPLT BSL entry is empty.
The pre-application region may contain a board updater. Its contents remain
unknown. The Linux updater's XMODEM path is separate from any chip ROM
recovery interface.

The flash code strongly matches the Nations N32G45x SDK. Independent
Capstone 5.0.6 Thumb decoding of the original bytes corroborated the saved
instruction listing. The installed part marking was reported separately above.

| Evidence in the archived app | Significance |
| --- | --- |
| Flash controller base 0x40022000, status at +0x0c and control at +0x10 | Shared by several families |
| Status bits 0, 2, 3, 4 and 6 map in that order to returns 1, 3, 4, 5 and 7. Default return is 6 | Matches the N32G45x driver and its enum, including the two verification errors at bits 3 and 6 |
| A four-byte-aligned destination is written with one 32-bit store. Misalignment returns 9. The wait budgets are 0xb0000 for erase and 0x2000 for program | Matches the SDK word routine and constants. ST documents halfword writes for STM32F10xxx main flash |
| The settings erase selects 0x0803f800. The program loop caps its target address at 0x0803fffc | Consistent with the last 2 KiB of a 256 KiB firmware-addressed window. Installed flash could be larger |

[NSING reference manual, §§3.2.1 and 3.2.5.2.4](https://www.nsing.com.sg/public/uploads/MCUProducts/N32G451/Chip_Documentation/User_Manual/EN_UM_N32G45x_Series_User_Manual.pdf) ·
[Vendor SDK flash source](https://raw.githubusercontent.com/NationsTechCoreLib/N32G455xx/main/firmware/n32g45x_std_periph_driver/src/n32g45x_flash.c) ·
[Vendor SDK status enum](https://raw.githubusercontent.com/NationsTechCoreLib/N32G455xx/main/firmware/n32g45x_std_periph_driver/inc/n32g45x_flash.h) ·
[ST PM0075, §2.3.3](https://www.st.com/resource/en/programming_manual/pm0075-stm32f10xxx-flash-memory-microcontrollers-stmicroelectronics.pdf)

The older STM32F103-family emulator remains a protocol rehearsal. Use the
Nations candidate when evaluating silicon-specific flash, boot and debug
behavior. The candidate family documents ROM USART1 and USB DFU and separate
readout protections. A board may expose neither usable recovery transport.
The manual specifies that reducing Level 1 read protection to Level 0 erases
main flash. A blocked read ends the acquisition. Preserve the existing
protection configuration.

## Settings page and interruption behavior

| Path | Original instruction evidence | Recovered extent |
| --- | --- | --- |
| Startup read at 0x080115ec | 0x080115f0 passes 0xb0 bytes. The reader divides by four. The caller then copies 0xac bytes to runtime state at 0x20001b78 | Reads 176 bytes, retains 172 |
| Defaults at 0x080117a0 | 0x08011804 invokes an erase helper. 0x08011820 passes 0xac to the writer | One page erase, then up to 172 word writes or 688 bytes |
| Deferred save at 0x08011890 | 0x080118a4 passes 0xb0. A stack copy made just before it is separate. The source passed to the writer is the global runtime state | One page erase, then up to 176 word writes or 704 bytes |

The write loop at 0x0800a918 advances the source and destination by four
bytes per iteration. Its counter advances by one, so the call arguments
represent word counts in this path. The ranges above describe the
successful path. The routine can stop on a controller error or failed
readback. The wider write range includes adjacent runtime bytes beyond the
logical settings record. Preserve the whole page privately. The logical
record also includes the unit's serial number.

Startup compares the marker at settings offset 0x11 with 0x53 to choose
whether to initialize defaults. This marker sits in the fifth programmed
word. A save interrupted after that word can satisfy the marker check with
later settings words still erased. Startup separately applies bounds to
some fields. This is an instruction-level failure case for the replacement
to cover with power-loss testing. No such event was observed on a physical
speaker.

## Board updater versus silicon ROM

On the archived 15482 Linux side, the firmware library's
NotifyHostUpgradeStarting formats the companion payload length as decimal and
passes notification 0x44 to luci_cb. The format and callback symbol were
resolved against the original ELF literal and dynamic relocation.
checkHostUpgrade calls this notifier conditionally before it opens the UART
and enters its XMODEM send loop. The send loop waits for a receiver request.

The matching archived MCU branch at 0x0800f718 accepts notification 0x44 with
a nonempty payload. It sets the runtime handoff flag, parses the length and
calls the flash-save routine. The cooperative loop consumes the flag at
0x0800b5d6 and enters the transition at 0x0800856c. That path writes the
persistent mode byte, saves settings a second time, waits 200 nominal ms and
requests an MCU system reset. Independent Thumb decoding confirmed these
calls. The pre-application loader and its handling of the mode byte remain
missing. This makes the stock handoff a state-changing update path even
before any XMODEM blocks are exchanged.

The archive configures two MCU application UARTs at 115200 baud. The
initializer at 0x0800b09c selects GPIOA masks 0x04/0x08 for USART2 and
remaps USART1 to GPIOB masks 0x40/0x80. The diagnostic text writer at
0x0800e178 uses USART1. These are MCU signal names from the firmware
and candidate register map. Carrier test pads and voltages still need
physical verification.

| Interface | Signal candidates | First evidence to collect |
| --- | --- | --- |
| Archived MCU application diagnostics | USART1 remapped to PB6 TX and PB7 RX | Receive-only log capture from verified TX during an attended bench session |
| Archived MCU to Linux application traffic | USART2 on PA2 TX and PA3 RX | Passive two-direction capture of normal traffic |
| Candidate N32G452/455/457 silicon ROM | USART1 on PA9 TX and PA10 RX, or USB DFU on PA12/PA11 | Confirm exact part, board routing and a documented identification path |

The ROM command list includes chip and
boot version queries, an option-byte read and a CRC check. It lists no command
for copying out arbitrary main-flash bytes. Its chip information includes
unique identifiers that should remain private. A response from this ROM
would help identify the part. A matched backup still needs a separately
verified acquisition path, such as SWD on a board with readable protection
state. The chip ROM and the speaker's XMODEM updater are distinct interfaces.
The physical carrier routing, installed firmware and protection state
remain unverified. [Nations boot command guide, §§1–2](https://nsing.com.sg/uploads/MCUProducts/N32G4FR/Chip_Documentation/User_Guide/EN_UG_N32G45x%26N32G4FR%26N32WB452_Series_BOOT_Interface_Instruction_Use_Guide.pdf) ·
[Nations UART register definitions](https://raw.githubusercontent.com/NationsTechCoreLib/N32G455xx/main/firmware/CMSIS/device/n32g45x.h)

## Interrupted settings-save rehearsal

The [in-memory rehearsal](../tools/firmware/rehearse_mcu_settings.py) uses
synthetic 2 KiB pages and aligned 32-bit writes. Across 177 stock-model write
boundaries, the startup marker accepted 38 states with incomplete logical
settings. The candidate writes the inactive page with a generation and CRC,
then writes the commit word last. It retained the previous committed record
through every tested erase prefix and incomplete program boundary. It
selected the new record after completion and rejected three torn commit
words and a corrupted payload.

This is a test of storage semantics using synthetic pages. It does not
allocate real pages, run vendor instructions, model electrical behavior or
migrate stock settings. A production format still needs board-specific
space and protection checks, generation rollover and a migration test.

Run the model with Python 3.10 or later.

    python tools/firmware/rehearse_mcu_settings.py

See the [handoff and fault validation receipt](v2-mcu-handoff-validation-2026-11-05.json).

## Physical evidence and next gate

Page 5 of the FCC LWF1V2 internal-photo exhibit identifies a
**Libre LS9AD-AC11DBT-GV** module on the certification sample. Pages 3 and
4 show the ring carrier and daughterboard placement. The carrier photos
do not resolve the MCU top marking or electrical pinout. The Libre module
identification and the Nations companion MCU inference are separate.
[Internal-photo exhibit 5775762](https://fccid.io/2AQOB-LWF1V2/Internal-Photos/Internal-Photos-5775762.pdf) ·
[Libre module filing](https://fcc.report/FCC-ID/2ADBM-LS9ADAC11DBT/3586979.pdf)

On a suitable bench, confirm the exact companion part, its boot/debug nets,
voltage and readout protection. Identify the acquisition and return route
for that board before attempting a change. Preserve two independently
acquired full main-flash dumps and separately preserve the readable
protection/option state. Keep the first 32 KiB and the settings page in
the rollback scope. The archived app alone cannot satisfy that scope.

The [offline readback checker](../tools/firmware/inspect_mcu_readback.py)
checks equality and length for two saved raw dumps based at 0x08000000,
with the main-flash size supplied from the identified part. It classifies
the pre-application span and settings page and compares the archived
application span. It reports metadata only. Independent acquisition, chip
identity, option-state preservation and a working restore must be established
separately. See the [validation receipt](v2-mcu-flash-validation-2026-11-05.json).

For the reported RE part, after independently confirming512KiB main flash, run this
from the rewrite repository against the two saved files.

```powershell
python tools/firmware/inspect_mcu_readback.py first.bin second.bin --flash-size 524288
```

The Linux host still needs a build-matched boot chain, exact NAND geometry
and an independent restore. The photographed Libre module narrows that
lookup. No speaker, VM or updater was used in this pass.
