# LiFi V2 Open Firmware (`lithe-v2-open-firmware`)

**An unofficial, open-source Linux & Cortex-M4F firmware rewrite for the Lithe Audio V2 (`LWF1V2-VM1_1`) wireless ceiling speaker.**

> [!CAUTION]
> **DISCLAIMER — AT YOUR OWN RISK / NO WARRANTY / BRICKING RISK**
>
> This is an **unofficial community reverse-engineered firmware project** — it is **not** affiliated with, endorsed by, or supported by Lithe Audio or Libre Wireless.
> - **You assume 100% of the risk.** Flashing custom code to SPI/NAND flash or the companion MCU can permanently brick your speaker or damage hardware if interrupted or applied to an incompatible board revision. The authors take **zero responsibility** for bricked hardware, voided warranties, audio damage, or property damage.
> - **Google Cast DOES NOT WORK.** Stock `cast_shell` / Google Cast integration is disabled and unsupported in this open firmware. Do not install this firmware if you rely on Google Cast. Audio playback uses **AirPlay 2** (`shairport-sync` + `nqptp`), **Bluetooth A2DP**, **AUX** (when enabled), and **AES67 Push-to-Talk**.
> - **No proprietary vendor firmware included.** This repository contains only open-source Go daemons, C/ARM assembly MCU patches, POSIX shell supervision scripts, hardware documentation, and provisioning scripts.

---

## Supported Hardware (Read Before Flashing!)

> [!IMPORTANT]
> **TARGET HARDWARE ONLY: Lithe Audio V2 Multi-Room Wi-Fi Ceiling Speakers (`LWF1V2-VM1_1`)**
>
> - **Supported:** **Lithe Audio V2 Multi-Room Wi-Fi** ceiling speakers built on the **`LWF1V2-VM1_1`** carrier board (Libre `LS9AD-AC11DBT-GV` / Marvell `3.8.13-mrvl` Linux module + Nations `N32G455REL7` Cortex-M4F MCU).
> - **NOT Compatible (Do Not Flash):** **Lithe Audio V1** speakers, **Lithe Audio V3** speakers, and **Bluetooth-only** models use different hardware architectures and firmware layouts. Flashing this firmware onto V1, V3, or Bluetooth-only units will fail or permanently brick them.

### Hardware Note: Lithe Pro Shared Ethernet Software (Future Mod Potential)

During reverse-engineering, we noticed that the V2 Multi-Room Wi-Fi model runs essentially the same underlying Linux/vendor software stack as the **Lithe Pro** series — with wired Ethernet software support already compiled in, and the USB-to-Ethernet chip simply left unpopulated on the standard non-Pro PCB. If the internal USB bus pins are fully traced and documented in the future, it should be possible to solder on the missing USB-Ethernet hardware to add wired Ethernet support.

---

## Easiest & Safest Way to Install: Use a Frontier Coding AI Agent

Because stock speakers vary slightly by boot-slot state, Wi-Fi config, and MCU readout protection, **the easiest and safest way to install this firmware without bricking your speaker is to point a capable frontier coding AI agent (recommended: Claude Opus 5 generation or newer, or an equivalent frontier agentic coding model) directly at this repository.**

Ask your AI agent to:
1. Read `docs/WIFI-FLASHING-AND-PREFLASH-CHECKLIST.md`, `docs/LED-STATES-AND-MCU-OVERRIDE.md`, [`tools/bootstrap-room.ps1`](tools/bootstrap-room.ps1), and [`tools/provision-stock-room.ps1`](tools/provision-stock-room.ps1) before touching any hardware.
2. **Gain root/admin access over the open stock port (`TCP/23`) first and inspect everything before writing anything:** On stock Lithe Audio V2 speakers, **TCP port `23`** is open and exposes the stock command dispatcher (`CONNECTED!!` banner). Use the discovered staging procedure implemented in [`tools/provision-stock-room.ps1`](tools/provision-stock-room.ps1) to connect over **TCP/23** and stage a temporary key-only `dropbear` SSH server (`port 22`) in RAM (`/tmp/bs-ssh`) without modifying flash. Then use SSH (or run [`tools/bootstrap-room.ps1`](tools/bootstrap-room.ps1) without `-Apply` as a read-only dry-run preflight) to verify MAC identity, kernel/partition layout, stock firmware version, free space, and Wi-Fi state, and take full backups (`mtd9`, `/system/chrome/rw/setup-wifi.key`, and a full **512 KiB** MCU SWD readback verified with `python tools/firmware/inspect_mcu_readback.py`) **before flashing or changing anything**.
3. Cross-compile `speakerd`, `speakerctl`, `mcu-ota`, and build the Cortex-M4 MCU patch, run `go test ./internal/... ./cmd/...` and Python MCU tests locally, and verify SHA-256 hashes at every flash step.

Manual CLI provisioning scripts live in [`tools/`](tools/) for advanced users who prefer step-by-step manual control.

---

## Companion Software & Multi-Room Ecosystem (Strongly Recommended!)

This firmware replaces the closed 2014 vendor control plane with a pinned TLS 1.3 REST API and mDNS service (`_lithe-speaker._tcp.local.`). Stock vendor apps **will not** control speakers flashed with this firmware, and the companion tools below **ONLY** work with **`lithe-v2-open-firmware`**:

- **Android Companion Controller & AirPlay 2 Multi-Room Caster (`lithe-v2-android-app`):** https://github.com/anonyplus/lithe-v2-android-app
- **Home Assistant Custom Integration / HACS (`lithe-v2-homeassistant`):** https://github.com/anonyplus/lithe-v2-homeassistant

**It is strongly recommended to download and use the companion Android app alongside the Home Assistant integration.** This ecosystem was built specifically to **overcome the Wi-Fi/control connection issues** of the 2014 stock software, **enable AirPlay 2 streaming from Android devices**, and deliver the **best multi-room experience** available today over Wi-Fi.

- **Future Multi-Room Roadmap (Wired USB / Ethernet + AES67):** Because this board shares the Lithe Pro software stack (with wired Ethernet software already present), tracing and soldering the missing USB-to-Ethernet hardware in the future will allow **wired USB/Ethernet to deliver the ultimate, rock-solid multi-room experience over AES67**.

---

## New Features Implemented (Why Upgrade?)

- **Native AirPlay 2 & Per-Room AirPlay Passwords:** Built-in `shairport-sync` + `nqptp` delivers synchronized AirPlay 2 multi-room streaming across iOS, macOS, and Android (via `lithe-v2-android-app`), with toggleable per-speaker AirPlay access passwords/codes.
- **Full Bluetooth Input & Pairing Controls:** Turn Bluetooth on or off on demand (with `psmode=0 drv_mode=1` coex tuning so BT no longer wedges Wi-Fi), open/close guest Bluetooth pairing mode remotely, and enable/set a Bluetooth pairing PIN.
- **Enable / Disable AUX Mode (`aux_available`):** Cleanly enable or disable wired AUX input switching from the Android app, Home Assistant, or `speakerctl`, persisted in MCU flash NVM so AUX never silently hijacks Wi-Fi/AirPlay after restarts or OTA updates.
- **LED Shutoff (Night Mode) & Calibrated RGB LED Palette:** Turn speaker LEDs completely off via **Night Mode** (synced across the MCU, REST API, Home Assistant, and Android) and get clear at-a-glance status colors (Warm Amber boot, Cyan Wi-Fi connecting, Dim/True White idle/AirPlay, Blue BT/pairing, Green AUX, Yellow PTT, Magenta Admin Mode, Fast-Blink Purple OTA, Double-Flash Red fault). See the complete table in [`docs/LED-COLORS.md`](docs/LED-COLORS.md).
- **Multi-Room Push-to-Talk Intercom & Announcements:** Low-latency live **AES67 RTP (`:5004`)** intercom broadcasting across individual speakers or the entire home, with high-priority playback locking.
- **Hardware Audio, DSP & EQ Controls:** Separate hardware/software gain control, dual-mono or linked stereo channel volume/balance, Bass, Treble, Loudness, Low Latency mode, and reboot/OTA-safe mute preservation.
- **Security, Admin Mode & On-Demand SSH:** TLS 1.3 REST API (`:8443`) with Trust-On-First-Use certificate pinning, 8-digit HMAC-SHA256 Management PIN pairing, PBKDF2-protected Admin Mode, and toggleable key-only `dropbear` SSH (`:22`).
- **Self-Recovering MCU & Safe Rollback OTA:** `USART2` sticky `ORE` error-flag clearing, `/dev/ttyS0` `4 KiB` RX drain, hardware **`SUB_SOFT_RESET` (`0x05 "RST1"`)** to recover wedged MCUs without flipping AC mains breakers, `ota_pending` boot rollback safety, and `Lithe-Setup-XXXX` onboarding fallback.

---

## Stock Software (ca. 2014) vs. New Open Firmware

The factory firmware on Lithe V2 (`LWF1V2-VM1_1`) runs on an aging **~2014 Libre Wireless / Android-init + Marvell `3.8.13-mrvl` Linux stack** paired with a **Nations `N32G455REL7` Cortex-M4F companion MCU** over `/dev/ttyS0` (`115200 8N1`). Years of field operation exposed major reliability bugs and missing features that motivated this full rewrite:

| Area | Old ~2014 Stock Software Problems | Fixed / New in Open Firmware |
| --- | --- | --- |
| **MCU Serial Lockups ("MCU Stuck")** | Missing `USART2` sticky error-flag (`ORE`/`FE`/`NE`) clearing and full-duplex serial drain caused the MCU UART parser to wedge silently or stall after noisy traffic — often forcing a **physical mains breaker reboot** to recover. | MCU code-cave patch clears sticky `USART2` error flags (`SR`/`DR`), Linux drains stale `/dev/ttyS0` bytes on open (`4 KiB` flush), and adds hardware **`SUB_SOFT_RESET` (`0x05 "RST1"`)** so Linux can cleanly reset the MCU without cutting AC mains power. |
| **Bootloader XMODEM Update Trap** | Entering MCU bootloader (`upgrade_flag=3` in flash `0x0803F800`) left the ROM/bootloader stuck in an XMODEM loop (`0x08000DE8`) if stray serial bytes arrived before transfer started. | Guarded OTA sequencing + **`mcu-ota -skip-enter-bl`** recovery path after a short mains cycle, verified block-by-block with CRC and NVM persistence checks (`docs/LED-STATES-AND-MCU-OVERRIDE.md`). |
| **Wi-Fi Drops & BT/Wi-Fi Coex Wedges** | Loading `bt8xxx.ko` alongside `sd8xxx.ko` without Marvell coex/power-save tuning wedged `wlan0` after ~10 minutes; Android `net_mgr` and `wpa_supplicant` raced and wiped Wi-Fi credentials. | Single-owner POSIX supervisor (`network-manager.sh`) kills conflicting stock daemons, disables aggressive sleep (`deepsleep 0`, `psmode 0`), loads `bt8xxx.ko` on-demand (`psmode=0 drv_mode=1`), and falls back cleanly to `Lithe-Setup-XXXX`. |
| **2014 Audio / AirPlay Stack** | Legacy AirPlay 1/early stack, no ALSA hardware volume decoupling, mute states could drift across reboots, and AUX input could silently hijack streaming. | Native **AirPlay 2** (`shairport-sync` + `nqptp`), hardware + software gain split, mute state preservation across OTA/reboots, and persistent MCU NVM `aux_available` enable/disable toggles. |
| **Status LEDs & Night Mode** | Stock blink states gave poor feedback and **Night Mode did not reliably suppress all MCU status LEDs** across restarts/OTA or Home Assistant toggles. | Direct calibrated hardware PWM (`TIM3` PB4 Red / `TIM4` Green & Blue), distinct semantic colors (steady purple/magenta Admin Mode, OTA cyan, Error red), and synchronized **`night_mode` LED suppression** across MCU + REST API + Home Assistant + Android. |
| **Security & Management API** | Cleartext legacy port `50007` / HTTP endpoints with no transport encryption, no per-client tokens, and weak admin protection. | **TLS 1.3 + TOFU fingerprint pinning (`:8443`)**, 8-digit HMAC-SHA256 PIN pairing, PBKDF2 Admin Mode lock, and key-only `dropbear` SSH toggle (`:22`). |
| **Multi-Room & Smart Home** | Closed vendor app; no native multi-room intercom or local push-button Home Assistant integration. | Built-in **AES67 Push-to-Talk** (`:5004`), `_lithe-speaker._tcp.local.` zero-conf discovery, native HACS Home Assistant integration, and full CLI (`speakerctl`). |
| **Google Cast** | Relied on unmaintained proprietary `cast_receiver` / `cast_shell` binaries. | **Not supported / disabled** (vendor Cast binary cannot be cleanly integrated with the open stack). |

See [`docs/KNOWN-ISSUES-AND-FIXES.md`](docs/KNOWN-ISSUES-AND-FIXES.md) for the full chronological engineering log.

---

## Architecture Comparison

![Architecture Comparison: Legacy ~2014 Stock Software vs. New Open Firmware](docs/architecture-comparison.svg)

### Key Architectural Changes at a Glance

- **Control Plane Replaced:** Cleartext port `50007` CGI + Android `net_mgr`/`process_manager` were replaced by `speakerd` (TLS 1.3 `:8443` with TOFU fingerprint pinning, 8-digit PIN pairing, PBKDF2 Admin Mode) and single-owner `network-manager.sh`.
- **Modern Streaming & Coexistence:** Proprietary `cast_receiver` (Google Cast) and legacy AirPlay were replaced by **AirPlay 2** (`shairport-sync` + `nqptp`), **AES67 PTT** (`:5004`), and on-demand `bt8xxx.ko` (`psmode=0 drv_mode=1`) so Bluetooth no longer wedges `wlan0`.
- **Self-Recovering UART & Patched MCU:** `/dev/ttyS0` now drains stale RX bytes (`4 KiB`), the MCU clears sticky `USART2` error flags (`ORE`/`FE`/`NE`) so serial hiccups do not lock up the speaker, `SUB_SOFT_RESET` resets the MCU from Linux without cutting AC mains, and `TIM3`/`TIM4` PWM cleanly shuts off status LEDs in **Night Mode**.

---

## Default Codes, Pairing, Admin Mode & Onboarding Reference

> [!IMPORTANT]
> On an unconfigured unit, the open setup window can return on each boot until a home network is saved. Nearby devices can join. Set up in a trusted area, verify the room, set an admin password and change the default management PIN promptly. Configured units use protected fallback even if the home network is down. Earlier firmware may require its setup key immediately.

The network manager is source code for the speaker runtime. Updating the Android app or Home Assistant alone leaves the installed speaker runtime unchanged. Run `sh tools/test-first-setup.sh` for isolated configuration checks. The test does not start a network interface.

Everything operators need to know before connecting to a freshly flashed speaker:

| Setting / Credential | Default / Format | Where It Lives / How It Works |
| --- | --- | --- |
| **Default Management PIN** | **`12345678`** | Defined as `DefaultManagementPIN` in [`internal/pairing/local_pin.go`](internal/pairing/local_pin.go) and stored at `/system/chrome/rw/speakerd-pairing.json.pin` on first boot or after a Factory Reset. Used for first-time TLS 1.3 HMAC-SHA256 pairing (`speakerctl pair`, Android app, or Home Assistant). **Change this PIN** once you set an Admin Password! |
| **Admin Password (Admin Mode)** | **None configured by default** (`6–64` ASCII chars once set) | Stored as PBKDF2-HMAC-SHA256 (`100,000` iterations) in `/system/chrome/rw/admin-auth.json`. Set it via Android (**Controls -> Admin Mode & SSH**), Home Assistant services, or `speakerctl admin-set-password`. Unlocking Admin Mode lights the speaker LED **steady magenta/purple** and gates SSH toggle, PIN changes, Factory Reset, and high-priority playback override. |
| **SSH Access (`dropbear :22`)** | Enabled on initial boot if `/system/chrome/rw/ssh/dropbear_ed25519_host_key` exists and `ssh_disabled` is absent; key-only (`-s -g`) | Toggled at runtime via Admin Mode (`speakerctl admin-ssh`, Android app, or HA `SSH access` switch). |
| **Setup Wi-Fi AP (`Lithe-Setup-XXXX`)** | Temporary open setup for an unconfigured unit, WPA2 for recovery | The [network manager](build/armv7-runtime/network-manager.sh) uses an open AP only when both `wpa.conf` and `wpa.conf.new` are absent and uptime is under five minutes. On the next watchdog check after expiry, the open AP stops even if a client is connected. Protected recovery uses the per-unit random key in `/system/chrome/rw/setup-wifi.key`. Keep a private copy when provisioning. |
| **Physical Button & Resets** | Software Reset vs. 10s Factory Reset | Short holds do not wipe config; holding **5–10s** restarts the software stack; **>=10s Factory Reset** (or UI Factory Reset) erases Wi-Fi credentials, pairing tokens (`speakerd-pairing.json`), Admin password (`admin-auth.json`), resets Management PIN back to **`12345678`**, and enters `Lithe-Setup-XXXX`. |
| **Google Cast** | **Disabled / Unsupported** | Do not enable `cast_available` — vendor Cast binaries do not operate in this open runtime. |

---

## Unbricking & Hardware Recovery Guide

If a flash goes wrong, the MCU wedges in an unresponsive state, or Wi-Fi/SSH becomes unreachable, you can recover **completely via hardware bench access** — provided you did not erase or overwrite readout protection/bootloader regions without a backup.

### Required Recovery Hardware

1. **3.3V USB-to-TTL UART Adapter** (CP2102 / FT232RL / CH340G set strictly to **3.3V logic — NEVER 5V**) at **`115200 8N1`**:
   - Used for observing MCU/Linux serial output and accessing a Linux root shell without networking.
2. **CMSIS-DAP / DAPLink (or ST-Link) SWD Programmer**:
   - Used with `pyocd` (`NSING.N32G45x_DFP` target pack at a conservative clock such as `25 kHz`) to dump, verify, and restore the **512 KiB** internal flash of the `N32G455REL7` MCU (`U200`).
3. **Fine-Pitch Micro Test Clips / IC Grabber Hooks + DuPont Jumper Wires** (plus fine solder equipment if permanently populating headers):
   - Essential for non-destructively clipping onto `J202`, `B2`/`B3`, and ground without lifting pads on the 10 mm × 10 mm LQFP64 MCU or carrier board.

### Hardware Reference Images

> [!IMPORTANT]
> Always disconnect mains/DC power and USB adapters before attaching or moving clips. Never connect a programmer's `3.3V` power pin into `J202` — connect **`GND`** cleanly and power the board from its normal supply (or verify continuity first per [`docs/VERIFIED-BENCH-CONNECTIONS.md`](docs/VERIFIED-BENCH-CONNECTIONS.md)).

![Verified Bench Overview](docs/verified_bench_overview.png)
*Measured bench overview showing `J202` SWD header, `U200` (`N32G455REL7`), and UART test points.*

![Verified Bench Macro](docs/verified_bench_macro.png)
*Macro closeup of `U200` (`N32G455REL7`) pin-1 orientation and surrounding passives/test pads.*

![LWF1V2-VM1_1 Block Schematic](docs/lwf1v2-vm1_1-block-schematic.svg)
*High-level electrical block schematic of the `LWF1V2-VM1_1` host + MCU interconnection.*

### Recovery Procedures

1. **Quick Un-Freeze via `NRST` -> `GND` Pulse:**
   - Locate yellow connector **`J202`** (with opening facing you, labels above, `U200` below, pins left-to-right are: **`3.3V` | `SWCLK` | `GND` | `SWDIO` | `NRST` | `SWO`**).
   - Connect **`GND`** (pin 3) and touch/pulse **`NRST`** (pin 5, connected to `U200` pin 7) briefly to **`GND`** (or let DAPLink assert `NRST`). This resets a halted Cortex-M4F core without erasing flash.
2. **Recovering an XMODEM-Latched MCU Bootloader (`upgrade_flag=3`):**
   - If the MCU entered bootloader mode (`0x08000DE8`) and serial noise latched XMODEM receive before `mcu-ota` could stream:
     1. Cut mains power completely for **~2 seconds**, then power back on (clears bootloader RAM while keeping `upgrade_flag=3` in flash `0x0803F800`).
     2. Once Linux boots, run `mcu-ota -skip-enter-bl` with the verified patched MCU binary.
3. **Full MCU SWD Flash Restore (`512 KiB` via DAPLink + `pyOCD`):**
   - Clip onto **`J202`**: **`SWCLK`** (pin 2 -> `U200` lead 49), **`GND`** (pin 3), **`SWDIO`** (pin 4 -> `U200` lead 46), and **`NRST`** (pin 5).
   - **Never downgrade readout protection blindly:** reducing Level 1 protection to Level 0 automatically mass-erases main flash on `N32G45x` silicon.
   - Verify any readback dumps before flashing using:
     ```powershell
     python tools/firmware/inspect_mcu_readback.py first.bin second.bin --flash-size 524288
     ```
   - Flash your clean verified backup or patched image via SWD (`25 kHz`), read back to confirm byte-for-byte equality, and pulse `NRST`.
4. **Linux UART Console Access (`115200 8N1`):**
   - Attach your **3.3V** USB-to-TTL UART adapter RX/TX (`B2`/`B3` / `R202` verified contacts — see [`docs/LWF1V2-VM1_1-BOARD-MAP.md`](docs/LWF1V2-VM1_1-BOARD-MAP.md)) with common **`GND`** to inspect kernel/Android init output and repair `/system/chrome/rw` or `/data/wifi` if Wi-Fi fails.

---

## Repository Layout

| Path | Contents |
| --- | --- |
| [`cmd/`](cmd/) | Go executables: `speakerd` (speaker daemon), `speakerctl` (CLI controller), `mcu-ota` (UART XMODEM flasher) |
| [`internal/`](internal/) | Core Go packages: `pairing`, `pairingapi`, `control`, `indicator` (PWM LED states), `audio`, `aes67`, `discovery`, `recovery` |
| [`build/armv7-runtime/`](build/armv7-runtime/) | Speaker rootfs runtime scripts (`start_new_stack.sh`, `network-manager.sh`, `restore-golden.sh`), ARMv7 receiver build docs |
| [`tools/`](tools/) | PowerShell/Python provisioning helpers, MCU disassembly & readback verification (`inspect_mcu_readback.py`), patch builders |
| [`clients/python/`](clients/python/) | Reference Python client library + Home Assistant integration source |
| [`docs/`](docs/) | Hardware schematics, board maps, pin references, [status LED color guide](docs/LED-COLORS.md), TLS/pairing spec, MCU flash recovery & calibration docs |

## Verification Tests (Included in Repo)

Run host-side Go unit/race tests and Python MCU/packaging checks before deploying any changes:

```powershell
go test ./internal/... ./cmd/...
python -B -m unittest discover -s tools/firmware -p "test_*.py"
```
