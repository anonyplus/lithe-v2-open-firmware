# Measured bench connections

9 November 2026. Owner measurements and saved captures; not a complete schematic.

| Purpose | Established route | Evidence/limit |
| --- | --- | --- |
| Ground | J202 GND to nearby SCL/GND/SDA middle contact, Libre shield, RCA sleeve | Owner continuity; use already verified J202 ground for observer |
| SWD clock | J202 SWCLK to U200 lead49 | 0.33 ohm; no debugger attach/readback |
| SWD data | J202 SWDIO to U200 lead46 | 0.33 ohm; protection unknown |
| Host B2 | MCU lead16/PA2 through33 ohm to owner-labelled B2 | 3.3 V; prior capture; actual series-resistor reference unassigned |
| Host B3 | MCU lead17/PA3 through33 ohm to B3 | 3.3 V; boot/protocol capture |
| Diagnostic output | Lead58/PB6 through R202 to white RX-labelled contact by mono/stereo | Near0/far33 ohm to lead58, far-to-contact0 ohm, far-pad3.3 V; readable1152008N1 |
| Diagnostic input candidate | Lead59/PB7 through R201 to white TX-labelled contact | Owner-reported; numeric resistance/voltage unreported; adapter TX remains disconnected |

White connector reference was transcribed J2O1C; exact spelling unverified.
Observer wiring: adapter RX on that measured board RX-labelled contact and
adapter GND on verified J202 ground. Leave adapter TX/VCC/RTS/DTR disconnected.
No logger or new connection is implied. Remove board supply and adapter USB
before moving wires; do not attach to guessed pads.

B2/B3 refer to a two-row, seven-round-joints-per-row area, excluding two separate
pads. The B row is nearer the module and aligned with the larger excluded pad;
count from the end nearest the excluded pads. These owner labels do not assign
module J1 contact numbers. Match the measured setup, not a rotated picture.

J202 in photo20 orientation (opening toward viewer, text above, U200 below):
left-to-right3.3V,SWCLK,GND,SWDIO,NRST,SWO. Reference voltage was measured;
NRST/SWO routing remains unverified. Do not inject power at the reference pin
or attach a debugger from a generic pinout.

R243/R244 were earlier photo guesses, never established UART resistor identities.
The two old raster guides are retained unchanged under
[historical unverified images](history/unverified-bench/README.md), not current
bench instructions. Use the [detailed board map](LWF1V2-VM1_1-BOARD-MAP.md),
[MCU orientation](N32G455REL7-PIN-REFERENCE.md) and
[diagnostic capture evidence](MCU-DIAGNOSTIC-CAPTURE-2026-11-08.md).
