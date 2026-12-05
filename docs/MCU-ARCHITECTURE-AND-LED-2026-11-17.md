# Installed MCU: architecture, rewrite boundary and LED work

17 November 2026. Recommendation: **retain the installed MCU for the first Linux
rewrite trial**. It already implements the board's audio/control sequencing.
Arbitrary new RGB/status overrides may require a small MCU protocol extension;
they are not established as an existing wireless feature. No MCU modification
or speaker deployment occurred in this investigation.

## Which firmware was inspected

This analysis uses the two matching 524,288-byte physical main-flash readbacks,
SHA-256 `1f5ffcf6740955e5a2adf2050cf74f1645a4d049e13d878f37228ff404c74ea5`.
It does not substitute the older update's MCU application. The installed code
differs from that archived application; addresses below apply only to this dump.
See [MCU acquisition and recovery](MCU-FLASH-RECOVERY.md).

The flash begins with a bootloader: initial SP `0x20003690`, reset entry
`0x080001b1`, embedded version `VC1.1`. The application's vector table is at
`0x08008000`: initial SP `0x200033e8`, reset entry `0x080081ad`.
Both programs use the flash settings page at `0x0803f800`; its contents must be
preserved independently of application code. Upper main-flash regions being
erased does not establish that they are available for a new persistent layout.

Private static outputs are under `~/lithe-backups/mcu-analysis-2026-11-17/`.
Original firmware, decoded initialized data, Ghidra databases and pseudocode
remain outside Git. The own offline inspector and sanitized receipt are:

- [`inspect_installed_mcu.py`](../tools/firmware/inspect_installed_mcu.py)
- [`mcu-installed-static-validation-2026-11-17.json`](mcu-installed-static-validation-2026-11-17.json)

The startup scatter-load descriptors were decoded as data, without executing
vendor instructions. They expand 392 source bytes into 708 initialized SRAM
bytes, exposing **35 diagnostic table entries**. Those pointers supplied missing
function entries, including the LED query.

Ghidra currently discovers 359 application functions (347 non-thunks, 12 thunks)
and 127 bootloader functions (120 non-thunks, seven thunks). Pseudocode was
exported for these discovered functions. In the imported application span
`0x08008000..0x08015fff`, the listing classifies 30,236 instruction bytes,
8,723 data bytes and leaves 18,385 unclassified bytes. In the 32 KiB boot region,
the corresponding counts are 7,890, 1,630 and 23,248. Unclassified ranges include
erased padding and tables, and may include undiscovered code. **These are
discovery counts, not a percentage of behaviour understood.** Decompiler
warnings and unresolved indirect paths remain. We do not possess original C
source, original symbols, or an exhaustive proof of every runtime path.

## What the MCU does

| Subsystem | Installed evidence and behaviour | Requirement for the Linux rewrite |
| --- | --- | --- |
| Boot and update | Boot main `0x08002394` initializes the board, checks saved update state and optional force-update input, then enters update processing or transfers control to the application. `0x08002538` obtains SP/reset entry from the application vector table. Boot command handler `0x08001184` handles update/start/complete and host messages. Flash routines erase/program NVM. | Preserve the bootloader, update flags, settings and recovery route. A backup is not a tested restore. Do not invoke update commands during ordinary control. |
| Board initialization | Application initialization/main loop `0x0800e4b4` initializes serial, settings, event queue, LEDs, switches and application state. Startup branches initialize audio devices and host-facing state. | Reproduce required host-side startup messages only after a measured ownership transfer. Keep board initialization in the MCU initially. |
| Cooperative scheduling and time | The repeating loop services serial diagnostics, LEDs, protocol framing, keys/switches, deferred settings, events and source state. Interrupts supply serial buffering and ticks. Several control/reset paths busy-wait. | Bound request rates and timeouts. Do not interpret a delayed response as a permanently broken chip or repeatedly reset it. |
| Host serial protocol | Semantic parser `0x0800f3fc` handles outer messages, host identity/startup, volume/mute, source/play state, network/setup information, update events and settings. Mailbox 112 (`0x70`) dispatches JSON or binary control. Transmit uses a startup/protocol gate. | One physical UART owner; matching framing, reply handling, state reconciliation and an explicit lifecycle contract. Static code does not prove live timing, ACK causality or electrical delivery. |
| Settings and control | Binary handler `0x08009368` includes three-band EQ (`0x09`), presets (`0x0a`), loudness (`0x0b`), night (`0x0c`), high-pass (`0x0d`), separate balance operations (`0x0e`), output (`0x0f`), BT permission (`0x20`), AUX permission (`0x21`) and AUX activity (`0x22`), plus identity/all-info/reset paths. JSON handler `0x08008898` covers volume, mute, source and power. | Maintain the conservative existing allowlist. Do not expose newly found reset/identity/high-pass operations just because a dispatcher contains them. Separate acceptance, readback and observed physical effect. |
| Audio processing and routing | EQ/balance/output and source routines program audio-control hardware and select routes/mute. DSP initialization includes register/table transfers; firmware strings identify DSP, TAS and CS8422 roles. `cs` diagnostic help names register `0x12`. | Preserve coefficients, gains, route sequencing and mute behaviour until device-specific replacement evidence exists. Register addresses alone do not prove every board net. |
| Controls with uncertain effects | In the traced setters, preset handling reaches `0x0800a3c6`, and loudness/night reach `0x0800a3c4`; both helpers are immediate returns in this image. Values can still be saved/reported. Other consumers and physical effects require separate checking. | Do not promise that a setting readback proves a changed EQ curve or that the night flag turns LEDs off. Keep those semantic questions explicit. |
| Buttons and switches | Key polling/event dispatch uses active-low GPIO callbacks, elapsed-time thresholds, long-press/repeat logic and application-state-dependent handlers. Source/switch changes feed the control state machine. | Continue receiving hardware events; reconcile them with Linux source ownership. Preserve switch/button behaviour rather than claiming exclusive control through HTTP alone. |
| LEDs | Main-loop engine `0x0800b834`, initialization `0x0800bb9c`, normal selector `0x0800c5fc`, one-shot event selector `0x0800c5e4`, and output callback `0x0800c5c0`. Tables contain 30 normal records and eight event records, with steady/blink/alternating/fade behaviour. | Reuse the MCU as the LED actuator where a verified command permits it. Add leased override semantics if necessary; retain automatic boot/local indications. |
| Saved settings | Load `0x08011520`, dirty marker `0x0801150c`, save `0x080117c4`, periodic save check `0x08011804`. The latter can save after more than 3,000 ticks when dirty and enabled. | A command sent from a RAM-resident Linux process can still write MCU flash. Readback/baseline/restoration must cover settings, not just where the Linux executable resides. |
| Diagnostic serial shell | Command table includes help/version, status queries, source changes, DSP/amp initialization, BT controls, provisioning, test/debug toggles, OTA and factory reset. It is a separate MCU diagnostic path, not a Linux shell or a documented wireless API. | Use only individually reviewed operations. Do not forward arbitrary shell commands or expose destructive diagnostics through the new management API. |
| Standby, reset and faults | Application states gate commands, mute/routing and host interaction. Factory/reset paths can block for LED indication, alter settings and request local reset. Some default exception paths loop indefinitely. | Preserve safe mute/ownership on loss of communication. Diagnose the particular state before attempting recovery. Reset indications are not LED test routines. |

The MCU does **not** implement the Linux Wi-Fi stack, AirPlay receiver/PTP,
Google Cast receiver, Spotify receiver, HA API or Android sender. Those are
different components. MCU acquisition does not recover the code of the DSP,
Bluetooth controller, Wi-Fi controller or every Linux executable.

## A confirmed code defect, with bounded implications

The installed queue initializer remains `0x08009800`, capacity **20**. Enqueue
`0x0800cfb6` and dequeue `0x0800cf92` index halfword slots with
`counter & (capacity - 1)`. Twenty is not a power of two. Five accepted events
`[1,2,3,4,5]` produce `[5,2,3,4,5]` in an independent arithmetic model. The
enqueue wrapper `0x080097f0` also discards its return value.

This confirms a latent FIFO defect in the installed version. It does not prove
that the household fault involved five pending events or that this was its cause.
A future focused repair could use a validated power-of-two capacity or proper
modulo indexing, plus explicit overflow handling. Allocation, wraparound,
interrupt interactions and recovery must be reviewed before deployment. No
patched image was generated or written here. Replacing the entire MCU program
is not the immediate response to this finding.

## What the LED evidence actually establishes

| Logical channel | Peripheral base | Compare register written | Installed selector/pattern correlation (`0x0800c5fc` / `0x0800b834`) |
| --- | --- | --- | --- |
| 0 | `0x40000400` | `0x40000434` | `libre_stats == 0` -> selector `5` -> pattern `3` (`0x0800d2ca`) -> `(100, 0, 0)` (boot / no-Libre Red component; combined in Optical `(100, 0, 30)` and AUX `(100, 70, 0)`) |
| 1 | `0x40000800` | `0x4000083c` | `libre_stats == 7 \|\| 9` -> selector `6` -> pattern `7` (`0x0800ae5c`) -> `(0, 100, 0)` (Wi-Fi ready Green; blinking pattern `0x0b` during Wi-Fi connect `selector 10` / WAC `selector 22`) |
| 2 | `0x40000400` | `0x40000438` | `libre_source == 0x13` -> selector `7` -> pattern `5` (`0x08009e68`) -> `(0, 0, 100)` (Bluetooth Blue; combined at 30% in Optical `source == 2` -> selector `9` -> pattern `0x0a` `(100, 0, 30)`) |

The output callback (`0x0800c5c0`) clamps requested drive to `0..100` across
these three compare registers (`0x0800d088`, `0x0800d0a0`, `0x0800d094`). Cross-referencing
the normal state selector (`0x0800c5fc`) and pattern callbacks (`0x0800b834`)
with the 30 normal records (`0x08011b1c`) and 8 one-shot event records
(`0x08011b94`) links `(100, 0, 0)` to boot (`Channel 0`), `(0, 100, 0)` to
Wi-Fi connected (`Channel 1`), `(0, 0, 100)` to Bluetooth (`Channel 2`),
`(100, 0, 30)` to Optical, and `(100, 70, 0)` to AUX. The channel-to-colour mapping is now physically confirmed
(see the verified channel map below); the state and pattern correlations are not.
Some generic pattern-engine branches mention
additional channel numbers; the installed board callback only implements 0â€“2.

The diagnostic entry named `led` resolves to **`0x08011060`**. It loads the
current selector byte through literal `0x0801106c = 0x2000017c` and tail-calls
the diagnostic formatter. It contains no LED write. Its help text, `led status`,
was therefore not evidence of a colour-setting command.

No arbitrary RGB setter was found in the reviewed mailbox-112 JSON/binary
handlers. This is a bounded result, not proof that every possible indirect path
has been exhausted. The Linux `LEDControl` executable/env labels previously
inspected also do not by themselves establish control of these MCU outputs.

## Verified channel map (17 November 2026)

The three colours were confirmed on the physical speaker with the QYF-CMSIS-DAP
probe, by halting the core and forcing one GPIO output bit at a time. While the
core is halted the timers and GPIO latches are static, so the LED holds the
forced value; each state was held until the owner reported the colour, then the
core was resumed. No flash write, no reset, no option-byte change.

| Channel | GPIO | Timer output on the same pin | Firmware writer | Observed colour |
| --- | --- | --- | --- | --- |
| 0 | `GPIOB` bit 4 | `TIM3_CH1` | `0x0800d298` -> `0x40000434` (TIM3_CCR1) | **Red** |
| 1 | `GPIOB` bit 8 | `TIM4_CH3` | `0x0800af50` -> `0x4000083c` (TIM4_CCR3) | **Green** |
| 2 | `GPIOB` bit 5 | `TIM3_CH2` | `0x08009e88` -> `0x40000438` (TIM3_CCR2) | **Blue** |

Mixed states, also observed: red + green = amber, and all three together read
light blue, so the red die is markedly dimmer than green and blue at equal
drive. This closes the "which channel is which colour" question that the static
analysis could only label as channels 0/1/2.

Two corrections follow from the observation:

- The status blink actually driven on this unit toggles **red + green together**
  (`GPIOB_ODR` alternating `0x0110` and `0x0000`, about 0.49 s per phase). That
  is amber, not the green-only `(0, 100, 0)` that pattern `0x0b` was believed to
  produce, and the dim red makes it read as green by eye. The state/pattern
  correlation in the table above therefore remains unverified, and at least that
  one entry is contradicted.
- The blink path only manages the red and green bits. Setting blue does not get
  cleared by the firmware, so a host-side test must clear it explicitly (done
  here; `GPIOB_ODR` was restored to the `0x0110`/`0x0000` blink).

The earlier blinking session measured TIM3/TIM4 clocks off and all three
compare registers zero while the GPIO latch toggled. The installed
bootloader's routine at `0x08001e88` reproduces the measured red-and-green
GPIO pattern in emulation without using those timers. The installed
application separately enables TIM3 and TIM4 during LED initialization.
The earlier measurement matches the bootloader path but did not record the
program counter needed to identify the running code. See the
[Night mode emulator](../tools/firmware/validate_night_led_hook.py).

The wireless route was measured in the same session and does not exist: sending
each of the seven previously derived mailbox-124 payloads left the GPIO pattern
completely unchanged (sampled every 20 ms before, during and after each write).

## Red PWM bench follow-up (17 November 2026)

The later DAPLink sweep sampled the GPIO input level 800 times per channel and
duty. These are fractions of samples high, not measurements of optical brightness.

| Requested duty | Red PB4 | Green PB8 | Blue PB5 |
| --- | ---: | ---: | ---: |
| 10% | 0.000 | 0.055 | 0.115 |
| 50% | 0.000 | 0.472 | 0.472 |
| 90% | 0.000 | 0.863 | 0.864 |

Green and blue responded to duty. Red stayed low in that setup, although its
on/off operation was observed separately. The attempt to switch to debug mode
`010` lost SWD with `No ACK`; its in-session restore failed. The saved session
shows that a reconnect found the core halted, then resumed it and observed the
blink. A fresh attach confirmed two installed application fingerprints, found
the core running before and after sampling, and saw the stock `0x0000`/`0x0110`
GPIO latch pattern with both LED timer clocks off. The fresh check made no
target memory writes and did not test audio, settings response, or a reset.

The [NSING N32G45x user manual, sections 7.2.5.5 and 7.4.3](https://www.nsing.com.sg/uploads/Microcontrollers/N32G455xx_V3.5.0/3-User_Manual/EN_UM_N32G45x_Series_User_Manual_V3.5.0.pdf)
explains the ambiguity: `AFIO_RMP_CFG.SW_JTAG_CFG` is write-only. The readback
`0x00000004` cannot tell us the active debug mode or whether the MCU reset. The
old test reused that raw readback to construct its pin-mux write and restore;
that can change ownership of PB4, which doubles as `NJTRST`.

The installed image already contains a narrower pin-mux choice. The app call
at `0x0800af6a` passes `0x00300100` to `0x0800a914`. Its special remap branch
clears the debug field and shifts the low `0x0100` left by 16, producing mode
`001`. The boot image contains the same call argument at `0x08000a00`. The
manual defines `001` as releasing PB4 from `NJTRST` while retaining both debug
ports. This is static evidence of the firmware's intended setup in those
routines; it does not identify the live write-only field or prove red PWM.

For the next bench test, verify an independent return to stock operation first.
Use the documented PB4-only release, explicitly manage the write-only mode,
and hold one moderate red setting for a short, fixed window. Validate the pin
waveform against the requested duty, then verify the stock blink and SWD again.
The lost-link experiment is not a reason to switch to software PWM or flash an
MCU patch. Keep the LED actuator disabled during Linux handover testing.

**Follow-up with NRST wired:** The owner connected the reset wire. At the start
of the red-only 50% hold, TIM3 remap readback matched the requested mapping and
the debugger reported that the hold had started. SWD then returned `No ACK`
while reading the red pin, before a usable duty measurement was produced.
The same session could not verify cleanup. A fresh attach found the core
halted with the TIM3 clock still on. One normal hardware NRST pulse through
DAPLink returned the core to running, with the stock `0x0000`/`0x0110` blink
and TIM3 clock off. The application fingerprints still matched. No flash,
option bytes, or factory reset commands were used. This verifies the reset
connection as a recovery route. That run did not establish red PWM or what
caused the SWD loss.

**18 November retry:** With the same NRST recovery available, the red-only test
used a lower requested SWD clock and sampled PB4 less frequently, with varied
intervals. A single 12-second hold at 75% requested duty produced 77 high
samples out of 103 (74.8%). TIM3 was observed at seven distinct count values.
SWD stayed connected and the test restored the running core, stock blink
pattern, and disabled TIM3 clock without using NRST. This confirms electrical
PWM on PB4 at one duty setting.

The owner reported flashing green when asked what they saw on the first
successful electrical run. A second run cued the owner after the hold had
started and sampled all three pins together. During the 24-second hold at 90%
requested duty, red was high in 186 of 205 samples (90.7%), and neither green
nor blue read high in any sample. The owner confirmed that the LED turned red
during this hold. The core and stock blink returned without a reset. This
confirms visible red with hardware PWM on PB4 at the 90% setting. Perceived
brightness across duty settings and control from Linux are still unverified.

An 18-second DAPLink trial then drove a red â†’ green â†’ blue â†’ red crossfade
with 161 steps and periodic compare-register readback. The stock blink
returned, and both LED timer clocks were off afterward. This verifies the
three-channel fade on the bench; it uses a temporarily halted MCU, not a
wireless command or a production actuator.

A fresh wireless check read the bench speaker's four published UPnP service
descriptors. None advertised LED, RGB or brightness controls. The existing
advanced-control connection did not return the Night Mode value, and the
stock integration's port lookup did not produce an alternate usable route.
No setting was changed. This does not establish whether Night Mode affects
the LED when the stock advanced controls are working.

## Measured result of the first wireless LED sequence (17 November 2026)

An online sequence was attempted through LUCI `:7777` (mailboxes 124/209/50) on
`192.0.2.55` and four other units, using the payload encoding previously
derived only by static correlation. The owner watched the LED throughout.

Observed, and therefore fact:

- The LED produced **only a green blink**; no red, blue, purple or amber step
  appeared at any point in the sequence.
- Sending the "restore Ready" payload (`1#1,1#2,0#3,0#4,0`) afterwards did not
  change it; the green blink continued.
- The LUCI transport itself was working. Registration and getters returned
  CRC-valid big-endian frames: name `Living Room Speaker`, firmware `15592`,
  volume `42`, source `14`.
- Mailbox `124` returns **no getter response at all**. Mailbox `209` returns its
  stored value (`btdisconnect`) and mailbox `50` returns `14`, so readback works
  for those two fields but not for 124.

Two conclusions follow, and one does not:

- The earlier seven-step table (`4#1,...`, `3#1,...` and the derived
  `libre_stats` values 5/6/7/10) was **inference, not a documented command**.
  The observation contradicts it. No wireless per-channel colour override is
  established, and the payload syntax must not be presented as working.
- Because mailbox `124` cannot be read back, a blind write cannot be confirmed
  from the host at all; any future wireless LED work needs a command with
  readback and an MCU-enforced lease.
- It does **not** disprove the three-channel PWM correlation in the table above.
  That mapping came from register writes in the installed code and is still the
  best available hypothesis; only the *host command* to select channels failed.

Side effect worth recording: driving the sequence through the TCP/23 diagnostic
dispatcher wedged that dispatcher on this unit. After the run, `192.0.2.55`
and `192.0.2.222` accept TCP connections on port 23 but never print
`CONNECTED!!` (45 s and 15 s waits), while `192.0.2.45`, `192.0.2.203` and
`192.0.2.202` still answer. Port 80 on `192.0.2.55` answers normally, so the
Linux userland is healthy. This matches the documented leak: each connection
leaves an `sh` plus a `TelnetServer`, and once enough of them accumulate the
accept path stops serving. Killing the leaked children is the documented
recovery, but it needs a working shell; otherwise a power cycle is the only
route. Both are owner decisions.

## Wireless control design and work completed

Desired path: **phone/HA -> new Linux service -> sole-owner UART bridge -> MCU
LED actuator -> PWM outputs**. DAPLink is not required for normal control once
that path exists. Reading the saved firmware and developing this path can
continue with the adapter disconnected. Static analysis cannot identify a
physical emitted colour without a schematic, component evidence or observation.

Implemented locally in [`internal/indicator`](../internal/indicator/plan.go):

- A pure status planner: starting, connecting, ready, playing and fault.
- Quiet mode, conservative brightness and explicit observed RGB mapping.
- A three-second test: channel 0, then 1, then 2, each at 20% requested drive
  for 750 ms followed by 250 ms off; return to automatic status at expiry or
  cancellation. These are channel labels until colours are observed.
- Bounds/rejection for invalid durations, brightness and colour maps.

This package is **not wired to hardware or the public API**. It introduces no
guessed MCU opcode, UART writer, GPIO write or claim of an operational LED feature.
Unit tests verify phase boundaries, cancellation/expiry, quiet behaviour,
mapping rejection and invalid-program release.

To complete the actuator: first establish whether an existing non-persistent
host command can safely override the LED selector. If none exists, implement a
small MCU extension with capability/version discovery, channel levels, sequence
identity, readback and a **short MCU-enforced lease**. Expiry restores the normal
selector; boot/safety indications take precedence. No per-frame NVM writes.
Keep refresh rate low and coalesce updates instead of flooding the event queue.
A host-side timer alone cannot recover from a Linux crash or a lost release.
The extension requires MCU validation/restore evidence before programming;
ordinary subsequent control can then be wireless.

## RAM-first trial and what remains

For the Linux rewrite, RAM-first means copying native Linux executables to a
verified tmpfs and starting temporary processes. It is not flashing MCU firmware
into RAM. The MCU image is linked to flash with absolute code/data references;
copying that `.bin` into arbitrary SRAM is not a valid relocated MCU trial.

The old `stage1_ram_test.sh` used a nonexistent `--token` flag, called simulated
API acceptance an MCU test, assumed `df /fw` proved tmpfs, and offered live
ALSA/radio actions without a measured ownership/return sequence. It was replaced
by read-only mount/platform preflight and an explicit bounded simulation via
the existing digest-pinned, unprivileged `benchlaunch` (45 seconds). `--live` now
rejects before any action. It does not claim that physical audio works.

Next sequence:

1. Run the bounded Linux-only trial through an established authenticated
   maintenance route with an independent stop/reconnect path. No stock service
   handover and no MCU setting writes for this first trial.
2. Validate the physical UART bridge/lifecycle with the installed MCU, preserve
   settings, and prove sole ownership plus return to stock services. This is
   still required; static analysis does not replace that experiment.
3. Connect new source/PCM controls and test real audio/coexistence. Preserve
   native Cast/Spotify until their own replacement/coexistence evidence exists.
4. Finish the LED transport/lease, then observe the bounded channel test and
   store the actual colour mapping. No test uses factory-reset indication code.
5. Only after physical RAM trials and matching rollback, prepare persistent
   Linux deployment. MCU changes remain a separate, narrowly scoped decision.

No speaker was contacted successfully in this analysis turn. A read-only SWD
attempt reported no adapter and performed no target reads or writes. The owner
then chose continued offline/wireless-path work. No firmware, settings, audio
output, stock service or radio state was changed.

Local validation: three Go indicator tests plus vet, three Python decoder/audit
tests, pinned-image inspection, POSIX shell syntax/help and rejection of live/
unknown options passed. ARMv7 `speakerd` and `benchlaunch` binaries were built
under ignored `build/ram-stage1-2026-11-17/`, with a manifest. These binaries have
not run on the speaker. See the [validation receipt](mcu-analysis-and-ram-prep-validation-2026-11-17.json).
