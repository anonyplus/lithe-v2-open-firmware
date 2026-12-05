#requires -Version 7.2
param(
    [Parameter(Mandatory)][string]$SSID,
    [ipaddress]$TargetIP = "192.168.43.1",
    [ipaddress]$KnownSpeakerIP = "192.0.2.55",
    [string]$IdentityFile = (Join-Path $env:USERPROFILE "lithe-backups\speaker-ssh\id_rsa"),
    [switch]$OpenNetwork
)
$ErrorActionPreference = "Stop"
$bytes = [Text.Encoding]::UTF8.GetBytes($SSID)
if ($bytes.Length -lt 1 -or $bytes.Length -gt 32 -or $SSID -match '[\x00-\x1f\x7f]') {
    throw "Enter a Wi-Fi name between 1 and 32 bytes."
}
$networkHex = [BitConverter]::ToString($bytes).Replace("-", "")
$keyLine = " key_mgmt=NONE"
if (!$OpenNetwork) {
    $secret = Read-Host "Home Wi-Fi password" -AsSecureString
    $ptr = [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secret)
    try {
        $password = [Runtime.InteropServices.Marshal]::PtrToStringBSTR($ptr)
        if ($password -match '^[a-fA-F0-9]{64}$') {
            $derived = $password
        } else {
            if ($password -notmatch '^[\x20-\x7e]{8,63}$') { throw "Enter an 8–63 character WPA passphrase or a 64-digit hexadecimal key." }
            # WPA2 uses PBKDF2-HMAC-SHA1 with the raw SSID as salt.
            $keyBytes = [System.Security.Cryptography.Rfc2898DeriveBytes]::Pbkdf2(
                [Text.Encoding]::ASCII.GetBytes($password), $bytes, 4096,
                [System.Security.Cryptography.HashAlgorithmName]::SHA1, 32)
            $derived = [BitConverter]::ToString($keyBytes).Replace("-", "")
        }
        $keyLine = " key_mgmt=WPA-PSK`n psk=$derived"
    } finally {
        [Runtime.InteropServices.Marshal]::ZeroFreeBSTR($ptr)
        $secret.Dispose()
    }
}
$profile = "ctrl_interface=/data/wifi`nupdate_config=0`nnetwork={`n ssid=$networkHex`n$keyLine`n}"
$sshArgs = @("-i", $IdentityFile, "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
    "-o", "StrictHostKeyChecking=yes", "-o", "HostKeyAlias=$KnownSpeakerIP", "-o", "ConnectTimeout=6", "root@$TargetIP")
$upload = 'set -eu; umask 077; cd /system/chrome/rw/runtime; test -x network-manager.sh; /bin/busybox mkdir -p network-queue; f=$(/bin/busybox mktemp network-queue/.ssh-XXXXXX); trap "rm -f $f" EXIT; /bin/busybox tr -d "\015" > "$f"; /bin/busybox ln "$f" network-queue/pending'
$profile | & ssh.exe @sshArgs ("/bin/busybox sh -c '" + $upload + "'")
if ($LASTEXITCODE -ne 0) { throw "Provisioning request was not accepted. Check the host key, SSH connection and pending requests." }
Write-Host "Wi-Fi change queued. The speaker will keep its previous profile until the new connection obtains an address."
