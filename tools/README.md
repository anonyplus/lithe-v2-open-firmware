# Fleet tooling

These scripts provision and update the speakers from a Windows workstation.
They talk to a unit only over its authenticated SSH (key-only Dropbear) and
never copy one room's Wi-Fi profile, pairing state or device identity to
another.

## One release, not one build per room

`release.json` pins the exact payload:

| Pinned | Meaning |
| --- | --- |
| `runtime` hashes | `speakerd`, `bt-hci-proxy`, `lithe-watchdog` |
| `rootfs` hash and size | the mtd9 image |
| `bundle` hash and size | the extracted runtime payload |
| `stockFirmware` | the stock build the image came from |

Every room runs the same bits. Room identity - name, device ID, host key,
Wi-Fi, pairing PIN - is data written per unit, never a separate build. That
keeps comparisons honest: two rooms with different `speakerd` hashes are a bug,
not a variation.

`fleet-deploy.ps1` refuses `-Mode Update -Apply` when the local tree does not
match `release.json`, so a room cannot quietly end up on uncommitted code.
`bootstrap-room.ps1` refuses a bundle or image that does not match it.

To ship a change: rebuild, test on one room, then update `release.json` in the
same commit. That edit is the deliberate "this is now the release" step.

## Before anything: the inventory

`rooms.local.json` is per-installation and untracked. Copy
`rooms.example.json` and fill in each room's address and its own WLAN MAC:

```json
{ "rooms": [ { "id": "kitchen", "name": "Kitchen", "ip": "192.0.2.56", "mac": "aa:bb:cc:dd:ee:00" } ] }
```

The MAC is the identity anchor. Every script refuses a unit that reports a
different MAC, so a stale DHCP lease cannot be provisioned as the wrong room.

## One-time per room

1. `build-room-bundle.ps1` - archive the runtime payload (`bin`, `lib`,
   `receivers`, boot scripts) from a working unit and pull it here.
   Run it again only when the payload changes.

   ```
   .\tools\build-room-bundle.ps1
   ```

2. `bootstrap-room.ps1` - preflight, back up mtd9, install the payload, flash
   the rootfs image and reboot. It is a dry run unless `-Apply` is given.

   ```
   .\tools\bootstrap-room.ps1 -TargetIP 192.0.2.56 -ExpectedMac aa:bb:cc:dd:ee:00 -RoomName 'Kitchen'
   .\tools\bootstrap-room.ps1 -TargetIP 192.0.2.56 -ExpectedMac aa:bb:cc:dd:ee:00 -RoomName 'Kitchen' -Apply
   ```

   Useful variants:

   - `-Apply -BackupOnly` reads mtd9 to `tools\backups\` and stops.
   - `-SkipRootfs` installs the payload only, for a unit whose mtd9 already
     carries the image.
   - `-Force` reinstalls on a unit that already has a runtime.
   - `-AllowStockMismatch` is required if the unit's stock firmware differs from
     the donor's `20230502:1545`. That difference is a real risk: the image and
     payload came from one stock build, so a different kernel or partition map
     is not something the script can safely assume.

   `-RoomName` is required for a fresh install. The bundle's
   `shairport-sync.conf` still carries the donor's name and is only rewritten
   from `/system/chrome/rw/device_name` at boot, so without a name the room
   would advertise itself as the donor room.

   The script needs the unit to accept our key first. A stock unit has no
   authenticated remote path, so that first step is manual
   (`onboard-speaker-ssh.ps1` or the documented bench route).

3. Add the room to `rooms.local.json` once it is up.

## Ongoing updates

`fleet-deploy.ps1` runs read-only preflight, or pushes a runtime OTA through
`ota-update.ps1`:

```
.\tools\fleet-deploy.ps1 -Mode Preflight
.\tools\fleet-deploy.ps1 -Mode Update            # dry run, lists what would change
.\tools\fleet-deploy.ps1 -Mode Update -Apply     # pushes and verifies
.\tools\fleet-deploy.ps1 -Mode Update -Apply -Only kitchen
```

`ota-update.ps1` writes `/system/chrome/rw/runtime` and the golden copy only. It
never reflashes mtd9 and never touches the MCU.

Pass `-SpeakerCtl`, `-HealthCredentials` and `-HealthDeviceId` to check the
existing paired TLS connection and fresh MCU output-mode readback before upload and before
confirming the new daemon. The credential store must already be paired to
that room. Without these options, the updater checks process ownership, the
executable digest and TCP reachability.

## What none of this does

- It does not remove the stock software. `USE_STOCK` in
  `/system/chrome/rw/` still selects it, and the stock files stay in place as
  the rollback.
- It does not change the LED. That needs the MCU application patch described in
  `docs/LED-STATES-AND-MCU-OVERRIDE.md`, flashed over SWD.
- It does not make a first contact with a stock unit: there is no authenticated
  channel there until a key is installed.
- It does not change the pairing PIN. `start_new_stack.sh` still launches
  `speakerd` with `SPEAKER_PAIRING_PIN=12345678` unless the environment says
  otherwise, so every room that uses that script has the same PIN. That is a
  fleet-wide secret and should be made per-device; it is not part of this
  tooling yet.

`tools\bundle\` and `tools\backups\` hold binaries and flash dumps; both are
untracked.
