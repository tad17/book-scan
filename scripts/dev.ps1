# Поднимает Go API (:8787) и Nue dev-сервер (:4000) с проксированием /api/.
#   .\scripts\dev.ps1
#   .\scripts\dev.ps1 -ApiPort 8787 -UiPort 4000
param(
    [int]$ApiPort = 8787,
    [int]$UiPort = 4000
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
$exe = Join-Path $root "bin/bookscan-dev.exe"

Write-Host "==> go build (dev)" -ForegroundColor Cyan
New-Item -ItemType Directory -Force (Split-Path $exe) | Out-Null
Push-Location $root
try {
    go build -o $exe ./cmd/bookscan
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }
}
finally {
    Pop-Location
}

Write-Host "==> API на http://127.0.0.1:$ApiPort" -ForegroundColor Cyan
$api = Start-Process -FilePath $exe `
    -ArgumentList "serve", "--dev", "--listen", "127.0.0.1:$ApiPort" `
    -WorkingDirectory $root -PassThru -NoNewWindow

Start-Sleep -Milliseconds 400

try {
    Write-Host "==> UI на http://127.0.0.1:$UiPort" -ForegroundColor Cyan
    Push-Location (Join-Path $root "web")
    try {
        nue3 dev --port $UiPort
    }
    finally {
        Pop-Location
    }
}
finally {
    if ($api -and -not $api.HasExited) {
        Write-Host "==> останавливаю API" -ForegroundColor Cyan
        Stop-Process -Id $api.Id -Force -ErrorAction SilentlyContinue
    }
}
