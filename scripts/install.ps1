<#
.SYNOPSIS
    Installs modalbox.exe on Windows.
.DESCRIPTION
    Run from a checkout with Go on PATH, this builds from source. Otherwise (or
    with -Release or -Version) it downloads the binary for this CPU from the
    GitHub release and verifies its SHA-256 against the release's checksums.txt.

    Without a checkout:
      irm https://raw.githubusercontent.com/Sethu-madhav/modalbox/master/scripts/install.ps1 | iex
.PARAMETER InstallDir
    Destination directory (defaults to "$env:LOCALAPPDATA\modalbox\bin").
.PARAMETER Version
    Release tag to install, e.g. v0.1.0 (defaults to the latest release).
.PARAMETER Release
    Download a release binary even when run from a checkout.
.PARAMETER Init
    Run `modalbox init` immediately after installation.
#>
[CmdletBinding()]
param(
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA "modalbox\bin"),
    [string]$Version = "",
    [switch]$Release,
    [switch]$Init
)

$ErrorActionPreference = "Stop"
$Repo = "Sethu-madhav/modalbox"

# $PSScriptRoot is empty when the script is piped into iex.
$RepoRoot = $null
if ($PSScriptRoot) {
    $candidate = Join-Path $PSScriptRoot ".."
    if ((Test-Path (Join-Path $candidate "go.mod")) -and (Test-Path (Join-Path $candidate "cmd\modalbox"))) {
        $RepoRoot = (Resolve-Path $candidate).Path
    }
}

$hasGo = [bool](Get-Command go -ErrorAction SilentlyContinue)
$fromSource = $RepoRoot -and $hasGo -and (-not $Release) -and (-not $Version)

New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
$Target = Join-Path $InstallDir "modalbox.exe"

if ($fromSource) {
    $buildVersion = "dev"
    try {
        $gitVer = (git -C $RepoRoot describe --tags --always --dirty 2>$null)
        if ($LASTEXITCODE -eq 0 -and $gitVer) {
            $buildVersion = $gitVer.Trim()
        }
    } catch {}

    Write-Host "==> Building modalbox.exe ($buildVersion)..."
    $hadCgo = Test-Path Env:CGO_ENABLED
    $prevCgo = $env:CGO_ENABLED
    Push-Location $RepoRoot
    try {
        $env:CGO_ENABLED = "0"
        go build -ldflags="-s -w -X main.version=$buildVersion" -o $Target ./cmd/modalbox
        if ($LASTEXITCODE -ne 0) {
            throw "go build failed with exit code $LASTEXITCODE"
        }
    } finally {
        if ($hadCgo) {
            $env:CGO_ENABLED = $prevCgo
        } else {
            Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
        }
        Pop-Location
    }
} else {
    # Windows PowerShell 5.1 defaults to TLS 1.0/1.1, which GitHub rejects.
    if (-not $PSVersionTable -or $PSVersionTable.PSVersion.Major -lt 6) {
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    }
    # A 32-bit PowerShell on 64-bit Windows reports the real CPU in PROCESSOR_ARCHITEW6432.
    $rawArch = $env:PROCESSOR_ARCHITEW6432
    if (-not $rawArch) { $rawArch = $env:PROCESSOR_ARCHITECTURE }
    switch ($rawArch) {
        "ARM64" { $arch = "arm64" }
        "AMD64" { $arch = "amd64" }
        default { throw "Unsupported CPU architecture: $rawArch" }
    }

    $asset = "modalbox-windows-$arch.exe"
    if ($Version) {
        $base = "https://github.com/$Repo/releases/download/$Version"
        $label = $Version
    } else {
        $base = "https://github.com/$Repo/releases/latest/download"
        $label = "latest release"
    }

    $tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("modalbox-install-" + [System.Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Force -Path $tmpDir | Out-Null
    try {
        $tmpBin = Join-Path $tmpDir $asset
        $tmpSums = Join-Path $tmpDir "checksums.txt"

        Write-Host "==> Downloading $asset ($label)..."
        try {
            Invoke-WebRequest -Uri "$base/$asset" -OutFile $tmpBin -UseBasicParsing
        } catch {
            throw "Could not download $base/$asset. If no release has been published yet, clone https://github.com/$Repo and run scripts\install.ps1 with Go installed. ($($_.Exception.Message))"
        }
        try {
            Invoke-WebRequest -Uri "$base/checksums.txt" -OutFile $tmpSums -UseBasicParsing
        } catch {
            throw "Could not download $base/checksums.txt; refusing to install an unverified binary. ($($_.Exception.Message))"
        }

        $expected = $null
        foreach ($line in Get-Content $tmpSums) {
            $parts = $line.Trim() -split "\s+", 2
            if ($parts.Count -eq 2 -and $parts[1].TrimStart("*") -eq $asset) {
                $expected = $parts[0].ToLowerInvariant()
                break
            }
        }
        if (-not $expected) {
            throw "$asset is not listed in checksums.txt; refusing to install."
        }
        $actual = (Get-FileHash -Algorithm SHA256 -Path $tmpBin).Hash.ToLowerInvariant()
        if ($expected -ne $actual) {
            throw "SHA-256 mismatch for $asset (expected $expected, got $actual)."
        }
        Write-Host "==> Checksum verified."
        Copy-Item -Force -Path $tmpBin -Destination $Target
    } finally {
        Remove-Item -Recurse -Force -Path $tmpDir -ErrorAction SilentlyContinue
    }
}

Write-Host "==> Installed: $Target"
& $Target --version

$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
$pathEntries = @()
if ($userPath) {
    $pathEntries = $userPath -split ";" | Where-Object { $_ -ne "" }
}
if ($pathEntries -notcontains $InstallDir) {
    $escapedInstallDir = $InstallDir.Replace("'", "''")
    Write-Host ""
    Write-Host "Note: $InstallDir is not in your User PATH. Add it with:"
    Write-Host "  `$p = [Environment]::GetEnvironmentVariable('Path', 'User'); [Environment]::SetEnvironmentVariable('Path', ((@(`$p -split ';') + '$escapedInstallDir' | Where-Object { `$_ }) -join ';'), 'User')"
}

if ($Init) {
    Write-Host ""
    Write-Host "==> Running modalbox init..."
    & $Target init
}
