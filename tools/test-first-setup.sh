#!/bin/sh
# Run only the configuration helpers. Never invoke the device network manager.
set -eu
script="$(dirname "$0")/../build/armv7-runtime/network-manager.sh"
sh -n "$script"
P=$(mktemp -d)
trap 'rm -f "$P/wpa.conf" "$P/wpa.conf.new" "$P/setup-wifi.key" "$P/helpers.sh"; rmdir "$P"' EXIT
sed -n '/^first_setup_open() {/,/^start_ap() {/p' "$script" | sed '$d' > "$P/helpers.sh"
. "$P/helpers.sh"
setup_window_active() { first_setup_open "$tick"; }
tick=0
[ "$(write_ap_security)" = "$(printf 'wpa=0\nap_isolate=1')" ]
[ ! -e "$P/setup-wifi.key" ]
tick=299
setup_window_active
printf 'fixture-only-12345678901' > "$P/setup-wifi.key"
assert_protected() {
  config=$(write_ap_security)
  printf '%s\n' "$config" | grep -qx 'wpa=2'
  printf '%s\n' "$config" | grep -qx 'wpa_key_mgmt=WPA-PSK'
  printf '%s\n' "$config" | grep -qx 'wpa_passphrase=fixture-only-12345678901'
}
tick=300
assert_protected
tick=invalid
assert_protected
tick=10
: > "$P/wpa.conf.new"
assert_protected
mv "$P/wpa.conf.new" "$P/wpa.conf"
assert_protected
printf 'saved-profile' > "$P/wpa.conf"
assert_protected
echo 'First setup and protected recovery checks passed'
