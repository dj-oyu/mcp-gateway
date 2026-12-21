<#
.SYNOPSIS
    Build what the gateway's setup page (/ui/attention/setup) hands out, into bin/setup:
    mcp-node-agent for Linux (x86_64, ARM64; static) and Windows, and the Windows runner.
    deploy/rdk-x5/deploy.ps1 calls this and installs the result on the gateway.
.NOTES
    Once per PC: rustup target add x86_64-unknown-linux-musl aarch64-unknown-linux-musl
#>
param([string]$OutDir = (Join-Path $PSScriptRoot "..\..\bin\setup"))

$ErrorActionPreference = "Stop"
$PSNativeCommandUseErrorActionPreference = $true
$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..\..")).Path
$OutDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutDir)
$Target = Join-Path $RepoRoot "agent\target\setup" # not agent\target\release, which may be running
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null

$builds = [ordered]@{
    "x86_64-unknown-linux-musl"  = "mcp-node-agent-linux-x86_64"
    "aarch64-unknown-linux-musl" = "mcp-node-agent-linux-aarch64"
    "x86_64-pc-windows-msvc"     = "mcp-node-agent-windows-x86_64.exe"
}
# No cross compiler is needed: the linker that comes with Rust links static Linux programs.
$env:CARGO_TARGET_X86_64_UNKNOWN_LINUX_MUSL_LINKER = "rust-lld"
$env:CARGO_TARGET_AARCH64_UNKNOWN_LINUX_MUSL_LINKER = "rust-lld"
try {
    foreach ($triple in $builds.Keys) {
        Write-Host "building $($builds[$triple])" -ForegroundColor Cyan
        cargo build --release --locked --quiet --manifest-path (Join-Path $RepoRoot "agent\Cargo.toml") --target $triple --target-dir $Target
        if ($LASTEXITCODE -ne 0) { throw "cargo build failed for $triple" }
        $ext = if ($triple -like "*windows*") { ".exe" } else { "" }
        Copy-Item (Join-Path $Target "$triple\release\mcp-node-agent$ext") (Join-Path $OutDir $builds[$triple]) -Force
    }
} finally {
    Remove-Item Env:CARGO_TARGET_X86_64_UNKNOWN_LINUX_MUSL_LINKER, Env:CARGO_TARGET_AARCH64_UNKNOWN_LINUX_MUSL_LINKER -ErrorAction SilentlyContinue
}
Copy-Item (Join-Path $RepoRoot "deploy\windows\Run-NodeAgentService.ps1") $OutDir -Force
# mcp-talk compares what the machines run with this.
[IO.File]::WriteAllText((Join-Path $OutDir "version.txt"), (& (Join-Path $OutDir "mcp-node-agent-windows-x86_64.exe") version))
Get-ChildItem $OutDir | Format-Table Name, Length -AutoSize
