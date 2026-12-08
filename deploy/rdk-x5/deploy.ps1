<#
.SYNOPSIS
    Cross-compile mcp-gateway for linux/arm64 and deploy to rdk-x5 via SSH/SCP.
.EXAMPLE
    .\deploy\rdk-x5\deploy.ps1
    .\deploy\rdk-x5\deploy.ps1 -EnableFunnel
    .\deploy\rdk-x5\deploy.ps1 -HostAlias rdk-x5 -SkipRestart
#>
param(
    [string]$HostAlias = "rdk-x5",
    [switch]$EnableFunnel,
    [switch]$SkipRestart
)

$ErrorActionPreference = "Stop"
$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
$BinDir = Join-Path $RepoRoot "bin"
$BinPath = Join-Path $BinDir "mcp-gateway-linux-arm64"
$ServiceFile = Join-Path $PSScriptRoot "mcp-gateway.service"
$TailscaleScript = Join-Path $PSScriptRoot "setup-tailscale.sh"

New-Item -ItemType Directory -Force -Path $BinDir | Out-Null

Write-Host "[1/4] Building linux/arm64 binary (CGO_ENABLED=0)..." -ForegroundColor Cyan
$env:GOOS = "linux"
$env:GOARCH = "arm64"
$env:CGO_ENABLED = "0"
Push-Location $RepoRoot
try {
    go build -trimpath -ldflags="-s -w" -o $BinPath ./cmd/mcp-gateway
} finally {
    Pop-Location
    Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED -ErrorAction SilentlyContinue
}

Write-Host "[2/5] Uploading binary, systemd unit, and tailscale helper to $HostAlias..." -ForegroundColor Cyan
scp $BinPath "${HostAlias}:/tmp/mcp-gateway"
scp $ServiceFile "${HostAlias}:/tmp/mcp-gateway.service"
scp $TailscaleScript "${HostAlias}:/tmp/mcp-gateway-setup-tailscale.sh"

Write-Host "[3/5] Installing binary, directories, and systemd service on $HostAlias..." -ForegroundColor Cyan
$remoteCmd = @'
set -euo pipefail
sudo install -m 0755 /tmp/mcp-gateway /usr/local/bin/mcp-gateway
sudo install -m 0644 /tmp/mcp-gateway.service /etc/systemd/system/mcp-gateway.service
sed -i 's/\r$//' /tmp/mcp-gateway-setup-tailscale.sh
sudo install -m 0755 /tmp/mcp-gateway-setup-tailscale.sh /usr/local/bin/mcp-gateway-setup-tailscale
sudo mkdir -p /etc/mcp-gateway /var/lib/mcp-gateway
sudo chown "$(whoami):$(whoami)" /var/lib/mcp-gateway
rm -f /tmp/mcp-gateway /tmp/mcp-gateway.service /tmp/mcp-gateway-setup-tailscale.sh
sudo systemctl daemon-reload
sudo systemctl enable mcp-gateway.service
'@ -replace "`r`n", "`n"
ssh $HostAlias $remoteCmd

if ($EnableFunnel) {
    Write-Host "[4/5] Configuring persistent Tailscale Funnel (:443 -> 127.0.0.1:8080) on $HostAlias..." -ForegroundColor Cyan
    ssh $HostAlias "/usr/local/bin/mcp-gateway-setup-tailscale 8080"
} else {
    Write-Host "[4/5] Tailscale Funnel skipped (pass -EnableFunnel to configure :443 -> 8080)." -ForegroundColor Yellow
}

if (-not $SkipRestart) {
    Write-Host "[5/5] Restarting mcp-gateway.service on $HostAlias..." -ForegroundColor Cyan
    ssh $HostAlias "if [ -f /etc/mcp-gateway/gateway.env ]; then sudo systemctl restart mcp-gateway.service && sudo systemctl status --no-pager mcp-gateway.service; else echo 'NOTE: /etc/mcp-gateway/gateway.env not found yet. Create it from gateway.env.example and run: sudo systemctl start mcp-gateway'; fi"
} else {
    Write-Host "[5/5] Skipped service restart (-SkipRestart)." -ForegroundColor Yellow
}
