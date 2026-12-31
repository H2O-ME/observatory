# 已废弃：0.3.61 起不再创建「服务守护任务」计划任务。
#
# Defender 会把 SYSTEM 每 2 分钟执行的 schtasks 判为 Persistence.A!ml；自启与
# 恢复只走 SCM 服务（Start=AUTO_START + 失败恢复）。本脚本不下载包、不注册
# 服务、不创建任务，只清理历史版本遗留的 \Observatory 任务与 watchdog 文件。
# 无 -Remove 与 -Remove 行为一致（幂等清理），保留参数仅为旧调用方兼容。
#
# 用法：
#   powershell -NoProfile -ExecutionPolicy Bypass -File install-watchdog.ps1
#   powershell -NoProfile -ExecutionPolicy Bypass -File install-watchdog.ps1 -Remove

[CmdletBinding()]
param(
    [switch]$Remove
)

$ErrorActionPreference = 'Stop'

$TaskName = 'Observatory'
$DataDir  = Join-Path $env:ProgramData 'Observatory'
$CmdPath  = Join-Path $DataDir 'watchdog.cmd'
$XmlPath  = Join-Path $DataDir 'watchdog-task.xml'

try {
    & schtasks.exe /Query /TN $TaskName *> $null
    if ($LASTEXITCODE -eq 0) {
        & schtasks.exe /Delete /TN $TaskName /F 2>&1 | Out-Null
        Write-Host "removed legacy task $TaskName"
    }
} catch { }

Remove-Item -LiteralPath $CmdPath -Force -ErrorAction SilentlyContinue
Remove-Item -LiteralPath $XmlPath -Force -ErrorAction SilentlyContinue
Write-Host 'watchdog task creation is retired; legacy cleanup done'
exit 0
