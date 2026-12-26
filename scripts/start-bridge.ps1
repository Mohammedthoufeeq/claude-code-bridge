<#
.SYNOPSIS
  Build (optional) and start claude-code-bridge on Windows.

.DESCRIPTION
  Stops any previous bridge started from this repo, optionally rebuilds the
  binary, starts a fresh one in code mode and waits for /health.

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File .\scripts\start-bridge.ps1 -Build
  powershell -ExecutionPolicy Bypass -File .\scripts\start-bridge.ps1 -CodeModel sonnet -Effort medium
#>
[CmdletBinding()]
param(
    [switch]$Build,
    [int]$BridgePort = 9898,
    [string]$CodeModel = 'opus',      # opus | sonnet | haiku | full model ID
    [string]$Effort    = 'high',      # low | medium | high | xhigh | max
    [int]$MaxTurns     = 12
)

$ErrorActionPreference = 'Stop'
$Root      = Split-Path -Parent $PSScriptRoot
$BridgeExe = Join-Path $Root 'bridge.exe'

function Info($m) { Write-Host "[start] $m" -ForegroundColor Cyan }
function Ok($m)   { Write-Host "[ ok  ] $m" -ForegroundColor Green }
function Die($m)  { Write-Host "[fail ] $m" -ForegroundColor Red; exit 1 }

# 1. claude CLI present?
$prev = $ErrorActionPreference; $ErrorActionPreference = 'SilentlyContinue'
$claude = (Get-Command claude -ErrorAction SilentlyContinue)
$ErrorActionPreference = $prev
if (-not $claude) { Die "The 'claude' CLI was not found on PATH. Install Claude Code and sign in first." }

# 2. Optional build (needs Go on PATH).
if ($Build -or -not (Test-Path $BridgeExe)) {
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
        Die "Go is required to build. Install Go 1.26+ or build 'bridge.exe' elsewhere and place it in the repo root."
    }
    Info "Building bridge.exe ..."
    Push-Location $Root
    go build -o bridge.exe ./cmd/bridge
    $code = $LASTEXITCODE
    Pop-Location
    if ($code -ne 0) { Die "Build failed." }
    Ok "Built $BridgeExe"
}

# 3. Stop any previous bridge from this repo.
$running = Get-Process bridge -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $BridgeExe }
if ($running) {
    Info "Stopping previous bridge (PID $($running.Id -join ', '))"
    $running | Stop-Process -Force
    Start-Sleep -Milliseconds 600
}

# 4. Start fresh.
Info "Starting bridge on 0.0.0.0:$BridgePort (code mode, model=$CodeModel, effort=$Effort)..."
$bridgeArgs = @('-code-mode', '-addr', "0.0.0.0:$BridgePort", '-code-model', $CodeModel,
                '-effort', $Effort, '-max-turns', "$MaxTurns")
$proc = Start-Process -FilePath $BridgeExe -ArgumentList $bridgeArgs -WindowStyle Hidden -PassThru

# 5. Health check.
$ok = $false
$sw = [Diagnostics.Stopwatch]::StartNew()
while ($sw.Elapsed.TotalSeconds -lt 30) {
    try {
        if ((Invoke-WebRequest "http://localhost:$BridgePort/health" -TimeoutSec 4 -UseBasicParsing).StatusCode -eq 200) { $ok = $true; break }
    } catch { }
    Start-Sleep -Milliseconds 700
}

Write-Host ""
if ($ok) { Ok "Bridge healthy, listening on 0.0.0.0:$BridgePort  (PID $($proc.Id))" }
else     { Write-Host "[warn ] Health check timed out (PID $($proc.Id)); it may still be starting." -ForegroundColor Yellow }
Write-Host "  Base URL for clients : http://<this-machine-ip>:$BridgePort/v1   (model: claude-code)"
Write-Host "  Stop it              : Stop-Process -Id $($proc.Id)"
