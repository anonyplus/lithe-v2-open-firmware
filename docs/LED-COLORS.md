# Status LED Color & Pattern Guide

Every status LED state implemented by `lithe-v2-open-firmware` (defined in [`internal/indicator/states.go`](../internal/indicator/states.go) and driven via hardware PWM on the patched `N32G455REL7` MCU) is listed below so operators can tell at a glance what a speaker is doing.

> [!TIP]
> Enabling **Night Mode** (from the Android app, Home Assistant, or `speakerctl`) turns the status LED **completely off** (`0, 0, 0`) across idle and active states.

## Quick Color Reference

| Color | Pattern | State Name | PWM (`R, G, B`) | Meaning |
| --- | --- | --- | :---: | --- |
| **Warm amber** | Slow blink (`1.0s on / 1.0s off`) | `boot` | `45, 18, 0` | Speaker / MCU booting up (red is reserved strictly for faults) |
| **Orange** | Fast blink (`0.3s on / 0.3s off`) | `setup` | `55, 12, 0` | `Lithe-Setup-XXXX` onboarding hotspot active, waiting for Wi-Fi setup |
| **Cyan** | Slow blink (`0.8s on / 0.8s off`) | `wifi_connecting` | `0, 30, 6` | Connecting to your configured home Wi-Fi network |
| **Dim white** | Steady (low brightness) | `idle` | `11, 10, 1` | Online on Wi-Fi and ready (no active audio source) |
| **True white** | Steady | `airplay` | `55, 50, 5` | Calibrated neutral white — AirPlay 2 playback active |
| **Blue** | Steady | `bluetooth` | `0, 0, 15` | Bluetooth connected / streaming |
| **Blue** | Fast blink (`0.25s on / 0.25s off`) | `pairing` | `0, 0, 20` | Bluetooth guest pairing window active |
| **Green** | Steady | `aux` | `0, 35, 0` | Wired AUX input active |
| **Yellow / gold** | Steady | `announcement` | `55, 42, 0` | Multi-room Push-to-Talk (PTT) intercom or high-priority announcement active |
| **Magenta / pink** | Steady | `admin` | `55, 0, 18` | Admin Mode unlocked or developer SSH session active |
| **Purple / magenta** | Fast blink (`0.25s on / 0.25s off`) | `updating` | `55, 0, 8` | OTA firmware or MCU update in progress — **do not unplug** |
| **Red** | **Double-flash** (`0.2s on, 0.2s off, 0.2s on, 1.0s off`) | `fault` | `60, 0, 0` | Error / fault condition |
| **Off (dark)** | Off | `night_mode` | `0, 0, 0` | Night Mode active — LEDs intentionally shut off |
| *(Reserved)* **Cyan / teal** | Steady | `cast` | `0, 40, 8` | Reserved palette entry for `cast` (unused — Google Cast does not work) |

---

## Calibration & Technical Notes

- **Why Blue PWM Values Look Lower:** On the `LWF1V2-VM1_1` LED package, the blue die (`GPIOB5` / `TIM3_CH2`) is substantially brighter per duty step than red (`GPIOB4` / `TIM3_CH1`) and green (`GPIOB8` / `TIM4_CH3`). Blue duty is scaled down proportionally so `airplay` true white (`55, 50, 5`), `idle` dim white (`11, 10, 1`), `cyan`, and `magenta` appear color-accurate instead of washing out to blue.
- **Full Technical Documentation:** For the MCU code-cave address (`0x08016000`), Mailbox `0x0070` / `0x30` override contract, sticky `USART2` error-flag clearing, and XMODEM-1K flashing details, see [`docs/LED-STATES-AND-MCU-OVERRIDE.md`](LED-STATES-AND-MCU-OVERRIDE.md).
