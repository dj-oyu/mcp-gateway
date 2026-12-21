# Logon runner for mcp-node-agent (copied to data/win-node-agent/ by Install-WinNodeAgentTask.ps1).
# - Runs ONLY mcp-node-agent. Local MCP servers behind it (for example esp-device-broker) are
#   started by their own logon tasks; this runner never starts or stops them. When BROKER_PORT is
#   set it only logs whether that loopback port is listening.
# - Prints and logs who it is and which version runs: script SHA-256, agent exe SHA-256 and the
#   mcp-gateway commit it was installed from (runner.version, written by the installer).
# - Single instance: if another runner or an mcp-node-agent.exe is already running it does NOT
#   kill anything by default. An interactive console asks [y/N] (No after 60s); a non-interactive
#   run (Task Scheduler, -NonInteractive) logs and exits with code 3.
#     -Force : stop the existing instance (process tree) and take over without asking.
# - Never calls tailscale.exe: the Tailscale IPv4 is read from the Windows "Tailscale" interface,
#   so this script does not open LocalAPI connections to tailscaled while the GUI is starting.
# - Waits (does not exit) until the Tailscale address exists.
# - Restarts mcp-node-agent 60s after it exits.
# - Logs to logs\run-YYYYMMDD.log next to this script (no secrets are written).
#
# node-agent.env keys:
#   NODE_GATEWAY_URL, GW_INTERNAL_TOKEN, NODE_LISTEN_PORT, NODE_CONF_DIR   (required by the agent)
#   NODE_AGENT_EXE   optional, default mcp-node-agent.exe next to this script if present,
#                    else <repo>\agent\target\release\mcp-node-agent.exe
#   NODE_LISTEN_HOST optional, e.g. 127.0.0.1 for a PC without MCP servers: no waiting for the
#                    Tailscale address and no port open to other machines
#   NODE_NAME        optional, name of this PC; turns on the door for app hooks (deploy/hooks)
#   NODE_CODEX       optional, full path of codex.exe when it is not on the PATH
#   NODE_CODEX_START optional, 1 = start Codex's shared server (app-server daemon) once when this
#                    runner starts. Codex does not bring it back after a reboot by itself.
#   BROKER_PORT      optional, loopback port of a local broker to report in the log (not started)
# ASCII only: Windows PowerShell 5.1 and PowerShell 7 compatible.

param([switch]$Force)

$ErrorActionPreference = "Stop"
$DataDir = $PSScriptRoot
$EnvFile = Join-Path $DataDir "node-agent.env"
$LogDir = Join-Path $DataDir "logs"
New-Item -ItemType Directory -Force -Path $LogDir | Out-Null
$LogFile = Join-Path $LogDir ("run-{0:yyyyMMdd}.log" -f (Get-Date))
Get-ChildItem $LogDir -Filter "run-*.log" -ErrorAction SilentlyContinue |
    Where-Object { $_.LastWriteTime -lt (Get-Date).AddDays(-14) } |
    Remove-Item -Force -ErrorAction SilentlyContinue

function Write-Log([string]$Message, [switch]$Console) {
    $masked = $Message -replace '(?i)((token|secret|password|authorization)[^\s=:]*\s*[=:]\s*)\S+', '$1***'
    $line = "{0:yyyy-MM-dd HH:mm:ss} [{1}] {2}" -f (Get-Date), $PID, $masked
    try { Add-Content -Path $LogFile -Value $line -Encoding UTF8 } catch {}
    if ($Console) { Write-Host $masked }
}

function Test-TcpPort([string]$HostName, [int]$Port, [int]$TimeoutMs) {
    try {
        $c = New-Object System.Net.Sockets.TcpClient
        $ar = $c.BeginConnect($HostName, $Port, $null, $null)
        $ok = $ar.AsyncWaitHandle.WaitOne($TimeoutMs, $false) -and $c.Connected
        $c.Close()
        return $ok
    } catch {
        return $false
    }
}

function Get-TailscaleIPv4 {
    $a = Get-NetIPAddress -AddressFamily IPv4 -ErrorAction SilentlyContinue |
        Where-Object { $_.InterfaceAlias -like "Tailscale*" -and $_.IPAddress -like "100.*" -and $_.AddressState -eq "Preferred" } |
        Select-Object -First 1
    if ($a) { return $a.IPAddress }
    return $null
}

function Wait-TailscaleIPv4 {
    $waited = 0
    while ($true) {
        $ip = Get-TailscaleIPv4
        if ($ip) {
            if ($waited -gt 0) { Write-Log "Tailscale IPv4 available after ${waited}s: $ip" }
            return $ip
        }
        if ($waited % 60 -eq 0) { Write-Log "waiting for Tailscale IPv4 on the Tailscale interface (${waited}s)" }
        Start-Sleep -Seconds 5
        $waited += 5
    }
}

# Codex refuses to start its server from a process whose job forbids children that outlive it, and
# Task Scheduler puts this runner in such a job. WMI starts it outside the job, as the same user.
# "daemon start" leaves a running server alone. A failure is only logged.
function Start-CodexServer([string]$Exe, [string]$OutFile, [int]$TimeoutSec = 60) {
    try {
        if (-not $Exe) { $Exe = (Get-Command codex.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source }
        if (-not $Exe -or -not (Test-Path -LiteralPath $Exe)) { Write-Log "codex server: codex.exe not found (set NODE_CODEX)"; return }
        $line = 'cmd.exe /d /s /c ""{0}" app-server daemon start > "{1}" 2>&1"' -f $Exe, $OutFile
        $startup = New-CimInstance -ClassName Win32_ProcessStartup -ClientOnly -Property @{ ShowWindow = [uint16]0 }
        $r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{ CommandLine = $line; ProcessStartupInformation = $startup }
        if ($r.ReturnValue -ne 0) { Write-Log "codex server: could not be started (WMI code $($r.ReturnValue))"; return }
        $p = Get-Process -Id $r.ProcessId -ErrorAction SilentlyContinue
        if ($p -and -not $p.WaitForExit($TimeoutSec * 1000)) { Write-Log "codex server: no answer after ${TimeoutSec}s"; return }
        $said = (Get-Content -LiteralPath $OutFile -Encoding UTF8 -ErrorAction SilentlyContinue) -join " "
        Write-Log "codex server: $said"
    } catch {
        Write-Log "codex server: $($_.Exception.Message)"
    }
}

# The agent writes UTF-8; Windows PowerShell 5.1 would read it with the OEM code page.
try { [Console]::OutputEncoding = New-Object Text.UTF8Encoding($false) } catch {}

foreach ($line in Get-Content $EnvFile) {
    $t = $line.Trim()
    if (-not $t -or $t.StartsWith("#")) { continue }
    $kv = $t.Split("=", 2)
    if ($kv.Length -eq 2) {
        [System.Environment]::SetEnvironmentVariable($kv[0].Trim(), $kv[1].Trim(), "Process")
    }
}

$AgentExe = $env:NODE_AGENT_EXE
if (-not $AgentExe) {
    $AgentExe = Join-Path $DataDir "mcp-node-agent.exe"
    if (-not (Test-Path -LiteralPath $AgentExe)) {
        $AgentExe = Join-Path (Join-Path $DataDir "..\..") "agent\target\release\mcp-node-agent.exe"
    }
}

# --- Identity banner: who am I and which version is running ---
# .NET directly (not Get-FileHash): works even when PSModulePath is inherited from PowerShell 7.
function Get-ShortSha256([string]$Path) {
    try {
        $sha = [Security.Cryptography.SHA256]::Create()
        try { return (-join ($sha.ComputeHash([IO.File]::ReadAllBytes($Path)) | ForEach-Object { $_.ToString("x2") })).Substring(0, 12) } finally { $sha.Dispose() }
    } catch { return "missing" }
}
function Get-SourceRevision {
    $stamp = Join-Path $DataDir "runner.version"
    if (Test-Path -LiteralPath $stamp) { return ((Get-Content -LiteralPath $stamp -TotalCount 1) -as [string]).Trim() }
    return "unknown(no runner.version)"
}
try { $Host.UI.RawUI.WindowTitle = "MCPNodeAgent" } catch {}
Write-Log ("=== mcp-node-agent runner (Run-NodeAgentService.ps1) === script_sha256={0} source={1} agent_exe_sha256={2} user={3} ps={4}" -f `
    (Get-ShortSha256 $PSCommandPath), (Get-SourceRevision), (Get-ShortSha256 $AgentExe), $env:USERNAME, $PSVersionTable.PSVersion) -Console
Write-Host "  log: $LogFile"

# --- Single-instance guard ---
function Get-ProcTree($All, [int]$RootId) {
    $out = @()
    $queue = New-Object System.Collections.Queue
    $queue.Enqueue($RootId)
    while ($queue.Count -gt 0) {
        $id = $queue.Dequeue()
        foreach ($k in @($All | Where-Object { $_.ParentProcessId -eq $id -and $_.ProcessId -ne $id })) { $out += $k; $queue.Enqueue([int]$k.ProcessId) }
    }
    return $out
}
function Test-ConsoleInteractive {
    if (@([Environment]::GetCommandLineArgs() | Where-Object { $_ -match '^-noni' }).Count -gt 0) { return $false }
    if (-not [Environment]::UserInteractive) { return $false }
    try { [void][Console]::KeyAvailable; return $true } catch { return $false }
}
function Confirm-Takeover([string]$Question, [int]$TimeoutSec = 60) {
    if (-not (Test-ConsoleInteractive)) { return $false }
    Write-Host "$Question [y/N] (No after ${TimeoutSec}s)"
    $deadline = (Get-Date).AddSeconds($TimeoutSec)
    try {
        while ((Get-Date) -lt $deadline) {
            if ([Console]::KeyAvailable) { $k = [Console]::ReadKey($true); Write-Host $k.KeyChar; return ($k.KeyChar -eq 'y' -or $k.KeyChar -eq 'Y') }
            Start-Sleep -Milliseconds 200
        }
    } catch { return $false }
    Write-Host "(timeout -> No)"
    return $false
}

$GuardMutex = New-Object System.Threading.Mutex($false, "Local\MCPNodeAgent-runner")
$GuardOwned = $false
try { $GuardOwned = $GuardMutex.WaitOne(0) } catch [System.Threading.AbandonedMutexException] { $GuardOwned = $true }

$allProcs = @(Get-CimInstance Win32_Process)
$covered = @{}
$existing = @()
foreach ($l in @($allProcs | Where-Object { $_.ProcessId -ne $PID -and ('powershell.exe', 'pwsh.exe') -contains $_.Name -and $_.CommandLine -match '-File\s+"?[^"]*\\Run-NodeAgentService\.ps1' })) {
    $existing += $l
    foreach ($c in (Get-ProcTree $allProcs $l.ProcessId)) { $covered[[int]$c.ProcessId] = $true }
}
$existing += @($allProcs | Where-Object { $_.Name -eq 'mcp-node-agent.exe' -and -not $covered.ContainsKey([int]$_.ProcessId) })

if ($existing.Count -gt 0 -or -not $GuardOwned) {
    Write-Log "existing instance detected (lock_owned=$GuardOwned)" -Console
    if ($existing.Count -eq 0) { Write-Log "  the instance lock is held by another process" -Console }
    foreach ($e in $existing) {
        Write-Log ("  {0} pid={1} parent={2} started={3} children={4}" -f $e.Name, $e.ProcessId, $e.ParentProcessId, $e.CreationDate, @(Get-ProcTree $allProcs $e.ProcessId).Count) -Console
    }
    if ($Force) {
        $go = $true
        Write-Log "-Force given: taking over"
    } else {
        $go = Confirm-Takeover "Stop the existing instance(s) and start this one?"
    }
    if (-not $go) {
        Write-Log "not starting: existing instance kept (run with -Force to take over without asking)" -Console
        exit 3
    }
    foreach ($e in $existing) {
        & taskkill.exe /PID $e.ProcessId /T /F 2>&1 | Out-Null
        Write-Log "stopped existing process tree pid=$($e.ProcessId) ($($e.Name))" -Console
    }
    if (-not $GuardOwned) {
        try { $GuardOwned = $GuardMutex.WaitOne(15000) } catch [System.Threading.AbandonedMutexException] { $GuardOwned = $true }
        if (-not $GuardOwned) {
            Write-Log "not starting: the instance lock is still held after takeover" -Console
            exit 4
        }
    }
    Start-Sleep -Seconds 2
}

$port = if ($env:NODE_LISTEN_PORT) { $env:NODE_LISTEN_PORT } else { "9800" }

$gwHost = $null
$gwPort = 0
try {
    $gwUri = [Uri]$env:NODE_GATEWAY_URL
    $gwHost = $gwUri.Host
    $gwPort = $gwUri.Port
} catch {
    Write-Log "NODE_GATEWAY_URL is not a valid URL"
}

$brokerPort = 0
if ($env:BROKER_PORT) { $brokerPort = [int]$env:BROKER_PORT }
if ($env:BROKER_EXE) {
    Write-Log "BROKER_EXE is ignored: this runner no longer starts the broker. Register the broker's own logon task (esp-device-broker-mcp Install-BrokerServiceTask.ps1)."
}

if ($env:NODE_CODEX_START -eq "1") { Start-CodexServer $env:NODE_CODEX (Join-Path $LogDir "codex-server-start.log") }

try {
    while ($true) {
        $winIP = if ($env:NODE_LISTEN_HOST) { $env:NODE_LISTEN_HOST } else { Wait-TailscaleIPv4 }
        $env:NODE_LISTEN_ADDR = "${winIP}:${port}"
        $env:NODE_ADVERTISE_BASE_URL = "http://${winIP}:${port}"

        if ($brokerPort -gt 0) {
            Write-Log ("broker 127.0.0.1:{0} listening={1} (not managed by this runner)" -f $brokerPort, (Test-TcpPort "127.0.0.1" $brokerPort 300))
        }
        if ($gwHost) {
            Write-Log ("gateway {0}:{1} reachable={2}" -f $gwHost, $gwPort, (Test-TcpPort $gwHost $gwPort 3000))
        }

        Write-Log "starting mcp-node-agent on ${winIP}:${port}"
        $prev = $ErrorActionPreference
        $ErrorActionPreference = "Continue"
        try {
            & $AgentExe 2>&1 | ForEach-Object { Write-Log ("agent: " + $_.ToString()) }
            $code = $LASTEXITCODE
        } catch {
            $code = "exception: $($_.Exception.Message)"
        } finally {
            $ErrorActionPreference = $prev
        }
        Write-Log "mcp-node-agent exited (code $code); restarting in 60s"
        Start-Sleep -Seconds 60
    }
} catch {
    Write-Log "fatal: $($_.Exception.Message)"
    throw
} finally {
    Write-Log "exit"
}
