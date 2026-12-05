# N32G455REL7 package and pin reference

The owner read N32G455 and REL7 on the installed U200. This reference uses
Nations' N32G455 datasheet v2.6, Figure 3-4 (page 32), Figure 5-7
(page 82), Figure 5-15 (page 86) and pin-function tables (pages 36–42).

## Marking and orientation

Figure 5-7 specifies an INDEX mark of diameter 1.20 ± 0.10 mm and depth
0.20 ± 0.10 mm. The larger TOP E-MARK is diameter 1.80 ± 0.10 mm and
depth 0.10 ± 0.05 mm. Figure 5-15 locates the pin-1 index at the bottom-left
when the printed logo and part text are upright. The owner's description
of a smaller deeper bottom-left indent and a larger shallower bottom-right
indent agrees with this arrangement.

This gives the following top-view orientation, with lettering upright.

| Edge | Numbering direction |
| --- | --- |
| Bottom | 1 at left to 16 at right |
| Right | 17 at bottom to 32 at top |
| Top | 33 at right to 48 at left |
| Left | 49 at top to 64 at bottom |

The original teardown photo has the lettering rotated relative to this
view. Earlier photo-based positions must be translated into the viewing
orientation actually used at the bench. The yellow paint dot is outside
the manufacturer's pin-index definition.

## All 64 leads

These are package functions and selected alternate functions. GPIO pins
can serve several peripherals. The actual installed configuration is
unverified. Application UART roles below come from the archived 15482 MCU
code, not from a physical traffic capture. Supply voltages and exposed
carrier taps still require measurement.

| Lead | Signal | Function or relevant alternative |
| --- | --- | --- |
| 1 | VBAT | Backup-domain supply |
| 2 | PC13 | GPIO / tamper / RTC function |
| 3 | PC14 | GPIO / low-speed oscillator input |
| 4 | PC15 | GPIO / low-speed oscillator output |
| 5 | PD0 | GPIO / high-speed oscillator input |
| 6 | PD1 | GPIO / high-speed oscillator output |
| 7 | NRST | Active-low reset input |
| 8 | PC0 | GPIO / multiple alternate peripheral functions |
| 9 | PC1 | GPIO / multiple alternate peripheral functions |
| 10 | PC2 | GPIO / multiple alternate peripheral functions |
| 11 | PC3 | GPIO / multiple alternate peripheral functions |
| 12 | VSSA | Analog ground |
| 13 | VDDA | Analog supply |
| 14 | PA0 | GPIO / wakeup / alternate peripherals |
| 15 | PA1 | GPIO / multiple alternate peripheral functions |
| 16 | PA2 | GPIO / USART2 TX in archived MCU application |
| 17 | PA3 | GPIO / USART2 RX in archived MCU application |
| 18 | VSS_4 | Digital ground |
| 19 | VDD_4 | Digital supply |
| 20 | PA4 | GPIO / multiple alternate peripheral functions |
| 21 | PA5 | GPIO / multiple alternate peripheral functions |
| 22 | PA6 | GPIO / multiple alternate peripheral functions |
| 23 | PA7 | GPIO / multiple alternate peripheral functions |
| 24 | PC4 | GPIO / multiple alternate peripheral functions |
| 25 | PC5 | GPIO / multiple alternate peripheral functions |
| 26 | PB0 | GPIO / multiple alternate peripheral functions |
| 27 | PB1 | GPIO / multiple alternate peripheral functions |
| 28 | PB2 | GPIO / BOOT1 selection |
| 29 | PB10 | GPIO / USART3 TX among alternate functions |
| 30 | PB11 | GPIO / USART3 RX among alternate functions |
| 31 | VSS_1 | Digital ground |
| 32 | VDD_1 | Digital supply |
| 33 | PB12 | GPIO / multiple alternate peripheral functions |
| 34 | PB13 | GPIO / multiple alternate peripheral functions |
| 35 | PB14 | GPIO / multiple alternate peripheral functions |
| 36 | PB15 | GPIO / multiple alternate peripheral functions |
| 37 | PC6 | GPIO / multiple alternate peripheral functions |
| 38 | PC7 | GPIO / multiple alternate peripheral functions |
| 39 | PC8 | GPIO / multiple alternate peripheral functions |
| 40 | PC9 | GPIO / multiple alternate peripheral functions |
| 41 | PA8 | GPIO / multiple alternate peripheral functions |
| 42 | PA9 | GPIO / default USART1 TX option, ROM candidate |
| 43 | PA10 | GPIO / default USART1 RX option, ROM candidate |
| 44 | PA11 | GPIO / USB D− / alternate peripherals |
| 45 | PA12 | GPIO / USB D+ / alternate peripherals |
| 46 | PA13 | PA13 / SWDIO / JTAG data select |
| 47 | VSS_2 | Digital ground |
| 48 | VDD_2 | Digital supply |
| 49 | PA14 | PA14 / SWCLK / JTAG clock |
| 50 | PA15 | GPIO / JTAG data input / alternate peripherals |
| 51 | PC10 | GPIO / multiple alternate peripheral functions |
| 52 | PC11 | GPIO / multiple alternate peripheral functions |
| 53 | PC12 | GPIO / multiple alternate peripheral functions |
| 54 | PD2 | GPIO / multiple alternate peripheral functions |
| 55 | PB3 | GPIO / SWO / JTAG data output / alternate peripherals |
| 56 | PB4 | GPIO / JTAG reset / alternate peripherals |
| 57 | PB5 | GPIO / multiple alternate peripheral functions |
| 58 | PB6 | GPIO / remapped USART1 TX in archived application |
| 59 | PB7 | GPIO / remapped USART1 RX in archived application |
| 60 | BOOT0 | Boot-mode selection input |
| 61 | PB8 | GPIO / multiple alternate peripheral functions |
| 62 | PB9 | GPIO / multiple alternate peripheral functions |
| 63 | VSS_3 | Digital ground |
| 64 | VDD_3 | Digital supply |

## First orientation check with the board unpowered

With the chip's lettering upright and the small deep index at bottom-left,
lead 18 is the second metal lead from the bottom on the chip's right edge.
Compare that contact to the already measured J202 GND in resistance mode,
recording the displayed value or OL. This is an expected digital-ground
connection for the identified part. Failure to measure it still leaves probe
contact, counting and circuit condition to inspect.

The other digital grounds are 31 (right edge, second from top),
47 (top edge, second from left) and 63 (left edge, second from bottom).
Do not infer UART presence from a high DC level alone.

[Manufacturer datasheet](https://www.nationstech.com/uploads/Microcontrollers/N32G455xx_V3.5.0/2-Datasheet/EN_DS_N32G455_Series_Datasheet_V2.6.0.pdf)
