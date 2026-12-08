<#
.SYNOPSIS
    Cross-compile Go mcp-gateway for linux/arm64, build Rust mcp-node-agent natively on rdk-x5,
    and install both systemd services.
.EXAMPLE
    .\deploy\rdk-x5\deploy.ps1
    .\deploy\rdk-x5\deploy.ps1 -EnableFunnel
#>
param(
    [string]$HostAlias = "rdk-x5",
    [switch]$EnableFunnel,
    [switch]$SkipRestart
)

$ErrorActionPreference = "Stop"
$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
$BinDir = Join-Path $RepoRoot "bin"
$GwBin = Join-Path $BinDir "mcp-gateway-linux-arm64"
$GwService = Join-Path $PSScriptRoot "mcp-gateway.service"
$AgentService = Join-Path $PSScriptRoot "mcp-node-agent.service"
$TailscaleScript = Join-Path $PSScriptRoot "setup-tailscale.sh"
$AgentSrcDir = Join-Path $RepoRoot "agent"

New-Item -ItemType Directory -Force -Path $BinDir | Out-Null

Write-Host "[1/6] Cross-compiling Go mcp-gateway for linux/arm64 (CGO_ENABLED=0)..." -ForegroundColor Cyan
$env:GOOS = "linux"
$env:GOARCH = "arm64"
$env:CGO_ENABLED = "0"
Push-Location $RepoRoot
try {
    go build -trimpath -ldflags="-s -w" -o $GwBin ./cmd/mcp-gateway
} finally {
    Pop-Location
    Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED -ErrorAction SilentlyContinue
}

Write-Host "[2/6] Uploading Go binary, Rust agent source, and systemd units to $HostAlias..." -ForegroundColor Cyan
ssh $HostAlias "rm -rf /tmp/mcp-node-agent-src && mkdir -p /tmp/mcp-node-agent-src/src"
scp $GwBin "${HostAlias}:/tmp/mcp-gateway"
scp $GwService "${HostAlias}:/tmp/mcp-gateway.service"
scp $AgentService "${HostAlias}:/tmp/mcp-node-agent.service"
scp $TailscaleScript "${HostAlias}:/tmp/mcp-gateway-setup-tailscale.sh"
scp (Join-Path $AgentSrcDir "Cargo.toml") "${HostAlias}:/tmp/mcp-node-agent-src/"
scp (Join-Path $AgentSrcDir "Cargo.lock") "${HostAlias}:/tmp/mcp-node-agent-src/"
scp (Join-Path $AgentSrcDir "src\*.rs") "${HostAlias}:/tmp/mcp-node-agent-src/src/"

Write-Host "[3/6] Running Rust cargo test & release build natively on $HostAlias..." -ForegroundColor Cyan
$buildAgentCmd = @'
set -euo pipefail
export PATH="$HOME/.cargo/bin:$PATH"
cd /tmp/mcp-node-agent-src
cargo test
cargo build --release
ls -lh target/release/mcp-node-agent
'@ -replace "`r`n", "`n"
ssh $HostAlias $buildAgentCmd

Write-Host "[4/6] Installing binaries, directories, and systemd services on $HostAlias..." -ForegroundColor Cyan
$installCmd = @'
set -euo pipefail
sudo install -m 0755 /tmp/mcp-gateway /usr/local/bin/mcp-gateway
sudo install -m 0755 /tmp/mcp-node-agent-src/target/release/mcp-node-agent /usr/local/bin/mcp-node-agent
sudo install -m 0644 /tmp/mcp-gateway.service /etc/systemd/system/mcp-gateway.service
sudo install -m 0644 /tmp/mcp-node-agent.service /etc/systemd/system/mcp-node-agent.service
sed -i 's/\r$//' /tmp/mcp-gateway-setup-tailscale.sh
sudo install -m 0755 /tmp/mcp-gateway-setup-tailscale.sh /usr/local/bin/mcp-gateway-setup-tailscale
sudo mkdir -p /etc/mcp-gateway /var/lib/mcp-gateway /etc/mcp-node-agent/conf.d
sudo chown "$(whoami):$(whoami)" /var/lib/mcp-gateway
rm -rf /tmp/mcp-gateway /tmp/mcp-node-agent-src /tmp/mcp-gateway.service /tmp/mcp-node-agent.service /tmp/mcp-gateway-setup-tailscale.sh
sudo systemctl daemon-reload
sudo systemctl enable mcp-gateway.service mcp-node-agent.service
'@ -replace "`r`n", "`n"
ssh $HostAlias $installCmd

if ($EnableFunnel) {
    Write-Host "[5/6] Configuring persistent Tailscale Funnel (:443 -> 127.0.0.1:8780) on $HostAlias..." -ForegroundColor Cyan
    ssh $HostAlias "/usr/local/bin/mcp-gateway-setup-tailscale 8780"
} else {
    Write-Host "[5/6] Tailscale Funnel skipped (pass -EnableFunnel to configure :443 -> 8780)." -ForegroundColor Yellow
}

if (-not $SkipRestart) {
    Write-Host "[6/6] Restarting services on $HostAlias..." -ForegroundColor Cyan
    ssh $HostAlias "if [ -f /etc/mcp-gateway/gateway.env ]; then sudo systemctl restart mcp-gateway.service; fi; if [ -f /etc/mcp-node-agent/node-agent.env ]; then sudo systemctl restart mcp-node-agent.service; fi"
} else {
    Write-Host "[6/6] Skipped service restart (-SkipRestart)." -ForegroundColor Yellow
}
