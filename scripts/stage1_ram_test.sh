#!/bin/sh
# RAM preflight and optional bounded SIMULATED process trial. No device opens,
# service handover, Bluetooth changes, audio playback or persistent installation.
# Staging in RAM does not make arbitrary hardware commands non-persistent.
set -u

case "${1:-}" in
  --help)
    echo "Usage: sh stage1_ram_test.sh [--simulate|--simulate-sources]"
    echo "Default: read-only platform checks. --simulate: verified unprivileged 45s trial."
    echo "Requires /fw tmpfs, staged speakerd + benchlaunch and SPEAKER_DEV_TOKEN, SPEAKERD_SHA256, BENCHLAUNCH_SHA256."
    exit 0 ;;
  --live)
    echo "Live handover is not implemented by this script. It cannot certify UART/audio ownership or restore." >&2
    exit 2 ;;
  ""|--simulate|--simulate-sources) ;;
  *) echo "Unknown option; use --help" >&2; exit 2 ;;
esac

STAGE_DIR=/fw/stage1_test
FAIL=0
check() {
  if "$@"; then printf '[PASS] %s\n' "$*"; else printf '[FAIL] %s\n' "$*"; FAIL=$((FAIL+1)); fi
}

echo "Stage 1 platform preflight; no physical integration is claimed."
printf 'Kernel: '; uname -r
printf 'Architecture: '; uname -m
check test "$(uname -s)" = Linux
check test "$(uname -m)" = armv7l
check test "$(uname -r)" = 3.8.13-mrvl
# df also succeeds for a directory on NAND. Check the actual mount first.
check awk '$2 == "/fw" && $3 == "tmpfs" {found=1} END {exit !found}' /proc/mounts
check test -d "$STAGE_DIR"
check test ! -L "$STAGE_DIR"
check test -x "$STAGE_DIR/speakerd"
check test -x "$STAGE_DIR/benchlaunch"
echo "ALSA inventory (presence is not playback/ownership proof):"
cat /proc/asound/cards 2>/dev/null || true
echo "Bluetooth inventory (presence is not a BlueZ compatibility test):"
ls /sys/class/bluetooth 2>/dev/null || true
echo "This script has not changed MCU settings, stock services, radio state or storage."
[ "$FAIL" -eq 0 ] || exit 1
case "${1:-}" in
  --simulate|--simulate-sources) ;;
  *) exit 0 ;;
esac

if [ "$(id -u)" -eq 0 ]; then
  echo "The bounded trial requires an existing unprivileged maintenance account." >&2
  exit 2
fi
TOKEN=${SPEAKER_DEV_TOKEN:-}
if [ "${#TOKEN}" -lt 32 ]; then
  echo "Supply a fresh SPEAKER_DEV_TOKEN of at least 32 characters in the environment." >&2
  exit 2
fi
if [ -z "${SPEAKERD_SHA256:-}" ] || [ -z "${BENCHLAUNCH_SHA256:-}" ]; then
  echo "Supply SPEAKERD_SHA256 and BENCHLAUNCH_SHA256 from the trusted build." >&2
  exit 2
fi
for DIGEST in "$SPEAKERD_SHA256" "$BENCHLAUNCH_SHA256"; do
  case "$DIGEST" in *[!0123456789abcdef]*|"") echo "Invalid build digest" >&2; exit 2;; esac
  [ "${#DIGEST}" -eq 64 ] || { echo "Invalid digest length" >&2; exit 2; }
done
printf '%s  %s\n' "$BENCHLAUNCH_SHA256" "$STAGE_DIR/benchlaunch" | sha256sum -c - || exit 1
echo "Starting a 45-second loopback simulation; MCU replies are in-memory fixtures."
# Pins the executable inode/digest, forces simulation and uses a deadline plus
# Linux parent-death cleanup. No --token flag exists in speakerd.
EXTRA_ARGS=""
if [ "${1:-}" = --simulate-sources ]; then
  EXTRA_ARGS="-simulate-sources"
fi
exec "$STAGE_DIR/benchlaunch" -speakerd "$STAGE_DIR/speakerd" \
  -sha256 "$SPEAKERD_SHA256" -lifetime 45s $EXTRA_ARGS
