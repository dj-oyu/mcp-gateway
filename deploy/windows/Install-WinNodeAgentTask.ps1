<#
.SYNOPSIS
    Register (or remove) mcp-node-agent.exe as a background auto-starting Windows Scheduled Task
    under the current user session (required so wslc / Sync-Strata / git work seamlessly).
.EXAMPLES
    .\deploy\windows\Install-WinNodeAgentTask.ps1 -GatewayURL http://<gateway-tailnet-ip>:9780 -InternalToken <token>
    .\deploy\windows\Install-WinNodeAgentTask.ps1 -Uninstall
#>
param(
    [string]$TaskName = "MCPNodeAgent",
    [string]$GatewayURL = "",
    [string]$InternalToken = $env:GW_INTERNAL_TOKEN,
    [int]$ListenPort = 9800,
    [string]$AllowedLocalRoot = "D:\vscode",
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
@(
    "NODE_GATEWAY_URL=$GatewayURL"
    "GW_INTERNAL_TOKEN=$InternalToken"
    "NODE_LISTEN_PORT=$ListenPort"
    "NODE_CONF_DIR=$ConfDir"
    "PI_ALLOWED_LOCAL_ROOT=$AllowedLocalRoot"
) | Set-Content -Path $EnvFile -Encoding UTF8

# Lightweight runner script that reads node-agent.env and resolves current Tailnet IP on each logon
$RunnerPath = Join-Path $DataDir "Run-NodeAgentService.ps1"
@'
$ErrorActionPreference = "Stop"
$DataDir = $PSScriptRoot
$RepoRoot = Resolve-Path (Join-Path $DataDir "..\..")
$AgentExe = Join-Path $RepoRoot "agent\target\release\mcp-node-agent.exe"
$EnvFile = Join-Path $DataDir "node-agent.env"

foreach ($line in Get-Content $EnvFile) {
    $t = $line.Trim()
    if (-not $t -or $t.StartsWith("#")) { continue }
    $kv = $t.Split("=", 2)
    if ($kv.Length -eq 2) {
        [System.Environment]::SetEnvironmentVariable($kv[0].Trim(), $kv[1].Trim(), "Process")
    }
}

$tsExe = "C:\Program Files\Tailscale\tailscale.exe"
$winIP = ""
for ($i = 0; $i -lt 30; $i++) {
    $winIP = (& $tsExe ip -4 2>$null | Select-Object -First 1)
    if ($winIP) { $winIP = $winIP.Trim(); break }
    Start-Sleep -Seconds 2
}
if (-not $winIP) { throw "Tailscale IPv4 unavailable" }

$port = if ($env:NODE_LISTEN_PORT) { $env:NODE_LISTEN_PORT } else { "9800" }
$env:NODE_LISTEN_ADDR = "${winIP}:${port}"
$env:NODE_ADVERTISE_BASE_URL = "http://${winIP}:${port}"

& $AgentExe
'@ | Set-Content -Path $RunnerPath -Encoding UTF8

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
