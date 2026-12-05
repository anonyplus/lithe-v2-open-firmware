#requires -Version 5.1
<#
.SYNOPSIS
Fast, single-command stock-to-custom provisioning for a Lithe V2 speaker.

.DESCRIPTION
Automates the entire conversion of a stock Lithe V2 speaker in one command:
  1. (Optional -RefreshBundle) Refreshes tools\bundle\room-bundle.tar.gz and
     tools\release.json from the donor speaker (default 192.0.2.55).
  2. Stages temporary key-only Dropbear SSH over the stock TCP/23 dispatcher
     (skipped automatically if port 22 is already open).
  3. Pins the speaker's ed25519 host key in ~/.ssh/known_hosts.
  4. Verifies the target is on the same Wi-Fi SSID as the donor and copies
     /system/chrome/rw/wpa.conf directly over SSH if missing (without writing
     credentials to the workstation).
  5. Writes /system/chrome/rw/device_id.
  6. Runs bootstrap-room.ps1 -Apply (full mtd9 backup, runtime bundle, Golden
     8/8 snapshot, setup-wifi.key backup, mtd9 flash + SHA256 verify, reboot,
     and post-boot verification).
  7. Registers the room in tools\rooms.local.json.

.EXAMPLE
.\tools\provision-stock-room.ps1 -TargetIP 192.0.2.203 -ExpectedMac cc:90:93:2c:67:e8 -RoomName "Living Dining Speaker" -DeviceId living-dining -RefreshBundle
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)][string]$TargetIP,
    [Parameter(Mandatory = $true)][string]$ExpectedMac,
    [Parameter(Mandatory = $true)][string]$RoomName,
    [Parameter(Mandatory = $true)][string]$DeviceId,
    [string]$DonorIP = "192.0.2.55",
    [string]$SSHKey = (Join-Path $env:USERPROFILE "lithe-backups\speaker-ssh\id_rsa"),
    [switch]$RefreshBundle,
    [switch]$AllowStockMismatch,
    [switch]$Force
)

$ErrorActionPreference = "Stop"
if ($DeviceId -notmatch '^[a-z0-9][a-z0-9-]{0,31}$') {
    throw "Invalid DeviceId '$DeviceId': must match ^[a-z0-9][a-z0-9-]{0,31}$."
}
$scriptDir = $PSScriptRoot
$repoRoot = Split-Path -Parent $scriptDir
$bundleArchive = Join-Path $scriptDir "bundle\room-bundle.tar.gz"
$pubKey = "$SSHKey.pub"
if (!(Test-Path -LiteralPath $SSHKey)) { throw "Missing SSH private key '$SSHKey'." }
if (!(Test-Path -LiteralPath $pubKey)) { throw "Missing SSH public key '$pubKey'." }

function Test-TcpPort([string]$HostIp, [int]$Port, [int]$TimeoutMs = 600) {
    $tcp = [System.Net.Sockets.TcpClient]::new()
    try {
        $ar = $tcp.BeginConnect($HostIp, $Port, $null, $null)
        return ($ar.AsyncWaitHandle.WaitOne($TimeoutMs, $false) -and $tcp.Connected)
    } catch {
        return $false
    } finally {
        $tcp.Close()
    }
}

# 1. Optionally refresh bundle & release.json from DonorIP
if ($RefreshBundle -or !(Test-Path -LiteralPath $bundleArchive)) {
    Write-Host "[1/6] Refreshing room bundle from donor $DonorIP..."
    & powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $scriptDir "build-room-bundle.ps1") -DonorIP $DonorIP -SSHKey $SSHKey -Force
    if ($LASTEXITCODE -ne 0) { throw "build-room-bundle.ps1 failed." }

    $releasePath = Join-Path $scriptDir "release.json"
    $rel = Get-Content -LiteralPath $releasePath -Raw | ConvertFrom-Json
    $speakerdPath = Join-Path $repoRoot "build\armv7-runtime\speakerd"
    $btProxyPath = Join-Path $repoRoot "build\armv7-runtime\bin\bt-hci-proxy"
    $wdPath = Join-Path $repoRoot "build\armv7-runtime\bin\lithe-watchdog"
    $rel.pinnedAt = (Get-Date).ToString("yyyy-MM-dd")
    $rel.name = "lithe-v2-runtime-$($rel.pinnedAt)"
    if (Test-Path -LiteralPath $speakerdPath) { $rel.runtime.speakerd = (Get-FileHash $speakerdPath -Algorithm SHA256).Hash.ToLower() }
    if (Test-Path -LiteralPath $btProxyPath) { $rel.runtime.'bin/bt-hci-proxy' = (Get-FileHash $btProxyPath -Algorithm SHA256).Hash.ToLower() }
    if (Test-Path -LiteralPath $wdPath) { $rel.runtime.'bin/lithe-watchdog' = (Get-FileHash $wdPath -Algorithm SHA256).Hash.ToLower() }
    $rel.bundle.bytes = (Get-Item -LiteralPath $bundleArchive).Length
    $rel.bundle.sha256 = (Get-FileHash $bundleArchive -Algorithm SHA256).Hash.ToLower()
    $rel | ConvertTo-Json -Depth 5 | Set-Content -LiteralPath $releasePath -Encoding UTF8
    Write-Host "  Updated release.json (speakerd $($rel.runtime.speakerd.Substring(0,12))..., bundle $($rel.bundle.sha256.Substring(0,12))...)"
} else {
    Write-Host "[1/6] Using existing bundle $bundleArchive"
}

# 2. Stage temporary key-only Dropbear SSH if port 22 is closed
if (!(Test-TcpPort $TargetIP 22)) {
    Write-Host "[2/6] Staging temporary key-only Dropbear SSH on $TargetIP via stock TCP/23..."
    $pyStage = @'
import http.server, os, socket, sys, tarfile, threading, time
from pathlib import Path

target_ip = sys.argv[1]
bundle = Path(sys.argv[2])
pub_bytes = Path(sys.argv[3]).read_bytes()

with tarfile.open(bundle, 'r:gz') as tf:
    member = next(m for m in tf.getmembers() if m.name.endswith('bin/dropbearmulti'))
    dropbear_bytes = tf.extractfile(member).read()

probe_s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
probe_s.connect((target_ip, 80))
local_ip = probe_s.getsockname()[0]
probe_s.close()

done_evt = threading.Event()

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == '/s':
            data = stage_sh
        elif self.path == '/dropbearmulti':
            data = dropbear_bytes
        elif self.path == '/authorized_keys':
            data = pub_bytes
        elif self.path == '/done':
            data = b'ok\n'
            done_evt.set()
        else:
            self.send_response(404)
            self.end_headers()
            return
        self.send_response(200)
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)
    def log_message(self, *args):
        pass

srv = http.server.HTTPServer(('0.0.0.0', 0), Handler)
port = srv.server_address[1]
stage_sh = f"""#!/bin/busybox sh
B=/bin/busybox
$B mkdir -p /tmp/bs-ssh /data/.ssh /system/chrome/rw/ssh
$B chmod 700 /data/.ssh /system/chrome/rw/ssh
$B wget -q -O /tmp/bs-ssh/dropbearmulti http://{local_ip}:{port}/dropbearmulti
$B chmod 755 /tmp/bs-ssh/dropbearmulti
$B ln -sf /tmp/bs-ssh/dropbearmulti /tmp/bs-ssh/dropbear
$B ln -sf /tmp/bs-ssh/dropbearmulti /tmp/bs-ssh/dropbearkey
$B wget -q -O /data/.ssh/authorized_keys http://{local_ip}:{port}/authorized_keys
$B cp /data/.ssh/authorized_keys /system/chrome/rw/ssh/authorized_keys
$B chmod 600 /data/.ssh/authorized_keys /system/chrome/rw/ssh/authorized_keys
if $B test ! -s /system/chrome/rw/ssh/dropbear_ed25519_host_key; then
  /tmp/bs-ssh/dropbearkey -t ed25519 -f /system/chrome/rw/ssh/dropbear_ed25519_host_key >/tmp/bs-ssh/key.log 2>&1
  $B chmod 600 /system/chrome/rw/ssh/dropbear_ed25519_host_key
fi
$B killall dropbear 2>/dev/null || true
/tmp/bs-ssh/dropbear -s -g -p 22 -r /system/chrome/rw/ssh/dropbear_ed25519_host_key -P /tmp/dropbear.pid >/tmp/bs-ssh/db.log 2>&1
$B wget -q -O /dev/null http://{local_ip}:{port}/done || true
""".encode('utf-8')

threading.Thread(target=srv.serve_forever, daemon=True).start()
for attempt in range(1, 6):
    try:
        with socket.create_connection((target_ip, 23), timeout=6.0) as conn:
            conn.settimeout(1.0)
            banner = b""
            started = time.time()
            while b"CONNECTED!!" not in banner and time.time() - started < 6.0:
                try:
                    c = conn.recv(256)
                    if not c: break
                    banner += c
                except socket.timeout:
                    continue
            if b"CONNECTED!!" in banner:
                cmd = f"/bin/busybox wget -q -O - http://{local_ip}:{port}/s | /bin/busybox sh\r\n"
                conn.sendall(cmd.encode())
                time.sleep(3.0)
                break
    except Exception:
        pass
    time.sleep(2.5)

done_evt.wait(timeout=15)
srv.shutdown()

for _ in range(10):
    try:
        with socket.create_connection((target_ip, 22), timeout=1.5):
            print("SSH_STAGED_OK")
            sys.exit(0)
    except Exception:
        time.sleep(0.5)
print("SSH_STAGE_FAILED", file=sys.stderr)
sys.exit(1)
'@
    $pyOut = $pyStage | & python - $TargetIP $bundleArchive $pubKey
    if ($LASTEXITCODE -ne 0 -or ($pyOut -join "`n") -notmatch "SSH_STAGED_OK") {
        throw "Failed to stage temporary SSH on $TargetIP."
    }
    Write-Host "  Temporary key-only Dropbear SSH is active on ${TargetIP}:22"
} else {
    Write-Host "[2/6] SSH port 22 is already open on $TargetIP"
}

# 3. Pin ed25519 host key
Write-Host "[3/6] Pinning ed25519 host key for $TargetIP..."
$knownHosts = Join-Path $env:USERPROFILE ".ssh\known_hosts"
New-Item -ItemType Directory -Force -Path (Split-Path $knownHosts) | Out-Null
if (Test-Path -LiteralPath $knownHosts) {
    cmd /c "ssh-keygen -R $TargetIP -f `"$knownHosts`" >nul 2>nul"
}
$scanned = cmd /c "ssh-keyscan -t ed25519 $TargetIP 2>nul"
if (-not $scanned) { throw "Failed to scan ed25519 host key from $TargetIP." }
Add-Content -LiteralPath $knownHosts -Value $scanned

# 4. Verify hardware MAC before writing anything, then preserve Wi-Fi profile & device_id
Write-Host "[4/6] Verifying MAC $ExpectedMac and preserving /system/chrome/rw/wpa.conf + device_id='$DeviceId' on $TargetIP..."
$sshBase = @("-i", $SSHKey, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8")
$actualMac = ((& ssh.exe @sshBase "root@$TargetIP" '/bin/busybox cat /sys/class/net/wlan0/address') -join "").Trim().ToLower()
if ($actualMac -ne $ExpectedMac.Trim().ToLower()) {
    throw "MAC mismatch on ${TargetIP}: expected $($ExpectedMac.ToLower()), got '$actualMac'. Refusing to modify target."
}
$hasWpa = (& ssh.exe @sshBase "root@$TargetIP" '/bin/busybox grep -q network /system/chrome/rw/wpa.conf 2>/dev/null && echo HAS_WPA || echo NEED_WPA') -join ""
if ($hasWpa -notmatch "HAS_WPA") {
    $donorSsid = (& ssh.exe @sshBase "root@$DonorIP" 'iw dev wlan0 link | /bin/busybox grep SSID') -join ""
    $targetSsid = (& ssh.exe @sshBase "root@$TargetIP" 'iw dev wlan0 link | /bin/busybox grep SSID') -join ""
    if ([string]::IsNullOrWhiteSpace($donorSsid) -or $donorSsid.Trim() -ne $targetSsid.Trim()) {
        throw "SSID mismatch between donor ($donorSsid) and target ($targetSsid); refusing to copy wpa.conf."
    }
    $wpaB64 = ((& ssh.exe @sshBase "root@$DonorIP" '/bin/busybox base64 /system/chrome/rw/wpa.conf') -join "") -replace '\s+', ''
    if ([string]::IsNullOrWhiteSpace($wpaB64)) { throw "Failed to read base64 wpa.conf from donor $DonorIP." }
    $wpaResult = $wpaB64 | & ssh.exe @sshBase "root@$TargetIP" 'umask 077; /bin/busybox base64 -d > /system/chrome/rw/wpa.conf.tmp && /bin/busybox grep -q network /system/chrome/rw/wpa.conf.tmp && /bin/busybox chmod 600 /system/chrome/rw/wpa.conf.tmp && /bin/busybox mv /system/chrome/rw/wpa.conf.tmp /system/chrome/rw/wpa.conf && /bin/busybox sync && echo WPA_OK'
    if (($wpaResult -join "`n") -notmatch "WPA_OK") { throw "Failed to install wpa.conf on $TargetIP." }
    Write-Host "  Installed wpa.conf for $($targetSsid.Trim())"
} else {
    Write-Host "  Existing /system/chrome/rw/wpa.conf found"
}
$idResult = & ssh.exe @sshBase "root@$TargetIP" "echo '$DeviceId' > /system/chrome/rw/device_id && /bin/busybox chmod 644 /system/chrome/rw/device_id && /bin/busybox sync && echo ID_OK"
if (($idResult -join "`n") -notmatch "ID_OK") { throw "Failed to write device_id on $TargetIP." }

# 5. Run bootstrap-room.ps1 -Apply
Write-Host "[5/6] Running bootstrap-room.ps1 -Apply for '$RoomName' ($TargetIP)..."
$bsArgs = @(
    "-NoProfile", "-ExecutionPolicy", "Bypass",
    "-File", (Join-Path $scriptDir "bootstrap-room.ps1"),
    "-TargetIP", $TargetIP,
    "-ExpectedMac", $ExpectedMac,
    "-RoomName", $RoomName,
    "-SSHKey", $SSHKey,
    "-Apply"
)
if ($AllowStockMismatch) { $bsArgs += "-AllowStockMismatch" }
if ($Force) { $bsArgs += "-Force" }
& powershell @bsArgs
if ($LASTEXITCODE -ne 0) { throw "bootstrap-room.ps1 failed for $TargetIP." }

# 6. Register room in tools\rooms.local.json
Write-Host "[6/6] Updating tools\rooms.local.json..."
$roomsPath = Join-Path $scriptDir "rooms.local.json"
if (Test-Path -LiteralPath $roomsPath) {
    $inv = Get-Content -LiteralPath $roomsPath -Raw | ConvertFrom-Json
    $list = @($inv.rooms | Where-Object { $_.mac -ne $ExpectedMac.ToLower() -and $_.id -ne $DeviceId })
} else {
    $list = @()
}
$list += [pscustomobject]@{
    mac  = $ExpectedMac.ToLower()
    ip   = $TargetIP
    name = $RoomName
    id   = $DeviceId
}
[pscustomobject]@{ rooms = $list } | ConvertTo-Json -Depth 4 | Set-Content -LiteralPath $roomsPath -Encoding UTF8
Write-Host "PROVISION_COMPLETE: '$RoomName' ($DeviceId) at $TargetIP is live and registered!"
