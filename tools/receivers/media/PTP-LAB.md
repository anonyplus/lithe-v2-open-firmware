
# Native AirPlay 2 and PTP lab

This lab uses the Music Assistant project's standalone cliairplay v0.5.9
Linux x86-64 sender with native AirPlay 2, realtime audio and PTP explicitly
selected. Its digest is pinned in [send_ptp.py](send_ptp.py).
The [upstream release](https://github.com/music-assistant/airplay-cli/releases/tag/v0.5.9)
publishes the executable. Keep it outside Git.

The driver uses a disposable Docker bridge in internal, isolated gateway
mode. The sender and receiver have different network namespaces because
both bind UDP 319 and 320. They accept only their fixed 192.0.2.0/29 lab
addresses and verify routes before running. The bridge has no host address
or published ports. Processes run as UID 101 with all capabilities dropped
and a read-only root. See [Docker's isolated mode documentation](https://docs.docker.com/engine/network/port-publishing/#gateway-modes).

## Reproduction

Use the [pinned media image and preparation steps](../abi/README.md). Build the
current ARMv7 airplayprobe, then prepare one private Docker-host directory
containing that executable, the cliairplay release executable named cliairplay,
fixture.c, probe_media.py, ptp_lab.py, send_ptp.py and both PTP configuration
files. Preserve execute permission on both binaries. The legacy run also
needs both ABI build recipes, both audit scripts and their locked inputs.

Run the [two-container driver](run_ptp_lab.py) on that Docker host with
the input directory, image ID, three unique resource names and the build mode.
For example:

```sh
python3 run_ptp_lab.py "$inputs" \
  sha256:1308d1f3f90bb996e3d6c1506b1b84b58ecc97e29110e3574a639a7a375710ea \
  speaker-ptp-test-net speaker-ptp-test-receiver speaker-ptp-test-sender legacy
```

Use legacy-scheduled in the final argument to measure the
[scheduled PCM v2 path](../../../docs/SCHEDULED-PCM.md).

The driver writes raw sender and receiver logs to the private input
directory. Those logs may contain ephemeral pairing details. Only
sanitized status and hashes belong in the project evidence.

## Timing evidence

The sender's readiness heuristic expects delay exchanges. In the first
trial it reported a stall after encrypted setup while the receiver's NQPTP
SMI records advanced. The lab now reads matching primary and secondary
SMI 11 records and gates START on three advancing records for the sender's
actual advertised timeline. The driver relays that one checked identity
using Docker exec. It does not change the sender, receiver or PTP packets.
The sender still reports its own readiness result separately.

The sender submits deterministic PCM, waits for the explicit start
acknowledgement and sends DISCONNECT after its EOF event. The receiver
must independently observe timed decoded frames, the synthetic sample
pattern, a matching Go/C PCM receipt, release and responsive RTSP.
The SMI record and acknowledged start establish the protocol path in the
lab. Acoustic latency, scheduled hardware output, Apple senders and group
drift each require separate measurements.

Use legacy-alsa to route one native PTP stream through the untimed
[ALSA file PCM](../../../docs/ALSA-PCM.md). Include the ALSA build script,
adapter sources and locked packages with the usual ABI inputs.

## Timed receiver startup

Use legacy-priming to run one PTP receiver with the opt-in startup silence
policy and scheduled null output. The pinned Shairport player sends untimed
lead-in silence, possibly with dither. The peer accepts up to two seconds of
S16LE samples in the range [-1, +1] before the first timed block and counts
those frames only on the receiver wire. PCM receives the timed blocks with
their original RAW clock deadlines. An unexpected untimed block closes the
stream and the controller fences active ownership. The other lab modes
continue forwarding untimed blocks through their existing paths.

The pinned NQPTP daemon allocates the named SMI on the first client message.
The lab sends Shairport's startup probe over loopback and waits for SMI 11
before launching the receiver. This prevents a race with initial version
publication. The live run and separate guest TAP pilot are recorded in
[the validation record](../../../docs/airplay2-startup-silence-validation-2026-11-04.json).

## Two receivers on one sender clock

Use legacy-group for the target-ABI receiver pair, or modern-group for a quick
run with the modern receiver build. Prepare the same input directory, plus
send_ptp_group.py, avahi-ptp-peer.conf and shairport-ptp-peer.conf.
The driver adds the second receiver at 192.0.2.4 with a distinct lab identity.
The sender at 192.0.2.3 runs one upstream PTP daemon and one stream per receiver.
Both streams must report attachment to the daemon. The driver checks both
NQPTP receivers are following that timeline and releases one scheduled start
only after both senders report buffered audio.

Run python3 measure_ptp_group.py "$inputs" after teardown. It requires both
native encrypted streams to acknowledge the same requested start. It then
compares three unique sample markers injected into the same synthetic track
for each stream. Each marker repeats an exact stereo pair for eight frames.
The C null sink records the first of at least four matching timed frames,
including matches that span timed batches. The measurement compares the local
deadline plus the sample offset, and the observed batch clock plus that offset.
Both sinks share the Docker host's raw monotonic clock.

A positive skew means the peer receiver was later than the first receiver.
The difference between first and last measured skew describes this short run.
The measurement is software timing of tagged content inside null-sink
batches. Independent physical clocks, acoustic output, changing group
membership and longer drift tests remain separate acceptance checks.
