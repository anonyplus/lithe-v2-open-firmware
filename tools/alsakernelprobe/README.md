# ARM kernel ALSA loopback lab

This probe runs the existing hardware-only PCM adapter in a disposable
QEMU ARM system guest. The guest uses the Debian ARMhf kernel and BusyBox
listed in the [validation record](../../docs/alsa-kernel-validation-2026-11-04.json).
The adapter and independent capture peer use the pinned glibc 2.27 and
libasound sysroot. The Go driver runs natively in the ARM guest.

The guest loads one snd-aloop card with one substream. Playback uses
hw:0,0 and the capture peer uses device 1 on the same virtual cable.
No host audio device, disk image, or network interface is attached.
QEMU runs with an unprivileged UID. The test uses only a private RAM
staging directory and does not start the older project VM.

## What the probe checks

- A second adapter gets an unknown availability result while the first
  owns the loopback substream. The Go engine refuses early release.
- The first adapter writes 4,096 uniquely tagged frames and a 2,048-frame
  silent tail. The independent kernel capture must contain every tagged
  frame, in order and byte-for-byte.
- The guest PCM status supplies the queued-frame delay before drain. The
  release call measures elapsed time and requires the existing drain
  and close receipt. The same process opens a fresh generation afterward.
- The probe then waits for a real kernel underrun. The next write must
  retire the adapter and leave output unknown. A fresh process can
  verify availability once that failed owner exits.

A separate PCM v2 test starts the hardware adapter at an absolute raw
clock deadline. It observes the first 352-frame acknowledgement while
ALSA is still prepared, completes the prefill, verifies the trigger and
appends a contiguous batch using fresh queue position. It checks tagged
capture and drain and rejects a 100 ms gap and a stalled short prefill.
The [live AirPlay trial](airplay/README.md) uses this same timed adapter.

The first unguarded tagged capture lost frames during its final drain
interval. The loopback driver's tail-clearing code is consistent with
that observation. The silent guard is part of the lab input and keeps
tagged data before the drain boundary. Queue delay and drain elapsed
time describe the virtual kernel device. Speaker presentation clocks,
final-sample fidelity on physical hardware and acoustic timing require
separate measurements.

## Timing fault and bounded rate-correction checks

The probe first withholds a write until the previously observed queue
must have drained. The next request must report XRUN and leave ownership
unknown. The rate test then compares:

- A twelve-second nominal schedule (`100000`) in `timed` mode, requiring
  zero dropped or inserted frames and clean release.
- A slowed `snd-aloop` cable (`100250`, ~0.25% slower) in `timed_uncorrected`
  mode, requiring boundary rejection above 12 ms without release.
- Sixteen-second runs against slowed (`100250`) and accelerated (`99750`)
  `snd-aloop` rates in bounded `timed` mode, requiring sustained playback
  and clean release within the 3,500 ppm correction bound.
- An excessive rate error (`101000`, ~1% slower) in `timed` mode, requiring
  boundary rejection above 12 ms even with bounded rate correction active.

See [the fault evidence](../../docs/alsa-xrun-drift-validation-2026-11-04.json)
and [rate-correction validation](../../docs/alsa-rate-correction-validation-2026-11-04.json).
The [ARM kernel receipt](../../docs/alsa-rate-correction-arm-validation-2026-11-05.json)
records all five rate cases and the deliberate starvation case.

## Reproduce

Build the Go probe from the project root for linux/arm, GOARM=7 and
CGO_ENABLED=0. Prepare the same locked Ubuntu sysroot inputs used by
the [ALSA ABI lab](../../docs/ALSA-PCM.md), plus the C fixture, device and
rate-control sources (`fixture.c`, `device_alsa.c`, `device_alsa.h`,
`rate_control.h`), build scripts, `testdata/capture.c` as `capture.c` and
the Go `alsakernelprobe` binary.

Run build_kernel_pcm.sh in the pinned read-only media builder with network
disabled, a private writable /tmp, and writable /adapters for the exported
guest.tar. Copy that tar to an empty private staging directory on the QEMU
host alongside init, run_guest.py, guest-inputs.json and the two exact
Debian packages. Use the guest_inputs object in the validation record as
the contents of guest-inputs.json. Run python3 run_guest.py with the staging
directory as its single argument. The launcher requires permission to drop
to UID and GID 65534 and access the host qemu-system-arm executable. Remove
the private staging directory after the run.
