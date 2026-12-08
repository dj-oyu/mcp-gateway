<#
.SYNOPSIS
    Register (or remove) mcp-node-agent.exe as a background auto-starting Windows Scheduled Task
    under the current user session (required so wslc / Sync-Strata / git work seamlessly).
.EXAMPLES
    .\deploy\windows\Install-WinNodeAgentTask.ps1 -GatewayURL http://<gateway-tailnet-ip>:9780 -InternalToken <token>
    .\deploy\windows\Install-WinNodeAgentTask.ps1 -GatewayURL http://<gateway-tailnet-ip>:9780 -InternalToken <token> -BrokerExe <path>\esp-broker.exe -BrokerPort 8766
    .\deploy\windows\Install-WinNodeAgentTask.ps1 -Uninstall
#>
param(
    [string]$TaskName = "MCPNodeAgent",
    [string]$GatewayURL = "",
    [string]$InternalToken = $env:GW_INTERNAL_TOKEN,
    [int]$ListenPort = 9800,
    [string]$BrokerExe = "",
    [string]$BrokerConfig = "",
    [int]$BrokerPort = 8765,
    [int]$WebUIPort = 8771,
    [switch]$Uninstall
)

$ErrorActionPreference = "Stop"

if ($Uninstall) {
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction SilentlyContinue
    Write-Host "Removed Scheduled Task '$TaskName'." -ForegroundColor Yellow
    return
}

$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
$AgentExe = Join-Path $RepoRoot "agent\target\release\mcp-node-agent.exe"
if (-not (Test-Path $AgentExe)) {
    throw "mcp-node-agent.exe not found. Build it first: cargo build --release --manifest-path agent/Cargo.toml"
}
if (-not $GatewayURL) {
    throw "-GatewayURL is required (e.g. http://<gateway-tailnet-ip>:9780)"
}
if (-not $InternalToken) {
    throw "-InternalToken (or `$env:GW_INTERNAL_TOKEN) is required"
}

$DataDir = Join-Path $RepoRoot "data\win-node-agent"
$ConfDir = Join-Path $DataDir "conf.d"
New-Item -ItemType Directory -Force -Path $ConfDir | Out-Null

# Store local secret env in gitignored data/win-node-agent/node-agent.env
$EnvFile = Join-Path $DataDir "node-agent.env"
$envLines = @(
    "NODE_GATEWAY_URL=$GatewayURL"
    "GW_INTERNAL_TOKEN=$InternalToken"
    "NODE_LISTEN_PORT=$ListenPort"
    "NODE_CONF_DIR=$ConfDir"
)
if ($BrokerExe) {
    $envLines += "BROKER_EXE=$BrokerExe"
    if ($BrokerConfig) { $envLines += "BROKER_CONFIG=$BrokerConfig" }
    $envLines += "BROKER_PORT=$BrokerPort"
    $envLines += "WEBUI_PORT=$WebUIPort"
}
$envLines | Set-Content -Path $EnvFile -Encoding UTF8

# Runner script (tracked: deploy/windows/Run-NodeAgentService.ps1). It waits for the Tailscale
# interface IPv4 without calling tailscale.exe, optionally chain-starts esp-broker, restarts the
# agent when it exits, and logs to data/win-node-agent/logs/.
$RunnerPath = Join-Path $DataDir "Run-NodeAgentService.ps1"
Copy-Item -Path (Join-Path $PSScriptRoot "Run-NodeAgentService.ps1") -Destination $RunnerPath -Force

$action = New-ScheduledTaskAction -Execute "pwsh.exe" -Argument "-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File `"$RunnerPath`""
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$settings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -RestartCount 999 `
    -RestartInterval (New-TimeSpan -Minutes 1) `
    -MultipleInstances IgnoreNew

Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Settings $settings -Description "MCP Node Agent (auto-discovery sidecar for mcp-gateway)" -Force | Out-Null
Start-ScheduledTask -TaskName $TaskName
Write-Host "Registered and started Scheduled Task '$TaskName' (auto-starts on logon, hidden background)." -ForegroundColor Green
