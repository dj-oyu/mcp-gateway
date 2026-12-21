<#
.SYNOPSIS
    Cross-compile Go mcp-gateway for linux/arm64, build Rust mcp-node-agent natively on rdk-x5,
    and install both systemd services.
.EXAMPLE
    .\deploy\rdk-x5\deploy.ps1
    .\deploy\rdk-x5\deploy.ps1 -EnableFunnel
    .\deploy\rdk-x5\deploy.ps1 -SkipAgent      # gateway only; the node agent and its servers keep running
#>
param(
    [string]$HostAlias = "rdk-x5",
    [switch]$EnableFunnel,
    [switch]$SkipAgent,
    [switch]$SkipSetup,    # leave the files of the Web UI's setup page as they are
    [switch]$SkipRestart
)

$ErrorActionPreference = "Stop"
# Stop when go, ssh or scp fails (PowerShell 7.4+); otherwise an old binary could be installed.
$PSNativeCommandUseErrorActionPreference = $true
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

if (-not $SkipSetup) { & (Join-Path $RepoRoot "deploy\setup\build.ps1") }

Write-Host "[2/6] Uploading Go binary, Rust agent source, and systemd units to $HostAlias..." -ForegroundColor Cyan
scp $GwBin "${HostAlias}:/tmp/mcp-gateway"
scp $GwService "${HostAlias}:/tmp/mcp-gateway.service"
scp $TailscaleScript "${HostAlias}:/tmp/mcp-gateway-setup-tailscale.sh"
ssh $HostAlias "rm -rf /tmp/mcp-gateway-setup"
if (-not $SkipSetup) { scp -r (Join-Path $BinDir "setup") "${HostAlias}:/tmp/mcp-gateway-setup" }
if (-not $SkipAgent) {
    ssh $HostAlias "rm -rf /tmp/mcp-node-agent-src && mkdir -p /tmp/mcp-node-agent-src/src /tmp/mcp-node-agent-src/clients"
    scp $AgentService "${HostAlias}:/tmp/mcp-node-agent.service"
    scp (Join-Path $AgentSrcDir "Cargo.toml") "${HostAlias}:/tmp/mcp-node-agent-src/"
    scp (Join-Path $AgentSrcDir "Cargo.lock") "${HostAlias}:/tmp/mcp-node-agent-src/"
    scp (Join-Path $AgentSrcDir "build.rs") "${HostAlias}:/tmp/mcp-node-agent-src/"
    scp (Join-Path $AgentSrcDir "src\*.rs") "${HostAlias}:/tmp/mcp-node-agent-src/src/"
    scp (Join-Path $AgentSrcDir "clients\*.json") "${HostAlias}:/tmp/mcp-node-agent-src/clients/"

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
} else {
    ssh $HostAlias "rm -rf /tmp/mcp-node-agent-src"
}

Write-Host "[4/6] Installing binaries, directories, and systemd services on $HostAlias..." -ForegroundColor Cyan
# The previous binary and unit stay next to the new ones as *.prev. Settings of this host only
# belong in /etc/systemd/system/<unit>.d/*.conf: edits of the unit itself are replaced (and shown).
$installCmd = @'
set -euo pipefail
put() { # <new file> <destination> <mode>
  if [ -f "$2" ] && ! cmp -s "$1" "$2"; then
    sudo cp -p "$2" "$2.prev"
    case "$2" in *.service) echo "unit changed: $2"; diff "$2" "$1" || true;; esac
  fi
  sudo install -m "$3" "$1" "$2"
}
sed -i 's/\r$//' /tmp/mcp-gateway.service
put /tmp/mcp-gateway /usr/local/bin/mcp-gateway 0755
put /tmp/mcp-gateway.service /etc/systemd/system/mcp-gateway.service 0644
units=mcp-gateway.service
if [ -d /tmp/mcp-node-agent-src ]; then
  sed -i 's/\r$//' /tmp/mcp-node-agent.service
  put /tmp/mcp-node-agent-src/target/release/mcp-node-agent /usr/local/bin/mcp-node-agent 0755
  put /tmp/mcp-node-agent.service /etc/systemd/system/mcp-node-agent.service 0644
  units="$units mcp-node-agent.service"
fi
sed -i 's/\r$//' /tmp/mcp-gateway-setup-tailscale.sh
sudo install -m 0755 /tmp/mcp-gateway-setup-tailscale.sh /usr/local/bin/mcp-gateway-setup-tailscale
sudo mkdir -p /etc/mcp-gateway /var/lib/mcp-gateway /etc/mcp-node-agent/conf.d
if [ -d /tmp/mcp-gateway-setup ]; then
  sudo install -d -m 0755 /usr/local/share/mcp-gateway/setup
  sudo install -m 0644 /tmp/mcp-gateway-setup/* /usr/local/share/mcp-gateway/setup/
  rm -rf /tmp/mcp-gateway-setup
fi
sudo chown "$(whoami):$(whoami)" /var/lib/mcp-gateway
rm -rf /tmp/mcp-gateway /tmp/mcp-node-agent-src /tmp/mcp-gateway.service /tmp/mcp-node-agent.service /tmp/mcp-gateway-setup-tailscale.sh
sudo systemctl daemon-reload
sudo systemctl enable $units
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
    # The database is copied while the gateway is stopped, so that the copy is consistent.
    $restartCmd = @'
set -euo pipefail
if [ -f /etc/mcp-gateway/gateway.env ]; then
  trap 'sudo systemctl start mcp-gateway.service' EXIT
  sudo systemctl stop mcp-gateway.service
  mkdir -p /var/lib/mcp-gateway/prev && rm -f /var/lib/mcp-gateway/prev/* && chmod 700 /var/lib/mcp-gateway/prev
  cp -p /var/lib/mcp-gateway/gateway.db* /var/lib/mcp-gateway/prev/ || echo "no database to back up"
fi
'@ -replace "`r`n", "`n"
    ssh $HostAlias $restartCmd
    if (-not $SkipAgent) {
        ssh $HostAlias "if [ -f /etc/mcp-node-agent/node-agent.env ]; then sudo systemctl restart mcp-node-agent.service; fi"
    }
} else {
    Write-Host "[6/6] Skipped service restart (-SkipRestart)." -ForegroundColor Yellow
}
