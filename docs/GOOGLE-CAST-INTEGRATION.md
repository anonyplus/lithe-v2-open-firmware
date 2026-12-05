# Google Cast integration architecture and bench plan

## Verified on-device layout (`192.0.2.55`)

- `/chrome/` holds the vendor Cast binaries and assets (`cast_shell`, `cast_cli`,
  `client_auth_indiv`, `process_manager`, `icudtl.dat`, `setup/`).
- `/sbin/cast_receiver.sh` launches `/chrome/cast_cli start cast async` with
  `--wpa-supplicant-unix-socket-path=/dev/socket/wpa_wlan0`,
  `--enable-multizone=true`, and ALSA output flags.

## Why stock `cast_shell` runs in an isolated chroot

- Factory Cast device authentication uses a non-exportable hardware/factory
  leaf key verified on 9 November (`client_auth_indiv`); no open-source signer
  exists.
- `internal/cast/` provides the chroot runner (`chroot.go`), playback producer
  (`producer.go`, 44.1/48 kHz S16LE stereo PCM pipeline), and zeroconf helper
  (`zeroconf.go`).
- At runtime today, `start_new_stack.sh` stops `cast_receiver`, `cast_shell`, and
  `process_manager`, and `speakerd` gates `cast_available` (default off on UART
  hardware until `/system/chrome/rw/cast_enabled` is opted in, suspended whenever
  AUX is active).

## Multi-protocol Home Assistant design

- **Dynamic multi-room grouping:** AirPlay 2 (via Music Assistant + Shairport Sync)
  is the single dynamic grouping backbone across rooms (`media_player.join` /
  `unjoin`, PTP timing, and consistent firmware fingerprints).
- **Direct walk-up inputs:** Google Cast, Bluetooth A2DP, and AUX operate as
  individual walk-up sources arbitrated by `speakerd` without mixing Cast and
  AirPlay into broken hybrid groups.

## Prerequisites before enabling live `cast_shell` on `.55`

1. **Never launch `/chrome/process_manager`:** stock `process_manager` reboots the
   SoC if `cast_shell` exits or restarts.
2. **Isolate `--wpa-supplicant-unix-socket-path`:** pass a dummy isolated path
   inside the chroot so `cast_shell` cannot touch `wlan0` or `network-manager.sh`.
3. **Broker ALSA cleanly:** route `cast_shell` audio through ALSA loopback/dmix
   or `internal/cast.Producer` so it yields `hw:0,0` cleanly to AirPlay 2,
   Bluetooth, and push-to-talk announcements.
