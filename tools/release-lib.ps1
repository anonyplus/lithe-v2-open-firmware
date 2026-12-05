# Shared release checks for the fleet scripts. Dot-source this file; it defines
# functions only and changes no state.
#
# The point is one artifact for every room. Room identity is data, not a build,
# so a mismatch here means the local tree is not the pinned release and must not
# be pushed.

function Get-ReleaseManifest {
    param([string]$Path)
    if (!(Test-Path -LiteralPath $Path)) { throw "Missing release manifest '$Path'." }
    $release = Get-Content -Raw -LiteralPath $Path | ConvertFrom-Json
    foreach ($field in @("name", "stockFirmware")) {
        if ([string]::IsNullOrWhiteSpace([string]$release.$field)) { throw "Release manifest is missing '$field'." }
    }
    return $release
}

function Get-Sha256 {
    param([string]$Path)
    return (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

# Returns a list of human-readable differences; an empty list means the tree
# matches the release exactly.
function Test-RuntimeArtifacts {
    param($Release, [string]$RuntimeDir)
    $problems = @()
    foreach ($entry in $Release.runtime.PSObject.Properties) {
        $file = Join-Path $RuntimeDir $entry.Name
        if (!(Test-Path -LiteralPath $file)) {
            $problems += "missing $($entry.Name)"
            continue
        }
        $sha = Get-Sha256 $file
        if ($sha -ne $entry.Value) {
            $problems += "$($entry.Name) is $sha, release expects $($entry.Value)"
        }
    }
    return $problems
}

function Test-ImageArtifact {
    param($Release, [string]$RepoRoot)
    $problems = @()
    $image = $Release.rootfs
    if (!$image) { return @("release has no rootfs entry") }
    $path = Join-Path $RepoRoot $image.file
    if (!(Test-Path -LiteralPath $path)) {
        return @("missing $($image.file)")
    }
    $size = (Get-Item -LiteralPath $path).Length
    if ($size -ne [long]$image.bytes) { $problems += "$($image.file) is $size bytes, release expects $($image.bytes)" }
    $sha = Get-Sha256 $path
    if ($sha -ne $image.sha256) { $problems += "$($image.file) is $sha, release expects $($image.sha256)" }
    return $problems
}

function Test-BundleArtifact {
    param($Release, [string]$ScriptDir, [string]$BundlePath = "")
    $bundle = $Release.bundle
    if (!$bundle) { return @() }
    if ([string]::IsNullOrWhiteSpace($BundlePath)) {
        $BundlePath = Join-Path $ScriptDir "bundle\room-bundle.tar.gz"
    }
    if (!(Test-Path -LiteralPath $BundlePath)) {
        return @("missing bundle at $BundlePath; run build-room-bundle.ps1")
    }
    $problems = @()
    $size = (Get-Item -LiteralPath $BundlePath).Length
    if ($size -ne [long]$bundle.bytes) { $problems += "bundle is $size bytes, release expects $($bundle.bytes)" }
    $sha = Get-Sha256 $BundlePath
    if ($sha -ne $bundle.sha256) { $problems += "bundle is $sha, release expects $($bundle.sha256)" }
    return $problems
}
