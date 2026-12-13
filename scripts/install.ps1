<#
.SYNOPSIS
    Builds and installs modalbox.exe on Windows.
.PARAMETER InstallDir
    Destination directory (defaults to "$env:LOCALAPPDATA\modalbox\bin").
.PARAMETER Init
    Run `modalbox init` immediately after installation.
#>
[CmdletBinding()]
param(
    [string]$InstallDir = (Join-Path $env:LOCALAPPDATA "modalbox\bin"),
    [switch]$Init
)

$ErrorActionPreference = "Stop"

$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..")
if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
    throw "Go toolchain not found on PATH. Install Go 1.23+ from https://go.dev/dl/"
}

$Version = "dev"
try {
    $gitVer = (git -C $RepoRoot describe --tags --always --dirty 2>$null)
    if ($LASTEXITCODE -eq 0 -and $gitVer) {
        $Version = $gitVer.Trim()
    }
} catch {}

New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
$Target = Join-Path $InstallDir "modalbox.exe"

Write-Host "==> Building modalbox.exe ($Version)..."
Push-Location $RepoRoot
try {
    $env:CGO_ENABLED = "0"
    go build -ldflags="-s -w -X main.version=$Version" -o $Target ./cmd/modalbox
    if ($LASTEXITCODE -ne 0) {
        throw "go build failed with exit code $LASTEXITCODE"
    }
} finally {
    Pop-Location
}

Write-Host "==> Installed: $Target"
& $Target --version

$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
$pathEntries = @()
if ($userPath) {
    $pathEntries = $userPath -split ";" | Where-Object { $_ -ne "" }
}
if ($pathEntries -notcontains $InstallDir) {
    Write-Host ""
    Write-Host "Note: $InstallDir is not in your User PATH. Add it with:"
    Write-Host "  [Environment]::SetEnvironmentVariable('Path', `$env:Path + ';$InstallDir', 'User')"
}

if ($Init) {
    Write-Host ""
    Write-Host "==> Running modalbox init..."
    & $Target init
}
