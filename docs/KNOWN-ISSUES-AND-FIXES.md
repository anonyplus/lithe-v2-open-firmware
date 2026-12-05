# Known Issues, Stock Firmware Bugs & Engineering Fixes

This document captures the real-world hardware, kernel, and MCU bugs discovered while rewriting and stabilizing the **Lithe Audio Wi-Fi V2 (`LWF1V2 VM1_1`)** platform.

---

## 1. Problems With the Stock Vendor Software

1. **Silent MCU UART RX Wedges (`observed_count=0`)**:
   - The N32G455REL7 MCU communicates with the Libre ARMv7 Linux SoC over `USART2` (`0x40004400`, `115200 8N1`).
   - If electrical noise or a partial boot byte triggers a USART Overrun (`ORE`), Framing (`FE`), Noise (`NE`), or Parity (`PE`) error bit in `USART2->STS`, stock firmware never clears the sticky error flag. MCU RX stops accepting settings commands indefinitely until mains power is physically cycled.
   - **Our Fix:** [`build_led_patch.py`](../tools/firmware/build_led_patch.py) checks `USART2->STS & 0x0F` on every main-loop tick and performs a dummy read of `USART2->DAT` only when an error flag is latched. We also added `SUB_SOFT_RESET` (`0x0070` cmd `0x30 0x05 "RST1"`) to trigger `NVIC_SystemReset()` over UART if recovery is ever needed.

2. **AirPlay Session Locking**:
   - Stock `shairport-sync.conf` used `allow_session_interruption = "no"` and `active_state_timeout = 10.0`, causing idle/paused Home Assistant or Music Assistant streams to lock out phones and laptops.
   - **Our Fix:** Changed [`build/armv7-runtime/shairport-sync.conf`](../build/armv7-runtime/shairport-sync.conf) to `allow_session_interruption = "yes"` and `active_state_timeout = 2.0`.

3. **Marvell SDIO Wi-Fi / Bluetooth Coexistence Drops**:
   - Loading `bt8xxx.ko` continuously alongside `sd8xxx.ko` at boot without SDIO coex tuning caused `wlan0` stalls after ~10 minutes.
   - **Our Fix:** Keep `bt8xxx.ko` unloaded until Bluetooth is actually enabled, supervised by `lithe-watchdog` on `/dev/watchdog` (`21s` hardware timeout, soft Wi-Fi rejoin before reset).

4. **Opaque LED Behavior**:
   - Stock MCU firmware does not expose direct RGB control, overdrives the bright blue LED die (washing out white/cyan/purple), has no SSH/admin indicator, and does not dim LEDs on Night Mode.
   - **Our Fix:** Added a Thumb-2 code cave (`0x08016000`) implementing Mailbox `0x0070` command `0x30`, calibrated PWM curves, `t=0` warm amber boot blink, and Linux-driven state transitions.

---

## 2. Subtle Bugs Discovered & Fixed in the New Software

### A. Marvell `3.8.13-mrvl` Kernel 4 KiB `/dev/ttyS0` RX Freeze (`~00:07:35` Reboot Loop)
- **Symptom:** After enabling 2-second LED lease renewals (`SUB_SET`), every updated speaker cleanly froze and rebooted right around `7m35s` uptime (`~212` replies × `20` bytes + startup frames ≈ `4,096` bytes RX).
- **Root Cause Isolation:** Stopping `speakerd` and bursting 300 **stock** `get_treble` frames (`16` bytes each) over `/dev/ttyS0` reproduced the exact same kernel freeze right after frame `250` (`256 × 16 = 4,096` bytes), proving it is a Marvell kernel `console=ttyS0,115200` / serial RX bug rather than our MCU code cave.
- **Dual Fix:**
  1. Added **`PERSISTENT_LEASE_MS = 0xFFFF`** on the MCU (`build_led_patch.py`) and updated `indicator.Controller` (`controller.go`) + `StateAdmin` (`states.go`) so steady states send **1 frame on state change** (zero periodic 2s polling).
  2. Added **automatic `/dev/ttyS0` fd reopen** at `2,048` cumulative RX bytes in [`internal/bridge/uart_linux.go`](../internal/bridge/uart_linux.go) so cumulative RX bytes per open descriptor can never approach `4,096`.

### B. Night Mode Switch Not Turning Off LEDs
- **Symptom:** Toggling Night Mode in Home Assistant or the companion app changed audio behavior, but LEDs stayed on.
- **Root Cause:** `night_mode` is registered as a `"bool"` setting (`internal/legacy/settings.go`), so `snap.Settings["night_mode"].Reported` is a Go `bool`, whereas `currentIndicatorState` in [`cmd/speakerd/main.go`](../cmd/speakerd/main.go) previously asserted `.(int)`.
- **Fix:** Switched to a type switch handling `bool`, `int`, and `float64`.

### C. Mute Cleared Unintentionally on Volume Changes
- **Symptom:** Updating volume while `muted: true` (`reg=0,0`) wrote non-zero ALSA gain registers and could unmute active audio streams.
- **Fix:** [`UpdateHardwareAudio`](../internal/control/uart_bridge_linux.go) now keeps ALSA/MCU volume muted whenever `nextCh.Muted` is true, and restores gain cleanly only when explicitly unmuting.

---

## 3. Operational Gotchas & Non-Goals

- **Google Cast Broken / Disabled:** Cast (`cast_shell`) is intentionally disabled (`cast_disabled`) and does not work on this firmware.
- **Stock Bootloader XMODEM Latch (`0x08000DE8`):** If `mcu-ota` triggers bootloader mode (`upgrade_flag=3` in flash `0x0803F800`) and non-XMODEM serial traffic hits `/dev/ttyS0` before streaming starts, the stock bootloader remains stuck in its XMODEM loop until power-cycled. A 2-second mains power cycle clears bootloader RAM while retaining `upgrade_flag=3`, allowing `mcu-ota -skip-enter-bl` to flash cleanly immediately after boot.
- **AUX Exclusivity Persists in MCU Flash (`0x0803F800`):** OTA only updates `0x08008000..0x080163FF` and preserves MCU NVM settings (`0x0803F800`). If `aux_available=1` was stored in MCU NVM prior to an OTA, the speaker will boot back into AUX lock until `aux_available=0` is commanded.
- **Low-Duty RGB Green Shift:** `StateIdle` (`R=11, G=10, B=1`) has a slight green tint at ~10% PWM due to LED die efficiency differences; full-brightness `StateAirPlay` (`R=55, G=50, B=5`) is neutral white.
