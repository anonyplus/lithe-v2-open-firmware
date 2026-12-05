#requires -Version 5.1
<#
.SYNOPSIS
Catch a speaker during its ~8-11s early-boot Wi-Fi window (before start_new_stack.sh
stops stock net_mgr) to capture setup-wifi.key, preserve wpa.conf, and initialize golden.

.DESCRIPTION
When a freshly flashed speaker lacks /system/chrome/rw/wpa.conf, /system/bin/startup.sh
still runs stock net_mgr + wifiloader and starts Dropbear SSH on port 22 before
start_new_stack.sh sleeps 8 seconds and tears down stock Wi-Fi. Running this script
right before power-cycling the speaker polls port 22 rapidly and executes a single
atomic recovery command over /bin/busybox sh the instant SSH becomes reachable.
#>
[CmdletBinding()]
param(
    [string]$TargetIP = "192.0.2.45",
    [string]$SSHKey = (Join-Path $env:USERPROFILE "lithe-backups\speaker-ssh\id_rsa"),
    [string]$SaveDir = (Join-Path $env:USERPROFILE "lithe-backups\bedroom-1-backup"),
    [int]$TimeoutSeconds = 180
)

$ErrorActionPreference = "Stop"
if (!(Test-Path -LiteralPath $SSHKey)) { throw "Missing SSH key '$SSHKey'." }
New-Item -ItemType Directory -Force -Path $SaveDir | Out-Null

$sshArgs = @(
    "-i", $SSHKey,
    "-o", "IdentitiesOnly=yes",
    "-o", "BatchMode=yes",
    "-o", "StrictHostKeyChecking=yes",
    "-o", "ConnectTimeout=2",
    "root@$TargetIP",
    "/bin/busybox sh"
)

$recoverScript = @'
set -u
B=/bin/busybox
P=/system/chrome/rw
R=$P/runtime
G=$P/golden
if $B test -s "$P/setup-wifi.key"; then
  printf 'SETUP_WIFI_KEY=%s\n' "$($B cat "$P/setup-wifi.key")"
fi
for profile in /data/wifi/wpa_supplicant.conf /data/wifi/wpa.conf; do
  if $B test -s "$profile" && $B grep -q 'network[[:space:]]*=' "$profile"; then
    $B cp "$profile" "$P/wpa.conf.tmp"
    $B chmod 600 "$P/wpa.conf.tmp"
    $B mv "$P/wpa.conf.tmp" "$P/wpa.conf"
    echo "WPA_SAVED_FROM=$profile"
    break
  fi
done
if $B test ! -s "$G/SHA256SUMS"; then
  S=$P/golden.bootstrap
  $B rm -rf "$S"
  $B mkdir -p "$S/bin"
  ok=1
  for f in bin/speakerd bin/bt-hci-proxy bin/lithe-watchdog start_new_stack.sh network-manager.sh udhcpc.sh restore-golden.sh shairport-sync.conf; do
    if $B test -s "$R/$f"; then
      $B cp -p "$R/$f" "$S/$f"
    else
      ok=0
    fi
  done
  if $B test "$ok" -eq 1; then
    (cd "$S" && $B sha256sum bin/speakerd bin/bt-hci-proxy bin/lithe-watchdog start_new_stack.sh network-manager.sh udhcpc.sh restore-golden.sh shairport-sync.conf > SHA256SUMS) && $B mv "$S" "$G" && echo "GOLDEN_CREATED"
  fi
fi
$B sync
echo "BOOT_RECOVERY_DONE"
'@.Replace("`r`n", "`n")

Write-Host "Waiting for $TargetIP:22 (power-cycle the speaker now; timeout ${TimeoutSeconds}s)..."
$deadline = (Get-Date).AddSeconds($TimeoutSeconds)
$attempts = 0
while ((Get-Date) -lt $deadline) {
    $attempts++
    $tcp = [System.Net.Sockets.TcpClient]::new()
    $connected = $false
    try {
        $ar = $tcp.BeginConnect($TargetIP, 22, $null, $null)
        if ($ar.AsyncWaitHandle.WaitOne(200, $false) -and $tcp.Connected) {
            $tcp.EndConnect($ar)
            $connected = $true
        }
    } catch {} finally {
        $tcp.Close()
    }
    if ($connected) {
        Write-Host "Port 22 OPEN on attempt $attempts — running recovery command!"
        $out = ($recoverScript | & ssh.exe @sshArgs 2>&1) -join "`n"
        Write-Host $out
        if ($out -match 'SETUP_WIFI_KEY=([0-9a-fA-F]{8,63})') {
            $keyPath = Join-Path $SaveDir "setup-wifi.key"
            [IO.File]::WriteAllText($keyPath, $Matches[1] + "`n", (New-Object System.Text.UTF8Encoding($false)))
            Write-Host "Saved Setup AP key to $keyPath"
        }
        if ($out -match 'BOOT_RECOVERY_DONE') {
            Write-Host "Recovery succeeded!"
            exit 0
        }
    }
    Start-Sleep -Milliseconds 150
}
Write-Host "Timed out after ${TimeoutSeconds}s without seeing $TargetIP:22."
exit 1
