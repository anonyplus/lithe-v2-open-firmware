# Living Room 01 carrier board reconstruction

Photo survey from 6 November 2026. The carrier reads `LWF1 Pro Main VM1_1`.
The daughterboard sticker reads `Libre LS9AD-AC11DBT-GV`, `MH-030.030` and
`01 2024`. Its Wi-Fi identifier matches the saved Living Room 01 unit.
The module marking does not establish a mapping to Libre's J1 pinout
revisions or identify the installed NAND. The PCB legend identifies this
carrier. The retail model is recorded separately.

![Photo-based carrier board block schematic](lwf1v2-vm1_1-block-schematic.svg)

This is a functional block worksheet, not a complete schematic. The original
photo diagram's links are hypotheses unless separately corroborated by the
later measurements/captures below. Selected ground, SWD and UART routes are
now owner-measured; hidden copper and the complete audio/load path remain open.
Use [measured bench connections](VERIFIED-BENCH-CONNECTIONS.md) for current
routes. The loudspeaker drivers were outside the photo set.

## Photo index and inventory

The8 November read-only review of the saved physical B3 boot log adds
software-reported storage geometry: Toshiba-labelled512MiB8-bit NAND,
manufacturer0x98/chip0xdc,4096-byte pages,128-byte OOB,262144-byte eraseblocks
and bootloader ECC value48. The17 logged partitions cover the512MiB main
space contiguously. Exact NAND marking/package and ECC layout remain unknown;
this is not a flash dump. See [acquisition findings](FULL-DEVICE-ACQUISITION.md)
and the linked metadata receipt before selecting a programmer.

Photo numbers use the 48-image attachment order. Filenames below omit the
common `WhatsApp Image 2026-11-06 at ` prefix and `.jpeg` extension.
Originals are in the owner's Pictures folder. The label photo contains
per-unit identifiers and stays private.

| Area | Observation | Best photos |
| --- | --- | --- |
| Carrier overview | Component side shows the barrel jack, RCA jacks, right speaker posts, output passives, Libre assembly on standoffs and a ribbon harness with unresolved pinout. | #1 `11.01.40 PM (1)`, #2 `11.01.40 PM` |
| Carrier ID and controller | `LWF1 Pro Main VM1_1`, populated U200 with 64 leads, adjacent Y200 and J202. The owner subsequently read `N32G455` and `REL7` on U200 on 7 November 2026, matching Nations N32G455REL7 LQFP64. | #20 `11.01.47 PM`, #22 `11.01.48 PM`, #23 `11.01.49 PM (1)`, owner transcription |
| Module | Confirmed Libre LS9AD-AC11DBT-GV label. The shield obscures the installed SoC and flash. Public exhibits show two NAND geometries on modules with this model marking. | #6 `11.01.41 PM` |
| Companion debug | Yellow six-way J202 with SWD-family labels. Actual targets and electrical levels require measurement. | #20 `11.01.47 PM` |
| Serial control pads | Three-way near U200 reads `SCL / GND / SDA` top-to-bottom in #22 and #27. A nearby separate silk group reads `SDA / GND / SCL`. These are I²C-style labels. Endpoints and whether the two groups share a bus remain open. | #18 `11.01.47 PM (2)`, #22 `11.01.48 PM`, #27 `11.01.49 PM` |
| DSP and codec | U400 top mark `ADAU 1761BCPZ` identifies the Analog Devices ADAU1761 SigmaDSP stereo codec. Nearby labelled audio pads include `DATA400`, `BCLK400`, `LRCK400` and `DSP_MCLK400`. | #36 `11.01.51 PM (5)`, #39 `11.01.52 PM (2)`, #43 `11.01.52 PM` |
| Digital receiver and SRC | Cirrus `8422CN` in the U700 area matches the CS8422 stereo asynchronous sample-rate converter with digital audio receiver. The input source and clock routing remain open. | #34 `11.01.51 PM (3)`, #36 `11.01.51 PM (5)`, #43 `11.01.52 PM` |
| Output stage | U500 is a 32-lead footprint by two mounting screws. The nearby passives and package style are consistent with the firmware's TAS5760 amplifier lead. Check fit and chip identity from both sides of the board. | #5 `11.01.41 PM (3)`, #46 `11.01.53 PM (3)`, #47 `11.01.53 PM (4)` |
| Output passives and loads | Four inductors marked `220`, capacitors marked `684J63`, two larger coils, and cement resistors marked `5W8R2JN` and `5W 3R9 J` (8.2 Ω and 3.9 Ω at 5 W). Right post `R+` is visible. The coil and capacitor topology, return paths, driver impedance and internal wiring are open. | #7–10 `11.01.42–43 PM`, #45–47 `11.01.53 PM` |
| Power | Barrel input and two inductor-based stages near L101/L102, both marked `100`. Rail values, source protection, sequencing and destinations are open. | #12 `11.01.44 PM`, #14 `11.01.46 PM (1)`, #18 `11.01.47 PM (2)` |
| Unidentified interfaces | J600 pad row, paired outlined through-hole footprints and bare IC footprints in the U600 area. Their functions remain open. | #25 `11.01.49 PM (3)`, #30 `11.01.50 PM (3)`, #32 `11.01.51 PM (1)`, #37 `11.01.51 PM` |

[ADAU1761 datasheet](https://www.analog.com/en/products/adau1761.html) ·
[Cirrus CS8422 datasheet](https://statics.cirrus.com/pubs/proDatasheet/CS8422_F3.pdf) ·
[TI TAS5760M family reference](https://www.ti.com/product/TAS5760M) ·
[Lithe V2 source and input documentation](https://support.litheaudio.com/portal/en/kb/lithe-audio/wifi-multi-room-ceiling-speaker/pro-wifi-speaker) ·
[Lithe manual](https://support.litheaudio.com/portal/en/kb/articles/user-manual-wifi-ceiling-speaker)

## Yellow J202 silkscreen

### Linux console search in the existing photos

Reinspection of the overview and module-area photos #23–32 against Libre's
module-bottom drawing establishes no accessible Linux-console TX/RX contact.
The green Libre module is seen mainly edge-on. Its mating contacts and pin-1
reference cannot be assigned reliably from those views.

| Visible area | Best original view | Classification |
| --- | --- | --- |
| Libre assembly and mating connector edge | #26 `11.01.49 PM (4)` | Correct area to inspect for module J1, but individual contacts are obscured |
| Double row of solder joints near the assembly | #24 `11.01.49 PM (2)` and #25 `11.01.49 PM (3)` | Endpoint and numbering unknown |
| J600 single-row footprint at the carrier rim | #30 `11.01.50 PM (3)` and #32 `11.01.51 PM (1)` | Function unknown, no readable TX/RX labels |
| Yellow J202 | #20 `11.01.47 PM` | SWCLK and SWDIO routes to U200 subsequently measured at 0.33 Ω each by the owner |
| Three-way by U200 | #22 `11.01.48 PM` | SCL/GND/SDA labels, outside the UART classification |

The primary module J1 table lists TX 43 and RX 45, with 49/51 also mentioned
in a revision note. These are reference candidates, not physically located
Linux-console contacts. A sharp view of the module's accessible underside,
including J1/J2 and a pin-1 reference, is the missing visual discriminator.
[Libre module-bottom drawing, page 12](https://fccid.io/2ADBM-LS9ADAC11DBT/User-Manual/User-manual-3586969.pdf#page=12)

### Header label positions

Use photo #20 orientation. The opening faces the viewer, the text is above
the connector and U200 is below. These are positions in the photo, with no
assumed factory numbering.

| Photo position, left to right | Label / reading | What to verify |
| --- | --- | --- |
| 1 | `3.3V` | Confirm the rail and voltage separately. Treat as a potential target reference. |
| 2 | SWD clock, normalized to `SWCLK` | Owner measured 0.33 Ω to U200 lead 49 PA14/SWCLK. |
| 3 | `GND` | Continuity to a known logic ground. |
| 4 | `SWDIO` | Owner measured 0.33 Ω to U200 lead 46 PA13/SWDIO. |
| 5 | `NRST` | Trace to U200 reset. |
| 6 | `SWO` | Trace the optional trace-output route if populated. |

The names and the owner's subsequent clock/data continuity measurements
identify an SWD connector routed to U200. Even a successful U200 debug session would cover that MCU's
accessible address space only. The Libre module's Linux console and flash
are a separate access problem. The visible 3.3V label alone is insufficient
for electrical hookup. The MCU's exact part, debug policy and a non-erasing
read path must be established before a probe session. Changing readout
protection can erase flash on the candidate family.
[Arm debug interface reference](https://developer.arm.com/Tools%20and%20Software/DSTREAM-ST) ·
[MCU flash and recovery evidence](MCU-FLASH-RECOVERY.md)

## Trace worksheet

### Owner-reported ground measurements, 7 November 2026

The owner reported the following measurements on the photographed board.
The meter model, probe baseline and numeric readings for the shield and RCA
comparisons were not supplied.

| Reference contact | Other contact | Owner's observation |
| --- | --- | --- |
| J202 GND-labelled contact | Middle GND-labelled contact of the three-way header beside U200 | Zero resistance |
| J202 GND-labelled contact | Libre module outer metal shield | Continuity |
| J202 GND-labelled contact | RCA metal casing | Continuity |

These support a common ground connection between the tested points.
UART pad assignments and signal levels remain unverified.

### Owner-reported UART continuity results, 7 November 2026

The owner reported no continuity for all four requested comparisons.

| U200 lead, as located in the annotation | Resistor contact | Report |
| --- | --- | --- |
| 16 | R243 pad nearest the chip | No continuity |
| 16 | R243 pad farther from the chip | No continuity |
| 17 | R244 pad nearest the chip | No continuity |
| 17 | R244 pad farther from the chip | No continuity |

No numeric resistances, meter range or OL indication were supplied.
The proposed R243/R244 UART routing remains unsupported. These early results
were obtained with the faulty probe and do not establish an open trace or a
device fault. The owner subsequently located different resistor paths below.

### Owner-measured UART series paths

After confirming probe operation and the SWD routes, the owner visually
followed U200 leads 16 and 17 and reported the following resistance readings.

| MCU endpoint | Resistor location as described by owner | Near pad | Far pad |
| --- | --- | --- | --- |
| Lead 17 PA3, archived USART2 RX | Rightmost resistor in the bottom row of resistors in the owner's viewing orientation | Approximately 0 Ω | Approximately 33 Ω |
| Lead 16 PA2, archived USART2 TX | Adjacent resistor, second from right in that row | Approximately 0 Ω | Approximately 33 Ω |

These support direct connections to the near pads and approximately 33 Ω
paths through the resistors to their far pads. Component reference
designators and exact nominal values still need matching to the board.
The owner's viewing orientation has not been tied to a new photo, so do not
assign R243/R244 or another reference from row position alone.

Use the owner-measured far pad of the lead-16 path as the MCU TX search
endpoint and the far pad of the lead-17 path as the MCU RX search endpoint.
With the board unpowered, candidate larger solder pads near the module can
be compared to these endpoints. A near-baseline match is a route candidate,
then cross-check that pad back to the corresponding MCU lead for the same
approximately 33 Ω path. The double-row solder joints near Libre are a
search area only. Their actual connectivity is still unclassified.
The owner confirmed 14 round joints, seven per row, excluding two separate
pads. In original photo #24, label the row nearer the long black connector
A1–A7 and the row nearer the bare square U600 footprint B1–B7, both counted
left-to-right in that image. These are temporary measurement labels and
do not assert connector pin numbers. Hold one probe on the measured resistor
far pad and touch the other to one round solder joint at a time.
The installed firmware UART configuration and Linux console remain open.

### Owner-located candidate taps B2 and B3

The owner reported near-zero resistance from the lead-16 resistor's far pad
to B2 and from the lead-17 resistor's far pad to B3. For these measurements,
the owner defines the row as the one aligned with the larger of the two
excluded pads and closer to the module. Count from the end nearest those
two excluded pads. B2 is the second round joint and B3 the third in that row.
These physical landmarks take precedence over ambiguous photo left/right
descriptions. The labels are temporary, not manufacturer connector numbers.

| Candidate tap | Measured connection | Interpretation based on archived firmware |
| --- | --- | --- |
| B2, owner-defined second round joint | Near 0 Ω to the far pad of the resistor traced to U200 lead 16 | Candidate MCU USART2 TX, toward Libre |
| B3, owner-defined third round joint | Near 0 Ω to the far pad of the resistor traced to U200 lead 17 | Candidate MCU USART2 RX, from Libre |

The owner then cross-checked B2 directly to U200 lead 16 at 33 Ω and B3
directly to lead 17 at 33 Ω. B2-to-B3 gave no continuity. No numeric
resistance range or OL value for that third comparison was supplied.
These support the two complete MCU-to-tap paths without a measured
low-resistance short between the taps. The exact header identity remains
unknown. UART functions come from the archived application and still need
live traffic confirmation.

On 8 November 2026, the owner reported all three requested voltage points
at 3.3 V relative to the verified ground: J202's 3.3V-labelled contact,
B2 and B3. These are DMM readings. They do not establish signal peaks,
UART framing or traffic. Receiver compatibility and Linux console access
remain unverified.

Next, identify the USB-UART adapter and verify its I/O specification.
With that adapter connected only to USB and physically separate from the
speaker, its TX-to-GND idle voltage can help cross-check its selected logic
level. A jumper's power-output label alone does not prove the I/O setting.
For the first capture with a compatible receiver, connect RX to B2 and
GND to verified board logic ground. Leave TX, VCC and modem-control outputs
disconnected. B3 is a later separate receive-only capture target.

The owner subsequently identified the adapter as FT232 and measured its
TX idle voltage at 3.3 V while separate from the speaker. This is consistent
with the measured target level for the first RX-only observation. The full
adapter board model remains unspecified. Windows then enumerated USB Serial
Port (COM8) and USB Serial Converter, both reporting OK and error code 0.
The first physical B2 capture is now complete, as recorded below.

### First physical B2 receive-only capture, 8 November 2026

The owner confirmed only adapter GND and RX connected, USB attached while
the speaker was off, then applied speaker power after COM8 was open.
The receiver used 115200 baud, 8N1, no handshake, with DTR/RTS disabled
and no software serial writes. It closed automatically after 300.086 seconds.
The raw 57-byte recording and metadata remain outside Git.

Offline inspection found one complete 11-byte outer envelope at byte offset
46: kind 2, mailbox 9, status 0, length 1, zero CRC. Its value is consistent
with the archived host-presence notification. Zero CRC is classified as
unverified, not as a successful integrity check. The preceding 46 bytes were
unclassified; no complete mailbox-112 frame was observed. This corroborates
recognizable stock-protocol traffic on B2 at the archived baud setting.
It establishes neither a Linux console nor settings recovery. With B3 still
unrecorded, this capture cannot establish whether Libre sent any request or
whether the MCU failed to answer one. See the
[sanitized capture receipt](v2-physical-uart-b2-validation-2026-11-08.json).

Next, capture B3 separately with adapter RX only. Remove speaker power and
unplug adapter USB before moving the RX wire; keep TX, VCC and modem-control
outputs disconnected. Prepare the receiver before the next bench startup.
Sequential direction captures do not provide simultaneous request/reply
timing; correlated two-direction observation remains a later discriminator.

### First physical B3 receive-only capture, 8 November 2026

After unpowered rewiring, the owner confirmed adapter RX on B3 and ground
only, then applied speaker power after the COM8 logger was ready. The same
115200 8N1 receive-only settings captured 52,036 bytes over 300.121 seconds.
The receiver sent no serial bytes and closed automatically. Raw boot logs,
payloads and acquisition metadata remain private outside Git.

The first 51,755 bytes precede the first checksum-valid protocol envelope
and are predominantly readable boot output. The boot log reports Linux
`3.8.13-mrvl`, an ARMv7 marker and 460,976 KiB available memory. The kernel
command line lists `ttyGS0,115200`, `ttyS0,115200` and `ttyUSB0,115200`.
An init console-start message is present. These are installed boot-log
observations, not replacement runtime or memory-budget validation.

Corrected offline inspection finds 15 CRC-matched outer frames after that
prefix: 12 with status 0/1 and three with unclassified status 2 at mailbox
111. The initial analyzer rejected those three before checking CRC; its
original result is preserved in the receipt. The other mailboxes were
43690, 124, 9, 64, 105, 103, 7, 224 and 223. Mailbox 9 has
one status-1 frame with a zero-length payload. No complete mailbox-112 frame
was observed. The corrected analysis has no rejected candidates and skips
the 51,755-byte boot prefix. CRC matches are not authentication.
See the [sanitized B3 receipt](v2-physical-uart-b3-validation-2026-11-08.json).

B3 therefore exposes Linux boot output followed by stock binary protocol
traffic, consistent with a shared console/control UART. Console output and
a console-start log do not establish interactive or authenticated input.
The B2 and B3 recordings came from separate startups; the mailbox-9 frames
cannot be claimed as a matched exchange. No settings request, missing reply,
fault cause, shell access or repair has been established. Next, analyze this
ownership transition and obtain simultaneous passive direction evidence
during an authorized ordinary settings request. Keep adapter TX disconnected.

### App navigation and controlled network volume trial, 8 November 2026

A separate five-minute B3 recording captured 454 bytes while the owner
opened the settings page and returned to the speaker list multiple times.
All 20 outer frames match CRC, with three status-2 frames labelled
unclassified. No complete mailbox-112 frame appeared. The owner reported
volume 42, zero EQ values, and AUX/Bluetooth switches changing on-screen
during refresh. Fresh MCU values and physical permission changes are not
established by those UI observations. See the
[navigation receipt](v2-physical-uart-app-navigation-validation-2026-11-08.json).

The owner then authorized direct normal network settings tests. With B3
recording already armed, the owner reported a power-off and then powered
the speaker on after the ready instruction. Identity was checked through
the existing AirPlay info endpoint. The combined volume/tunnel-port getter
timed out; a separate volume getter returned 42. One network volume setter
requested 41, and one restoration setter requested 42. Both LUCI readbacks
matched. At offsets 52,200/52,212, mailbox-64 UART payloads encode 41; at
52,224/52,236 they encode 42. All four envelopes match CRC. Each network
setter was invoked once; the duplicate UART envelopes are observed without
assigning their cause. The 52,258-byte recording stopped after 242.547
seconds and COM8 closed; the capture tool sent no serial bytes.

The treble getter did not yield a baseline, and a separate connection-only
check to the existing advanced-control TCP50007 timed out. No EQ setter,
SET111, source grant, reset or firmware command was sent. No mailbox-112
frame appeared. Volume readback plus outgoing wire evidence does not prove
MCU receipt, amplifier gain or audible output. See the
[network trial receipt](v2-physical-network-control-validation-2026-11-08.json).
Next, resolve the advanced-control request/listener path through read-only
evidence and obtain simultaneous direction captures before assigning a
fault or testing persistent EQ changes.

Start with the board disconnected from its supply. Record each endpoint and
any series component in the path. These targets are candidate routes.

### UART continuity targets

The owner subsequently noted that the yellow paint dot is at the upper-left
when the chip's lettering is upright. Prior top/bottom/left/right descriptions
used the original photo orientation. The paint dot and lettering have not
established the manufacturer's pin-1 index. Suspend physical lead assignments
from the annotated photos until the orientation is independently checked.
Retain earlier negative measurements as reports about the contacts probed.

The owner read `N32G455` and `REL7` from U200 on 7 November 2026.
The combined ordering code N32G455REL7 is listed by Nations as LQFP64.
This identifies the installed part by owner transcription. Installed debug
permissions, firmware version and actual alternate-function selection remain
unknown. Confirm pin-1 orientation before applying the lead numbers below.
The owner also reported zero resistance between J202 GND and the middle
contact of the nearby SCL/GND/SDA header.

| Interface | Reference endpoints | Carrier evidence |
| --- | --- | --- |
| U200 USART2 to Libre | U200 lead 16 PA2 TX and lead 17 PA3 RX. On Libre J1, the primary table gives 43 TX and 45 RX, with 49 TX and 51 RX also named in a revision note. J1.46 is labelled GND. | U200 leads visible in photo #22. J1 is obscured in photo #24. Verify module revision, connector orientation and both directions before assigning any carrier pads. |
| U200 USART1 diagnostics | Lead 58 PB6 TX and lead 59 PB7 RX. | Owner measured lead58 → R202 near pad approximately0 Ω, far pad33 Ω; far pad → RX-labelled contact on white three-way by mono/stereo switch approximately0 Ω, lead58/near pad → contact33 Ω. Connector reference transcribed `J2O1C`, not independently verified. Far-pad DC voltage reported3.3 V. Accessible candidate tap established by owner measurements; installed diagnostic activity and lead59 routing remain unverified. |
| Candidate U200 ROM USART1 | Lead 42 PA9 TX and lead 43 PA10 RX. | Reference only. ROM entry and carrier routing remain unverified. |
| Libre Linux console output | B3 now carries boot text and later checksum-valid control frames at 115200 8N1. The installed boot command line names ttyS0 among its consoles. | Physical output observed; interactive input, authentication and supported execution access remain unverified. |

[Nations N32G455 LQFP64 pinout](https://www.nationstech.com/uploads/Microcontrollers/N32G455xx_V3.5.0/1-Product_Brief/EN_PB_N32G455_Series_Product_Brief_V1.4.0.pdf) ·
[Libre J1 drawing and table](https://fccid.io/2ADBM-LS9ADAC11DBT/User-Manual/User-manual-3586969.pdf#page=14)

The white RX-labelled contact now has a successful receive-only115200 8N1
startup capture:85,130 bytes, readable diagnostics and14 CRC-matched printed
receive frames. [Capture findings](MCU-DIAGNOSTIC-CAPTURE-2026-11-08.md) supersede
the earlier unverified-activity status, without proving handler completion or
interactive Linux access.

The owner also reports lead59/PB7 routed through R201 to the white connector's
TX-labelled contact. Numeric resistance and voltage for this route remain
unreported. Archived PB7 is MCU RX; retain receive-only FT232 RX on the
lead58/R202 contact and verified ground for the next diagnostic trial.

### Measured SWD clock and data routes

After replacing the faulty probe, the owner measured 0.33 Ω on both pairs
below on 7 November 2026. This supports direct routing and corroborates the
manufacturer-based orientation. Readings include probe and contact resistance.

| J202 contact by label | N32G455REL7 lead | Position in photo #22 |
| --- | --- | --- |
| SWCLK, second from left in the header photo | 49, PA14/SWCLK | Bottommost lead along U200's right edge |
| SWDIO, fourth from left in the header photo | 46, PA13/SWDIO | Third lead from the right along U200's bottom edge |

The earlier negative SWD comparisons were made with the faulty probe and
are superseded by these reported measurements. This establishes clock/data
routing only. Target voltage, NRST/SWO routing, debug access and readout
permissions remain unverified.
[N32G455 datasheet, Figure 3-4 and pin functions](https://www.nationstech.com/uploads/Microcontrollers/N32G455xx_V3.5.0/2-Datasheet/EN_DS_N32G455_Series_Datasheet_V2.6.0.pdf#page=32)

### Ground pattern to check package orientation

The owner subsequently identified a faulty meter probe and reported
continuity from U200 lead 18 to the established ground on 7 November 2026.
With lettering upright, lead 18 is the second lead from the bottom along
the chip's right edge. This corroborates the manufacturer's marking
orientation and reliable contact for that measurement. The earlier negative
R243/R244, SWD and eight-contact ground checks are inconclusive because of
the probe problem. Both labelled SWD pairs were then measured at 0.33 Ω
with the working probe, as recorded above. R243/R244 still need retesting.

Subsequent manufacturer drawing review resolved the marking convention.
The owner described a small deep indent at bottom-left and a larger shallow
one at bottom-right with the lettering upright. This matches the INDEX and
TOP E-MARK distinction in Figure 5-7 and the pin-1 location in Figure 5-15.
With text upright, pin 1 starts at bottom-left, and pins 16/17 meet at
bottom-right. See the [complete part and pin reference](N32G455REL7-PIN-REFERENCE.md).
The original photo orientation is different. Translate its circles before
probing. The prior ground reports remain inconclusive as to contact.

Keep the board unpowered and the black probe on the measured J202 ground.
With U200 lettering upright, identify the second lead from each end of
each of its four sides. This gives eight separate red-probe targets.
Record resistance or OL at each. The N32G455 LQFP64 ground leads are
18, 31, 47 and 63. Their positions fall within these eight targets.
Comparing the observed pattern with the datasheet can help test orientation
and contact without relying on the paint dot or an assumed UART route.
Additional grounded signals can make the pattern inconclusive.

The owner reported no continuity at all eight second-from-end positions.
On the identified LQFP64 package, this pattern does not corroborate any
rotation of the expected VSS arrangement. Before inferring device faults
or proposing more signal pads, verify the exact physical contact and meter
indication. Possible explanations include insulating coating, unreliable
fine-pitch contact, a different interpretation of the lead positions, or
resistance above the beeper threshold. No cause has been established.

| Chip side, lettering upright | First target | Second target |
| --- | --- | --- |
| Top | Second lead from left | Second lead from right |
| Right | Second lead from top | Second lead from bottom |
| Bottom | Second lead from left | Second lead from right |
| Left | Second lead from top | Second lead from bottom |

### Measurement order

| Priority | Trace or observation | What it resolves |
| --- | --- | --- |
| 1 | Photograph the U200 top mark with low-angle light. Correlate confirmed package orientation, J202 GND and the clock/data/reset routes with the exact part's datasheet. | Whether J202 actually reaches the candidate MCU and which signals are accessible. |
| 2 | Identify module J1 orientation and revision using board-side evidence. Trace candidate J1 pairs 43/45 and 49/51 to carrier pads and controller endpoints. Keep TX and RX as separate nets. | An accessible tap for the MCU protocol. A module boot console still needs independent evidence. |
| 3 | Trace each SCL/SDA group to U200 and U400 control pins through any series parts. | Whether there is an accessible tap for DSP programming. The archived MCU bit-bangs a write byte of `0x70` (7-bit address `0x38`). The code does not assign the exposed carrier pads. |
| 4 | Trace the audio test pads to module J1, U400, the Cirrus device and U500, recording branches. Trace the RCA jacks and analog front end separately. | Serial audio topology, analog input routing and endpoints to check for clock ownership in a later capture. |
| 5 | Identify the U500 marking if readable and follow its outputs through the inductors and passive network to the posts and internal harness. Record both conductors of each output. | Amplifier type, which filters serve which loads and what remains to map when the driver wiring is available. |

The archived MCU application distinguishes a diagnostic USART1 path
(PB6/PB7) and a host-link USART2 path (PA2/PA3), both configured for
115200 baud. Those names describe the archived application. J1 assignments
vary by Libre module revision, and no carrier UART header or voltage has
been measured. [Libre module pin tables](https://fccid.io/2ADBM-LS9ADAC11DBT/User-Manual/User-manual-3586969.pdf) ·
[Access and rollback evidence](ACCESS-AND-ROLLBACK.md#board-evidence-and-first-physical-discriminator)

For the rewrite, U400 provides a concrete target for documenting DSP load
and parameter behavior. The physical capture priority remains the MCU host
link in both directions. The photo survey advances hardware identification.
It establishes no speaker-side code execution, flash readback or rollback.
