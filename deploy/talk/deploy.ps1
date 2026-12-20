<#
.SYNOPSIS
    Build mcp-talk for linux/arm64 and install it on the gateway host. mcp-gateway is not touched.
.EXAMPLE
    .\deploy\talk\deploy.ps1
#>
param([string]$HostAlias = "rdk-x5")

$ErrorActionPreference = "Stop"
$PSNativeCommandUseErrorActionPreference = $true
$RepoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
$Out = Join-Path $RepoRoot "bin\talk"
New-Item -ItemType Directory -Force -Path $Out | Out-Null

Push-Location $RepoRoot
try {
    go test ./internal/talk ./cmd/mcp-talk
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = "linux", "arm64", "0"
    go build -trimpath -ldflags="-s -w" -o (Join-Path $Out "mcp-talk") ./cmd/mcp-talk
} finally {
    Pop-Location
    Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED -ErrorAction SilentlyContinue
}
foreach ($f in "install.sh", "mcp-talk-admin", "mcp-talk.service") {
    $text = [IO.File]::ReadAllText((Join-Path $PSScriptRoot $f)).Replace("`r`n", "`n")
    [IO.File]::WriteAllText((Join-Path $Out $f), $text)
}

ssh $HostAlias "rm -rf /tmp/mcp-talk-install && mkdir -m 700 /tmp/mcp-talk-install"
scp -q (Join-Path $Out "*") "${HostAlias}:/tmp/mcp-talk-install/"
ssh -t $HostAlias "bash /tmp/mcp-talk-install/install.sh; r=`$?; rm -rf /tmp/mcp-talk-install; exit `$r"
