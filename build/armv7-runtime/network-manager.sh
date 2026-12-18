#!/bin/busybox sh
# One owner for STA, AP and DHCP. The watchdog invokes tick every 15 seconds.
set -eu
umask 077
B=/bin/busybox
P=/system/chrome/rw
R=$P/runtime
Q=$R/network-queue
D=/dev/lithe-network
export LD_LIBRARY_PATH=/lib:/system/lib
export PATH=/bin:/system/bin:/usr/bin:/sbin
$B mkdir -p "$D" "$Q"
$B chmod 755 "$D"
exec 9>"$D/lock"
if [ "${1:-tick}" = boot ] || [ "${1:-tick}" = rejoin ]; then
  # An explicit recovery must wait for a running tick to finish.
  $B flock 9
else
  $B flock -n 9 || exit 0
fi

ap_failure() {
  # Keep only the latest failed stage, with no credentials or command output.
  if [ "$($B cat "$P/setup-failure" 2>/dev/null || true)" != "$1" ]; then
    printf '%s\n' "$1" > "$P/setup-failure.new" &&
      $B mv "$P/setup-failure.new" "$P/setup-failure" &&
      $B sync
  fi
  echo "Setup AP failed at $1"
}

station_ready() {
  [ "$(cat /sys/class/net/wlan0/carrier 2>/dev/null)" = 1 ] &&
    $B timeout -t 3 iw dev wlan0 link 2>/dev/null | $B grep -q "^Connected to " &&
    $B ip -4 addr show dev wlan0 | $B grep -q "inet "
}

stop_ap() {
  $B killall hostapd dnsmasq 2>/dev/null || true
  $B rm -f /data/wifi/p2p0 "$D/ctrl/p2p0" "$D/ap-ticks" 2>/dev/null || true
  $B ifconfig p2p0 0.0.0.0 down 2>/dev/null || true
}
owns_station_dhcp() {
  case "${1:-}" in ''|*[!0-9]*) return 1 ;; esac
  $B test -r "/proc/$1/cmdline" &&
    $B tr '\000' '\n' < "/proc/$1/cmdline" | $B grep -Fxq "$D/udhcpc.pid"
}

stop_station_dhcp() {
  station_pid=$($B cat "$D/udhcpc.pid" 2>/dev/null || true)
  if owns_station_dhcp "$station_pid"; then
    $B kill -TERM "$station_pid" 2>/dev/null || true
    $B sleep 1
    if owns_station_dhcp "$station_pid"; then
      $B kill -KILL "$station_pid" 2>/dev/null || true
    fi
  fi
  $B rm -f "$D/udhcpc.pid"
}

stop_sta() {
  # Android init owners are stopped during boot. Only terminate the
  # standalone clients here; a setup request must not block on init.
  stop_station_dhcp
  $B killall net_mgr wpa_supplicant dhcpcd 2>/dev/null || true
  $B ifconfig wlan0 0.0.0.0 up
}
join_sta() {
  [ -s "$1" ] || return 1
  stop_ap
  stop_sta || return 1
  $B mkdir -p /data/wifi
  $B chmod 755 /data/wifi
  $B cp "$1" /data/wifi/wpa.conf || return 1
  $B cp "$1" /data/wifi/wpa_supplicant.conf || return 1
  $B chown 1010:1010 /data/wifi/wpa.conf /data/wifi/wpa_supplicant.conf 2>/dev/null || true
  $B chmod 644 /data/wifi/wpa.conf /data/wifi/wpa_supplicant.conf
  /system/bin/iwpriv wlan0 deepsleep 0 2>/dev/null || true
  /system/bin/iwconfig wlan0 power off 2>/dev/null || true
  /system/bin/mlanutl wlan0 psmode 0 2>/dev/null || true
  /bin/wpa_supplicant -B -Dnl80211 -iwlan0 -c/data/wifi/wpa.conf 9>&- >"$D/station.log" 2>&1 || return 1
  count=0
  until iw dev wlan0 link 2>/dev/null | $B grep -q "^Connected to "; do
    [ "$count" -lt 20 ] || return 1
    $B sleep 1
    count=$((count+1))
  done
  # Keep the client that acquired the lease alive for renewal. Starting a
  # second client would deconfigure wlan0 as the services come online.
  dhcp_host=$(
    $B head -n 1 "$P/device_name" 2>/dev/null |
      $B tr '[:upper:]' '[:lower:]' |
      $B sed 's/[^a-z0-9]/-/g; s/-\+/-/g; s/^-//; s/-$//' |
      $B cut -c1-32 || true
  )
  [ -n "$dhcp_host" ] || dhcp_host=audiocast
  $B hostname "$dhcp_host" 2>/dev/null || true
  $B setsid $B udhcpc -x "hostname:$dhcp_host" -i wlan0 -s "$R/udhcpc.sh" -t 4 -T 3 -f -n -p "$D/udhcpc.pid" 9>&- >"$D/dhcp.log" 2>&1 </dev/null &
  dhcp_pid=$!
  printf '%s\n' "$dhcp_pid" > "$D/udhcpc.pid"
  count=0
  until $B ip -4 addr show dev wlan0 | $B grep -q "inet "; do
    if [ "$count" -ge 14 ] || ! $B kill -0 "$dhcp_pid" 2>/dev/null; then
      stop_station_dhcp
      return 1
    fi
    $B sleep 1
    count=$((count+1))
  done
  if ! station_ready; then
    stop_station_dhcp
    return 1
  fi
  return 0
}

# The watchdog checks the window on each tick. Use uptime so a daemon
# restart or a failed join cannot extend unauthenticated association.
first_setup_open() {
  [ ! -e "$P/wpa.conf" ] && [ ! -e "$P/wpa.conf.new" ] || return 1
  case "${1:-}" in ''|*[!0-9]*) return 1 ;; esac
  [ "$1" -lt 300 ]
}

setup_window_active() {
  read -r uptime_s rest < /proc/uptime || return 1
  first_setup_open "${uptime_s%%.*}"
}

write_ap_security() {
  if setup_window_active; then
    # Network association only. Control and Wi-Fi writes still require pairing.
    printf 'wpa=0\nap_isolate=1\n'
    return
  fi
  if [ ! -s "$P/setup-wifi.key" ]; then
    $B od -An -N12 -tx1 /dev/urandom | $B tr -d ' \n' > "$P/setup-wifi.key.new"
    if [ "$($B wc -c < "$P/setup-wifi.key.new")" -ne 24 ] ||
       ! $B mv "$P/setup-wifi.key.new" "$P/setup-wifi.key"; then
      return 1
    fi
  fi
  setup_key=$(cat "$P/setup-wifi.key") || return 1
  [ -n "$setup_key" ] || return 1
  cat <<EOF
wpa=2
wpa_key_mgmt=WPA-PSK
rsn_pairwise=CCMP
wpa_passphrase=$setup_key
EOF
}

start_ap() {
  mac4=$($B awk -F: '{print toupper($5 $6)}' /sys/class/net/wlan0/address)
  [ "${#mac4}" = 4 ] || { ap_failure interface-address; return 1; }
  $B mkdir -p /data/wifi || { ap_failure configuration; return 1; }
  $B chmod 755 /data/wifi || { ap_failure configuration; return 1; }
  cat > "$D/hostapd.conf" <<EOF || { ap_failure configuration; return 1; }
interface=p2p0
country_code=00
driver=nl80211
ssid=Lithe-Setup-$mac4
hw_mode=g
channel=6
ieee80211n=1
ctrl_interface=/data/wifi
ignore_broadcast_ssid=0
auth_algs=1
EOF
  write_ap_security >> "$D/hostapd.conf" || { ap_failure setup-key; return 1; }
  $B chown 1010:1010 "$D/hostapd.conf" 2>/dev/null || true
  $B chmod 644 "$D/hostapd.conf" || { ap_failure configuration; return 1; }
  stop_sta || { ap_failure station-stop; return 1; }
  stop_ap
  $B ifconfig p2p0 192.168.43.1 netmask 255.255.255.0 up || { ap_failure interface; return 1; }
  /bin/hostapd -B "$D/hostapd.conf" 9>&- >"$D/ap.log" 2>&1 || { ap_failure hostapd; return 1; }
  /system/bin/dnsmasq --conf-file=/dev/null --port=0 --bind-interfaces --interface=p2p0 --except-interface=lo --dhcp-range=192.168.43.100,192.168.43.155,255.255.255.0,12h --dhcp-leasefile="$D/leases" --pid-file="$D/dhcp.pid" --user=root 9>&- >"$D/ap-dhcp.log" 2>&1 || { ap_failure dhcp; return 1; }
  count=0
  until ap_healthy; do
    [ "$count" -lt 5 ] || { ap_failure readiness; return 1; }
    $B sleep 1
    count=$((count+1))
  done
  echo 0 > "$D/ap-ticks"
}

ap_iface_mode_ok() {
  if ! iw dev p2p0 info >"$D/ap-info.log" 2>&1; then
    return 0
  fi
  if $B grep -Eq '^[[:space:]]*type[[:space:]]+' "$D/ap-info.log"; then
    $B grep -Eq '^[[:space:]]*type (AP|P2P-GO)$' "$D/ap-info.log"
    return $?
  fi
  return 0
}

ap_healthy() {
  $B pidof hostapd >/dev/null && $B pidof dnsmasq >/dev/null &&
    [ -S /data/wifi/p2p0 ] &&
    $B ip -4 addr show dev p2p0 | $B grep -q '192[.]168[.]43[.]1/' &&
    ap_iface_mode_ok
}

ap_has_clients() {
  iw dev p2p0 station dump 2>/dev/null | $B grep -q "^Station "
}

# A normal reboot retries the last known-good network. Ignore a stale
# setup-only request from an interrupted transition on a previous build.
force_sta=0
force_rejoin=0
case "${1:-tick}" in
  boot|rejoin)
    force_sta=1
    [ "${1:-tick}" = rejoin ] && force_rejoin=1
    $B rm -f "$P/setup-requested" "$D/setup-requested" "$D/ap-ticks"
    if [ -s "$Q/pending" ] && [ "$($B head -1 "$Q/pending")" = setup ]; then
      $B rm -f "$Q/pending"
    fi
    if [ "$force_rejoin" -eq 1 ]; then
      stop_sta || true
      $B ifconfig wlan0 0.0.0.0 down 2>/dev/null || true
      $B sleep 1
    fi
    ;;
esac
if [ -s "$Q/pending" ]; then
  if [ "$($B head -1 "$Q/pending")" = setup ]; then
    $B touch "$D/setup-requested"
  elif join_sta "$Q/pending"; then
    $B cp "$Q/pending" "$P/wpa.conf.new"
    $B chmod 644 "$P/wpa.conf.new"
    $B mv "$P/wpa.conf.new" "$P/wpa.conf"
    name=$($B sed -n '1s/^# name=//p' "$Q/pending")
    if [ -n "$name" ]; then printf '%s\n' "$name" > "$P/device_name.new"; $B mv "$P/device_name.new" "$P/device_name"; fi
    $B rm -f "$D/setup-requested" "$Q/pending"
    $B sync
    echo 'Wi-Fi candidate joined and committed'
    exit 0
  else
    echo 'Wi-Fi candidate failed; keeping previous profile'
  fi
  $B rm -f "$Q/pending"
  if start_ap; then exit 0; fi
  echo 'Setup AP startup failed; trying last working station profile'
  $B rm -f "$D/setup-requested"
  join_sta "$P/wpa.conf"
  exit $?
fi

if [ "$force_rejoin" -eq 0 ] && [ ! -f "$D/setup-requested" ] && station_ready; then exit 0; fi
# Stop an expired open AP before trying to start its protected replacement,
# including when a client remains associated or the key cannot be read.
if [ -f "$D/hostapd.conf" ] && $B grep -qx 'wpa=0' "$D/hostapd.conf" && ! setup_window_active; then
  stop_ap
fi
if [ "$force_sta" -eq 0 ] && ap_healthy; then
  # A setup client can stay as long as it is associated. Once the AP
  # is idle for three minutes, retry the saved network, even when setup
  # was requested explicitly. With no saved profile it stays available.
  if [ ! -s "$P/wpa.conf" ] || ap_has_clients; then
    echo 0 > "$D/ap-ticks"
    exit 0
  fi
  ticks=$($B cat "$D/ap-ticks" 2>/dev/null || echo 0)
  case "$ticks" in ''|*[!0-9]*) ticks=0 ;; esac
  ticks=$((ticks + 1))
  if [ "$ticks" -lt 12 ]; then
    echo "$ticks" > "$D/ap-ticks"
    exit 0
  fi
  $B rm -f "$D/setup-requested"
  echo 0 > "$D/ap-ticks"
  echo 'Setup AP idle; retrying saved Wi-Fi'
fi
if [ ! -f "$D/setup-requested" ] && join_sta "$P/wpa.conf"; then exit 0; fi
if ! start_ap; then
  echo 'AP unavailable; retrying saved Wi-Fi'
  $B rm -f "$D/setup-requested"
  join_sta "$P/wpa.conf"
fi
