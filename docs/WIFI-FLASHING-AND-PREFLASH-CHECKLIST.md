# Historical pre-install and return-to-stock checklist

This records the earlier installation plan. The replacement stack is now
installed on the bench speaker. Follow the
[current bench status](CUTOVER-STATUS-2026-11-18.md) for replacement-stack testing.

The bench V2 has run the simulated replacement daemon from the `/fw` RAM
filesystem. That earlier trial left the stock audio and MCU interfaces in
place. See the [new cutover observations](CUTOVER-STATUS-2026-11-18.md) and
the [scope-matched recovery gates](ACCESS-AND-ROLLBACK.md).

## Reset-button behaviour

| Debounced hold | Action on release |
| --- | --- |
| Under 5 seconds | No reset or software change |
| 5 to under 10 seconds | Restart the current software |
| 10 seconds or longer | Select intact stock software and boot it |

Both actions are decided on release, so reaching five seconds cannot interrupt
a ten-second hold. Returning to stock must preserve settings and device
identity, and keep stock selected across a reboot until the operator explicitly
chooses the replacement again. It must never invoke the stock factory reset.

[`internal/recovery`](../internal/recovery/button.go) models the hold, contact
bounce, missing samples, and one action per release. It has no hardware input
or reboot/boot-selection side effects. A production reader needs a monotonic
clock and continuous samples; it must reject a press already held when the
reader starts or a hold interrupted by lost samples.

## Before enabling persistent startup

1. Identify the actual user button on the installed board and passively trace
   its press and release events. Determine whether Linux, U200 or a dedicated
   reset input owns it, and rule out a competing factory-reset path. J202
   `NRST` resets U200; the successful debugger recovery pulse does not
   establish a Linux reset button or a stock boot selector.
2. Identify a supported maintenance/startup path and a stock selection path
   independent of the replacement service. For a hung replacement kernel,
   a Linux-only button listener cannot observe a hold; recovery must have an
   independent button reader and restart/selection path. If the button cannot
   supply that, use a supported independent recovery route before deploying,
   and do not advertise the button as failed-boot recovery.
3. With the stock MCU retained and an independent return route available,
   hand over one interface at a time in RAM: obtain a real MCU reply and
   validate the audio path with actual playback, then prove exclusive release
   and return to stock. Keep stock Cast and Spotify unless their replacements
   or coexistence have been demonstrated. The existing launcher rejects
   `--live`; simulated API and process checks do not count as this gate.
4. Keep the stock image and its data intact. Prove stock boots when the
   replacement payload is missing, damaged, fails to start or stops responding.
   Also verify the ten-second gesture with the replacement failed, and verify
   settings and playback after returning. A documented, accepted image or
   supported extension with a demonstrated return path is required before
   touching startup or persistent storage.

The stock browser updater accepts vendor-supplied model-specific images.
A custom image accepted by that updater has not been demonstrated. The
`bootimgs`/`bootimgs_B` names and writable `/lsync` mount establish neither slot
selection nor a supported startup hook. Do not write these on that assumption.

The owner deferred the physical button and asked about reverting online. The
stock web landing page responded and showed a password prompt; only the
landing page was read. That confirms the web service is reachable with stock
running, not that a downgrade is offered or will remain reachable after a
failed boot. An online rollback can be the normal way back if a supported
installer leaves stock startup intact and the stock supervisor can disable the
replacement without depending on it. The failed-start test must demonstrate
that behavior before any persistent activation. A full flash that takes down
the kernel, network or management service needs an independent recovery path.

## Deliberate failure before cutover

The local suite starts the real simulated daemon, verifies its loopback API,
forcibly stops that exact process and checks for a nonzero exit and a closed
listener. Its ARM trial bundle includes a Linux lifecycle test that kills
only the verified simulated child and checks failure propagation and cleanup.
The bundle has no installer and cannot perform a hardware handover.

The live acceptance test still requires a supported maintenance route. Use
the designated bench speaker, preserve the stock startup path, and prove
stock playback and settings readback before touching service ownership. With
an independent stock recovery path available, deliberately fail only the
replacement during a temporary hardware handover. Confirm that the original
services take back exclusive ownership; verify playback, settings and
management reachability again. Socket reachability alone is not a pass.
Before retiring the stock installation, also demonstrate that a separately
retained stock recovery image or environment remains usable when the new
system cannot start.

A fresh online observation found all four published stock descriptors and
both the AirPlay and Cast listeners reachable, while the standard SSH
connection timed out. No live failure was injected and no firmware was
written. The online check therefore supplies a reachability baseline only.

## 18 November bench checkpoint

- The owner traced the LED daughterboard button to the carrier's single-row
  `J600` connector in photos #30/#32. The switch closes between contacts **2
  and 6**, counting from the end nearest the printed `J600` label. These are
  bench labels; the carrier-side destinations are still unmeasured.
- DAPLink read the running stock MCU and its configured digital inputs.
  A four-second idle capture recorded 42 samples and no transitions on the
  eleven watched inputs. The button was not pressed. This is an idle baseline,
  not proof that the switch reaches the MCU. A dedicated reset input or a
  Libre-side input would not be visible in those GPIO samples.
- In the saved block images `postbootloaderB` is all `FF` across 2 MiB. Both
  10 MiB `bootimgs` copies contain data and are bytewise different. The OOB
  ledger's spare-byte classification does not establish whether the main
  data is erased. The observed files do not prove a complete secondary boot
  chain or a working stock boot selector. No partition or setting was changed.

The installed MCU's two-key polling table at `0x08011af8` points to active-low
GPIO reads of **PC11 (U200 pin 52)** and **PC2 (U200 pin 10)**. These are the
first candidate pins to trace if the switch pair is a ground and a signal;
the static lookup does not establish that either pin is wired to J600.

Next physical check: with power and DAPLink USB removed and the button
released, check J600 contacts 2 and 6 individually against verified ground
and U200 NRST (pin 7). If one is ground and the other is not NRST, trace the
remaining contact to the two key GPIO candidates. An open direct continuity
measurement does not exclude a series component or a route into the Libre.
