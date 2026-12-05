[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [System.Net.IPAddress]$TargetIP,
    [string]$SSHKey = (Join-Path $env:USERPROFILE "lithe-backups\speaker-ssh\id_rsa"),
    [string]$RuntimeDir = "",
    [switch]$IncludeRuntimeScripts,
    [switch]$PromoteGolden,
    [switch]$PreflightOnly,
    [ValidatePattern('^[a-fA-F0-9]{2}(:[a-fA-F0-9]{2}){5}$')]
    [string]$ExpectedMac,
    [string]$DeviceName = "",
    [string]$SpeakerCtl = "",
    [string]$HealthCredentials = "",
    [string]$HealthDeviceId = "",
    [ValidatePattern('^[a-fA-F0-9]{64}$')]
    [string]$ExpectedSha256,
    [switch]$SkipPreReboot,
    [int]$PreRebootUptimeSeconds = 1800,
    [string]$ConnectHost = "",
    [int]$SshPort = 22,
    [int]$ApiPort = 8443
)

$ErrorActionPreference = "Stop"
if ([string]::IsNullOrWhiteSpace($RuntimeDir)) {
    $RuntimeDir = Join-Path $PSScriptRoot "..\build\armv7-runtime"
}
if ($TargetIP.AddressFamily -ne [System.Net.Sockets.AddressFamily]::InterNetwork) {
    throw "TargetIP must be the speaker's current IPv4 address."
}
$ip = $TargetIP.ToString()
$connectIp = if ([string]::IsNullOrWhiteSpace($ConnectHost)) { $ip } else { $ConnectHost.Trim() }
$runtime = "/system/chrome/rw/runtime"
$stage = "/tmp/.ota-$([Guid]::NewGuid().ToString('N'))"
$sshArgs = @(
    "-i", $SSHKey, "-p", "$SshPort", "-T", "-o", "HostKeyAlias=$ip",
    "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
    "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=15",
    "-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=6",
    "-o", "TCPKeepAlive=yes",
    "root@$connectIp"
)

function Write-OtaStep([string]$Msg) {
    [Console]::WriteLine(("[{0}] {1}" -f (Get-Date -Format "HH:mm:ss"), $Msg))
}

function Invoke-Speaker([string]$Command, [switch]$NoRetry) {
    $maxTries = if ($NoRetry) { 1 } else { 3 }
    for ($try = 1; $try -le $maxTries; $try++) {
        $output = & ssh.exe -n @sshArgs $Command
        $code = $LASTEXITCODE
        if ($code -eq 0) { return $output }
        if ($code -ne 255 -or $try -eq $maxTries) {
            throw "The speaker SSH command exited with code $code."
        }
        Write-OtaStep "SSH attempt $try exited with 255; retrying..."
        Start-Sleep -Seconds (2 * $try)
    }
}

$usePairedHealth = [bool]($SpeakerCtl -or $HealthCredentials -or $HealthDeviceId)
if ($usePairedHealth) {
    if (!$HealthDeviceId -or !(Test-Path -LiteralPath $SpeakerCtl -PathType Leaf) -or
        !(Test-Path -LiteralPath $HealthCredentials -PathType Leaf)) {
        throw "Paired health checks require SpeakerCtl, HealthCredentials and HealthDeviceId."
    }
    $SpeakerCtl = (Resolve-Path -LiteralPath $SpeakerCtl).Path
    $HealthCredentials = (Resolve-Path -LiteralPath $HealthCredentials).Path
}

function Test-PairedHealth {
    try {
        $json = & $SpeakerCtl status -url "https://${ip}:8443" -device $HealthDeviceId -credentials $HealthCredentials 2>$null
        if ($LASTEXITCODE -ne 0) { return $false }
        $response = $json | ConvertFrom-Json
        $outputMode = $response.state.settings.output
        return ($response.device_id -ceq $HealthDeviceId -and
            $response.state.backend -ceq "uart" -and
            $response.state.hardware_connected -eq $true -and
            $outputMode.fresh -eq $true -and $outputMode.provenance -ceq "mcu_field_readback")
    } catch {
        return $false
    }
}

function Get-Sha256Hex([byte[]]$Content) {
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try {
        return [BitConverter]::ToString($sha.ComputeHash($Content)).Replace("-", "").ToLowerInvariant()
    } finally {
        $sha.Dispose()
    }
}

function Invoke-SshBinaryInput([byte[]]$Payload, [string]$RemoteCommand) {
    $allArgs = @($sshArgs) + @($RemoteCommand)
    $quoted = foreach ($a in $allArgs) {
        if ($a -match '[\s"]') {
            '"' + ($a -replace '(\\*)"', '$1$1\"' -replace '(\\+)$', '$1$1') + '"'
        } else {
            $a
        }
    }
    $psi = [System.Diagnostics.ProcessStartInfo]::new("ssh.exe", ($quoted -join " "))
    $psi.UseShellExecute = $false
    $psi.RedirectStandardInput = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.CreateNoWindow = $true
    $proc = [System.Diagnostics.Process]::Start($psi)
    try {
        $outTask = $proc.StandardOutput.ReadToEndAsync()
        $errTask = $proc.StandardError.ReadToEndAsync()
        $inStream = $proc.StandardInput.BaseStream
        $offset = 0
        try {
            while ($offset -lt $Payload.Length) {
                $chunk = [Math]::Min(32768, $Payload.Length - $offset)
                $inStream.Write($Payload, $offset, $chunk)
                $offset += $chunk
                if ($offset -lt $Payload.Length) {
                    Start-Sleep -Milliseconds 15
                }
            }
            $inStream.Flush()
            $inStream.Close()
        } catch [System.IO.IOException] {
        }
        $proc.WaitForExit()
        return [pscustomobject]@{
            ExitCode = $proc.ExitCode
            Output   = $outTask.Result
            Error    = $errTask.Result
        }
    } finally {
        $proc.Dispose()
    }
}

function Send-Verified([byte[]]$Content, [string]$Name) {
    $expected = Get-Sha256Hex $Content
    if ($Content.Length -ge 65536) {
        Add-Type -AssemblyName System.IO.Compression -ErrorAction SilentlyContinue
        $ms = [System.IO.MemoryStream]::new()
        try {
            $gz = [System.IO.Compression.GZipStream]::new($ms, [System.IO.Compression.CompressionLevel]::Optimal, $true)
            try {
                $gz.Write($Content, 0, $Content.Length)
            } finally {
                $gz.Dispose()
            }
            $payloadBytes = $ms.ToArray()
        } finally {
            $ms.Dispose()
        }
        $remoteCmd = "umask 077; /bin/busybox gunzip > '$stage/$Name' && /bin/busybox sha256sum '$stage/$Name'"
        for ($try = 1; $try -le 3; $try++) {
            Write-OtaStep "Uploading $Name (raw=$($Content.Length) B, gz=$($payloadBytes.Length) B, try=$try)..."
            $sw = [System.Diagnostics.Stopwatch]::StartNew()
            $res = Invoke-SshBinaryInput $payloadBytes $remoteCmd
            $sw.Stop()
            if ($res.ExitCode -eq 0 -and ($res.Output -split "\s+")[0] -eq $expected) {
                Write-OtaStep "Uploaded $Name in $($sw.ElapsedMilliseconds) ms"
                return $expected
            }
            Write-OtaStep "Upload $Name failed (try=$try exit=$($res.ExitCode) elapsed=$($sw.ElapsedMilliseconds) ms): $($res.Error.Trim())"
            if ($try -lt 3) { Start-Sleep -Seconds 3 }
        }
        throw "The transfer or SHA-256 check failed for $Name."
    } else {
        $encoded = [Convert]::ToBase64String($Content)
        $remoteCmd = "umask 077; /bin/busybox base64 -d > '$stage/$Name' && /bin/busybox sha256sum '$stage/$Name'"
        for ($try = 1; $try -le 3; $try++) {
            $sw = [System.Diagnostics.Stopwatch]::StartNew()
            $remote = $encoded | & ssh.exe @sshArgs $remoteCmd
            $sw.Stop()
            if ($LASTEXITCODE -eq 0 -and ($remote -split "\s+")[0] -eq $expected) {
                Write-OtaStep "Uploaded $Name (raw=$($Content.Length) B) in $($sw.ElapsedMilliseconds) ms"
                return $expected
            }
            Write-OtaStep "Upload $Name failed (try=$try exit=$LASTEXITCODE elapsed=$($sw.ElapsedMilliseconds) ms)"
            if ($try -lt 3) { Start-Sleep -Seconds 3 }
        }
        throw "The transfer or SHA-256 check failed for $Name."
    }
}

function Stage-AuxBinary([string]$RelPath, [string]$BinName) {
    $path = Join-Path $RuntimeDir $RelPath
    if (!(Test-Path -LiteralPath $path -PathType Leaf)) { return }
    $bytes = [IO.File]::ReadAllBytes((Resolve-Path $path))
    $localSha = Get-Sha256Hex $bytes
    $probeScript = "if /bin/busybox test -x '$runtime/bin/$BinName'; then /bin/busybox sha256sum '$runtime/bin/$BinName' | /bin/busybox awk '{print `$1}'; fi`n"
    $probeB64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($probeScript))
    $remoteOut = Invoke-Speaker "/bin/busybox printf '%s' '$probeB64' | /bin/busybox base64 -d | /bin/busybox sh"
    if ((($remoteOut | Out-String).Trim()) -eq $localSha) { return }
    $null = Send-Verified $bytes $BinName
    $BinName
}

function Install-AuxBinary([string]$BinName) {
    $installScript = @"
set -eu
B=/bin/busybox
`$B mkdir -p '$runtime/bin'
`$B cp '$stage/$BinName' '$runtime/bin/$BinName.tmp'
`$B chmod 755 '$runtime/bin/$BinName.tmp'
`$B mv '$runtime/bin/$BinName.tmp' '$runtime/bin/$BinName'
`$B rm -f '$stage/$BinName'
"@
    $installB64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($installScript.Replace("`r`n", "`n")))
    $null = Invoke-Speaker "/bin/busybox printf '%s' '$installB64' | /bin/busybox base64 -d | /bin/busybox sh"
}

if ($DeviceName -and ($DeviceName.Length -gt 63 -or $DeviceName -match '[\x00-\x1f\x7f]')) {
    throw "DeviceName must fit on one line and be at most 63 characters."
}

Write-OtaStep "Preflight on $ip..."
$targetInfo = @(Invoke-Speaker '/bin/busybox uname -m; /bin/busybox cat /sys/class/net/wlan0/address; /bin/busybox test -x /system/chrome/rw/runtime/bin/speakerd')
if ($targetInfo.Count -ne 2 -or $targetInfo[0].Trim() -ne "armv7l" -or
    $targetInfo[1].Trim() -notmatch '^[a-fA-F0-9]{2}(:[a-fA-F0-9]{2}){5}$') {
    throw "The host has no verified ARMv7 replacement runtime and WLAN identity."
}
$actualMac = $targetInfo[1].Trim()
if ($ExpectedMac -and $actualMac -ne $ExpectedMac) {
    throw "Target WLAN MAC does not match ExpectedMac."
}
Write-OtaStep "Preflight OK: $ip ($actualMac)"
if ($usePairedHealth -and !(Test-PairedHealth)) {
    throw "The installed daemon failed the paired TLS and MCU readback check."
}
if ($PreflightOnly) {
    Write-Output "Authenticated replacement runtime on $ip ($actualMac)."
    if ($usePairedHealth) { Write-Output "Paired control API returned a fresh MCU output-mode readback." }
    Invoke-Speaker 'cd /system/chrome/rw/golden && /bin/busybox sha256sum -c SHA256SUMS'
    return
}

function Test-TcpPort([string]$HostIp, [int]$Port, [int]$TimeoutMs = 1000) {
    $client = [Net.Sockets.TcpClient]::new()
    try {
        $connect = $client.ConnectAsync($HostIp, $Port)
        return ($connect.Wait($TimeoutMs) -and $client.Connected)
    } catch {
        return $false
    } finally {
        $client.Dispose()
    }
}

if (!$SkipPreReboot) {
    $uptimeRaw = (Invoke-Speaker '/bin/busybox cut -d. -f1 /proc/uptime' | Out-String).Trim()
    [double]$uptimeSec = 0
    if ([double]::TryParse($uptimeRaw, [Globalization.NumberStyles]::Float, [Globalization.CultureInfo]::InvariantCulture, [ref]$uptimeSec) -and
        $uptimeSec -ge $PreRebootUptimeSeconds) {
        Write-OtaStep ("Speaker uptime is {0:N1}m (>={1}m); performing clean pre-OTA reboot..." -f ($uptimeSec / 60.0), [int]($PreRebootUptimeSeconds / 60))
        $null = Invoke-Speaker "/bin/busybox sync && /bin/busybox setsid /bin/busybox sh -c '/bin/busybox sleep 1; /system/bin/reboot || /bin/busybox reboot -f' >/dev/null 2>&1 </dev/null &"
        if ($connectIp -eq $ip) {
            $downDeadline = (Get-Date).AddSeconds(25)
            while ((Get-Date) -lt $downDeadline) {
                if (!(Test-TcpPort $connectIp $SshPort 800)) { break }
                Start-Sleep -Seconds 2
            }
            $upDeadline = (Get-Date).AddSeconds(120)
            $sshBack = $false
            while ((Get-Date) -lt $upDeadline) {
                if (Test-TcpPort $connectIp $SshPort 1000) {
                    $sshBack = $true
                    break
                }
                Start-Sleep -Seconds 2
            }
            if (!$sshBack) {
                throw "Target $ip did not return on SSH port $SshPort after pre-OTA reboot."
            }
            $apiDeadline = (Get-Date).AddSeconds(45)
            $apiReady = $false
            while ((Get-Date) -lt $apiDeadline) {
                if (Test-TcpPort $connectIp $ApiPort 1000) {
                    $apiReady = $true
                    break
                }
                Start-Sleep -Seconds 2
            }
            if (!$apiReady) {
                throw "Target $ip did not start speakerd on port $ApiPort after pre-OTA reboot."
            }
            $postBoot = @(Invoke-Speaker '/bin/busybox cut -d. -f1 /proc/uptime; /bin/busybox pidof speakerd')
            $newUptimeRaw = if ($postBoot.Count -ge 1) { $postBoot[0].Trim() } else { "" }
            $newPid = if ($postBoot.Count -ge 2) { $postBoot[1].Trim() } else { "" }
            [double]$newUptime = 0
            if (![double]::TryParse($newUptimeRaw, [Globalization.NumberStyles]::Float, [Globalization.CultureInfo]::InvariantCulture, [ref]$newUptime) -or
                $newUptime -ge $PreRebootUptimeSeconds -or [string]::IsNullOrWhiteSpace($newPid)) {
                throw "Pre-OTA reboot verification failed on $ip (uptime='$newUptimeRaw', speakerd_pid='$newPid')."
            }
        } else {
            Start-Sleep -Seconds 25
            $probeCmd = '/bin/busybox echo UP=$(/bin/busybox cut -d. -f1 /proc/uptime) PID=$(/bin/busybox pidof speakerd) LS=$(/bin/busybox netstat -ltnp | /bin/busybox grep -c ' + $ip + ':8443 || true)'
            $rebootDeadline = (Get-Date).AddSeconds(150)
            $bootVerified = $false
            [double]$newUptime = 0
            while ((Get-Date) -lt $rebootDeadline) {
                try {
                    $probeOut = (Invoke-Speaker -NoRetry $probeCmd | Out-String).Trim()
                    if ($probeOut -match 'UP=([0-9]+)\s+PID=([0-9]*)\s+LS=([0-9]+)') {
                        [double]$u = [double]$Matches[1]
                        $p = $Matches[2]
                        [int]$ls = [int]$Matches[3]
                        if ($u -lt $PreRebootUptimeSeconds -and $p -and $ls -ge 1) {
                            $newUptime = $u
                            $bootVerified = $true
                            break
                        }
                    }
                } catch {
                }
                Start-Sleep -Seconds 3
            }
            if (!$bootVerified) {
                throw "Target $ip did not come back ready via tunnel after pre-OTA reboot."
            }
        }
        Write-OtaStep "Pre-OTA reboot complete (uptime=${newUptime}s); continuing OTA..."
    }
}

$roomName = $DeviceName.Trim()
if ($IncludeRuntimeScripts -and !$roomName) {
    $identity = @(Invoke-Speaker 'if /bin/busybox test -s /system/chrome/rw/device_name; then /bin/busybox head -n 1 /system/chrome/rw/device_name; elif /bin/busybox test -s /system/chrome/rw/runtime/shairport-sync.conf; then /bin/busybox grep -m 1 "^[[:space:]]*name[[:space:]]*=" /system/chrome/rw/runtime/shairport-sync.conf; fi')
    if ($identity.Count -eq 1) {
        $roomName = $identity[0].Trim()
        if ($roomName -match '^name\s*=\s*"([^"]+)";$') { $roomName = $Matches[1] }
    }
    if (!$roomName) { throw "Specify DeviceName to avoid copying the build speaker's name onto this room." }
}
if ($roomName -match '[\x00-\x1f\x7f"\\;&/]' -or [Text.Encoding]::UTF8.GetByteCount($roomName) -gt 63) {
    throw "The room name must fit within 63 UTF-8 bytes and contain no config delimiters."
}
$binPath = Join-Path $RuntimeDir "speakerd"
$binary = [IO.File]::ReadAllBytes((Resolve-Path $binPath))
if ($ExpectedSha256 -and (Get-Sha256Hex $binary) -ne $ExpectedSha256) {
    throw "The staged executable does not match the selected release."
}
# Each upload owns a unique stage. Leave previous attempts available for diagnosis.
$null = Invoke-Speaker "umask 077; /bin/busybox mkdir '$stage'"
$expected = Send-Verified $binary "speakerd"
$stagedCompanions = @(
    Stage-AuxBinary "bin\bt-hci-proxy" "bt-hci-proxy"
    Stage-AuxBinary "bin\lithe-watchdog" "lithe-watchdog"
)
$verifyScripts = @()
if ($IncludeRuntimeScripts) {
    foreach ($name in @("network-manager.sh", "udhcpc.sh", "start_new_stack.sh", "restore-golden.sh")) {
        $path = Join-Path $RuntimeDir $name
        if (!(Test-Path -LiteralPath $path -PathType Leaf)) { throw "Incomplete Wi-Fi runtime bundle: $name is missing" }
        if (Test-Path -LiteralPath $path -PathType Leaf) {
            $lf = [IO.File]::ReadAllText($path).Replace("`r`n", "`n")
            $null = Send-Verified ([Text.Encoding]::UTF8.GetBytes($lf)) $name
            $null = Invoke-Speaker "/bin/busybox sh -n '$stage/$name'"
            $verifyScripts += $name
        }
    }
    $confPath = Join-Path $RuntimeDir "shairport-sync.conf"
    if (Test-Path -LiteralPath $confPath -PathType Leaf) {
        $lfConf = [IO.File]::ReadAllText($confPath).Replace("`r`n", "`n")
        $namePattern = [regex]'(?m)^([ \t]*name[ \t]*=[ \t]*)"[^"\r\n]*";[ \t]*$'
        if ($namePattern.Matches($lfConf).Count -ne 1) { throw "Expected exactly one AirPlay name in the configuration." }
        $lfConf = $namePattern.Replace($lfConf, { param($line) $line.Groups[1].Value + '"' + $roomName + '";' }, 1)
        $null = Send-Verified ([Text.Encoding]::UTF8.GetBytes($lfConf)) "shairport-sync.conf"
    }
}
if ($DeviceName) {
    $null = Send-Verified ([Text.Encoding]::UTF8.GetBytes($DeviceName.Trim() + "`n")) "device_name"
}

# The speaker owns the health deadline and rollback so loss of this SSH
# session cannot interrupt them while Linux is running.
$worker = @'
set -eu
B=/bin/busybox
R=/system/chrome/rw/runtime
stage=$1
ip=$2
expected=$3
if ! $B mkdir /tmp/lithe-ota.lock; then
  other_act=0
  for p in /proc/[0-9]*/cmdline; do
    pid=${p#/proc/}; pid=${pid%/cmdline}
    [ "$pid" = "$$" ] && continue
    if $B tr '\000' ' ' < "$p" 2>/dev/null | $B grep -q 'activate\.sh'; then
      other_act=1; break
    fi
  done
  if [ "$other_act" -eq 0 ]; then
    $B rmdir /tmp/lithe-ota.lock 2>/dev/null || true
  fi
  if ! $B mkdir /tmp/lithe-ota.lock; then
    echo busy > "$stage/result"
    exit 1
  fi
fi
trap '$B rmdir /tmp/lithe-ota.lock' EXIT
live="$R/bin/speakerd"
pending=/system/chrome/rw/ota_pending
if [ -e "$pending" ]; then
  echo preflight_pending_update > "$stage/result"
  exit 1
fi
listener() {
  $B netstat -ltnp | $B awk -v addr="$ip:8443" -v owner="$1/speakerd" '$4 == addr && $6 == "LISTEN" && $7 == owner {seen=1} END {exit !seen}'
}
old=$($B pidof speakerd || true)
case "$old" in ""|*[!0-9]*) echo preflight_no_daemon > "$stage/result"; exit 1;; esac
if ! listener "$old" || [ "$($B readlink "/proc/$old/exe")" != "$live" ]; then
  echo preflight_unexpected_owner > "$stage/result"
  exit 1
fi
if [ "$($B sha256sum "$stage/speakerd" | $B awk '{print $1}')" != "$expected" ]; then
  echo preflight_hash_mismatch > "$stage/result"
  exit 1
fi
copy_paced() {
  cp_src=$1; cp_dst=$2
  cp_sz=$($B wc -c < "$cp_src")
  if [ "$cp_sz" -le 1048576 ]; then
    $B cp "$cp_src" "$cp_dst"
    return
  fi
  : > "$cp_dst"
  cp_off=0
  cp_blocks=$(( (cp_sz + 524287) / 524288 ))
  while [ "$cp_off" -lt "$cp_blocks" ]; do
    $B dd if="$cp_src" of="$cp_dst" bs=524288 count=1 skip="$cp_off" seek="$cp_off" conv=notrunc,fsync 2>/dev/null
    $B usleep 150000 2>/dev/null || true
    cp_off=$((cp_off + 1))
  done
}
$B chmod 755 "$stage/speakerd"
trace_file="$R/.ota-trace.log"
: > "$trace_file"
net_dumped=0
trace() {
  ts=$($B date -u +%H:%M:%S 2>/dev/null || echo ?)
  up=$($B cut -d' ' -f1 /proc/uptime 2>/dev/null || echo ?)
  printf '%s up=%s %s\n' "$ts" "$up" "$1" >> "$trace_file"
  if [ -r /proc/net/route ]; then
    $B sync
  fi
}
check_net_dump() {
  [ -r /proc/net/route ] || return 0
  [ "$net_dumped" -eq 0 ] || return 0
  gw=$($B ip route 2>/dev/null | $B awk '/^default/{print $3; exit}')
  if [ -n "$gw" ] && $B ping -c 1 -W 1 "$gw" >/dev/null 2>&1; then
    return 0
  fi
  net_dumped=1
  ts=$($B date -u +%H:%M:%S 2>/dev/null || echo ?)
  up=$($B cut -d' ' -f1 /proc/uptime 2>/dev/null || echo ?)
  {
    printf '=== %s up=%s WLAN_LOST gw=%s (%s) ===\n' "$ts" "$up" "${gw:-none}" "$1"
    /bin/iw dev wlan0 link 2>&1 || true
    $B ifconfig wlan0 2>&1 || true
    echo "--- dmesg ---"
    $B dmesg 2>/dev/null | $B tail -n 35 || true
    echo "--- watchdog.log ---"
    $B tail -n 20 /tmp/lithe-watchdog.log 2>/dev/null || true
    echo "--- network-manager.log ---"
    $B tail -n 20 /tmp/network-manager.log 2>/dev/null || true
    echo "--- speakerd.log ---"
    $B tail -n 20 /tmp/speakerd.log 2>/dev/null || true
    echo "--- ps ---"
    $B ps 2>/dev/null || true
  } >> "$trace_file"
  $B sync
}
trace "START old=$old expected=$expected"
check_net_dump START
live_sha=$($B sha256sum "$live" | $B awk '{print $1}')
good_sha=""
if $B test -f "$live.last_good"; then
  good_sha=$($B sha256sum "$live.last_good" | $B awk '{print $1}')
fi
if [ "$good_sha" != "$live_sha" ]; then
  trace BACKUP_START
  copy_paced "$live" "$live.last_good.tmp"
  $B chmod 755 "$live.last_good.tmp"
  $B mv "$live.last_good.tmp" "$live.last_good"
  trace BACKUP_DONE
  check_net_dump BACKUP_DONE
fi
trace NEXT_START
copy_paced "$stage/speakerd" "$live.next"
$B chmod 755 "$live.next"
$B rm -f "$stage/speakerd"
trace NEXT_DONE
check_net_dump NEXT_DONE
# Persist the prior executable and the trial marker before exposing the candidate.
printf '%s\n' "$expected" > "$pending.tmp"
$B mv "$pending.tmp" "$pending"
$B sync
trace PENDING_SYNCED
$B mv "$live.next" "$live"
$B sync
trace SWAP_SYNCED
check_net_dump SWAP_SYNCED
trace "KILL_OLD pid=$old"
$B kill -TERM "$old" || true
stable_pid=
stable_for=0
last_seen_pid=""
confirmed_logged=0
for iter in $($B seq 1 85); do
  pid=$($B pidof speakerd || true)
  if [ "$pid" != "$last_seen_pid" ]; then
    last_seen_pid=$pid
    check_net_dump "pid_change_$iter"
  elif [ $((iter % 5)) -eq 0 ]; then
    check_net_dump "poll_$iter"
  fi
  if [ -n "$pid" ] && [ "$pid" != "$old" ] && listener "$pid"; then
    if [ "$stable_pid" = "$pid" ]; then
      stable_for=$((stable_for + 1))
      if [ "$stable_for" -eq 16 ]; then
        trace "STABLE_16 pid=$pid"
      fi
      if [ "$stable_for" -ge 16 ] &&
         [ "$($B sha256sum "/proc/$pid/exe" | $B awk '{print $1}')" = "$expected" ]; then
        if [ "$($B cat "$stage/confirm" 2>/dev/null || true)" = "$expected $pid" ]; then
          trace "CONFIRMED pid=$pid"
          $B rm -f "$pending"
          $B sync
          trace "READY expected=$expected"
          echo "ready $expected" > "$stage/result"
          exit 0
        fi
        if [ "$confirmed_logged" -eq 0 ]; then
          trace "AWAITING_CONFIRM pid=$pid"
          confirmed_logged=1
        fi
        echo "awaiting_confirmation $expected $pid" > "$stage/result"
      fi
    else
      stable_pid=$pid
      stable_for=0
      trace "NEW_PID pid=$pid"
    fi
  else
    stable_pid=
    stable_for=0
  fi
  if [ "$stable_for" -lt 16 ]; then
    $B rm -f "$stage/result"
  fi
  $B sleep 1
done
trace ROLLBACK
copy_paced "$live.last_good" "$live.rollback"
$B chmod 755 "$live.rollback"
$B mv "$live.rollback" "$live"
$B sync
$B rm -f "$pending"
$B sync
pid=$($B pidof speakerd || true)
case "$pid" in
  ""|*[!0-9]*) ;;
  *) $B kill -TERM "$pid" || true ;;
esac
echo rollback_binary_restored > "$stage/result"
'@
$null = Send-Verified ([Text.Encoding]::UTF8.GetBytes($worker.Replace("`r`n", "`n"))) "activate.sh"
$null = Invoke-Speaker "/bin/busybox sh -n '$stage/activate.sh'"
Write-OtaStep "Launching activate.sh ($stage)..."
$null = Invoke-Speaker "/bin/busybox setsid /bin/busybox sh '$stage/activate.sh' '$stage' '$ip' '$expected' > '$stage/log' 2>&1 < /dev/null &"

$state = ""
$lastLoggedState = ""
Start-Sleep -Seconds 15
for ($attempt = 0; $attempt -lt 40; $attempt++) {
    Start-Sleep -Seconds 4
    try {
        $state = (Invoke-Speaker -NoRetry "if /bin/busybox test ! -d '$stage'; then echo STAGE_LOST_REBOOT; elif /bin/busybox test -f '$stage/result'; then /bin/busybox cat '$stage/result'; fi" | Out-String).Trim()
    } catch {
        Write-OtaStep "Poll #$attempt SSH error: $($_.Exception.Message)"
        continue
    }
    if ($state -and $state -ne $lastLoggedState) {
        Write-OtaStep "Poll #$attempt state: $state"
        $lastLoggedState = $state
    }
    if ($state -eq "STAGE_LOST_REBOOT") {
        try {
            $traceOut = Invoke-Speaker -NoRetry "/bin/busybox cat /system/chrome/rw/runtime/.ota-trace.log 2>/dev/null || echo NO_TRACE_LOG"
            Write-OtaStep "=== .ota-trace.log from $ip ==="
            ($traceOut | Out-String).TrimEnd() | ForEach-Object { [Console]::WriteLine($_) }
        } catch {
            Write-OtaStep "Could not read .ota-trace.log from ${ip}: $($_.Exception.Message)"
        }
        throw "Target $ip rebooted during OTA (stage $stage disappeared). Check /system/chrome/rw/runtime/bin/speakerd."
    }
    if ($state -match "^awaiting_confirmation $expected ([0-9]+)$") {
        $candidatePid = $Matches[1]
        # Without supplied pairing credentials, confirm the direct TCP route.
        # With them, require a pinned TLS response with a fresh MCU readback.
        $client = [Net.Sockets.TcpClient]::new()
        try {
            if ($usePairedHealth) {
                if (!(Test-PairedHealth)) { continue }
            } else {
                $connect = $client.ConnectAsync($connectIp, $ApiPort)
                if (!$connect.Wait(1500) -or !$client.Connected) { continue }
            }
            $null = Invoke-Speaker -NoRetry "/bin/busybox printf '%s\n' '$expected $candidatePid' > '$stage/confirm.tmp' && /bin/busybox mv '$stage/confirm.tmp' '$stage/confirm'"
            Write-OtaStep "Confirmed $candidatePid on $ip"
        } catch {
            Write-OtaStep "Confirm attempt for $candidatePid failed: $($_.Exception.Message)"
            continue
        } finally {
            $client.Dispose()
        }
        continue
    }
    if ($state) { break }
}
if ($state -ne "ready $expected") {
    if ($state -and !$state.StartsWith("awaiting_confirmation ")) {
        throw "Update did not pass verification ($state). Release state is in $stage."
    }
    throw "Update status is unknown. Check $stage/result through the speaker's verified SSH connection."
}
foreach ($name in $stagedCompanions) {
    Install-AuxBinary $name
}
foreach ($name in $verifyScripts) {
    $null = Invoke-Speaker "/bin/busybox cp '$stage/$name' '$runtime/$name.tmp' && /bin/busybox chmod 755 '$runtime/$name.tmp' && /bin/busybox mv '$runtime/$name.tmp' '$runtime/$name'"
}
if ($IncludeRuntimeScripts) {
    $confScript = @"
if /bin/busybox test -f '$stage/shairport-sync.conf'; then
  /bin/busybox cp '$stage/shairport-sync.conf' '$runtime/shairport-sync.conf.tmp'
  /bin/busybox chmod 644 '$runtime/shairport-sync.conf.tmp'
  /bin/busybox mv '$runtime/shairport-sync.conf.tmp' '$runtime/shairport-sync.conf'
fi
"@
    $confB64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($confScript.Replace("`r`n", "`n")))
    $null = Invoke-Speaker "/bin/busybox printf '%s' '$confB64' | /bin/busybox base64 -d | /bin/busybox sh"
}
if ($DeviceName) {
    $null = Invoke-Speaker "/bin/busybox cp '$stage/device_name' /system/chrome/rw/device_name.tmp && /bin/busybox chmod 644 /system/chrome/rw/device_name.tmp && /bin/busybox mv /system/chrome/rw/device_name.tmp /system/chrome/rw/device_name"
}
$null = Invoke-Speaker "/bin/busybox rm -rf '$stage' /system/chrome/rw/runtime/.ota-trace.log && /bin/busybox sync"
Write-OtaStep "OTA verified on $ip ($expected)."
Write-Output "OTA verified on $ip ($expected)."
if ($PromoteGolden) {
    Write-OtaStep "Promoting Golden recovery image on $ip..."
    $promoteScript = @'
set -eu
B=/bin/busybox
R=/system/chrome/rw/runtime
G=/system/chrome/rw/golden
$B mkdir -p "$G/bin"
copy_paced() {
  cp_src=$1; cp_dst=$2
  cp_sz=$($B wc -c < "$cp_src")
  if [ "$cp_sz" -le 1048576 ]; then
    $B cp -p "$cp_src" "$cp_dst"
    return
  fi
  : > "$cp_dst"
  cp_off=0
  cp_blocks=$(( (cp_sz + 524287) / 524288 ))
  while [ "$cp_off" -lt "$cp_blocks" ]; do
    $B dd if="$cp_src" of="$cp_dst" bs=524288 count=1 skip="$cp_off" seek="$cp_off" conv=notrunc,fsync 2>/dev/null
    $B usleep 150000 2>/dev/null || true
    cp_off=$((cp_off + 1))
  done
}
copy_golden() {
  src=$1
  dst=$2
  mode=$3
  copy_paced "$src" "${dst}.tmp"
  $B chmod "$mode" "${dst}.tmp"
  $B mv "${dst}.tmp" "$dst"
}
copy_golden "$R/bin/speakerd" "$G/bin/speakerd" 755
if [ -x "$R/bin/bt-hci-proxy" ]; then
  copy_golden "$R/bin/bt-hci-proxy" "$G/bin/bt-hci-proxy" 755
fi
if [ -x "$R/bin/lithe-watchdog" ]; then
  copy_golden "$R/bin/lithe-watchdog" "$G/bin/lithe-watchdog" 755
fi
copy_golden "$R/start_new_stack.sh" "$G/start_new_stack.sh" 755
copy_golden "$R/network-manager.sh" "$G/network-manager.sh" 755
copy_golden "$R/udhcpc.sh" "$G/udhcpc.sh" 755
if [ -f "$R/restore-golden.sh" ]; then
  copy_golden "$R/restore-golden.sh" "$G/restore-golden.sh" 755
fi
if [ -f "$R/shairport-sync.conf" ]; then
  copy_golden "$R/shairport-sync.conf" "$G/shairport-sync.conf" 644
fi
(cd "$G" && $B sha256sum bin/speakerd $([ -x "$G/bin/bt-hci-proxy" ] && echo bin/bt-hci-proxy) $([ -x "$G/bin/lithe-watchdog" ] && echo bin/lithe-watchdog) start_new_stack.sh network-manager.sh udhcpc.sh $([ -f "$G/restore-golden.sh" ] && echo restore-golden.sh) $([ -f "$G/shairport-sync.conf" ] && echo shairport-sync.conf) > "$G/SHA256SUMS.tmp" && $B mv "$G/SHA256SUMS.tmp" "$G/SHA256SUMS")
$B sync
'@
    $promoteCmd = $promoteScript.Replace("`r`n", "`n")
    $promoteB64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($promoteCmd))
    $null = Invoke-Speaker "/bin/busybox printf '%s' '$promoteB64' | /bin/busybox base64 -d | /bin/busybox sh"
    Write-OtaStep "Golden recovery image promoted on $ip."
    Write-Output "Golden recovery image promoted on $ip."
}
