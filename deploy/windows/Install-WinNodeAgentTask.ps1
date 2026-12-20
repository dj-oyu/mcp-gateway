<#
.SYNOPSIS
    Register (or remove) mcp-node-agent.exe as a background auto-starting Windows Scheduled Task
    under the current user session (required so wslc / Sync-Strata / git work seamlessly).
.EXAMPLES
    .\deploy\windows\Install-WinNodeAgentTask.ps1 -GatewayURL http://<gateway-tailnet-ip>:9780 -InternalToken <token>
    .\deploy\windows\Install-WinNodeAgentTask.ps1 -GatewayURL http://<gateway-tailnet-ip>:9780 -InternalToken <token> -BrokerPort 8765
    .\deploy\windows\Install-WinNodeAgentTask.ps1 -Uninstall
#>
param(
    [string]$TaskName = "MCPNodeAgent",
    [string]$GatewayURL = "",
    [string]$InternalToken = $env:GW_INTERNAL_TOKEN,
    [int]$ListenPort = 9800,
    # Optional: loopback port of a local broker that the runner only reports in its log (0 = off).
    # The broker is started by its own logon task, never by this agent.
    [int]$BrokerPort = 0,
    # Optional: name of this PC for app hooks (a-z 0-9 - _). Unset = keep what node-agent.env has.
    [string]$NodeName = "",
    # Deprecated, ignored (kept so older command lines still run).
    [string]$BrokerExe = "",
    [string]$BrokerConfig = "",
    [int]$WebUIPort = 0,
    [switch]$Uninstall
)

$ErrorActionPreference = "Stop"

# Inbound firewall rule for the agent's listen port, limited to the Tailscale interface.
# Windows' first-run prompt otherwise makes per-program rules, and a Block rule it leaves
# for the Private profile (Tailscale is Private) silently stops the gateway from reaching
# the agent: block wins over allow. All rules this script makes carry this group.
$FirewallGroup = "mcp-node-agent"
$TailscaleAlias = "Tailscale"

function Test-Admin {
    ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Get-ManagedFirewallRules {
    Get-NetFirewallRule -Group $FirewallGroup -ErrorAction SilentlyContinue
}

function Set-AgentFirewallRule([int]$Port) {
    $name = "MCP node agent $Port (Tailscale)"
    $command = "New-NetFirewallRule -DisplayName '$name' -Group '$FirewallGroup' -Direction Inbound -Protocol TCP -LocalPort $Port -Profile Private -InterfaceAlias $TailscaleAlias -Action Allow"
    if (-not (Test-Admin)) {
        Write-Warning "Not elevated, so the firewall rule was not made. The gateway cannot reach this agent without it. In an elevated PowerShell run:`n  $command"
        return
    }
    if (-not (Get-NetAdapter -Name $TailscaleAlias -ErrorAction SilentlyContinue)) {
        Write-Warning "No network adapter named '$TailscaleAlias'; the firewall rule was not made. Install Tailscale, then run this script again."
        return
    }
    # Replace this script's rules (and a hand-made rule of the same name) so a re-install leaves exactly one.
    Get-ManagedFirewallRules | Remove-NetFirewallRule
    Get-NetFirewallRule -DisplayName $name -ErrorAction SilentlyContinue | Remove-NetFirewallRule
    New-NetFirewallRule -DisplayName $name -Group $FirewallGroup -Direction Inbound -Protocol TCP -LocalPort $Port `
        -Profile Private -InterfaceAlias $TailscaleAlias -Action Allow | Out-Null
    Write-Host "Firewall: allowed inbound TCP $Port on the $TailscaleAlias interface only." -ForegroundColor Green
}

# Per-program rules for the agent, as Windows' first-run prompt makes them. Reported, never changed:
# a Block rule overrides the rule above, and an Allow rule opens every port the program listens on.
function Write-ProgramRuleWarning([string]$Exe) {
    $rules = @(Get-NetFirewallApplicationFilter -ErrorAction SilentlyContinue |
        Where-Object { $_.Program -and ($_.Program -ieq $Exe -or (Split-Path $_.Program -Leaf) -ieq "mcp-node-agent.exe") } |
        Get-NetFirewallRule | Where-Object { $_.Direction -eq "Inbound" -and $_.Group -ne $FirewallGroup })
    if (-not $rules) { return }
    $list = ($rules | ForEach-Object { "  $($_.Action) $($_.Profile) '$($_.DisplayName)' (Name $($_.Name))" }) -join "`n"
    Write-Warning ("Per-program firewall rules for mcp-node-agent.exe exist. A Block rule stops the gateway from reaching this agent; " +
        "an Allow rule opens every port it listens on, also on Public networks. Delete them unless you need them (Remove-NetFirewallRule -Name <Name>):`n$list")
}

# Adds a folder to the PATH of this user, or removes it. True if that changed anything. The rest of
# the value stays as it is: [Environment]::SetEnvironmentVariable would expand its %...% parts.
function Set-UserPath([string]$Folder, [switch]$Remove, [string]$Key = 'Environment') {
    $k = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey($Key, $true)
    try {
        $raw = [string]$k.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $others = @($raw -split ';' | Where-Object { [Environment]::ExpandEnvironmentVariables($_).TrimEnd('\') -ne $Folder.TrimEnd('\') })
        $has = $others.Count -lt @($raw -split ';').Count
        if ($has -ne [bool]$Remove) { return $false }
        $new = if ($Remove) { $others -join ';' } elseif ($raw) { $raw.TrimEnd(';') + ';' + $Folder } else { $Folder }
        $kind = if ($k.GetValueNames() -contains 'Path') { $k.GetValueKind('Path') } else { [Microsoft.Win32.RegistryValueKind]::ExpandString }
        $k.SetValue('Path', $new, $kind)
    } finally { $k.Close() }
    # Setting any variable tells Explorer to read them again, so that new terminals see the change.
    [Environment]::SetEnvironmentVariable('MCP_NODE_AGENT_UNUSED', $null, 'User')
    return $true
}

$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
$AgentExe = Join-Path $RepoRoot "agent\target\release\mcp-node-agent.exe"

if ($Uninstall) {
    if (Set-UserPath (Split-Path $AgentExe) -Remove) { Write-Host "Removed mcp-node-agent from your PATH." -ForegroundColor Yellow }
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction SilentlyContinue
    Write-Host "Removed Scheduled Task '$TaskName'." -ForegroundColor Yellow
    if (Get-ManagedFirewallRules) {
        if (Test-Admin) {
            Get-ManagedFirewallRules | Remove-NetFirewallRule
            Write-Host "Removed the firewall rules of group '$FirewallGroup'." -ForegroundColor Yellow
        } else {
            Write-Warning "Not elevated, so the firewall rules were left. In an elevated PowerShell run:`n  Remove-NetFirewallRule -Group '$FirewallGroup'"
        }
    }
    return
}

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

# Returns the existing env lines with the keys in $Set updated in place (or appended) and the keys
# in $Remove dropped. Every other line (extra keys for child servers, comments) is kept as is.
function Merge-EnvLines([string[]]$Lines, [System.Collections.IDictionary]$Set, [string[]]$Remove) {
    $seen = @{}
    foreach ($line in $Lines) {
        $key = ""
        if ($line -match '^\s*([^#=\s][^=]*?)\s*=') { $key = $Matches[1] }
        if ($key -and $Remove -contains $key) { continue }
        if ($key -and $Set.Contains($key)) {
            if (-not $seen[$key]) { "$key=$($Set[$key])"; $seen[$key] = $true }
            continue
        }
        $line
    }
    foreach ($key in $Set.Keys) { if (-not $seen[$key]) { "$key=$($Set[$key])" } }
}

# Store local secret env in gitignored data/win-node-agent/node-agent.env. A re-install keeps
# settings this script does not manage; -ListenPort/-BrokerPort change only when passed.
$EnvFile = Join-Path $DataDir "node-agent.env"
$existing = @()
if (Test-Path -LiteralPath $EnvFile) { $existing = @([IO.File]::ReadAllLines($EnvFile)) }
$managed = [ordered]@{
    NODE_GATEWAY_URL  = $GatewayURL
    GW_INTERNAL_TOKEN = $InternalToken
    NODE_CONF_DIR     = $ConfDir
}
if ($PSBoundParameters.ContainsKey("ListenPort") -or -not ($existing -match '^\s*NODE_LISTEN_PORT\s*=\s*\S')) {
    $managed["NODE_LISTEN_PORT"] = $ListenPort
}
if ($NodeName) { $managed["NODE_NAME"] = $NodeName }
$obsolete = @("BROKER_EXE", "BROKER_CONFIG", "WEBUI_PORT")
if ($BrokerPort -gt 0) { $managed["BROKER_PORT"] = $BrokerPort }
elseif ($PSBoundParameters.ContainsKey("BrokerPort")) { $obsolete += "BROKER_PORT" }
if ($BrokerExe -or $BrokerConfig -or $WebUIPort) {
    Write-Warning "-BrokerExe/-BrokerConfig/-WebUIPort are ignored: mcp-node-agent no longer starts the broker. Register the broker's own logon task (esp-device-broker-mcp Install-BrokerServiceTask.ps1)."
}
# UTF-8 with BOM, so the Windows PowerShell 5.1 runner reads non-ASCII paths correctly.
$envLines = @(Merge-EnvLines $existing $managed $obsolete)
[IO.File]::WriteAllLines($EnvFile, [string[]]$envLines, (New-Object Text.UTF8Encoding($true)))

# The port the agent will listen on: the one kept in node-agent.env when -ListenPort was not passed.
$agentPort = $ListenPort
foreach ($line in $envLines) { if ($line -match '^\s*NODE_LISTEN_PORT\s*=\s*(\d+)\s*$') { $agentPort = [int]$Matches[1] } }
Set-AgentFirewallRule $agentPort
Write-ProgramRuleWarning ([string]$AgentExe)

# Runner script (tracked: deploy/windows/Run-NodeAgentService.ps1). It waits for the Tailscale
# interface IPv4 without calling tailscale.exe, runs only mcp-node-agent (single instance),
# restarts it when it exits, and logs to data/win-node-agent/logs/.
$RunnerPath = Join-Path $DataDir "Run-NodeAgentService.ps1"
Copy-Item -Path (Join-Path $PSScriptRoot "Run-NodeAgentService.ps1") -Destination $RunnerPath -Force

# runner.version: the source commit the runner reports in its start banner.
$rev = "unknown"
try {
    $r = (& git -C $RepoRoot rev-parse --short=12 HEAD 2>$null)
    if ($r) {
        $rev = $r
        if (& git -C $RepoRoot status --porcelain --untracked-files=no 2>$null) { $rev = "$rev-dirty" }
    }
} catch {}
"mcp-gateway@$rev installed $(Get-Date -Format s)" | Set-Content -Path (Join-Path $DataDir "runner.version") -Encoding ASCII

# No window: with Windows Terminal as the default terminal, -WindowStyle Hidden alone still leaves
# an empty window, so the runner is hosted by a headless conhost. -NonInteractive makes a second
# start exit (code 3) instead of prompting; the task never passes -Force.
$powershell = Join-Path $env:SystemRoot "System32\WindowsPowerShell\v1.0\powershell.exe"
$conhost = Join-Path $env:SystemRoot "System32\conhost.exe"
$action = New-ScheduledTaskAction -Execute $conhost -Argument "--headless `"$powershell`" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File `"$RunnerPath`""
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
if (Set-UserPath (Split-Path $AgentExe)) {
    Write-Host "Added mcp-node-agent to your PATH. Terminals opened from now on find it by name." -ForegroundColor Green
}
Write-Host "Registered and started Scheduled Task '$TaskName' (auto-starts on logon, hidden background)." -ForegroundColor Green
