# LED states and the MCU override

This records the calibrated status LED palette, the MCU PWM override firmware
patch verified on bench hardware (`N32G455REL7`, Bedroom 1 `192.0.2.45`),
and the Linux-to-MCU XMODEM OTA update path.

## Hardware verification & calibration

- **Verified RGB channel map:** `ch0` = Red (`GPIOB4` / `TIM3_CH1`), `ch1` = Green
  (`GPIOB8` / `TIM4_CH3`), `ch2` = Blue (`GPIOB5` / `TIM3_CH2`), driven at 1 kHz
  hardware PWM (`ARR=99`, duty `0..100`).
- **Blue scaling:** The blue die is markedly brighter than red and green at equal
  PWM duty. Calibrated neutral **true white** on physical hardware is **`R=55, G=50, B=5`**
  (and **`R=11, G=10, B=1`** for subtle dim white). Mixed colours (`cyan`, `purple`,
  `white`) keep blue scaled down proportionally so they do not wash out to blue.
- **MCU override patch:** Offline Thumb-2 patcher [`tools/firmware/build_led_patch.py`](../tools/firmware/build_led_patch.py)
  adds a code cave at `0x08016000` handling Mailbox `0x0070` command `0x30`
  (`Capability`, `Set`, `Release`, `Read`, and guarded `SoftReset` `0x05 "RST1"`)
  with timed lease (250 ms–10 s) or persistent (`0xFFFF`) override, plus per-tick
  `USART2->STS` (`PE/FE/NE/ORE`) error-flag clearing so noisy serial bytes do not
  wedge MCU RX into `observed_count=0`.
  From `t=0` during early boot/no-Libre state, the MCU drives the **Warm Amber**
  slow blink (`45, 18, 0`) directly; [`start_new_stack.sh`](../build/armv7-runtime/start_new_stack.sh)
  drives **Cyan** (`0, 30, 6`) while connecting Wi-Fi before `speakerd` takes over.
  Bootloader (`0x08000000..0x08007FFF`) and per-unit settings page (`0x0803f800`)
  remain untouched.

## Isolating Linux LED traffic

For a single-speaker comparison, the updated launcher and daemon both check
`/system/chrome/rw/mcu_led_override_disabled` at startup. A marker suppresses the
launcher's early cyan serial writes and the daemon's capability probe and lease
updates. Removing the marker restores those operations on the next startup. The
patched MCU still runs its own boot and idle LED code. Compare boot identity,
reachability, settings readback, and playback across several prior outage
intervals in each condition.

## Color & Pattern Guide

Implemented in [`internal/indicator/states.go`](../internal/indicator/states.go)
and rendered with `StatePlan`. Levels are calibrated PWM drive `0..100` per channel
(`R, G, B`).

| State | Color | Pattern | RGB (`R, G, B`) | Meaning |
| --- | --- | --- | :---: | --- |
| **Boot** (`boot`) | Warm amber | Slow blink (`1.0s on / 1.0s off`) | `45, 18, 0` | Starting up (red is reserved for faults) |
| **Setup AP** (`setup`) | Orange | Fast blink (`0.3s on / 0.3s off`) | `55, 12, 0` | Waiting for Wi-Fi onboarding |
| **Wi-Fi connecting** (`wifi_connecting`) | Cyan | Slow blink (`0.8s on / 0.8s off`) | `0, 30, 6` | Joining home Wi-Fi |
| **Idle** (`idle`) | Dim white | Steady (low brightness) | `11, 10, 1` | Online and ready (no active source) |
| **AirPlay / Wi-Fi** (`airplay`) | True white | Steady | `55, 50, 5` | Calibrated neutral white — AirPlay playing |
| **Bluetooth** (`bluetooth`) | Blue | Steady | `0, 0, 15` | Bluetooth connected / streaming |
| **BT pairing** (`pairing`) | Blue | Fast blink (`0.25s on / 0.25s off`) | `0, 0, 20` | Guest Bluetooth pairing active |
| **Google Cast** (`cast`) | Cyan / teal | Steady | `0, 40, 8` | Google Cast active |
| **AUX / Optical** (`aux`) | Green | Steady | `0, 35, 0` | Wired AUX / optical input active |
| **Announcement / PTT** (`announcement`) | Yellow / gold | Steady | `55, 42, 0` | Intercom PTT or Adhan announcement |
| **Admin / Developer** (`admin`) | Magenta / pink | Steady | `55, 0, 18` | Developer / Admin mode (active SSH session or admin unlock) |
| **Updating** (`updating`) | Purple / magenta | Fast blink (`0.25s on / 0.25s off`) | `55, 0, 8` | OTA firmware update in progress — do not unplug |
| **Fault** (`fault`) | Red | **Double-flash** (`0.2s on, 0.2s off, 0.2s on, 1.0s off`) | `60, 0, 0` | Error / fault condition |
| **Night mode** (`night_mode`) | Off | Dark | `0, 0, 0` | Quiet / dark mode enabled |

## Linux-to-MCU XMODEM OTA path

The stock `N32G455REL7` pre-application bootloader (`0x08000000..0x08002694`,
`Boot: Version: VC1.1`, identical across inspected units) supports unencrypted
UART XMODEM-1K flashing of the application region starting at `0x08008000`
without touching the bootloader or the `0x0803f800` settings page:

1. **Enter bootloader:** Send outer-framed `cmdtype=0x02`, `cmd=0x0044` with the
   decimal byte length (e.g. `"58368"`) on `/dev/ttyS0` (`115200 8N1`). The app
   persists `upgrade_flag = 3` and resets into the bootloader.
2. **Start XMODEM:** Send `cmdtype=0x02`, `cmd=0x0044` (empty payload) until the
   bootloader replies with `'C'` (`0x43`).
3. **Stream blocks:** Send 1024-byte `STX` (`0x02`) XMODEM-CRC (`0x1021`) blocks
   (`blk`, `~blk`, 1024B payload, 2B big-endian CRC-16), waiting for `ACK` (`0x06`)
   per block. The bootloader erases and programs sequential 2048-byte flash pages
   starting at `0x08008000`.
4. **Finish & reboot:** Send `EOT` (`0x04`) and wait for `ACK` (`0x06`), then send
   `cmdtype=0x02`, `cmd=0x0042` with payload `"complete"` so the bootloader clears
   `upgrade_flag` to `0` and resets into the new application.

Implemented in [`cmd/mcu-ota`](../cmd/mcu-ota/main.go).

## Why Linux alone cannot do it

The MCU owns the pins and the UART protocol carries settings, not pixels. There
is no path from `speakerd`, the pairing API or Home Assistant to `GPIOB4/5/8`.
Writing the timers from Linux is impossible: they are inside the MCU. Driving
them over SWD is a bench action with the core halted, not a product path.

So the LED feature is **an MCU firmware change, flashed once per speaker**.
After that, colour changes are ordinary network controls: Linux sends UART
commands and the MCU drives the pins. This is separate from firmware OTA.

## The MCU-side contract

[`internal/indicator/actuator.go`](../internal/indicator/actuator.go) defines the
host side. The MCU must implement the matching commands, versioned and
discoverable:

| Command | Payload | Reply |
| --- | --- | --- |
| Capability | none | `version`, `channels=3`, `max_level=100`, `max_lease_ms` |
| Set | `version`, `sequence`, `lease_ms`, `r`, `g`, `b` | accepted, remaining lease |
| Release | `sequence` | released, selector restored |
| Read | none | current levels, remaining lease, owner (`stock`/`override`) |
| SoftReset | `"RST1"` (`0x52 0x53 0x54 0x31`) | calls `NVIC_SystemReset()` immediately |

Rules enforced on the MCU, not in Linux:

- Finite leases (`250 ms .. 10 s`) are counted down by the MCU; `0xFFFF` selects
  persistent mode for steady states so Linux does not poll UART every 2 s.
  selector, so a crashed or suspended Linux cannot leave a colour latched.
- Boot, fault and factory-reset indications take precedence; an override is
  only accepted after boot completes.
- No NVM writes while an override is active. Coalesce updates; the host should
  not exceed ~20 Hz.
- Unknown version or unsupported level refuses the request. The host checks
  `Capability.Supports` first and must not guess a payload.

## Where the patch hooks

The application already contains everything needed to emit colour:

| Purpose | Address |
| --- | --- |
| Output callback (clamps 0..100) | `0x0800c5c0` |
| Channel 0 writer -> `TIM3_CCR1` | `0x0800d298` |
| Channel 1 writer -> `TIM4_CCR3` | `0x0800af50` |
| Channel 2 writer -> `TIM3_CCR2` | `0x08009e88` |
| Timer clock helpers | `0x0800d0ac`, `0x0800d0c8` |
| Pin mux call (releases PB4, mode `001`) | `0x0800af6a` -> `0x0800a914(0x00300100)` |
| Binary command handler | `0x08009368` |
| JSON command handler | `0x08008898` |
| State selector / patterns | `0x0800c5fc`, `0x0800b834` |

Minimal change: add three commands to the command handler, a code cave for the
lease countdown, and a `1 ms`-driven decrement that falls back to selector
ownership on expiry. The writers already clamp, so the patch does not need new
arithmetic. Enabling the timer path must set the APB1 clocks, program `PSC`/
`ARR` for a ~1 kHz PWM (no visible flicker, low CPU), and keep the PB4 release
the application already performs - `AFIO_RMP_CFG.SW_JTAG_CFG` is **write-only**,
so the patch must write the mode explicitly instead of reading and reusing it.

What must not change: the boot indication, the `0x008D`/`0x0096` button events,
the settings protocol, and the option bytes.

## Flashing and recovery

SWD is the demonstrated programming/recovery route. The earlier claim that
there is no host update path was incorrect; the installed bootloader implements
a UART image receiver (see below). Until that route has been qualified, use the
following bench procedure for an eventual LED patch:

1. Validate the patched image in the existing emulator harness
   (`tools/firmware/`) against the pinned application image: capability reply,
   set/release, lease expiry, boot indication untouched.
2. Read and keep a full flash image per unit before writing (the `.55` image and
   fingerprints are already archived).
3. Write through DAPLink, verify by read-back, and keep the NRST recovery wired:
   a reset pulse returned the core to the stock blink after the earlier lost-link
   experiments.
4. Observe the palette on the physical unit, including lease expiry and the
   stock patterns returning.
5. Identify and back up each destination MCU before considering the patch for
   another room. Matching Linux versions alone do not prove matching MCUs.

## Can the MCU be updated OTA?

There is an existing Linux-to-UART update path. Review on 19 November used the
saved installed bootloader and application, without sending update commands:

- The application parser at `0x0800f3fc` contains the `0x44` handoff branch.
  The archived Linux updater sends an image-length notification before XMODEM.
- Boot routine `0x08000d7c` enters the application-update receive loop.
  `0x08000de8` handles SOH/128-byte and STX/1024-byte blocks, calls validation at
  `0x08001620`, buffers data, invokes a flash-write routine at `0x08002590`, and
  handles EOT. These are implementation observations, not a live transfer test.
- Boot command parser `0x08001184` includes update-control notifications
  `0x45` and `0x42`; the latter has start/complete handling. The mode/settings
  save routine is `0x0800194c`.

Thus a future OTA LED patch could be downloaded and verified by Linux, then
transferred through the existing UART loader. No MCU rewrite is required merely
to investigate this transport. The patch itself is still unimplemented.

Before using it, verify the destination MCU/image identity, allowed flash range,
settings-page preservation, block/checksum/retry behavior, image integrity check,
and loader behavior after interruption with independent SWD recovery available.
The inspected receive code does not establish an atomic A/B MCU installation or
a cryptographic signature check. A network connection to Linux is not MCU rescue.
Do not trigger the handoff as a read-only probe: it changes persistent state.
No MCU update or LED firmware patch was sent during this review.

## Rollout order

1. Linux palette and contract (this repository) - done, no device change.
2. MCU patch, validated in emulation.
3. Flash one unit (`.55`), observe, keep the image and the recovery recipe.
4. Fleet OTA of the Linux side (`tools/fleet-deploy.ps1`).
5. Flash remaining MCUs only after the first unit has run the palette for a
   while.
