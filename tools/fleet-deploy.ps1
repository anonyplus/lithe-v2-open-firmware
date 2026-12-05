#requires -Version 5.1
<#
.SYNOPSIS
Preflight and update the replacement runtime on a fleet of Lithe V2 speakers.

.DESCRIPTION
Reads a local room inventory (IP, expected WLAN MAC, room name, optional SSH
key) and, per room, either verifies the installed runtime or pushes an OTA.

Each room keeps its own identity: the room name is written to that unit only,
and the Wi-Fi profile and pairing state are never copied between units.

The inventory is deliberately untracked. Never put Wi-Fi passphrases, pairing
tokens or private keys in it - the SSH key path is enough.

.PARAMETER Mode
Preflight runs read-only checks. Update applies the bundle and then verifies.

.PARAMETER Apply
Update mode is a dry run unless this switch is present.

.PARAMETER FailFast
Stop at the first failing room (default behaviour is to continue and report).

.EXAMPLE
.\tools\fleet-deploy.ps1 -Mode Preflight

.EXAMPLE
.\tools\fleet-deploy.ps1 -Mode Update -Apply -FailFast
#>
[CmdletBinding()]
param(
    [string]$RoomsFile = "",
    [ValidateSet("Preflight", "Update")]
    [string]$Mode = "Preflight",
    [switch]$Apply,
    [switch]$IncludeRuntimeScripts,
    [string[]]$Only = @(),
    [string]$ResultsFile = "",
    [switch]$FailFast
)

$ErrorActionPreference = "Stop"

# $PSScriptRoot is not reliably populated when a default is evaluated in the
# param block under Windows PowerShell 5.1, so resolve the script directory here
# and fall back through the command path and the current location.
$scriptDir = $PSScriptRoot
if ([string]::IsNullOrWhiteSpace($scriptDir)) {
    if ($MyInvocation.MyCommand.Path) {
        $scriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
    } elseif ($MyInvocation.MyCommand.Definition -and $MyInvocation.MyCommand.Definition -ne "") {
        $scriptDir = Split-Path -Parent $MyInvocation.MyCommand.Definition
    }
}
if ([string]::IsNullOrWhiteSpace($scriptDir)) { $scriptDir = (Get-Location).Path }

$repoRoot = Split-Path -Parent $scriptDir
. (Join-Path $scriptDir "release-lib.ps1")
$release = Get-ReleaseManifest (Join-Path $scriptDir "release.json")

if ([string]::IsNullOrWhiteSpace($RoomsFile)) {
    $RoomsFile = Join-Path $scriptDir "rooms.local.json"
} elseif (![System.IO.Path]::IsPathRooted($RoomsFile)) {
    $RoomsFile = Join-Path $scriptDir $RoomsFile
}

$ota = Join-Path $scriptDir "ota-update.ps1"
if (!(Test-Path -LiteralPath $ota)) { throw "Missing ota-update.ps1 next to this script." }
if (!(Test-Path -LiteralPath $RoomsFile)) {
    throw "Missing room inventory '$RoomsFile'. Copy rooms.example.json and fill it in locally."
}

$manifests = @(Get-Content -Raw -LiteralPath $RoomsFile | ConvertFrom-Json)
$rooms = @()
foreach ($entry in $manifests) {
    if ($entry.PSObject.Properties.Name -contains "rooms") { $rooms += @($entry.rooms) }
    else { $rooms += $entry }
}
if ($rooms.Count -eq 0) { throw "The room inventory contains no rooms." }

$seenIP = @{}
$seenMac = @{}
foreach ($room in $rooms) {
    foreach ($field in @("id", "name", "ip", "mac")) {
        if ([string]::IsNullOrWhiteSpace([string]$room.$field)) {
            throw "Room entry is missing '$field': $($room | ConvertTo-Json -Compress)"
        }
    }
    if ($room.mac -notmatch '^[a-fA-F0-9]{2}(:[a-fA-F0-9]{2}){5}$') {
        throw "Room '$($room.id)' has an invalid MAC: $($room.mac)"
    }
    $ip = [System.Net.IPAddress]::Parse([string]$room.ip)
    if ($seenIP.ContainsKey($ip.ToString())) { throw "Duplicate IP $ip in the inventory." }
    if ($seenMac.ContainsKey($room.mac.ToLower())) { throw "Duplicate MAC $($room.mac) in the inventory." }
    $seenIP[$ip.ToString()] = $true
    $seenMac[$room.mac.ToLower()] = $true
    if ($room.name -match '[\x00-\x1f\x7f"\\;&/]') {
        throw "Room '$($room.id)' has a name with unsupported characters."
    }
}

function Invoke-RoomSSH {
    param($Room, [string]$Command)
    $sshArgs = @(
        "-i", $Room.key, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
        "-o", "StrictHostKeyChecking=yes", "-o", "HostKeyAlias=$($Room.ip)",
        "-o", "ConnectTimeout=6", "-o", "ServerAliveInterval=5",
        "root@$($Room.ip)", $Command
    )
    $previous = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $output = & ssh.exe @sshArgs 2>&1
        return [pscustomobject]@{ ExitCode = $LASTEXITCODE; Output = ($output -join "`n") }
    } finally {
        $ErrorActionPreference = $previous
    }
}

function Test-Listener {
    param([string]$IP, [int]$Port = 8443)
    $client = [System.Net.Sockets.TcpClient]::new()
    try {
        $task = $client.ConnectAsync($IP, $Port)
        return $task.Wait(4000) -and $client.Connected
    } catch {
        return $false
    } finally {
        $client.Dispose()
    }
}

function Invoke-Room {
    param($Room)
    $result = [ordered]@{
        id     = $Room.id
        name   = $Room.name
        ip     = $Room.ip
        mode   = $Mode
        status = "unknown"
        detail = ""
    }
    try {
        $identity = Invoke-RoomSSH $Room "uname -m; /bin/busybox cat /system/chrome/rw/device_name 2>/dev/null | /bin/busybox head -n 1"
        if ($identity.ExitCode -ne 0) { throw "SSH failed: $($identity.Output.Trim())" }
        $lines = @($identity.Output -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ })
        if ($lines.Count -lt 1 -or $lines[0] -ne "armv7l") { throw "Unexpected architecture: $($lines -join ' ')" }

        $installedName = ""
        if ($lines.Count -ge 2) { $installedName = $lines[1] }
        if ($installedName -and ($installedName -ne $Room.name)) {
            throw "Room name mismatch: installed '$installedName', inventory '$($Room.name)'. Refusing to write another room's identity."
        }
        if ($installedName) {
            $nameNote = "installed name '$installedName'"
        } else {
            # A stock or freshly flashed unit has no device_name yet, so the room
            # name cannot be cross-checked. The WLAN MAC check in ota-update.ps1
            # is the identity anchor for that first named write.
            $nameNote = "no device_name installed yet (identity checked by WLAN MAC)"
        }
        $result.detail = $nameNote

        # Hashtable splatting: an array splat binds positionally, so "-TargetIP"
        # would be consumed as the value of TargetIP itself.
        $otaArgs = @{
            TargetIP    = $Room.ip
            SSHKey      = $Room.key
            ExpectedMac = $Room.mac
        }
        if ($Mode -eq "Preflight") {
            $otaArgs.PreflightOnly = $true
        } else {
            if (!$Apply) {
                $result.status = "planned"
                $result.detail = "would push $($Room.name) to $($Room.ip)"
                return $result
            }
            $otaArgs.DeviceName = $Room.name
            $otaArgs.ExpectedSha256 = $release.runtime.speakerd
            if ($IncludeRuntimeScripts) { $otaArgs.IncludeRuntimeScripts = $true }
        }

        # ota-update.ps1 reports failure by throwing, so an exception is the
        # signal here; $LASTEXITCODE is not set by a dot-script call.
        & $ota @otaArgs | ForEach-Object { Write-Host "  [$($Room.id)] $_" }

        if ($Mode -eq "Update") {
            $verify = Invoke-RoomSSH $Room "/bin/busybox pidof speakerd; /bin/busybox pidof dropbear; cd /system/chrome/rw/golden && /bin/busybox sha256sum -c SHA256SUMS >/dev/null 2>&1 && echo GOLDEN_OK"
            if ($verify.ExitCode -ne 0) { throw "Post-update SSH check failed" }
            if ($verify.Output -notmatch "GOLDEN_OK") { throw "Golden manifest check failed after update" }
            if (!(Test-Listener $Room.ip)) { throw "speakerd is not listening on 8443 after update" }
            $result.detail = "updated and verified"
        } else {
            $result.detail = "preflight passed; $nameNote"
        }
        $result.status = "ok"
    } catch {
        $result.status = "failed"
        $result.detail = $_.Exception.Message
    }
    return $result
}

foreach ($room in $rooms) {
    if (!($room.PSObject.Properties.Name -contains "key") -or [string]::IsNullOrWhiteSpace($room.key)) {
        $room | Add-Member -NotePropertyName key -NotePropertyValue (Join-Path $env:USERPROFILE "lithe-backups\speaker-ssh\id_rsa") -Force
    }
}

$selected = @($rooms | Where-Object { $Only.Count -eq 0 -or $Only -contains $_.id })
if ($selected.Count -eq 0) { throw "No rooms matched -Only." }

# One artifact for every room: refuse to push a tree that is not the pinned
# release, so a room cannot quietly end up on uncommitted local code.
$runtimeDir = Join-Path $repoRoot "build\armv7-runtime"
$drift = @(Test-RuntimeArtifacts $release $runtimeDir)
if ($drift.Count -gt 0) {
    if ($Mode -eq "Update" -and $Apply) {
        throw "The local runtime is not release '$($release.name)': $($drift -join '; '). Rebuild and commit, or update tools\release.json deliberately."
    }
    Write-Host "warning: local runtime differs from release '$($release.name)'"
    foreach ($item in $drift) { Write-Host "  $item" }
} else {
    Write-Host "runtime matches release '$($release.name)'"
}

Write-Host "$Mode for $($selected.Count) room(s)"
$results = @()
foreach ($room in $selected) {
    Write-Host "== $($room.id) ($($room.ip))"
    $result = Invoke-Room $room
    $results += [pscustomobject]$result
    Write-Host "   $($result.status): $($result.detail)"
    if ($result.status -eq "failed" -and $FailFast) { break }
}

$results | Format-Table id, name, ip, status, detail -AutoSize | Out-String -Width 200 | Write-Host

if ($ResultsFile) {
    $payload = [ordered]@{
        generatedAt = (Get-Date).ToString("o")
        mode        = $Mode
        results     = $results
    }
    $payload | ConvertTo-Json -Depth 5 | Set-Content -LiteralPath $ResultsFile -Encoding utf8
    Write-Host "Results written to $ResultsFile"
}

if (@($results | Where-Object { $_.status -eq "failed" }).Count -gt 0) { exit 1 }
