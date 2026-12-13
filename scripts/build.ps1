# Собирает UI (Nue) и Go-бинарник с встроенной статикой.
#   .\scripts\build.ps1
#   .\scripts\build.ps1 -Version 0.2.0
param(
    [string]$Version = "0.1.0-dev",
    [switch]$SkipUI
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
$dist = Join-Path $root "web/.dist"
$target = Join-Path $root "internal/webui/dist"
$out = Join-Path $root "bin/bookscan.exe"

if (-not $SkipUI) {
    Write-Host "==> nue3 build" -ForegroundColor Cyan
    Push-Location (Join-Path $root "web")
    try {
        nue3 build --clean
        if ($LASTEXITCODE -ne 0) { throw "nue3 build failed" }
    }
    finally {
        Pop-Location
    }

    Write-Host "==> копирую UI в internal/webui/dist" -ForegroundColor Cyan
    New-Item -ItemType Directory -Force $target | Out-Null
    Get-ChildItem $target -Force | Where-Object { $_.Name -ne ".gitkeep" } | Remove-Item -Recurse -Force
    Copy-Item (Join-Path $dist "*") $target -Recurse -Force
}

Write-Host "==> go build" -ForegroundColor Cyan
New-Item -ItemType Directory -Force (Split-Path $out) | Out-Null
Push-Location $root
try {
    $ldflags = "-s -w -X github.com/tad17/book-scan/internal/version.Version=$Version"
    go build -trimpath -ldflags $ldflags -o $out ./cmd/bookscan
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }
}
finally {
    Pop-Location
}

Write-Host "==> готово: $out" -ForegroundColor Green
