# Logon runner for mcp-node-agent (copied to data/win-node-agent/ by Install-WinNodeAgentTask.ps1).
# Optional chain: esp-broker serve -> esp-broker webui -> mcp-node-agent (when BROKER_EXE is set).
# - Never calls tailscale.exe: the Tailscale IPv4 is read from the Windows "Tailscale" interface,
#   so this script does not open LocalAPI connections to tailscaled while the GUI is starting.
# - Waits (does not exit) until the Tailscale address exists.
# - Restarts mcp-node-agent 60s after it exits; re-checks broker/webui on each cycle.
# - Logs to logs\run-YYYYMMDD.log next to this script (no secrets are written).
#
# node-agent.env keys:
#   NODE_GATEWAY_URL, GW_INTERNAL_TOKEN, NODE_LISTEN_PORT, NODE_CONF_DIR   (required by the agent)
#   NODE_AGENT_EXE   optional, default <repo>\agent\target\release\mcp-node-agent.exe
#   BROKER_EXE       optional, path to esp-broker.exe; broker chain is skipped when empty
#   BROKER_CONFIG    optional, default %LOCALAPPDATA%\DeviceBroker\device.local.toml
#   BROKER_PORT      optional, default 8765
#   WEBUI_PORT       optional, default 8771
# ASCII only: Windows PowerShell 5.1 and PowerShell 7 compatible.

$ErrorActionPreference = "Stop"
$DataDir = $PSScriptRoot
$EnvFile = Join-Path $DataDir "node-agent.env"
$LogDir = Join-Path $DataDir "logs"
New-Item -ItemType Directory -Force -Path $LogDir | Out-Null
$LogFile = Join-Path $LogDir ("run-{0:yyyyMMdd}.log" -f (Get-Date))
Get-ChildItem $LogDir -Filter "run-*.log" -ErrorAction SilentlyContinue |
    Where-Object { $_.LastWriteTime -lt (Get-Date).AddDays(-14) } |
    Remove-Item -Force -ErrorAction SilentlyContinue

function Write-Log([string]$Message) {
    $masked = $Message -replace '(?i)((token|secret|password|authorization)[^\s=:]*\s*[=:]\s*)\S+', '$1***'
    $line = "{0:yyyy-MM-dd HH:mm:ss} [{1}] {2}" -f (Get-Date), $PID, $masked
    try { Add-Content -Path $LogFile -Value $line -Encoding UTF8 } catch {}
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

function Test-LoopbackPort([int]$Port) {
    return (Test-TcpPort "127.0.0.1" $Port 300)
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

Write-Log "start (user=$env:USERNAME, ps=$($PSVersionTable.PSVersion))"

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
    $RepoRoot = Resolve-Path (Join-Path $DataDir "..\..")
    $AgentExe = Join-Path $RepoRoot "agent\target\release\mcp-node-agent.exe"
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

$brokerExe = $env:BROKER_EXE
$brokerProfile = if ($env:BROKER_CONFIG) { $env:BROKER_CONFIG } else { Join-Path $env:LOCALAPPDATA "DeviceBroker\device.local.toml" }
$brokerPort = if ($env:BROKER_PORT) { [int]$env:BROKER_PORT } else { 8765 }
$webuiPort = if ($env:WEBUI_PORT) { [int]$env:WEBUI_PORT } else { 8771 }
$brokerProc = $null
$webuiProc = $null

function Start-BrokerChain {
    if (-not $brokerExe) { return }
    if (-not ((Test-Path $brokerExe) -and (Test-Path $brokerProfile))) {
        Write-Log "broker skipped: BROKER_EXE or BROKER_CONFIG missing"
        return
    }
    if ($script:brokerProc -and $script:brokerProc.HasExited) {
        Write-Log "broker pid $($script:brokerProc.Id) had exited (code $($script:brokerProc.ExitCode))"
        $script:brokerProc = $null
    }
    if ($script:webuiProc -and $script:webuiProc.HasExited) {
        Write-Log "webui pid $($script:webuiProc.Id) had exited (code $($script:webuiProc.ExitCode))"
        $script:webuiProc = $null
    }
    if (-not (Test-LoopbackPort $brokerPort)) {
        $env:BROKER_LOCAL_TOKEN = ([guid]::NewGuid().ToString("N") + [guid]::NewGuid().ToString("N"))
        $env:BROKER_REMOTE_TOKEN = ([guid]::NewGuid().ToString("N") + [guid]::NewGuid().ToString("N"))
        $script:brokerProc = Start-Process -FilePath $brokerExe `
            -ArgumentList @("--auth-source", "environment", "serve", "--config", $brokerProfile, "--require-auth", "--enable-serial") `
            -WindowStyle Hidden -PassThru
        for ($i = 0; $i -lt 30; $i++) {
            if (Test-LoopbackPort $brokerPort) { break }
            Start-Sleep -Milliseconds 500
        }
        Write-Log ("broker started pid {0}, port {1} listening={2}" -f $script:brokerProc.Id, $brokerPort, (Test-LoopbackPort $brokerPort))
    }
    if ((Test-LoopbackPort $brokerPort) -and (-not (Test-LoopbackPort $webuiPort))) {
        $script:webuiProc = Start-Process -FilePath $brokerExe `
            -ArgumentList @("webui", "--config", $brokerProfile) `
            -WindowStyle Hidden -PassThru
        Write-Log "webui started pid $($script:webuiProc.Id)"
    }
}

try {
    while ($true) {
        $winIP = Wait-TailscaleIPv4
        $env:NODE_LISTEN_ADDR = "${winIP}:${port}"
        $env:NODE_ADVERTISE_BASE_URL = "http://${winIP}:${port}"

        try {
            Start-BrokerChain
        } catch {
            Write-Log "broker chain error: $($_.Exception.Message)"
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
    foreach ($p in @($webuiProc, $brokerProc)) {
        if ($p -and (-not $p.HasExited)) {
            try { Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue } catch {}
        }
    }
    Write-Log "exit"
}
