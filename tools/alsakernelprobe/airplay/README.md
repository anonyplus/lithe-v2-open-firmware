# Live AirPlay 2 into the ARM ALSA loopback guest

The isolated guest runs the direct-IP AirPlay 2 PTP sender path, the ARM
glibc 2.27 receiver and timed PCM v2. An independent snd-aloop capture
process checks actual output bytes against the PCM acceptance evidence.

## Build the guest closure

Use the pinned read-only receiver media builder with network disabled, a
private writable /tmp and an output directory mounted at /adapters.
Stage the locked Shairport, NQPTP and ALSA inputs and scripts referenced
in the [ABI recipe](../../receivers/abi/README.md). Include the PCM adapter
sources, adapters/shairport/audio_native.c and testdata/capture.c as
capture.c. Run build_guest.sh in the builder to export guest.tar. The direct-IP guest uses the TinySVCmDNS backend.
AirPlay 2 discovery is a separate test.

Build tools/airplayprobe for linux/arm, GOARM=7 and CGO_ENABLED=0.

## Stage and run

In a fresh private directory on the Linux QEMU host, stage guest.tar,
airplayprobe, init, relay.py, run_guest.py and the receiver lab's
shairport-ptp.conf. Use Unix line endings for init. Include the two pinned
Debian packages and guest-inputs.json from the [networkless probe](../README.md),
send_ptp.py, ptp_lab.py and the executable pinned x86-64 cliairplay
binary from the [PTP recipe](../../receivers/media/PTP-LAB.md).
The runner places the sender's files in the same private stage.

Run python3 run_guest.py with the staging directory. The optional second
argument selects natural (default), managed, crash, group or group-dynamic. Managed and
crash cut a live timed stream and require drain and release. Crash first
requires unknown ownership, refusal of a foreign lease and recovery of
the retained owner. Natural stop requires a complete capture match.
Interrupted capture permits zero replacement only within the last 512
frames and reports those frames separately.

The host needs QEMU system ARM, TAP and the ability to create isolated
namespaces and drop QEMU and the sender to UID and GID 65534. The namespace
allows the PTP sender to open UDP 319/320 as that user. The guest uses an
explicit mDNS multicast route on its test interface. The relay gates
START on the sender timeline and advancing NQPTP records. There is no
uplink, disk image or host audio device. Keep the serial and sender logs
private and remove the staging directory after the run.

## Two guests on one PTP timeline

Add relay_group.py, send_ptp_group.py and shairport-ptp-peer.conf to the
stage and select group. Two ARM kernels with separate RAW clock epochs
use a private bridge with two TAP ports. The shared sender daemon uses
private shared memory. Both streams must acknowledge the same start
after each NQPTP reader observes the sender timeline. Group mode requests
150 ms of receiver lead within the existing ALSA ring.

Each capture process estimates the time of the first sample of three
content markers from the ALSA capture timestamp and unread frame count.
The Go probe maps these local times to the shared timeline using matched
SMI 11 offset samples. The relay requires both full digests, marker frame
spacing and output release before reporting skew. The estimates depend
on virtual driver position updates and PTP offsets.

Group mode also captures bounded timing records for the receiver callback,
Go acknowledgement and ALSA fault. Run python3 measure_callback_gap.py
with a private guest serial log to correlate an underrun and its callback
by deadline on the guest RAW clock. It reports null when the log contains
no timed ALSA underrun. The probe reserves capture storage at startup to
keep allocation and buffer growth off the timed acknowledgement path.

## Join and leave during playback

Use the same two-guest inputs and select `group-dynamic`. After the primary
sender reports playback, the second sender opens its session and requests a
start four seconds after the primary's scheduled start. It plays the
corresponding section of the same synthetic audio and disconnects at EOF
while the primary continues. The relay checks playback and EOF order, both
full captures and release receipts, and skew at three overlap markers.

The shared-clock capture tests use `timed_uncorrected` so the capture can be
checked byte-for-byte against the accepted PCM. The 12 ms timing fence
still applies. The [networkless rate probe](../README.md) separately
exercises frame insertion and removal under injected clock drift.
