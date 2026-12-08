<#
.SYNOPSIS
    Manage MCP servers registered with the local Windows mcp-node-agent (conf.d/*.json hot-reload).
.EXAMPLES
    .\deploy\windows\mcp-node.ps1 list
    .\deploy\windows\mcp-node.ps1 add-stdio -Name pi-sandbox -Command D:\apps\pi-sandbox\pi-proxy.exe -Args mcp-server
    .\deploy\windows\mcp-node.ps1 add-http -Name esp-broker -TargetURL http://127.0.0.1:8765/tunnel/mcp -EnvFile C:\Users\you\AppData\Local\DeviceBroker\gateway-broker.env
    .\deploy\windows\mcp-node.ps1 disable -Name pi-sandbox
    .\deploy\windows\mcp-node.ps1 enable -Name pi-sandbox
    .\deploy\windows\mcp-node.ps1 remove -Name pi-sandbox
    .\deploy\windows\mcp-node.ps1 status
#>
param(
    [Parameter(Mandatory = $true, Position = 0)]
    [ValidateSet("list", "add-stdio", "add-http", "enable", "disable", "remove", "status")]
    [string]$Action,

    [string]$Name = "",
    [string]$Command = "",
    [string[]]$Args = @(),
    [string]$TargetURL = "",
    [string]$UIURL = "",
    [string]$EnvFile = "",
    [string]$EnvKey = "MCP_AUTH_TOKEN",
    [int]$TTLSec = 30,
    [string]$ConfDir = ""
)

$ErrorActionPreference = "Stop"
$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
if (-not $ConfDir) {
    $ConfDir = if ($env:NODE_CONF_DIR) { $env:NODE_CONF_DIR } else { Join-Path $RepoRoot "data\win-node-agent\conf.d" }
}
New-Item -ItemType Directory -Force -Path $ConfDir | Out-Null

function Get-ConfigPath([string]$ServerName) {
    if (-not $ServerName -or $ServerName -notmatch '^[a-z0-9][a-z0-9_-]{0,31}$') {
        throw "Invalid -Name '$ServerName'. Use lowercase letters, digits, '-' or '_'."
    }
    return Join-Path $ConfDir "${ServerName}.json"
}

switch ($Action) {
    "list" {
        $files = Get-ChildItem -Path $ConfDir -Filter "*.json" -File | Sort-Object Name
        if (-not $files) {
            Write-Host "No MCP servers configured in $ConfDir" -ForegroundColor Yellow
            return
        }
        $rows = foreach ($f in $files) {
            $obj = Get-Content $f.FullName -Raw | ConvertFrom-Json
            $enabled = if ($null -eq $obj.enabled) { $true } else { [bool]$obj.enabled }
            $target = if ($obj.transport -eq "stdio") {
                "$($obj.command) $($obj.args -join ' ')".Trim()
            } else {
                $obj.target_url
            }
            [PSCustomObject]@{
                Name      = $obj.name
                Enabled   = $enabled
                Transport = $obj.transport
                TTL       = if ($obj.ttl_sec) { $obj.ttl_sec } else { 30 }
                Target    = $target
            }
        }
        $rows | Format-Table -AutoSize
    }

    "add-stdio" {
        $path = Get-ConfigPath $Name
        if (-not $Command) { throw "-Command is required for add-stdio" }
        $cfg = [ordered]@{
            name      = $Name
            enabled   = $true
            transport = "stdio"
            command   = $Command
            args      = @($Args)
            ttl_sec   = $TTLSec
        }
        if ($UIURL) {
            $cfg["ui_url"] = $UIURL
        }
        $cfg | ConvertTo-Json -Depth 4 | Set-Content -Path $path -Encoding UTF8
        Write-Host "Added stdio MCP server '$Name' -> $path (hot-reloads within ~2s)" -ForegroundColor Green
    }

    "add-http" {
        $path = Get-ConfigPath $Name
        if (-not $TargetURL) { throw "-TargetURL is required for add-http" }
        $cfg = [ordered]@{
            name       = $Name
            enabled    = $true
            transport  = "http_proxy"
            target_url = $TargetURL
            ttl_sec    = $TTLSec
        }
        if ($UIURL) {
            $cfg["ui_url"] = $UIURL
        }
        if ($EnvFile) {
            $cfg["env_file"] = $EnvFile
            $cfg["env_key"] = $EnvKey
        }
        $cfg | ConvertTo-Json -Depth 4 | Set-Content -Path $path -Encoding UTF8
        Write-Host "Added http_proxy MCP server '$Name' -> $path (hot-reloads within ~2s)" -ForegroundColor Green
    }

    "enable" {
        $path = Get-ConfigPath $Name
        if (-not (Test-Path $path)) { throw "Config not found: $path" }
        $obj = Get-Content $path -Raw | ConvertFrom-Json
        $obj | Add-Member -NotePropertyName enabled -NotePropertyValue $true -Force
        $obj | ConvertTo-Json -Depth 4 | Set-Content -Path $path -Encoding UTF8
        Write-Host "Enabled '$Name'" -ForegroundColor Green
    }

    "disable" {
        $path = Get-ConfigPath $Name
        if (-not (Test-Path $path)) { throw "Config not found: $path" }
        $obj = Get-Content $path -Raw | ConvertFrom-Json
        $obj | Add-Member -NotePropertyName enabled -NotePropertyValue $false -Force
        $obj | ConvertTo-Json -Depth 4 | Set-Content -Path $path -Encoding UTF8
        Write-Host "Disabled '$Name' (gateway will unmount immediately)" -ForegroundColor Yellow
    }

    "remove" {
        $path = Get-ConfigPath $Name
        if (-not (Test-Path $path)) {
            Write-Host "Not found: $path" -ForegroundColor Yellow
            return
        }
        Remove-Item -Force $path
        Write-Host "Removed '$Name' ($path). Gateway will unmount immediately." -ForegroundColor Yellow
    }

    "status" {
        $procs = Get-Process -Name "mcp-node-agent" -ErrorAction SilentlyContinue
        if ($procs) {
            Write-Host "mcp-node-agent is RUNNING:" -ForegroundColor Green
            $procs | Select-Object Id, ProcessName, @{N="RSS_MB";E={[math]::Round($_.WorkingSet64/1MB,2)}}, StartTime | Format-Table -AutoSize
        } else {
            Write-Host "mcp-node-agent is NOT running." -ForegroundColor Yellow
        }
        $task = Get-ScheduledTask -TaskName "MCPNodeAgent" -ErrorAction SilentlyContinue
        if ($task) {
            Write-Host "Scheduled Task 'MCPNodeAgent': State=$($task.State)" -ForegroundColor Cyan
        }
    }
}
