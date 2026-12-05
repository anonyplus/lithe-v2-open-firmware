#requires -Version 5.1
<#
.SYNOPSIS
One-time per-room install of the replacement stack on a Lithe V2 speaker.

.DESCRIPTION
Takes a room that already accepts our SSH key and makes it self-hosting:

  1. preflight   - identity, partition map, space, stock state (read only)
  2. backup      - read mtd9 over SSH to a local .img.gz (always before a flash)
  3. payload     - upload the room bundle and install it in
                   /system/chrome/rw/runtime, preserving per-device state
  4. rootfs      - upload new_rootfs.img, verify its hash, flash mtd9, reboot
  5. verify      - SSH back in, check speakerd, Dropbear and the golden set

Nothing is written unless -Apply is given: the default is a dry run that prints
the plan and performs only the read-only preflight.

Prerequisite: the unit must already accept the key and its host key must be
pinned locally. onboard-speaker-ssh.ps1 only provisions Wi-Fi over existing
SSH; it does not install an SSH server on stock firmware.

What this deliberately does NOT do:
  - copy a Wi-Fi profile, pairing state, device_id or SSH host key between rooms;
  - touch the MCU;
  - delete the stock software (stock stays behind USE_STOCK as the rollback).

.PARAMETER TargetIP
Current IPv4 address of the room.

.PARAMETER ExpectedMac
WLAN MAC that this room is expected to have. The install refuses a mismatch, so
a stale DHCP lease cannot be provisioned as the wrong room.

.PARAMETER RoomName
Name written to this unit only, e.g. "Kitchen". Required for a fresh install:
the AirPlay name is rewritten from device_name at boot, so without it the room
would advertise the donor's name.

.PARAMETER AllowStockMismatch
Proceed even when the unit's stock firmware differs from the version the donor
bundle and rootfs image came from. Only use it after confirming the partition
map and kernel match.

.PARAMETER Apply
Perform the install. Without it the script is a dry run.

.PARAMETER SkipRootfs
Install payload only, for a unit whose mtd9 already carries the image.

.PARAMETER BackupOnly
With -Apply, take the mtd9 backup and stop. Use it to capture a unit before
changing anything else, or to test the backup path on its own.

.EXAMPLE
.\tools\bootstrap-room.ps1 -TargetIP 192.0.2.56 -ExpectedMac aa:bb:cc:dd:ee:00 -RoomName 'Kitchen'

.EXAMPLE
.\tools\bootstrap-room.ps1 -TargetIP 192.0.2.56 -ExpectedMac aa:bb:cc:dd:ee:00 -RoomName 'Kitchen' -Apply
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string]$TargetIP,
    [Parameter(Mandatory = $true)]
    [string]$ExpectedMac,
    [string]$RoomName = "",
    [string]$SSHKey = (Join-Path $env:USERPROFILE "lithe-backups\speaker-ssh\id_rsa"),
    [string]$BundleDir = "",
    [string]$RootfsImage = "",
    [string]$BackupDir = "",
    [switch]$SkipRootfs,
    [switch]$BackupOnly,
    [switch]$AllowStockMismatch,
    [switch]$Apply,
    [switch]$Force
)

$ErrorActionPreference = "Stop"

$scriptDir = $PSScriptRoot
if ([string]::IsNullOrWhiteSpace($scriptDir)) {
    if ($MyInvocation.MyCommand.Path) { $scriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path }
    elseif ($MyInvocation.MyCommand.Definition -and $MyInvocation.MyCommand.Definition -ne "") {
        $scriptDir = Split-Path -Parent $MyInvocation.MyCommand.Definition
    }
}
if ([string]::IsNullOrWhiteSpace($scriptDir)) { $scriptDir = (Get-Location).Path }
$repoRoot = Split-Path -Parent $scriptDir

. (Join-Path $scriptDir "release-lib.ps1")
$release = Get-ReleaseManifest (Join-Path $scriptDir "release.json")

if ([string]::IsNullOrWhiteSpace($BundleDir)) { $BundleDir = Join-Path $scriptDir "bundle" }
if ([string]::IsNullOrWhiteSpace($RootfsImage)) { $RootfsImage = Join-Path $repoRoot "build\armv7-runtime\new_rootfs.img" }
if ([string]::IsNullOrWhiteSpace($BackupDir)) { $BackupDir = Join-Path $scriptDir "backups" }

$ExpectedMac = $ExpectedMac.ToLowerInvariant()
if ($ExpectedMac -notmatch '^[a-f0-9]{2}(:[a-f0-9]{2}){5}$') { throw "ExpectedMac is not a MAC address: $ExpectedMac" }
if ($RoomName -and $RoomName -match '[\x00-\x1f\x7f"\\;&/]') { throw "RoomName contains unsupported characters." }
if ($RoomName.Contains([char]39)) { throw "RoomName cannot contain a single quote." }
if (!(Test-Path -LiteralPath $SSHKey)) { throw "Missing SSH key '$SSHKey'." }

$archive = Join-Path $BundleDir "room-bundle.tar.gz"
$manifestPath = Join-Path $BundleDir "manifest.json"
if (!(Test-Path -LiteralPath $archive)) { throw "Missing bundle '$archive'. Run build-room-bundle.ps1 first." }
if (!(Test-Path -LiteralPath $manifestPath)) { throw "Missing bundle manifest '$manifestPath'." }
$manifest = Get-Content -Raw -LiteralPath $manifestPath | ConvertFrom-Json
$archiveSha = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
$archiveSize = (Get-Item -LiteralPath $archive).Length
if ($archiveSha -ne $manifest.archive.sha256 -or $archiveSize -ne [long]$manifest.archive.bytes) {
    throw "Bundle does not match its manifest. Rebuild it with build-room-bundle.ps1 -Force."
}
$releaseProblems = @(Test-BundleArtifact $release $scriptDir $archive)
if ($releaseProblems.Count -gt 0) {
    throw "Bundle is not release '$($release.name)': $($releaseProblems -join '; '). Rebuild it, or update tools\release.json if the change is intended."
}

$rootfsSha = $release.rootfs.sha256
$rootfsBlocks = [long]$release.rootfs.bytes / 4096
if ($rootfsBlocks -ne [Math]::Floor($rootfsBlocks)) { throw "Rootfs must contain complete 4096-byte NAND pages." }
if (!$SkipRootfs) {
    if (!(Test-Path -LiteralPath $RootfsImage)) { throw "Missing rootfs image '$RootfsImage'." }
    $localRootfsSha = (Get-FileHash -LiteralPath $RootfsImage -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($localRootfsSha -ne $rootfsSha) {
        throw "Rootfs image hash $localRootfsSha does not match the pinned $rootfsSha."
    }
    $localRootfsSize = (Get-Item -LiteralPath $RootfsImage).Length
    if ($localRootfsSize -ne [long]$release.rootfs.bytes) {
        throw "Rootfs image is $localRootfsSize bytes, release expects $($release.rootfs.bytes)."
    }
}

$sshBase = @(
    "-i", $SSHKey, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
    "-o", "StrictHostKeyChecking=yes", "-o", "HostKeyAlias=$TargetIP",
    "-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=10"
)

function Invoke-Target {
    param([string]$Command, [switch]$AllowFailure)
    $previous = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $out = & ssh.exe @sshBase "root@$TargetIP" $Command 2>&1
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $previous
    }
    $text = ($out | ForEach-Object { "$_" }) -join "`n"
    if ($code -ne 0 -and !$AllowFailure) { throw "Remote command failed ($code): $text" }
    return [pscustomobject]@{ ExitCode = $code; Output = $text }
}

function Test-Tcp {
    param([int]$Port, [int]$TimeoutMs = 3000)
    $client = [System.Net.Sockets.TcpClient]::new()
    try {
        $task = $client.ConnectAsync($TargetIP, $Port)
        return $task.Wait($TimeoutMs) -and $client.Connected
    } catch {
        return $false
    } finally {
        $client.Dispose()
    }
}

function Compress-IfSmaller {
    param([string]$Path)
    $source = [IO.File]::ReadAllBytes($Path)
    $buffer = New-Object System.IO.MemoryStream
    $gzip = New-Object System.IO.Compression.GZipStream($buffer, [System.IO.Compression.CompressionLevel]::Optimal, $true)
    try { $gzip.Write($source, 0, $source.Length) } finally { $gzip.Dispose() }
    if ($buffer.Length -ge $source.Length) { return $null }
    $temp = Join-Path $env:TEMP ("upload-" + [Guid]::NewGuid().ToString("N") + ".gz")
    [IO.File]::WriteAllBytes($temp, $buffer.ToArray())
    return $temp
}

function Send-Text {
    param([string]$Command, [string]$Text)
    $previous = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $out = $Text | & ssh.exe @sshBase "root@$TargetIP" $Command 2>&1
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $previous
    }
    $joined = ($out | ForEach-Object { "$_" }) -join "`n"
    if ($code -ne 0) { throw "Remote stdin command failed ($code): $joined" }
    return $joined
}

# Base64 through stdin: the pipe is ASCII, so it survives the PS 5.1 native
# pipeline encoding, and busybox verifies the hash before the file is renamed.
function Send-File {
    param([string]$LocalPath, [string]$RemotePath)
    $bytes = [IO.File]::ReadAllBytes($LocalPath)
    $sha256 = [Security.Cryptography.SHA256]::Create()
    try { $digest = $sha256.ComputeHash($bytes) } finally { $sha256.Dispose() }
    $sha = [BitConverter]::ToString($digest).Replace("-", "").ToLowerInvariant()
    $b64 = [Convert]::ToBase64String($bytes)
    $command = "umask 077; /bin/busybox base64 -d > '$RemotePath.tmp' && /bin/busybox sha256sum '$RemotePath.tmp' | /bin/busybox cut -d' ' -f1 && /bin/busybox mv '$RemotePath.tmp' '$RemotePath'"
    $reported = (Send-Text $command $b64).Trim()
    if ($reported -ne $sha) { throw "Upload hash mismatch for $RemotePath (device $reported, local $sha)." }
    return $sha
}

# mtd9 is 60 MB. Stream it raw over SSH (a local cmd.exe would consume the
# remote pipe and 2>/dev/null as its own syntax), verify the size and the
# device's own checksum, then compress locally.
function Save-Mtd9Backup {
    New-Item -ItemType Directory -Force -Path $BackupDir | Out-Null
    $stamp = (Get-Date).ToString("yyyyMMdd-HHmmss")
    $base = Join-Path $BackupDir ("{0}-mtd9-{1}" -f ($ExpectedMac -replace ':',''), $stamp)
    $raw = "$base.img"
    $gz = "$base.img.gz"

    $sshExe = (Get-Command ssh.exe).Source
    $argLine = @(
        "-i", "`"$SSHKey`"",
        "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
        "-o", "StrictHostKeyChecking=yes", "-o", "HostKeyAlias=$TargetIP",
        "-o", "ConnectTimeout=8",
        "root@$TargetIP", "`"/bin/busybox dd if=$mtd9Device bs=65536 2>/dev/null`""
    ) -join " "
    $proc = Start-Process -FilePath $sshExe -ArgumentList $argLine -RedirectStandardOutput $raw -NoNewWindow -Wait -PassThru
    if ($proc.ExitCode -ne 0) { throw "mtd9 read failed over SSH (exit $($proc.ExitCode))." }

    $size = (Get-Item -LiteralPath $raw).Length
    if ($size -ne 62914560) {
        Remove-Item -LiteralPath $raw -Force -ErrorAction SilentlyContinue
        throw "mtd9 read returned $size bytes, expected 62914560."
    }
    $localSha = (Get-FileHash -LiteralPath $raw -Algorithm SHA256).Hash.ToLowerInvariant()
    $remoteSha = (Invoke-Target "/bin/busybox dd if=$mtd9Device bs=65536 2>/dev/null | /bin/busybox sha256sum | /bin/busybox cut -d' ' -f1").Output.Trim()
    if ($remoteSha -ne $localSha) {
        Remove-Item -LiteralPath $raw -Force -ErrorAction SilentlyContinue
        throw "mtd9 checksum mismatch: device $remoteSha, local $localSha."
    }

    $source = [System.IO.File]::OpenRead($raw)
    $target = [System.IO.File]::Create($gz)
    try {
        $gzip = New-Object System.IO.Compression.GZipStream($target, [System.IO.Compression.CompressionLevel]::Fastest)
        try { $source.CopyTo($gzip) } finally { $gzip.Dispose() }
    } finally {
        $source.Dispose()
        $target.Dispose()
    }
    Remove-Item -LiteralPath $raw -Force

    # Prove the stored file restores to the full partition before trusting it.
    $checkStream = [System.IO.File]::OpenRead($gz)
    $count = 0L
    try {
        $check = New-Object System.IO.Compression.GZipStream($checkStream, [System.IO.Compression.CompressionMode]::Decompress)
        $buffer = New-Object byte[] 1048576
        try {
            while (($read = $check.Read($buffer, 0, $buffer.Length)) -gt 0) { $count += $read }
        } finally { $check.Dispose() }
    } finally { $checkStream.Dispose() }
    if ($count -ne 62914560) {
        throw "Backup integrity check failed: $gz restores to $count bytes, expected 62914560."
    }
    return [pscustomobject]@{ Path = $gz; Bytes = $count; Sha256 = $localSha }
}

Write-Host "Preflight $TargetIP ($ExpectedMac)"
$probeCommand = @'
set -e
uname -m
/bin/busybox cat /sys/class/net/wlan0/address
/bin/busybox grep '^mtd9:' /proc/mtd
/bin/busybox grep 'NAND Image Version' /system/chrome/Software_Version 2>/dev/null || echo 'NAND Image Version: unknown'
/bin/busybox df -Pk /tmp | /bin/busybox tail -n 1
/bin/busybox df -Pk /fw | /bin/busybox tail -n 1
/bin/busybox df -Pk /system/chrome/rw | /bin/busybox tail -n 1
/bin/busybox test -d /system/chrome/rw/runtime/bin &&
  /bin/busybox test -x /system/chrome/rw/runtime/bin/speakerd && echo RUNTIME_PRESENT || echo RUNTIME_ABSENT
/bin/busybox test -e /system/chrome/rw/USE_STOCK && echo STOCK_SELECTED || echo STOCK_CURRENT
/bin/busybox test -x /bin/flash_image && echo FLASH_IMAGE_PRESENT || echo FLASH_IMAGE_MISSING
/bin/busybox test -d /fw && echo FW_PRESENT || echo FW_MISSING
/bin/busybox test -e /system/chrome/rw/ssh/dropbear_ed25519_host_key && echo HOSTKEY_PRESENT || echo HOSTKEY_ABSENT
/bin/busybox test -e /system/chrome/rw/device_name && echo NAME_PRESENT || echo NAME_ABSENT
/bin/busybox test -e /dev/mtd/mtd9 && echo MTD9_SUBDIR || echo MTD9_FLAT
'@
$probe = Invoke-Target $probeCommand
$lines = @($probe.Output -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ })

if ($lines.Count -lt 8) { throw "Preflight returned too little data: $($probe.Output.Trim())" }
$arch = $lines[0]
$actualMac = $lines[1].ToLowerInvariant()
$mtd9 = $lines[2]
$stockVersion = ($lines[3] -replace '^NAND Image Version:\s*', '').Trim()
$freeTmpKB = [int](@($lines[4] -split '\s+' | Where-Object { $_ })[3])
$freeFwKB = [int](@($lines[5] -split '\s+' | Where-Object { $_ })[3])
$freeRwKB = [int](@($lines[6] -split '\s+' | Where-Object { $_ })[3])
$flags = @($lines | Select-Object -Skip 7)

if ($arch -ne "armv7l") { throw "Unexpected architecture '$arch'." }
if ($actualMac -ne $ExpectedMac) {
    throw "Identity mismatch: $TargetIP reports $actualMac, inventory expects $ExpectedMac. Refusing to provision the wrong room."
}
if ($mtd9 -notmatch '03c00000') { throw "Unexpected mtd9 geometry: $mtd9" }
if ($flags -contains "MTD9_SUBDIR") { $mtd9Device = "/dev/mtd/mtd9" } else { $mtd9Device = "/dev/mtd9" }
if ($flags -contains "FLASH_IMAGE_MISSING") { throw "/bin/flash_image is missing; this is not the expected firmware family." }
if ($flags -contains "FW_MISSING") { throw "/fw is missing; the image cannot be staged for flashing." }

$alreadyProvisioned = $flags -contains "RUNTIME_PRESENT"
if ($alreadyProvisioned -and !$Force -and !$BackupOnly) {
    throw "This room already has a runtime. Use tools\ota-update.ps1 for an update, or re-run with -Force to reinstall and reflash."
}
if (!$alreadyProvisioned -and !$RoomName) {
    # The bundle's shairport-sync.conf carries the donor's room name and is only
    # rewritten from device_name at boot. A fresh install without a name would
    # advertise itself as the donor room.
    throw "A fresh install needs -RoomName: the AirPlay name is rewritten from device_name at boot, and without it this room would advertise the donor's name."
}

# The bundle and the rootfs image were both taken from a 2023-05-02 stock unit.
# A room on different stock firmware could have a different kernel or partition
# layout, so refuse to flash one without an explicit override.
$expectedStock = $release.stockFirmware
if (!$alreadyProvisioned -and $stockVersion -ne $expectedStock -and !$AllowStockMismatch) {
    throw "Stock firmware '$stockVersion' differs from the expected '$expectedStock'. Refusing to flash the donor-derived image; pass -AllowStockMismatch only after confirming the partition map and kernel match."
}
if ($stockVersion -ne $expectedStock) {
    Write-Host "  warning: stock firmware '$stockVersion' (expected '$expectedStock')"
} else {
    Write-Host "  stock firmware $stockVersion matches the donor"
}
if ($flags -contains "STOCK_SELECTED") {
    Write-Host "  note: USE_STOCK is present, so the unit boots the stock stack today"
}

$needTmpKB = [int][Math]::Ceiling($archiveSize / 1024 * 1.2)
if ($freeTmpKB -lt $needTmpKB) { throw "/tmp has ${freeTmpKB} KB free; the payload needs ${needTmpKB} KB." }
if (!$SkipRootfs -and $freeFwKB -lt 40960) {
    throw "/fw has only ${freeFwKB} KB free; the rootfs image and its staged copy need about 40 MB."
}
Write-Host "  arch $arch, MAC $actualMac, /tmp ${freeTmpKB} KB free, /fw ${freeFwKB} KB free, /system/chrome/rw ${freeRwKB} KB free"

$steps = @()
$steps += "back up mtd9 (rootfs) to $BackupDir"
$steps += "install runtime payload ($archiveSize bytes, sha256 $archiveSha)"
if ($RoomName) { $steps += "write device_name '$RoomName'" } else { $steps += "leave device_name untouched (no -RoomName)" }
if ($flags -contains "HOSTKEY_ABSENT") { $steps += "generate a per-device Dropbear ed25519 host key" }
if (!$SkipRootfs) {
    $steps += "upload new_rootfs.img, verify sha256 $rootfsSha, flash mtd9, reboot"
} else {
    $steps += "leave mtd9 untouched (-SkipRootfs)"
}
$steps += "verify SSH, speakerd and the golden set after boot"

Write-Host ""
Write-Host "Plan:"
$i = 1
foreach ($step in $steps) { Write-Host ("  {0}. {1}" -f $i, $step); $i++ }
Write-Host ""

if (!$Apply) {
    Write-Host "Dry run only. Re-run with -Apply to perform these steps."
    return
}

if ($BackupOnly) {
    Write-Host "Backing up mtd9"
    $backup = Save-Mtd9Backup
    Write-Host "  $($backup.Path) ($($backup.Bytes) bytes, sha256 $($backup.Sha256))"
    return
}

# 1. Backup before anything is written.
Write-Host "Backing up mtd9"
$backup = Save-Mtd9Backup
$backupPath = $backup.Path
Write-Host "  $backupPath ($($backup.Bytes) bytes, sha256 $($backup.Sha256))"

# 2. Payload. Upload to /tmp, verify, extract, then copy into the runtime.
Write-Host "Installing runtime payload"
$remoteArchive = "/tmp/room-bundle.tar.gz"
[void](Send-File $archive $remoteArchive)
$install = @'
set -e
B=/bin/busybox
R=/system/chrome/rw/runtime
# /tmp is only 32 MiB: the 15 MiB archive plus its 30 MiB contents cannot
# coexist there. /fw is the separately checked 150 MiB staging tmpfs.
S=/fw/room-stage
$B killall speakerd 2>/dev/null || true
$B rm -rf "$S"
$B mkdir -p "$S" "$R"
$B tar xzf /tmp/room-bundle.tar.gz -C "$S"
# Dropbear may be running from the bootstrap runtime already. Replace its
# executable by rename, never truncate the inode serving our SSH connection.
if $B test -f "$S/bin/dropbearmulti"; then
  $B mkdir -p "$R/bin"
  $B mv "$S/bin/dropbearmulti" "$R/bin/dropbearmulti.bootstrap"
  $B mv "$R/bin/dropbearmulti.bootstrap" "$R/bin/dropbearmulti"
fi
$B cp -a "$S"/. "$R"/
$B rm -rf "$S" /tmp/room-bundle.tar.gz
$B sync
echo PAYLOAD_OK
'@
$installResult = Send-Text "/bin/busybox sh" ($install.Replace("`r`n", "`n"))
if ($installResult -notmatch "PAYLOAD_OK") { throw "Payload install did not confirm: $($installResult.Trim())" }

if ($RoomName) {
    $nameScript = "/bin/busybox printf '%s\n' '$RoomName' > /system/chrome/rw/device_name.tmp && /bin/busybox chmod 644 /system/chrome/rw/device_name.tmp && /bin/busybox mv /system/chrome/rw/device_name.tmp /system/chrome/rw/device_name && echo NAME_OK"
    $nameResult = Invoke-Target $nameScript
    if ($nameResult.Output -notmatch "NAME_OK") { throw "Failed to write device_name." }
    Write-Host "  device_name set to '$RoomName'"
}

if ($flags -contains "HOSTKEY_ABSENT") {
    $keyScript = @'
set -e
B=/bin/busybox
R=/system/chrome/rw/runtime
S=/system/chrome/rw/ssh
$B mkdir -p "$S"
$B chmod 700 "$S"
"$R/bin/dropbearmulti" dropbearkey -t ed25519 -f "$S/dropbear_ed25519_host_key" >/dev/null
"$R/bin/dropbearmulti" dropbearkey -y -f "$S/dropbear_ed25519_host_key" > "$S/dropbear_ed25519_host_key.pub"
$B chmod 600 "$S/dropbear_ed25519_host_key"
$B chmod 644 "$S/dropbear_ed25519_host_key.pub"
echo HOSTKEY_OK
'@
    $keyResult = Invoke-Target $keyScript
    if ($keyResult.Output -notmatch "HOSTKEY_OK") { throw "Failed to generate the host key: $($keyResult.Output.Trim())" }
    Write-Host "  generated a per-device host key"
}

# Retain this room's working station profile before replacing the rootfs. The
# new network manager reads rw/wpa.conf; it cannot recover a profile that only
# existed under the old /data tmpfs. Never copy the donor's credentials.
$prepareRoom = @'
set -eu
B=/bin/busybox
P=/system/chrome/rw
R=$P/runtime
if ! $B test -s "$P/wpa.conf" || ! $B grep -q 'network[[:space:]]*=' "$P/wpa.conf"; then
  saved=0
  for profile in /data/wifi/wpa_supplicant.conf /data/wifi/wpa.conf; do
    if $B test -s "$profile" && $B grep -q 'network[[:space:]]*=' "$profile"; then
      $B cp "$profile" "$P/wpa.conf.tmp"
      $B chmod 600 "$P/wpa.conf.tmp"
      $B mv "$P/wpa.conf.tmp" "$P/wpa.conf"
      saved=1
      break
    fi
  done
  $B test "$saved" -eq 1 || { echo NO_WORKING_WIFI_PROFILE; exit 31; }
fi
# A first installation has no Golden snapshot. Build it before touching mtd9
# so the new launcher has a checksum-verified fallback on its first boot.
G=$P/golden
if $B test ! -s "$G/SHA256SUMS"; then
  S=$P/golden.bootstrap
  $B test ! -e "$S" || { echo GOLDEN_STAGING_EXISTS; exit 32; }
  $B mkdir -p "$S/bin"
  for file in bin/speakerd bin/bt-hci-proxy bin/lithe-watchdog start_new_stack.sh network-manager.sh udhcpc.sh restore-golden.sh shairport-sync.conf; do
    $B test -s "$R/$file" || { echo "MISSING_GOLDEN_FILE $file"; exit 33; }
    $B cp -p "$R/$file" "$S/$file"
  done
  (cd "$S" && $B sha256sum bin/speakerd bin/bt-hci-proxy bin/lithe-watchdog start_new_stack.sh network-manager.sh udhcpc.sh restore-golden.sh shairport-sync.conf > SHA256SUMS && $B sha256sum -c SHA256SUMS)
  $B test ! -e "$G" || { echo INCOMPLETE_GOLDEN_EXISTS; exit 34; }
  $B mv "$S" "$G"
fi
$B test -s "$P/setup-wifi.key" || {
  $B od -An -N12 -tx1 /dev/urandom | $B tr -d ' \n' > "$P/setup-wifi.key.new"
  $B chmod 600 "$P/setup-wifi.key.new"
  $B mv "$P/setup-wifi.key.new" "$P/setup-wifi.key"
}
printf 'SETUP_WIFI_KEY=%s\n' "$($B cat "$P/setup-wifi.key")"
(cd "$G" && $B sha256sum -c SHA256SUMS)
$B sync
echo ROOM_RECOVERY_PREPARED
'@
$prepareResult = Send-Text "/bin/busybox sh" ($prepareRoom.Replace("`r`n", "`n"))
if ($prepareResult -notmatch "ROOM_RECOVERY_PREPARED") { throw "Room recovery preparation failed: $($prepareResult.Trim())" }
if ($prepareResult -match 'SETUP_WIFI_KEY=([0-9a-fA-F]{8,63})') {
    $setupKeyFile = Join-Path $BackupDir ("{0}-setup-wifi.key" -f ($ExpectedMac -replace ':',''))
    [IO.File]::WriteAllText($setupKeyFile, $Matches[1] + "`n", (New-Object System.Text.UTF8Encoding($false)))
    Write-Host "  saved Setup AP key to $setupKeyFile"
}

# 3. Rootfs. Compressed upload, hash verified on the device before flashing.
if (!$SkipRootfs) {
    Write-Host "Staging rootfs image"
    $compressed = Compress-IfSmaller $RootfsImage
    $upload = if ($compressed) { $compressed } else { $RootfsImage }
    $uploadSize = (Get-Item -LiteralPath $upload).Length
    Write-Host "  uploading $uploadSize bytes to /fw"
    $remoteImage = if ($compressed) { "/fw/new_rootfs.img.gz" } else { "/fw/new_rootfs.img" }
    # A stale staged image must not be decompressed over this upload.
    [void](Invoke-Target "/bin/busybox rm -f /fw/new_rootfs.img /fw/new_rootfs.img.gz")
    [void](Send-File $upload $remoteImage)
    if ($compressed) { Remove-Item -LiteralPath $compressed -Force }

    $flashScript = @"
set -e
B=/bin/busybox
if `$B test -f /fw/new_rootfs.img.gz; then
  `$B gzip -dc /fw/new_rootfs.img.gz > /fw/new_rootfs.img
  `$B rm -f /fw/new_rootfs.img.gz
fi
echo '$rootfsSha  /fw/new_rootfs.img' | `$B sha256sum -c -
/bin/flash_image rootfs /fw/new_rootfs.img
`$B dd if=$mtd9Device bs=4096 count=$rootfsBlocks 2>/dev/null | `$B sha256sum | `$B grep -q '^$rootfsSha '
`$B sync
echo FLASH_OK
"@
    $flashScript = $flashScript.Replace("`r`n", "`n")
    $flashResult = Invoke-Target $flashScript
    if ($flashResult.Output -notmatch "FLASH_OK") { throw "Flash did not confirm: $($flashResult.Output.Trim())" }
    Write-Host "  flashed and verified; rebooting"
    [void](Invoke-Target "/bin/busybox sync; /bin/busybox reboot -f" -AllowFailure)
} else {
    Write-Host "Restarting the runtime without touching mtd9"
    [void](Invoke-Target "/bin/busybox killall speakerd 2>/dev/null; /bin/busybox sync; /bin/busybox reboot -f" -AllowFailure)
}

# 4. Verify after boot.
Write-Host "Waiting for the room to come back"
$deadline = (Get-Date).AddMinutes(6)
$up = $false
while ((Get-Date) -lt $deadline) {
    Start-Sleep -Seconds 5
    if (Test-Tcp -Port 22) { $up = $true; break }
}
if (!$up) { throw "The unit did not answer on port 22 within six minutes. Keep it powered and inspect it before retrying." }

# Dropbear comes up before the rest of the stack; speakerd needs several more
# seconds for ALSA, nqptp and UART init. Wait for its listener before verifying.
$readyDeadline = (Get-Date).AddMinutes(3)
do {
    $ready = Test-Tcp -Port 8443
    if (!$ready) { Start-Sleep -Seconds 3 }
} until ($ready -or (Get-Date) -ge $readyDeadline)
if (!$ready) {
    throw "SSH returned, but speakerd did not open port 8443 within three minutes."
}

$verifyCommand = @'
set -e
uname -m
/bin/busybox pidof speakerd
/bin/busybox pidof dropbear
/bin/busybox cat /system/chrome/rw/device_name
cd /system/chrome/rw/golden && /bin/busybox sha256sum -c SHA256SUMS >/dev/null 2>&1 && echo GOLDEN_OK || echo GOLDEN_FAIL
/bin/busybox test -e /system/chrome/rw/USE_STOCK && echo STOCK_SELECTED || echo STOCK_CURRENT
'@
$verify = Invoke-Target $verifyCommand -AllowFailure
$vlines = @($verify.Output -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ })
Write-Host "  $($vlines -join ' | ')"
if ($vlines -notcontains "GOLDEN_OK") { throw "Golden manifest check failed after the install." }
if (!$SkipRootfs -and !(Test-Tcp -Port 8443)) { throw "speakerd is not listening on 8443 after the install." }

$installedAs = if ($RoomName) { $RoomName } else { "(unnamed)" }
Write-Host ""
Write-Host "Installed $TargetIP as $installedAs."
Write-Host "Backup kept at $backupPath"
Write-Host "Next: add this room to tools\rooms.local.json and run fleet-deploy.ps1 -Mode Preflight."
