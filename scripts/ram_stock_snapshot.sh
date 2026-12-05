#!/bin/sh
# Read-only /proc inventory. Save stdout in /fw or collect it over maintenance
# access; it contains private process/device metadata. No settings/control calls.
set -u
TRIAL_PID=${1:-}
case "$TRIAL_PID" in *[!0-9]*) echo 'Invalid trial PID' >&2; exit 2;; esac
printf 'schema\t1\n'
printf 'trial_requested\t%s\n' "$TRIAL_PID"
printf 'boot\t'; cat /proc/sys/kernel/random/boot_id || exit 1
printf 'uptime\t'; awk '{print $1}' /proc/uptime || exit 1
printf 'fw_type\t'; awk '$2=="/fw" {print $3; found=1} END {if(!found) print "missing"}' /proc/mounts
VISIBLE=complete
for DIR in /proc/[0-9]*; do
  [ -r "$DIR/comm" ] || continue
  IFS= read -r NAME < "$DIR/comm" || continue
  case "$NAME" in luci*|cast_shell*|spotify*|Spotify*|mDNSResponder*|wpa_supplicant*|bluetooth*|mediaserver*) ;;
    *) continue;; esac
  PID=${DIR#/proc/}
  START=$(awk '{print $22}' "$DIR/stat" 2>/dev/null) || { VISIBLE=incomplete; continue; }
  printf 'stock\t%s\t%s\t%s\n' "$NAME" "$PID" "$START"
  for FD in "$DIR"/fd/*; do
    [ -e "$FD" ] || [ -L "$FD" ] || continue
    TARGET=$(readlink "$FD" 2>/dev/null) || { VISIBLE=incomplete; continue; }
    case "$TARGET" in /dev/ttyS*|/dev/snd/*|/dev/mtd*|/dev/i2c*|/dev/gpiochip*|/dev/mem)
      printf 'owner\t%s\t%s\t%s\n' "$NAME" "$PID" "$TARGET";; esac
  done
  # /proc/other-user/fd symlinks may be hidden from an unprivileged collector.
  [ -r "$DIR/fd" ] && [ -x "$DIR/fd" ] || VISIBLE=incomplete
done
printf 'visibility\t%s\n' "$VISIBLE"
if [ -z "$TRIAL_PID" ]; then printf 'trial_state\tnot_requested\n'; exit 0; fi
DIR=/proc/$TRIAL_PID
if [ ! -e "$DIR/stat" ]; then printf 'trial_state\tabsent\n'; exit 0; fi
printf 'trial_state\tpresent\n'
EXE=$(readlink "$DIR/exe" 2>/dev/null) || { printf 'trial_error\texe_unreadable\n'; exit 1; }
SHA=$(sha256sum "$DIR/exe" 2>/dev/null | awk '{print $1}')
printf 'trial\t%s\t%s\t%s\n' "$TRIAL_PID" "$EXE" "$SHA"
for FD in "$DIR"/fd/*; do
  TARGET=$(readlink "$FD" 2>/dev/null) || { printf 'trial_error\tfd_unreadable\n'; continue; }
  case "$TARGET" in /dev/ttyS*|/dev/snd/*|/dev/mtd*|/dev/i2c*|/dev/gpiochip*|/dev/mem)
    printf 'trial_error\thardware_device_open\n';;
    socket:*)
      INODE=$(printf '%s' "$TARGET" | tr -cd '0-9')
      for NET in tcp tcp6 udp udp6; do
        [ -r "$DIR/net/$NET" ] || continue
        awk -v inode="$INODE" -v kind="$NET" '$10==inode {print "trial_socket\t" kind "\t" $2 "\t" $4}' "$DIR/net/$NET"
      done;;
  esac
done
