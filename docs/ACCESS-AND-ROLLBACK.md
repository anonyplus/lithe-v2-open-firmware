# Supported access and matching return route

9 November2026 correction: later private installed partition/file acquisition
and root command dispatch are documented, but not a complete physical NAND
image or tested restoration. The mtd10 integrity discrepancy was repaired from
its original hash-matching sink file; short rootfs, cenv holes, partial localstorage/OOB and
MCU readback gaps remain. The old diagnostic dispatcher is neither supported
authenticated maintenance nor independent rescue. Two boot regions do not
prove automatic rollback. Use the [corrected gates](FULL-STACK-REWRITE-AND-FALLBACK-PLAN.md)
and [remediation evidence](REVIEW-REMEDIATION-2026-11-09.md); no G1–G4 gate is
passed merely by acquisition or architecture claims below.

Research checkpoint: 2 November 2026. No speaker contact, firmware upload,
vendor contact or agreement acceptance occurred. Existing physical control faults
remain unresolved. These findings do not enable a physical backend.

## Current public support evidence

| Route | Supported scope in the reviewed source | Missing for this project |
| --- | --- | --- |
| Restricted JSON API | Lithe offers app-equivalent integration functions after intended-use review and an NDA | No authenticated execution, process supervision, backup, UART ownership transfer or MCU recovery contract is supplied by that article |
| V2 browser logs | Lithe documents `download_logs.asp` for Wi-Fi V2, distinct from the V3 Generate Log flow | Logs are diagnostic data, not privileged maintenance or a return route; no new logs were requested |
| V2 manual update | Lithe documents browser upload of a support-supplied, model-specific image | No downgrade guarantee, configuration/identity preservation proof, full installed backup or failed-boot/MCU restore is documented there |

Sources, reviewed on the checkpoint date:

- [Lithe API access](https://support.litheaudio.com/portal/en/kb/articles/do-you-have-an-api-to-connect-to-the-wifi-speakers).
- [Model-specific log collection](https://support.litheaudio.com/portal/en/kb/articles/how-to-get-logs-from-your-lithe-audio-wi-fi-speakers-29-10-2026-2).
- [V2/Pro/Subwoofer manual update](https://support.litheaudio.com/portal/en/kb/articles/how-to-update-a-wi-fi-v2-pro-and-subwoofer).

Inference bounded to these pages: they do not establish supported authenticated
speaker-side code execution or a rollback matched to our proposed changes. An API
being available does not establish SSH/service access. No port scans, guessed
service commands or excluded debug-shell access were substituted for that gap.

## Existing offline recovery evidence

Re-read original `BUILD-AND-RECOVERY.md` and `FIRST-BOOT-RECOVERY.md` in the
original reverse-engineering project. The downloaded update is not a full
installed NAND backup: installed Cast, per-device environments/calibration,
bootloaders and MCU bootloader remain absent or unverified. The empty rootfs
recovery image and absent referenced burner in the saved recovery archive do
not support a complete restore claim. Two boot-named slots do not prove fallback.
Retain the static firstboot copy/status concerns as bounded findings, not a new
physical diagnosis. A successful private-file restore is only a file restore.

## Scope-matched gates and precise outstanding inputs

| Proposed change | Required access and return evidence | Current result |
| --- | --- | --- |
| G1 temporary Go process, no persistence or device opens | Supported authenticated login/launcher, exact unit/build, private temporary directory, independent stop/cleanup and reconnection after an intentional process failure | No supported speaker execution channel established; server SSH is separate |
| G2 sole UART/service owner | G1 plus exact original services/dependencies/config backups; reversible ownership transfer; independent original-service restore and measured settings/playback checks | No physical transfer or restore demonstrated |
| G3 kernel/rootfs/storage | Exact board/build, installed partition backup, geometry/OOB/ECC/bad-block handling and tested boot restoration | Generic update and VM/file restore are insufficient |
| G4 MCU/boot firmware | Exact chip/bootloader, protected NVM/identity, programmer or supported loader and verified restore | Neither inferred MCU model nor host-image update passes this gate |

The [existing unsent request](../../../Research/2026-10-29/Vendor-recovery-and-API-request-draft.md)
remains in Home Infrastructure/Research.
It already asks for non-destructive control recovery and native development access.
Before any eventual owner-authorized contact, add these specific questions:

1. Which authenticated, revocable V2 service/development launcher is supported
   for these exact host/MCU builds? Can it stop a temporary process independently
   if that process hangs, without changing boot configuration or native playback?
2. Which original service owns UART, who else uses it, and what supported
   stop/start sequence restores its settings and receiver dependencies?
3. Which exact signed recovery package and procedure restore each proposed
   scope while preserving Wi-Fi, calibration and individual Cast identity?
   Is downgrade permitted and what remains recoverable after a failed boot?
4. Is there a documented queue barrier or echoed transaction identifier for
   settings? If not, which logical observations can legitimately confirm a command?

No message is sent by this work and no confidential material is accepted.
Continue trusted local development while these external inputs remain missing.

The [8 November manufacturer HA review](UPSTREAM-HA-CONTROL-REVIEW-2026-11-08.md)
maps the normal control paths and model capabilities. Its existing TCP4444
connection-only check timed out without initializing a listener. Settings
API access and UART boot output remain distinct from supported execution.
G1's temporary Linux process does not require a complete settings/schematic
map; UART ownership and hardware behavior become separate G2 prerequisites.

## Read-only V2 unit check on 5 November 2026

An identity-gated LAN check of Living Room 01 confirmed the cached host base
`15592`, AirPlay source version `366.0` and installed Cast-reported build
`1.52.272222`. The web server's published stylesheet matched the verified
archived `15482` asset byte-for-byte. This match identifies one static asset.
The comparison still needs the unit's executable hashes and a matched build
image. The served diagnostic file was the October 29 snapshot, with 22
logged mailbox-112 writes and no UART-read records in that file. Current
MCU response behavior remains unmeasured by this check.

Offline review of the archived ASP and ARM library distinguished three
routes. Reading the published text file returns the existing snapshot.
Opening the ASP invokes a handler that removes the prior diagnostic file
and generates a local replacement. The separate upload action can call
the cloud uploader. Only the existing file was read. See the
[validation receipt](v2-read-only-access-validation-2026-11-05.json).

The next useful acquisition is the exact 15592 service build or read-only
hashes of its tunnel and LUCI binaries, plus a supported temporary launcher
and independently verified stop path for G1. A full installed backup,
including the Cast application and per-unit boot and calibration state,
remains a separate request for broader changes.

The same unit also served its published UPnP/DLNA renderer description
and all four service descriptions on TCP 38400. RenderingControl,
AVTransport, ConnectionManager and Tencent QPlay matched the archived
15482 service types and action names. The raw XML bytes differed.
This gives a renderer discovery baseline for coexistence checks.
The published QPlay action names describe renderer functions. Supported
maintenance access remains open. Only description GETs were used.
See the [renderer validation receipt](v2-renderer-read-only-validation-2026-11-05.json).

## Console path recovered from the supplied 15482 update

The attached 42,028,667-byte image matches the archived carrier by SHA-256.
The target previously reported host base 15592, so this identifies behavior
in the supplied 15482 image. The installed target must be checked separately.

| Candidate | What the carrier establishes | What would make it usable |
| --- | --- | --- |
| USB host serial console | The normal boot stanza starts a root `mksh` service. Its console helper checks for `/dev/ttyUSB0`, waits while uptime is below 16 seconds if it is missing, then uses the configured console, initially `/dev/console`. A failed open falls back to `/dev/null`. The helper maps the chosen device to the shell's standard streams. | Verify the exact installed board exposes a serviceable USB host connection, supports a USB serial adapter and starts the same console path. Access and independent stop still need validation. |
| SoC UART console | The carrier names `ttyGS0` and `ttyS0` in its boot arguments. The stock LUCI initializer opens `/dev/ttyS1` and `/dev/ttyS0` in that order. Its MCU-facing writer uses the second descriptor, and the updater also uses `ttyS0` for MCU programming. | Treat the shared-UART possibility as a reason to begin with passive observation on verified hardware. Determine the actual mux, pinout and electrical level before attaching anything. |
| USB device/gadget | Startup config selects `adb,tnl`; the ACM line is commented out. The supplied rootfs declares a disabled ADB service and lacks its declared executable. Related Linux 3.8.13 source has the Android gadget framework, but its inspected gadget driver has no `tnl` function entry. | Establish exact Lithe kernel/configuration and board USB wiring before classifying the actual device interface. |
| Network SSH | Dropbear server code is present in the multi-call binary. The disabled init SSH service names a separate missing executable, and this archive has no active SSH launcher in the inspected startup scripts. The previous live TCP22 check refused the connection. | Obtain a supported authenticated launcher or confirmed installed override. |

The [Libre LS9 evaluation-board guide](https://manuals.plus/m/9f412a8a75177f76a92aaeca7c0763e9dae7bb0c49990c0b66a7267a55eea5a1)
describes USB null-modem and UART terminal paths for the evaluation board.
The [Lithe V2 installation manual](https://www.litheaudio.com/user/products/Manuals/Lithe%20Audio/Lithe%20Audio%20Wifi%20V2%20Speaker%20Manual_LWF1V2IBGBA.pdf)
does not identify a user-accessible service USB port. The related kernel source
has one defconfig with USB serial built in and another with it disabled, so
the selected driver's presence cannot be inferred for Living Room 01.

The read-only [console inspector](../tools/firmware/inspect_v2_console.py)
verifies the carrier and three component digests and resolves the ELF device
references. Its [receipt](v2-console-path-validation-2026-11-05.json) also
records the independent Thumb and recovery-archive checks. This pass inspected
files only. Start with exact board identification and a connector/pinout
check. An eventual attended bench test should first observe the verified
console or serial line with a receive-only connection.

## What happens to the console on an MCU-equipped unit

The archived LUCI initialization path adds a second gate. When the stored
`hostpresent` value is ASCII `1`, LUCI checks for `/dev/ttyUSB0`. If the check
fails it requests that init stop the console service, then initializes the MCU
UART. The startup files inspected contain one active console start in the
normal boot stanza. They contain no console restart trigger for USB hotplug.
Living Room 01 previously reported stored `hostpresent=1`. On the archived
build, connecting an adapter after startup would therefore not by itself
bring up the stopped shell. The installed 15592 startup behavior remains open.

### Installed root filesystem follow-up (18 November 2026)

The saved installed SquashFS was checked against its per-file hash inventory.
Unlike the archived 15482 carrier, it includes the binary for the disabled
ADB service. The inspected default properties and ADB binary did not establish
authenticated debugging. The SSH service is disabled and its declared
executable is absent from this filesystem. The inspected sources do not
establish a usable authenticated launcher.

The installed console stanza starts a shell, not a documented credential
prompt. The browser's upgrade page contains a file upload, but no explicit
rollback option was found in that page. The bundled recovery image is zero
bytes and no recovery executable was found at either conventional path
checked. Those are bounded observations on the saved filesystem; they do not
rule out a separate boot-ROM or vendor-service recovery procedure.

A follow-up verified the stock management, diagnostic settings, manual
update, OTA, and update confirmation pages against the saved file hashes.
The diagnostic settings page refers to Telnet/ADB and showed no key
enrollment or debugger authentication interface. The manual update page
mentions factory reset; that is not an old-image selector. None of these
pages showed an explicit firmware rollback control. This was offline
inspection only; no diagnostic service or firmware action was enabled.

No debug transport was connected, enabled or modified in this check. The next
positive evidence would be an authenticated service mode or an independently
bootable stock recovery medium matched to this board. The existing B3 boot
capture can help identify such a route but does not itself provide one.

### Pre-kernel capture and a reversible bench alternative

Two saved B3 captures contain roughly 8 KiB of output before the Linux
banner. Both contain USB-boot checks, NAND initialization, partition records
and an image-verification message. The same loader version stamp appears in
both captures: `202305021544`. Neither recording shows USB storage booting,
a documented boot menu, a recovery-media handoff or an authenticated prompt.
The USB checks are a board-specific recovery lead, not proof that a generic
USB image can be used. The public V2 manual and the public LS9AD module
reference do not document a recovery procedure for this carrier and loader.

Lithe's [failed-update guide for V2, Pro and subwoofers](https://support.litheaudio.com/portal/en/kb/articles/updating-wi-fi-v2-pro-and-subwoofer-firmware-checks-and-escalation)
requires the exact retail variant and a matching file from Support. It
explicitly excludes the older V1 LED/reset procedure and leaves disassembly and
programmer recovery out of scope. Libre's [development resources](https://www.librewireless.com/development.html)
describe design files and application notes available through its customer
portal; the public development page did not identify an LS9AD recovery kit.

Exact scope for a service request: carrier `LWF1 Pro Main VM1_1`, Libre module
`LS9AD-AC11DBT-GV`, installed host firmware last observed as `15592`, loader
stamp `202305021544`. Confirm the retail SKU from the product label. Request
an official recovery image, a procedure that works when the normal web
interface is down, and whether recovery preserves settings and device
identity. Separately request whether the supported service mode can start a
temporary ARMv7 program without changing the installed image. No ticket was
submitted.

If the priority is to test replacement network playback before installer
access is available, the [V2 installation manual](https://www.litheaudio.com/user/products/Manuals/Lithe%20Audio/Lithe%20Audio%20Wifi%20V2%20Speaker%20Manual_LWF1V2IBGBA.pdf)
does document an auto-detecting analog RCA line input. Run the replacement
receiver on a separate maintained Linux host, feeding its line-level DAC
output into the speaker's RCA input. Keep native playback available and
verify that stock takes over after the external receiver stops. This can
validate playback through the speaker and a reversible audio handback. It
does not replace the internal Linux firmware, exercise the MCU protocol, or
establish on-device boot recovery. Neither route was run on the speaker in
this review.

### Board evidence and first physical discriminator

The 6 November 2026 teardown photos identify Living Room 01's carrier as
`LWF1 Pro Main VM1_1` with a Libre `LS9AD-AC11DBT-GV` module marked
`MH-030.030`. The owner subsequently identified U200 as N32G455REL7.
After correcting a faulty meter probe, J202 SWCLK to U200 lead 49 and
SWDIO to lead 46 each measured 0.33 Ω. Ground continuity was also reported.
The nearby three-way is labelled SCL/GND/SDA. The owner's later measurements
locate B2 through 33 Ω to MCU lead 16 and B3 through 33 Ω to lead 17, with
no B2-to-B3 continuity reported. These tap labels are tied to physical
landmarks in the board map. On 8 November the owner measured 3.3 V on the
labelled J202 reference and B2/B3. The first receive-only B2 capture at
115200 8N1 recorded 57 bytes over 300.086 seconds, including one complete
zero-CRC mailbox-9 host-presence-shaped envelope and 46 unclassified bytes.
No complete mailbox-112 frame was observed on B2. That direction alone
does not establish request presence, settings-response behavior or fault cause.
The receiver made no serial writes and closed at the duration limit. Raw
data stays private; see the [capture receipt](v2-physical-uart-b2-validation-2026-11-08.json).
The subsequent B3 capture recorded 52,036 bytes over 300.121 seconds with
no serial writes: Linux boot output followed by 15 CRC-matched stock outer
frames, including three status-2 frames retained as unclassified after an
offline analyzer correction. The boot log reports kernel `3.8.13-mrvl` and lists ttyS0 at 115200
among its consoles. A console-start message is present, but interactive
input, authentication and supported code execution remain unverified.
No complete mailbox-112 frame appeared. The mailbox-9 status-1 frame in
B3 cannot be matched to B2's frame from a separate startup. See the
[B3 capture receipt](v2-physical-uart-b3-validation-2026-11-08.json).
Debug permissions and non-erasing readback remain open. G1 is not passed.
A later app-navigation capture contains 20 CRC-matched frames but no
mailbox-112 frame. The owner's displayed EQ values and changing AUX/BT
switches are UI observations, not verified MCU state. The owner-authorized
network trial then read volume 42, requested 41 once and restored 42 once,
with matching LUCI readbacks and four correlated mailbox-64 UART envelopes.
The existing advanced-control TCP50007 connection timed out; no EQ setter
or listener reconfiguration was sent. No new execution or rollback gate is
passed. See [navigation](v2-physical-uart-app-navigation-validation-2026-11-08.json)
and [network control](v2-physical-network-control-validation-2026-11-08.json).
See the [photo-based schematic and trace worksheet](LWF1V2-VM1_1-BOARD-MAP.md).

Libre's LWF1V2 certification letter associates the product with its LS9
module test data. The related LS9 and LS9AD module datasheets give J1 nets
to trace on a photographed board. The LS9 table assigns the MCU UART to
pins 43/45 for revision 1.1 and 49/51 for revision 1.2. The preliminary LS9AD
table labels 43/45 for host MCU or debug use, while its revision 2.0 note
mentions both pairs. The LS9AD table places USB VBUS, D+, D− and ID at module
J1 pins 17, 21, 23 and 67 respectively. These are module connector references.
The Lithe carrier header, signal levels, routing and module revision still
need identification before an electrical connection.

- [Libre's LWF1V2 certification letter](https://fcc.report/FCC-ID/2aqoblwf1v2/5775793.pdf)
- [LS9 datasheet, pages 14–15](https://fccid.io/2ADBM-LS9AC11DBT/User-Manual/User-manual-3586750.pdf)
- [LS9AD datasheet, pages 15–16](https://fccid.io/2ADBM-LS9ADAC11DBT/User-Manual/User-manual-3586969.pdf)

The LWF1V2 carrier views in exhibit 5775762 are embedded at 932 × 699
pixels. The yellow connector and unpopulated holes are visible. Their
pin labels and routing remain unreadable. Libre's separate exhibit
3586980 contains 1155 × 866 close-ups of the LS9AD daughterboard. Pages 2
and 8–9 show the Marvell 88DE3006-BTK2 and 88W8887-NAA2 and two different
NAND parts under the LS9AD-AC11DBT-GV marking. The installed carrier pinout
and NAND geometry still need verification. [Lithe carrier photos](https://fccid.io/2AQOB-LWF1V2/Internal-Photos/Internal-Photos-5775762.pdf) ·
[Libre module photos](https://fccid.io/2ADBM-LS9ADAC11DBT/Internal-Photos/internal-photos-3586980.pdf) ·
[Marvell SoC identification](https://origin.kernel.org/doc/html/latest/arch/arm/marvell.html#berlin-family-multimedia-solutions)

| NAND shown in the Libre exhibit | Main data capacity | Page data + spare | Erase block data |
| --- | --- | --- | --- |
| TC58NVG1S3HTA00 | 256 MiB | 2048 + 128 bytes | 128 KiB |
| TC58NVG2S0HTA00 | 512 MiB | 4096 + 256 bytes | 256 KiB |

The larger part's capacity is consistent with the historical Kitchen
partition total. The geometry and actual part for an installed unit
still need confirmation before acquiring or restoring a raw image.
[Kioxia 256 MiB datasheet](https://americas.kioxia.com/content/dam/kioxia/newidr/productinfo/datasheet/202502/DST_TC58NVG1S3HTA00-TDE_EN_31442.pdf) ·
[Kioxia 512 MiB datasheet](https://www.kioxia.com/content/dam/kioxia/newidr/productinfo/datasheet/202502/DST_TC58NVG2S0HTA00-TDE_EN_31488.pdf)

The photographed SoC is the BG2CDP. Its use in other products gives
a source comparison for USB and RAM boot. The Chromecast tool removes
a 256-byte prefix to expose an Android image. The pinned Lithe 15482
bootimgs region (SHA-256 51577e10641bc1402a66cb54c85a46aa56d2100bed415c064eee83338c3b6ad4)
contains no ANDROID! magic, including at offset 0x100. This rules out that
simple strip-and-parse path for the supplied carrier. The installed
Lithe bootloader and the availability of USB or RAM boot remain unknown.
[Chromecast image tool source](https://github.com/tchebb/chromecast-tools/blob/master/cc-strip-bootimg) ·
[Independent Invoke RAM-boot project](https://github.com/Aristoddle/hk-invoke-opensource-speaker)

For an already-running unit, prioritize passive, two-direction observation
of the verified MCU UART. Seeing a reply electrically when LUCI records none
would direct the investigation toward the Linux receive path. Seeing an
outgoing request with no electrical reply would direct it toward the MCU
or the link. A physical capture should retain the two directions separately.

The archived MCU application's retained emulation trace adds a discriminator
for that capture. All ten decoded mailbox-112 settings replies had a zero
outer CRC field, and all ten differ from the CRC-16/XMODEM value used in the
strict simulated bridge. Record zero-CRC replies as observations during
offline analysis. Physical framing and a native receive policy still require
direction-specific verification. See the
[bench evidence receipt](v2-console-bench-validation-2026-11-05.json).

## Deeper MCU and boot recovery evidence

The certification sample's radio module is identified as Libre
LS9AD-AC11DBT-GV. The companion MCU flash code in the 15482 archive
matches the Nations N32G45x driver. The unit's exact MCU marking and
protection state remain open. Keep the pre-application flash region,
the full settings erase page and option state in the rollback scope.
See [MCU identification and recovery](MCU-FLASH-RECOVERY.md).

## V2 supply-chain leads

- **Brand and filing.** The LWF1V2 compliance report names Lithe Audio Ltd
  as the applicant and manufacturer and Bureau Veritas Shanghai as the
  test laboratory. Libre separately authorized use of its LS9 module
  certification data. These establish the roles in the filing. They leave
  the final assembly site open. [FCC test report](https://manuals.plus/m/12e2a3fc7fdb7d4fbc87f11cd690a843af68e9a3c95ad6458e5ced61455ab728.pdf) · [Libre authorization](https://fcc.report/FCC-ID/2aqoblwf1v2/5775793.pdf)
- **Design and manufacture.** Co-founder Amit Ravat described design in
  Surrey and manufacturing in Asia, without naming a factory.
  [Co-founder interview](https://kbbfocus.com/news/5798-interview-invisible-tech-is-the-kbb-designers-secret-weapon-says-amit-ravat)
- **China shipment lead.** A public trade-data preview lists the 06601
  V2 IP44 speaker on shipments from China to India with BIS number
  `R-41231320`. The exporter is hidden on those rows. The aggregate
  supplier list names Anam Electronics, and Anam identifies its Hong Kong
  operation as trading, Dongguan as R&D and Vietnam as audio production.
  The assembly contractor for 06601 and the installed room unit remains
  unverified. The public BIS search form was located, but the registration
  record could not be retrieved in this pass. [Shipment preview](https://www.eximpedia.app/companies/lithe-audio-limited/16157020) · [Anam sites](https://www.aname.co.kr/eng/cate05/page01.php) · [BIS registry](https://crsbis.in/BIS/publicdashAction.do)

## Receive-only bench intake

### What each physical interface can establish

| Interface | First useful result | Evidence still required |
| --- | --- | --- |
| Libre module console UART, if present and enabled | Passive boot text could reveal bootloader and kernel versions, board identifiers, flash geometry and partition names. Availability depends on what the installed build prints. | A supported login or maintenance command path is a separate result. An authenticated shell with sufficient privileges can inventory drivers, mounts and services and read exposed partitions. Exact backup scope and recovery still need separate proof. |
| Libre ↔ U200 MCU traffic | A passive capture can distinguish requests present on the wire, response-shaped frames, noise, and periods without observed activity. | It cannot by itself confirm a matched response, root cause, or physical change in the DSP or amplifier. |
| J202 SWD on the carrier | A possible route to identify U200 and read MCU regions if debug policy allows. | U200 identity, continuity and an approved non-erasing debug session. Any MCU readback has its own scope and does not include the Libre module's flash. |

An installed image, per-unit factory data, boot and recovery partitions,
MCU flash, and inaccessible or hardware-bound credentials are different
acquisition scopes. Keep an inventory of which ranges were actually read
before treating a snapshot as a backup. Even a privileged Linux login
does not establish that the hardware can boot from that backup. See the
[board map](LWF1V2-VM1_1-BOARD-MAP.md), the
[Linux serial console documentation](https://cdn.kernel.org/doc/html/latest/admin-guide/serial-console.html)
and the [Arm SWD reference](https://developer.arm.com/Tools%20and%20Software/DSTREAM-ST).

### Capture sequence

1. Record the rear model label, carrier PCB marking and radio module
   revision on the exact unit. Use the Libre J1 references only after
   matching the installed module. Confirm the routed nets, ground and
   signal levels before connecting a receiver.
2. On the identified serial link, retain synchronized host-to-MCU and
   MCU-to-host captures separately. Start with passive traffic. Record
   capture duration, UART settings and whether the analyzer saw traffic
   in each direction. Keep the raw files outside Git.
3. Export each direction as UART payload bytes and run the offline
   summarizer. It accepts saved regular files and emits only counts.
   Compare mailbox 112 across directions and inspect gaps or truncation.
   The `mailbox_112_shapes` counts distinguish CRC-matched getter-shaped
   envelopes from zero-CRC envelopes shaped like archived MCU readbacks.
   These are structural observations. Preserve analyzer timestamps privately
   for timing comparison. An empty count means the signature was not
   observed in those bytes.

```powershell
python tools/firmware/inspect_uart_capture.py --host-to-mcu host-to-mcu.bin --mcu-to-host mcu-to-host.bin
```

On the retained archived-MCU emulation byte export, the summarizer counted
32 mailbox-112 envelopes with zero CRC and consumed the full stream.
The separate stock rehearsal covers the nine allowlisted settings represented
in the ten saved bulk-report frames. The second balance getter
remains outside this profile. Physical evidence still depends on the board
identification and receive-only capture above. See the
[validation receipt](stock-mcu-rehearsal-validation-2026-11-05.json).
