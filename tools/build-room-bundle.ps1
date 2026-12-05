#requires -Version 5.1
<#
.SYNOPSIS
Capture the live runtime payload from a working speaker as a room bundle.

.DESCRIPTION
The replacement stack needs files that are not built in this repository -
Dropbear, nqptp, shairport-sync, the AP2 receiver tree and its shared libraries.
They exist only on the deployed unit. This script archives them there and pulls
the archive here, so a room install does not depend on a network share.

The archive is deliberately not extracted on Windows: it contains symlinks
(bin/dropbear -> dropbearmulti) that a Windows extraction would either refuse
or silently convert to copies. bootstrap-room.ps1 uploads the archive and
extracts it on the speaker with busybox tar.

Output is tools\bundle\ which is untracked. It contains binaries and build
inputs, not device identity, so it still must not be committed.

.PARAMETER DonorIP
Working speaker to copy from (the deployed .55 unit by default).

.PARAMETER SSHKey
Private key for the donor.

.PARAMETER OutputDir
Where the archive and manifest land. Defaults to tools\bundle.

.EXAMPLE
.\tools\build-room-bundle.ps1
#>
[CmdletBinding()]
param(
    [string]$DonorIP = "192.0.2.55",
    [string]$SSHKey = (Join-Path $env:USERPROFILE "lithe-backups\speaker-ssh\id_rsa"),
    [string]$OutputDir = "",
    [switch]$Force
)

$ErrorActionPreference = "Stop"

$scriptDir = $PSScriptRoot
if ([string]::IsNullOrWhiteSpace($scriptDir)) {
    if ($MyInvocation.MyCommand.Path) { $scriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path }
    else { $scriptDir = (Get-Location).Path }
}
if ([string]::IsNullOrWhiteSpace($OutputDir)) { $OutputDir = Join-Path $scriptDir "bundle" }

if (!(Test-Path -LiteralPath $SSHKey)) { throw "Missing SSH key '$SSHKey'." }
$sshBase = @(
    "-i", $SSHKey, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
    "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8"
)

function Invoke-Donor {
    param([string]$Command, [switch]$AllowFailure)
    $previous = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    try {
        $out = & ssh.exe @sshBase "root@$DonorIP" $Command 2>&1
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $previous
    }
    if ($code -ne 0 -and !$AllowFailure) { throw "Donor command failed ($code): $($out -join "`n")" }
    return [pscustomobject]@{ ExitCode = $code; Output = ($out -join "`n") }
}

New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null
$archive = Join-Path $OutputDir "room-bundle.tar.gz"
$manifestPath = Join-Path $OutputDir "manifest.json"
if ((Test-Path -LiteralPath $archive) -and !$Force) {
    throw "Bundle already exists at $archive. Re-run with -Force to replace it."
}

Write-Host "Checking donor $DonorIP"
[void](Invoke-Donor "/bin/busybox rm -f /tmp/room-bundle.tar.gz /tmp/room-bundle.names /tmp/room-bundle.*.tar.gz" -AllowFailure)
$probe = Invoke-Donor @'
R=/system/chrome/rw/runtime
set -e
for p in bin lib receivers start_new_stack.sh network-manager.sh udhcpc.sh restore-golden.sh shairport-sync.conf apply_wifi.sh enter_onboarding.sh restore_stock.sh; do
  test -e "$R/$p" || { echo "MISSING $p"; exit 3; }
done
test -x "$R/bin/speakerd" || { echo "MISSING bin/speakerd"; exit 3; }
test -e "$R/bin/dropbearmulti" || { echo "MISSING bin/dropbearmulti"; exit 3; }
test -e "$R/bin/nqptp" || { echo "MISSING bin/nqptp"; exit 3; }
test -d "$R/receivers/current" || { echo "MISSING receivers/current"; exit 3; }
uname -m
/bin/busybox cat /sys/class/net/wlan0/address
/bin/busybox df -k /tmp | /bin/busybox tail -n 1
'@

$probeLines = @($probe.Output -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ })
if ($probe.ExitCode -ne 0 -or $probeLines -contains "MISSING") {
    throw "Donor preflight failed: $($probe.Output.Trim())"
}
if ($probeLines[0] -ne "armv7l") { throw "Donor architecture is '$($probeLines[0])', expected armv7l." }
$donorMac = $probeLines[1]
$freeKB = 0
if ($probeLines.Count -ge 3) {
    $fields = @($probeLines[2] -split '\s+' | Where-Object { $_ })
    if ($fields.Count -ge 4) { [void][int]::TryParse($fields[3], [ref]$freeKB) }
}
if ($freeKB -gt 0 -and $freeKB -lt 20000) {
    throw "Donor /tmp has only ${freeKB} KB free; the compressed payload needs about 15 MB. Free space on the donor and retry."
}
Write-Host "  arch armv7l, donor MAC $donorMac, /tmp free ${freeKB} KB"

Write-Host "Archiving runtime payload on the donor"
$archiveScript = @'
set -e
B=/bin/busybox
R=/system/chrome/rw/runtime
T=/tmp/room-bundle.$$.tar.gz
$B tar czf "$T" -C "$R" \
  bin lib receivers \
  start_new_stack.sh network-manager.sh udhcpc.sh restore-golden.sh \
  shairport-sync.conf apply_wifi.sh enter_onboarding.sh restore_stock.sh
$B sha256sum "$T"
$B wc -c < "$T"
$B rm -f "$T.names"
$B tar tzf "$T" > "$T.names"
$B mv "$T" /tmp/room-bundle.tar.gz
$B mv "$T.names" /tmp/room-bundle.names
'@
$archiveResult = Invoke-Donor $archiveScript
$archiveLines = @($archiveResult.Output -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ })
if ($archiveLines.Count -lt 2) { throw "Donor archive step produced no checksum: $($archiveResult.Output.Trim())" }
$donorSha = ($archiveLines[0] -split '\s+')[0]
$donorSize = 0
[void][long]::TryParse($archiveLines[1], [ref]$donorSize)
if ($donorSha -notmatch '^[0-9a-f]{64}$') { throw "Donor returned an unusable checksum: $($archiveLines[0])" }
if ($donorSize -le 0) { throw "Donor returned an unusable archive size: $($archiveLines[1])" }
Write-Host "  archive $donorSize bytes, sha256 $donorSha"

Write-Host "Downloading archive"
# The donor's /usr/bin/scp is the stock binary and cannot load its libraries, so
# pull the bytes with ssh+cat and a cmd redirection. cmd copies stdout verbatim;
# a PowerShell pipeline would decode text and corrupt the archive.
$tempArchive = Join-Path $env:TEMP ("room-bundle-" + [Guid]::NewGuid().ToString("N") + ".tar.gz")
$sshLine = @(
    "`"$((Get-Command ssh.exe).Source)`"",
    "-i", "`"$SSHKey`"",
    "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
    "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=8",
    "root@$DonorIP", "/bin/busybox cat /tmp/room-bundle.tar.gz"
) -join " "
$cmdLine = "$sshLine > `"$tempArchive`""
cmd.exe /c $cmdLine | Out-Null
if (!(Test-Path -LiteralPath $tempArchive)) { throw "Archive download produced no file." }

$localSha = (Get-FileHash -LiteralPath $tempArchive -Algorithm SHA256).Hash.ToLowerInvariant()
$localSize = (Get-Item -LiteralPath $tempArchive).Length
if ($localSha -ne $donorSha -or $localSize -ne $donorSize) {
    Remove-Item -LiteralPath $tempArchive -Force -ErrorAction SilentlyContinue
    throw "Transfer mismatch: donor $donorSize/$donorSha, local $localSize/$localSha."
}
Move-Item -LiteralPath $tempArchive -Destination $archive -Force

Write-Host "Reading archive listing"
$listResult = Invoke-Donor "/bin/busybox cat /tmp/room-bundle.names"
$names = @($listResult.Output -split "`n" | ForEach-Object { $_.Trim() } | Where-Object { $_ })
[void](Invoke-Donor "/bin/busybox rm -f /tmp/room-bundle.tar.gz /tmp/room-bundle.names" -AllowFailure)

$manifest = [ordered]@{
    createdAt   = (Get-Date).ToString("o")
    donor       = [ordered]@{ ip = $DonorIP; mac = $donorMac; arch = "armv7l" }
    archive     = [ordered]@{ name = "room-bundle.tar.gz"; bytes = $localSize; sha256 = $localSha }
    files       = $names
    extractNote = "Extract into /system/chrome/rw/runtime with busybox tar xzf; the archive preserves symlinks."
}
$manifest | ConvertTo-Json -Depth 5 | Set-Content -LiteralPath $manifestPath -Encoding utf8

Write-Host ""
Write-Host "Bundle written:"
Write-Host "  $archive  ($localSize bytes)"
Write-Host "  $manifestPath  ($($names.Count) entries)"
Write-Host ""
Write-Host "Next: .\tools\bootstrap-room.ps1 -TargetIP <room> -ExpectedMac <mac> -RoomName '<room>'
"
