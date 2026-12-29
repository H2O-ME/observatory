# DSS 校内推流器构建：交叉编译 Windows exe（纯 stdlib，CGO_ENABLED=0）+ VERSION + zip + sha256。
# 产物在 dist/；CI 也可直接执行：
#   GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=..." -o dist/obs-relay-agent.exe .
$ErrorActionPreference = "Stop"
Set-Location -Path $PSScriptRoot

$go = "go"
if ($env:GO_EXE) { $go = $env:GO_EXE }

$version = (Get-Content (Join-Path $PSScriptRoot "VERSION") -Raw).Trim()
if (-not $version) { throw "relay-agent/VERSION 为空" }

$oldGOOS = $env:GOOS
$oldGOARCH = $env:GOARCH
$oldCGO = $env:CGO_ENABLED
try {
    $env:GOOS = "windows"
    $env:GOARCH = "amd64"
    $env:CGO_ENABLED = "0"
    New-Item -ItemType Directory -Force -Path (Join-Path $PSScriptRoot "dist") | Out-Null
    & $go build -trimpath -ldflags "-s -w -X main.version=$version" -o dist/obs-relay-agent.exe .
    if ($LASTEXITCODE -ne 0) { exit 1 }
} finally {
    $env:GOOS = $oldGOOS
    $env:GOARCH = $oldGOARCH
    $env:CGO_ENABLED = $oldCGO
}

$dist = Join-Path $PSScriptRoot "dist"
Set-Content -Path (Join-Path $dist "VERSION") -Value $version -NoNewline -Encoding ascii

$zipName = "obs-relay-agent-$version.zip"
$zip = Join-Path $dist $zipName
if (Test-Path $zip) { Remove-Item $zip -Force }
Compress-Archive -Path (Join-Path $dist "obs-relay-agent.exe"), (Join-Path $dist "VERSION") `
    -DestinationPath $zip -CompressionLevel Optimal

$sha = (Get-FileHash $zip -Algorithm SHA256).Hash.ToLower()
Set-Content -Path (Join-Path $dist "SHA256SUMS") -Value "$sha  $zipName" -Encoding ascii

Write-Output "构建完成：dist/obs-relay-agent.exe, $zipName（版本 $version，sha256 $sha）"
