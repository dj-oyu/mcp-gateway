<#
Installs mcp-node-agent for the current user and connects the AI apps of this PC to the gateway.
No administrator rights. Run it again at any time to update or to add an app installed later.
  powershell -ExecutionPolicy Bypass -File install-mcp-node-agent.ps1              install or update
  powershell -ExecutionPolicy Bypass -File install-mcp-node-agent.ps1 -Uninstall   remove everything it made
Works in Windows PowerShell 5.1 and PowerShell 7.
#>
param(
    [string]$Code = '@CODE@',
    [string]$Name = '@NAME@',
    [string]$TaskName = 'MCPNodeAgent',
    [switch]$Uninstall
)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue' # the progress bar makes downloads in 5.1 very slow
$Gateway = '@GATEWAY@'

# Not under %LOCALAPPDATA%: packaged desktop apps see a private copy of that folder.
$Base = Join-Path $env:USERPROFILE '.mcp-node-agent'
$Dir = Join-Path $Base 'service'
$Exe = Join-Path $Dir 'mcp-node-agent.exe'
$Runner = Join-Path $Dir 'Run-NodeAgentService.ps1'
$EnvFile = Join-Path $Dir 'node-agent.env'
$Door = Join-Path $Base 'hook.json'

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

function Stop-Agent {
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    # Only what runs from this folder: the runner first, so that it does not start the agent again.
    $all = @(Get-CimInstance Win32_Process)
    @($all | Where-Object { $_.Name -in 'powershell.exe', 'pwsh.exe' -and $_.CommandLine -and $_.CommandLine.Contains($Runner) }) +
    @($all | Where-Object { $_.ExecutablePath -eq $Exe }) |
        ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }
}

function Invoke-Agent([string[]]$Arguments) {
    $old = [Console]::OutputEncoding
    try {
        try { [Console]::OutputEncoding = New-Object Text.UTF8Encoding($false) } catch {}
        & $Exe @Arguments
    } finally { try { [Console]::OutputEncoding = $old } catch {} }
}

function Install-Agent {
    if ($env:OS -ne 'Windows_NT') { throw 'Windows 用です' }
    $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if ($task -and -not "$($task.Actions[0].Arguments)".Contains($Runner)) {
        throw "この PC の node agent は別の方法で入っています（タスク $TaskName）。リポジトリの deploy/windows の手順で更新し、そこの mcp-node-agent.exe で 'hooks install' を実行してください"
    }

    New-Item -ItemType Directory -Force -Path (Join-Path $Dir 'conf.d') | Out-Null
    # The settings hold the gateway token: this user, SYSTEM and administrators only.
    $me = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
    & icacls.exe $Dir /inheritance:r /grant:r "*${me}:(OI)(CI)F" '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "$Dir の権限を設定できません" }

    $new = "$Exe.new"
    try {
        Invoke-WebRequest -UseBasicParsing -TimeoutSec 120 -Uri "$Gateway/setup/files/mcp-node-agent-windows-x86_64.exe" -OutFile $new
        Invoke-WebRequest -UseBasicParsing -TimeoutSec 30 -Uri "$Gateway/setup/files/Run-NodeAgentService.ps1" -OutFile "$Runner.new"
    } catch {
        throw "gateway（$Gateway）からダウンロードできません。Tailscale の接続を確かめてください: $($_.Exception.Message)"
    }

    if (-not (Test-Path -LiteralPath $EnvFile)) {
        if (-not $Code) { throw '導入コードが必要です。Web UI の「導入」で作ってください' }
        if (-not $Name) {
            $script:Name = ($env:COMPUTERNAME.ToLowerInvariant() -replace '[^a-z0-9_-]', '-').TrimStart('-', '_')
        }
        if ($Name -cnotmatch '^[a-z0-9][a-z0-9_-]{0,31}$') { throw "名前は小文字の英数字と - _ で指定してください: $Name" }
        try {
            $token = (Invoke-RestMethod -Method Post -TimeoutSec 20 -Uri "$Gateway/setup/redeem" -Body $Code -ContentType 'text/plain').Trim()
        } catch {
            throw '導入コードが違うか、使用済みか、期限切れです。Web UI で作り直してください'
        }
        $lines = @(
            "NODE_GATEWAY_URL=$Gateway"
            "GW_INTERNAL_TOKEN=$token"
            'NODE_LISTEN_HOST=127.0.0.1'
            'NODE_LISTEN_PORT=9800'
            "NODE_CONF_DIR=$(Join-Path $Dir 'conf.d')"
            "NODE_NAME=$Name"
        )
        [IO.File]::WriteAllLines($EnvFile, [string[]]$lines, (New-Object Text.UTF8Encoding($true)))
    } else {
        Write-Host "今の設定を使います: $EnvFile"
    }

    Stop-Agent
    # A hook may be running the old program right now, which can be renamed but not overwritten.
    Get-ChildItem -LiteralPath $Dir -Filter 'mcp-node-agent.exe.old-*' | Remove-Item -Force -ErrorAction SilentlyContinue
    if (Test-Path -LiteralPath $Exe) { Move-Item -LiteralPath $Exe -Destination "$Exe.old-$(Get-Date -Format yyyyMMddHHmmss)" }
    Move-Item -LiteralPath $new -Destination $Exe
    Move-Item -LiteralPath "$Runner.new" -Destination $Runner -Force
    "gateway setup installed $(Get-Date -Format s)" | Set-Content -LiteralPath (Join-Path $Dir 'runner.version') -Encoding ASCII
    Remove-Item -LiteralPath $Door -Force -ErrorAction SilentlyContinue

    # A headless conhost, because -WindowStyle Hidden alone leaves an empty Windows Terminal window.
    $powershell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
    $user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
    $action = New-ScheduledTaskAction -Execute (Join-Path $env:SystemRoot 'System32\conhost.exe') `
        -Argument "--headless `"$powershell`" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File `"$Runner`""
    $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) `
        -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -MultipleInstances IgnoreNew
    Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger (New-ScheduledTaskTrigger -AtLogOn -User $user) -Settings $settings `
        -Description 'MCP Node Agent (app hooks)' -Force | Out-Null
    Start-ScheduledTask -TaskName $TaskName

    $deadline = (Get-Date).AddSeconds(40)
    while (-not (Test-Path -LiteralPath $Door)) {
        if ((Get-Date) -gt $deadline) { throw "node agent が起動しません。記録: $(Join-Path $Dir 'logs')" }
        Start-Sleep -Milliseconds 500
    }
    Write-Host ''
    Invoke-Agent @('hooks', 'install')
    if ($LASTEXITCODE -ne 0) { Write-Warning '「変更していません」のアプリは、設定ファイルを直してからもう一度実行してください' }
    $ErrorActionPreference = 'Continue' # 5.1 turns text on stderr into errors
    $last = ''
    foreach ($e in 'UserPromptSubmit', 'SessionEnd') {
        $last = "$('{"session_id":"setup-check","cwd":"/setup-check","hook_event_name":"' + $e + '"}' | & $Exe hook --client claude-code --verbose 2>&1)"
    }
    $ErrorActionPreference = 'Stop'
    if ($last -notmatch 'closed -> 202') { throw "受け口が応答しません: $last" }
    $shown = ((Get-Content -LiteralPath $EnvFile) -match '^NODE_NAME=') -replace '^NODE_NAME=', ''
    if (Set-UserPath $Dir) {
        $env:Path = "$env:Path;$Dir"
        Write-Host 'mcp-node-agent を PATH に足しました。新しく開いたターミナルから、名前だけで使えます。'
    }
    Write-Host ''
    Write-Host "終わりました。この PC は「$shown」として、Web UI の「あなた待ち」に出ます。" -ForegroundColor Green
}

function Uninstall-Agent {
    $task = Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    if (-not (Test-Path -LiteralPath $Dir)) { throw "このスクリプトで入れた node agent はありません（$Dir）" }
    if (Test-Path -LiteralPath $Exe) { Invoke-Agent @('hooks', 'remove') }
    Stop-Agent
    if ($task -and "$($task.Actions[0].Arguments)".Contains($Runner)) { Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false }
    Remove-Item -LiteralPath $Door -Force -ErrorAction SilentlyContinue
    [void](Set-UserPath $Dir -Remove)
    for ($i = 0; $i -lt 10 -and (Test-Path -LiteralPath $Dir); $i++) {
        try { Remove-Item -LiteralPath $Dir -Recurse -Force } catch { Start-Sleep -Milliseconds 500 }
    }
    if (Test-Path -LiteralPath $Dir) { Write-Warning "使用中のため残りました。後で消してください: $Dir" }
    Write-Host '取り除きました。'
}

try {
    if ($Uninstall) { Uninstall-Agent } else { Install-Agent }
} catch {
    Write-Host "中止しました: $($_.Exception.Message)" -ForegroundColor Red
    if ($PSCommandPath) { exit 1 } # pasted as one line, this would close the window
}
