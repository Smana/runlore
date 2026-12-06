# Repeatable Baseline vs RunLore+Gemini Evaluation Script (Windows)
# Starts an ephemeral RunLore workbench server, runs all 12 documented scenarios
# against both RunLore+Gemini and the Single Raw-Log Prompt baseline, prints the
# scorecard, and writes eval/reports/workbench-compare.json.

param(
    [switch]$Offline
)

$ErrorActionPreference = "Stop"
$RepoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $RepoRoot

$proc = $null
try {
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
        $localGo = Join-Path $env:USERPROFILE ".local\go\bin"
        if (Test-Path $localGo) { $env:Path = "$localGo;$env:Path" }
    }

    go build -o lore.exe ./cmd/lore

    $port = 18080
    $addr = "127.0.0.1:$port"
    $workDir = Join-Path $env:TEMP ("runlore-eval-" + [guid]::NewGuid().ToString("N").Substring(0,8))
    $argsList = @("workbench", "--addr", $addr, "--workdir", $workDir)
    if ($Offline) { $argsList += "--offline" }

    $proc = Start-Process -FilePath ".\lore.exe" -ArgumentList $argsList -PassThru -NoNewWindow

    $ready = $false
    for ($i = 0; $i -lt 30; $i++) {
        try {
            $r = Invoke-WebRequest -Uri "http://$addr/readyz" -UseBasicParsing -TimeoutSec 2
            if ($r.StatusCode -eq 200) { $ready = $true; break }
        } catch {
            Start-Sleep -Milliseconds 300
        }
    }
    if (-not $ready) { throw "Workbench server did not become ready on $addr" }

    Write-Host "==> Running 12-scenario Baseline Comparison..." -ForegroundColor Cyan
    $report = Invoke-RestMethod -Uri "http://$addr/api/eval/compare" -Method Post -ContentType "application/json" -Body "{}" -TimeoutSec 180

    New-Item -ItemType Directory -Force -Path "eval/reports" | Out-Null
    $outPath = "eval/reports/workbench-compare.json"
    $report | ConvertTo-Json -Depth 8 | Set-Content -Path $outPath -Encoding UTF8

    Write-Host ""
    Write-Host ("Mode: {0} | Model: {1} | Scenarios: {2}" -f $report.mode, $report.model, $report.total_scenarios) -ForegroundColor Green
    Write-Host ("RunLore Accuracy:  {0:P0} | Avg Grounding: {1:P0} | Total Tokens: {2} | Cost: `${3:N4}" -f $report.runlore_accuracy, $report.runlore_avg_grounding, $report.runlore_total_tokens, $report.runlore_total_cost_usd)
    Write-Host ("Baseline Accuracy: {0:P0} | Avg Grounding: {1:P0} | Total Tokens: {2} | Cost: `${3:N4}" -f $report.baseline_accuracy, $report.baseline_avg_grounding, $report.baseline_total_tokens, $report.baseline_total_cost_usd)
    Write-Host ""
    $report.results | Select-Object scenario_id, category, runlore_pass, runlore_grounding_ratio, baseline_pass, baseline_miss_reason | Format-Table -AutoSize
    Write-Host "Saved full JSON report to $outPath" -ForegroundColor Cyan
}
finally {
    if ($proc -and -not $proc.HasExited) {
        Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue
    }
    Pop-Location
}
