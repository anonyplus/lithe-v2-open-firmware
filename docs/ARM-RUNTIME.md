# ARM execution and resource evidence

This document retains the earlier bridge checkpoint. The newer typed-engine
executable and its runtime checks are recorded separately in
`typed-control-validation-2026-11-02.json` and IMPLEMENTATION-STATUS.md.

Checkpoint: 2 November 2026. ARM instructions now execute under QEMU user-mode;
cross-compilation is no longer the only ARM evidence. Physical ARM CPU, installed
speaker kernel and board-resource compatibility remain unverified.

## Executed environment and results

- Go 1.27.3, `CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7`, trimpath builds.
- Existing trusted Debian/QEMU image pinned by digest in the validation JSON;
  qemu-arm 7.2.22, `-cpu cortex-a9`. Host kernel: Linux 6.5.13-6-pve.
  User-mode translates syscalls to that host; it does not boot 3.8.13-mrvl.
- Disposable containers: network none, read-only root/input mount, UID 65534,
  no capabilities, no-new-privileges, 96 PID/256 MiB/one CPU limits. Only trusted
  independently authored binaries were mounted, with no proprietary inputs.
- Four ARM test executables (bridge, control, legacy, HTTP API) exited zero.
- The exact simulated speakerd ELF started on loopback, served authenticated
  state/schema and initial SSE, completed 50 serial simulated commands and exited
  zero on Interrupt. `tools/runtimeprobe` also passed verified loopback TLS using
  an in-process test server. Production speakerd still uses loopback HTTP.
- VM900 was observed stopped before and after. No speaker, old lab VM, HA/MA
  container or production configuration was changed. Temporary inputs and helper
  containers were removed and their absence checked separately.

Latest run: accept-to-polled-simulated-confirmation wall times p50 22.373 ms,
p95 24.083 ms, p99 37.404 ms (nearest rank, 50 samples, configured simulated
delay 20 ms). The qemu-arm child's RSS was 31,080 KiB at startup and 39,252 KiB
after commands; lifetime user+system CPU was 565.319 ms. RSS and CPU **include
QEMU**. These describe this short harness run, not hardware budgets, real DSP
latency, an ongoing memory bound or a speaker-sized SLA.

The speakerd hash is unchanged from the preceding P1 checkpoint: the offline
bridge is deliberately not linked into it. Exact test/probe/executable/source
hashes, log hashes and results are in
[p1-bridge-runtime-validation-2026-11-02.json](p1-bridge-runtime-validation-2026-11-02.json).
Raw logs and orchestration scripts remain in this continuing chat's `work/`.

## Compatibility remains layered

| Evidence level | Result |
| --- | --- |
| Static build/ELF | Passed; ELF32/EM_ARM and no dynamic interpreter, with cgo disabled |
| ARM instructions and translated syscalls | Passed in QEMU: timers, goroutines, deadlines, sockets, TLS and process shutdown |
| Matching full-system ARM kernel | Not tested; vendor kernel/configuration was not used |
| Physical CPU/RAM, entropy/syscalls, C/glibc ABI, native playback contention | Not tested |
| Settings/source/audio effects or recoverable physical deployment | Not tested |

The [Go Linux port](https://go.dev/wiki/Linux) and
[minimum requirements](https://go.dev/wiki/MinimumRequirements), reviewed on this
date, put current ARM Linux's baseline at kernel 3.2 with required futex/epoll
support. Saved vendor-module version 3.8.13 is above that numeric baseline.
This is a screening inference only: vendor configuration, patches, entropy and
actual syscalls need execution checks. Go explicitly does not treat QEMU
user-mode as an officially supported Linux platform.

After supported authenticated G1 access and independent cleanup exist, repeat
the trusted simulated executable/harness on one exact unit without UART/audio
opens or persistence. Measure real CPU/RSS/FD/thread growth, monotonic timing,
entropy, stop/cleanup and native-playback contention. Prove the C ABI separately:
static Go does not exercise glibc 2.27 or vendor libraries. Retain G2–G4 gates.

## Reproduction

Use the pinned Go executable and shell-appropriate environment assignments:

```text
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7
go build -trimpath -o build/speakerd-bridge-linux-armv7 ./cmd/speakerd
go build -trimpath -o build/runtimeprobe-linux-armv7 ./tools/runtimeprobe
go test -c -trimpath -o build/arm-bridge.test ./internal/bridge
```

Repeat test compilation for control, legacy and httpapi. Execute each test ELF
with `qemu-arm -cpu cortex-a9` in isolated trusted Linux with time/resource bounds.
Run the probe ELF with `-emulator /usr/bin/qemu-arm` and
`-speakerd /inputs/speakerd-bridge-linux-armv7`, using read-only trusted inputs.
The probe generates a temporary bearer token without printing it. It never
contacts LAN devices or loads firmware.

## Stock MCU rehearsal in a full ARM system guest

The runtime probe now accepts `-bridge-mode stock-mcu` and checks all 50
commands for a matching reported field, stale observation and
`outcome_unknown`. The default simulated profile still verifies fresh,
confirmed readbacks. The probe checks that its child's loopback listener
closes after an interrupt or, with `-force-stop`, after a forced child
exit. It records kernel release and child RSS, peak RSS, threads and open
file descriptors at startup and after the command batch.

The [system guest receipt](arm-stock-runtime-validation-2026-11-05.json)
records the nominal profile and two stock-MCU runs, one per stop method.
The pinned Debian guest uses a single virtual Cortex-A15 CPU, 256 MiB,
loopback only and a disposable RAM filesystem. The process metrics come
from the guest's procfs. The guest uses a generic kernel and exercises
the simulated protocol path. The installed vendor kernel and unit
resources still require a separate test.

To repeat, build both static Linux ARMv7 binaries as above. Boot a private
QEMU ARM system guest with only the trusted binaries and BusyBox in its
initramfs. Mount procfs and bring up loopback. Run the probe directly
inside the guest, without `-emulator`, for these three scenarios.

```text
runtimeprobe -speakerd /bin/speakerd
runtimeprobe -speakerd /bin/speakerd -bridge-mode stock-mcu
runtimeprobe -speakerd /bin/speakerd -bridge-mode stock-mcu -force-stop
```

## Temporary simulation launcher

The Linux-only bench launcher runs the stock-MCU simulation on an ephemeral
loopback port. Run as an unprivileged user with a fresh SPEAKER_DEV_TOKEN
and a trusted static binary in immutable staging. The launcher checks the
binary's SHA-256 and executes the same open file through procfs. On interrupt
or expiry it requests shutdown, with a three-second fallback. Linux signals
the child if the launcher is killed. The creating thread stays locked through
the child's exit. See the [Linux signal semantics](https://man7.org/linux/man-pages/man2/PR_SET_PDEATHSIG.2const.html).

Build with the Linux ARMv7 environment above.

```text
go build -trimpath -o build/benchlaunch-linux-armv7 ./tools/benchlaunch
benchlaunch -speakerd /private-read-only/speakerd -sha256 <trusted-build-digest> -lifetime 45s
```

The [ARM validation receipt](bench-launcher-arm-validation-2026-11-05.json)
records the bad digest refusal, authenticated simulated startup and cleanup
after interrupt, expiry and independent forced launcher death. The test
verified both child exit and listener closure in the disposable guest.
On a bench unit, G1 still requires supported access and an independent
stop path tested under the installed kernel.
