[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)][string]$Alpine,
    [Parameter(Mandatory = $true)][string]$GoTar,
    [Parameter(Mandatory = $true)][string]$GoExe,
    [Parameter(Mandatory = $true)][string]$Output
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
if (-not [IO.Path]::IsPathRooted($GoExe)) {
    throw 'GoExe must be the absolute path to the trusted Go 1.27.4 Windows ARM64 compiler.'
}
$Alpine = (Resolve-Path -LiteralPath $Alpine).Path
$GoTar = (Resolve-Path -LiteralPath $GoTar).Path
$GoExe = (Resolve-Path -LiteralPath $GoExe).Path
if (-not [IO.Path]::IsPathRooted($Output)) {
    $Output = Join-Path (Get-Location).Path $Output
}
$Output = [IO.Path]::GetFullPath($Output)

$target = Join-Path $PSScriptRoot 'target'
if (-not (Test-Path -LiteralPath $target)) {
    $null = New-Item -ItemType Directory -Path $target
}
$scratch = Join-Path $target ('.image-build-' + [Guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $scratch
$names = @('GOENV', 'GO111MODULE', 'GOTOOLCHAIN', 'GOPROXY', 'GOSUMDB', 'GOOS', 'GOARCH', 'CGO_ENABLED', 'GOCACHE', 'GOTMPDIR', 'TEMP', 'TMP')
$previous = @{}
foreach ($name in $names) {
    $previous[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
}
try {
    $null = New-Item -ItemType Directory -Path (Join-Path $scratch 'cache')
    $null = New-Item -ItemType Directory -Path (Join-Path $scratch 'tmp')
    $env:GOENV = 'off'
    $env:GO111MODULE = 'off'
    $env:GOTOOLCHAIN = 'local'
    $env:GOPROXY = 'off'
    $env:GOSUMDB = 'off'
    $env:GOOS = 'windows'
    $env:GOARCH = 'arm64'
    $env:CGO_ENABLED = '0'
    $env:GOCACHE = Join-Path $scratch 'cache'
    $env:GOTMPDIR = Join-Path $scratch 'tmp'
    $env:TEMP = Join-Path $scratch 'tmp'
    $env:TMP = $env:TEMP
    $version = & $GoExe version
    if ($LASTEXITCODE -ne 0 -or $version -ne 'go version go1.27.4 windows/arm64') {
        throw 'GoExe must be the actual Go 1.27.4 Windows ARM64 compiler, not a toolchain-selection shim.'
    }
    & $GoExe run (Join-Path $PSScriptRoot 'image-builder\main.go') `
        -alpine $Alpine -go-tar $GoTar -go-exe $GoExe `
        -init-source (Join-Path $PSScriptRoot 'guest-init\main.go') `
        -scratch $scratch -output $Output
    if ($LASTEXITCODE -ne 0) {
        throw 'Certified image build failed.'
    }
}
finally {
    foreach ($name in $names) {
        [Environment]::SetEnvironmentVariable($name, $previous[$name], 'Process')
    }
    Remove-Item -LiteralPath $scratch -Recurse -Force
}
