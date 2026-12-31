# Go 受控端构建：exe（windowsgui 子系统，服务模式无控制台窗口；--console 仍输出 stderr）
# + VERSION → zip + sha256。cmd/agent/rsrc.syso 内嵌 VERSIONINFO 与 asInvoker manifest。
$ErrorActionPreference = "Stop"
Set-Location -Path $PSScriptRoot

$go = "go"
if ($env:GO_EXE) { $go = $env:GO_EXE }

& $go build -trimpath -ldflags "-s -w -H=windowsgui" -o dist/observatory-agent.exe ./cmd/agent
if ($LASTEXITCODE -ne 0) { exit 1 }

$version = (Get-Content (Join-Path $PSScriptRoot "VERSION") -Raw).Trim()
if (-not $version) { throw "agent-go/VERSION 为空" }
Set-Content -Path dist/VERSION -Value $version -NoNewline -Encoding ascii
Set-Content -Path dist/GOAGENT -Value "observatory-goagent`n" -NoNewline -Encoding ascii

$dist = Join-Path $PSScriptRoot "dist"
$zipName = "observatory-goagent-$version.zip"
$zip = Join-Path $dist $zipName
if (Test-Path $zip) { Remove-Item $zip -Force }
# 旧命名的实验包清理掉，避免误上传成 Python 包（observatory-agent-*.zip）。
Get-ChildItem -Path $dist -Filter "observatory-agent-go.zip" -ErrorAction SilentlyContinue | Remove-Item -Force
Compress-Archive -Path (Join-Path $dist "observatory-agent.exe"), (Join-Path $dist "VERSION"), (Join-Path $dist "GOAGENT") `
    -DestinationPath $zip -CompressionLevel Optimal

$sha = (Get-FileHash $zip -Algorithm SHA256).Hash.ToLower()
Set-Content -Path (Join-Path $dist "SHA256SUMS") -Value "$sha  $zipName" -Encoding ascii

Write-Output "构建完成：$zipName（版本 $version，sha256 $sha）"
