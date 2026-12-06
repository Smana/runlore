# RunLore Change-Aware SRE Workbench — Quickstart & Fault-Injection Demo (Windows)
# Usage:
#   .\hack\workbench-demo.ps1              # Offline deterministic replay (no API key needed)
#   $env:GEMINI_API_KEY="..."; .\hack\workbench-demo.ps1   # Live Gemini API mode

param(
    [string]$Addr = "127.0.0.1:8080",
    [switch]$Offline
)

$ErrorActionPreference = "Stop"
$RepoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $RepoRoot

try {
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
        $localGo = Join-Path $env:USERPROFILE ".local\go\bin"
        if (Test-Path $localGo) { $env:Path = "$localGo;$env:Path" }
    }

    Write-Host "==> Building React UI (ui/dist)..." -ForegroundColor Cyan
    Push-Location ui
    npm run build
    Pop-Location

    Write-Host "==> Building lore.exe..." -ForegroundColor Cyan
    go build -o lore.exe ./cmd/lore

    $argsList = @("workbench", "--addr", $Addr)
    if ($Offline) { $argsList += "--offline" }

    if ($env:GEMINI_API_KEY -and -not $Offline) {
        Write-Host "==> Starting RunLore Workbench in LIVE GEMINI mode on http://$Addr" -ForegroundColor Green
    } else {
        Write-Host "==> Starting RunLore Workbench in OFFLINE REPLAY mode on http://$Addr" -ForegroundColor Yellow
        Write-Host "    (Set `$env:GEMINI_API_KEY to use live Gemini API)" -ForegroundColor DarkGray
    }

    & .\lore.exe @argsList
}
finally {
    Pop-Location
}
