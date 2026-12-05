param(
    [Parameter(Mandatory = $true)]
    [string]$SSID,
    [string]$PSK = "",
    [string]$DeviceName = "",
    [string]$TargetIP = "192.168.43.1",
    [int]$Port = 8443,
    [string]$DeviceID = "living-room",
    [string]$PIN = "12345678",
    [string]$CredsPath = (Join-Path $env:USERPROFILE "lithe-backups\onboard-client.json")
)

$ErrorActionPreference = "Stop"
$ctl = Join-Path $PSScriptRoot "..\build\speakerctl.exe"
if (-not (Test-Path $ctl)) {
    throw "Missing speakerctl.exe at $ctl"
}

$url = "https://${TargetIP}:${Port}"
Write-Host "Probing speaker at $url..."
$probeJson = & $ctl probe -device $DeviceID -url $url
if ($LASTEXITCODE -ne 0) { throw "Failed probing $url" }
$probe = $probeJson | ConvertFrom-Json
$fp = $probe.fingerprint
if ([string]::IsNullOrWhiteSpace($fp)) {
    throw "Probe did not return certificate fingerprint"
}
Write-Host "Found device=$($probe.device) fingerprint=$fp"

$env:SPEAKER_PAIRING_PIN = $PIN
Write-Host "Pairing with PIN..."
& $ctl pair -credentials $CredsPath -device $DeviceID -url $url -fingerprint $fp -name "onboard-cli"
if ($LASTEXITCODE -ne 0) { throw "Pairing failed" }

Write-Host "Sending Wi-Fi credentials for SSID '$SSID'..."
$args = @("wifi", "-credentials", $CredsPath, "-device", $DeviceID, "-url", $url, "-ssid", $SSID, "-psk", $PSK)
if (-not [string]::IsNullOrWhiteSpace($DeviceName)) {
    $args += @("-name", $DeviceName)
}
& $ctl @args
if ($LASTEXITCODE -ne 0) { throw "Wi-Fi provisioning failed" }
Write-Host "ONBOARDING_PROVISIONED: speaker is switching to '$SSID'."
