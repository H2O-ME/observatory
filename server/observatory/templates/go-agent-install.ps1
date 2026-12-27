# Observatory Go 受控端（并存形态）手动部署脚本。
#
# 用途：由操作者在控制台对「已安装 Python 受控端」的灰度设备通过 exec 命令通道手动执行：
#   powershell -NoProfile -ExecutionPolicy Bypass -Command "irm <控制台>/api/v1/public/go-agent/install.ps1 | iex"
# 也支持无 Python 的全新机器独立安装（Go-only）：服务端若启用了部署准入密钥，
# 通过 -EnrollCode 参数或 OBS_ENROLL_KEY 环境变量传入：
#   powershell -NoProfile -ExecutionPolicy Bypass -Command "$env:OBS_ENROLL_KEY='<key>'; irm <控制台>/api/v1/public/go-agent/install.ps1 | iex"
# 只安装 Go 伴生受控端（或 Go-only 主受控端）：
#   - 服务名 ObservatoryAgentGo / 显示名 Observatory 受控端 (Go)
#   - 安装目录 %ProgramFiles%\ObservatoryGo，数据目录 %ProgramData%\ObservatoryGo
#   - 设备标识 OBS-<MachineGuid12>-G（host_uid = OBS-<MachineGuid12>）
# 不触碰现有 Python 受控端（服务 ObservatoryAgent / 目录 Observatory），也不改安装程序。
# 本脚本绝不自动下发：只对操作者选中的设备逐台执行（手动灰度）。
#
# 自升级安全（0.3.36+）：脚本分两段执行。stage1 只把渲染后的脚本副本放到
# 临时目录，用 WMI Win32_Process.Create 在独立进程里拉起 stage2 后立即退出；
# stage2 等 2 秒再停服/替换/注册服务。这样无论 exec 由 Python 还是 Go 执行，
# 执行者的命令回执都会先落盘发出，不会出现「Go 停自己 → pending 命令重放 →
# 新服务启动又被同一条命令打死」的循环，也不依赖 Python 版存在。

[CmdletBinding()]
param(
    # 内部参数：由 stage1 通过 WMI 独立进程拉起，真正执行停服/替换/注册。
    [switch]$Stage2,
    # 部署准入密钥（可选）：服务端启用 OBS_ENROLL_KEY 时用于裸机/无 Python 安装；
    # 刻意不由服务端渲染进脚本（公开端点内嵌密钥等于公开密钥）。
    [string]$EnrollCode = '',
    # 内部参数：stage1 把准入密钥写入仅 SYSTEM/Administrators 可读的临时文件，
    # 命令行只传文件路径（不把密钥暴露在进程命令行/Sysmon 审计里）；stage2 读完即删。
    [string]$EnrollKeyFile = ''
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
try { [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12 } catch { }
$GoVersion   = '@@VERSION@@'
$GoSha256    = '@@SHA256@@'
$BaseUrls    = @(@@BASE_URLS@@)

$InstallDir  = Join-Path $env:ProgramFiles 'ObservatoryGo'
$DataDir     = Join-Path $env:ProgramData 'ObservatoryGo'
$ServiceName = 'ObservatoryAgentGo'
$ExeName     = 'observatory-agent.exe'
$StageLog    = Join-Path $DataDir 'logs\install.log'
$PyConfigs   = @(
    (Join-Path $env:ProgramData 'Observatory\config.json'),
    (Join-Path $env:ProgramFiles 'Observatory\observatory-config.json')
)

function Write-Step([string]$message) {
    Write-Host "[go-agent] $message"
    if ($Stage2) {
        try {
            $logDir = Split-Path -Parent $StageLog
            if (-not (Test-Path -LiteralPath $logDir)) {
                New-Item -ItemType Directory -Path $logDir -Force | Out-Null
            }
            Add-Content -LiteralPath $StageLog -Value ("{0} {1}" -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss'), $message) -Encoding UTF8 -ErrorAction SilentlyContinue
        } catch { }
    }
}

# console exec 默认以 SYSTEM 运行；非提权（人工误跑）时明确失败，不弹 UAC。
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$principal = New-Object Security.Principal.WindowsPrincipal($identity)
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    Write-Host '[go-agent] 需要管理员或 SYSTEM 身份执行（请通过控制台 exec 命令通道下发）'
    exit 1
}

# 0) stage1 → 独立后台 stage2。WMI 创建的进程不在调用方的 Job Object 里
#    （Go exec / PowerShell 退出不会连带杀掉它），且本进程立即返回让命令回执
#    先完成；stage2 等待 2 秒后才开始停服与替换。
if (-not $Stage2) {
    $stageFile = Join-Path $env:TEMP ("observatory-go-install-" + [guid]::NewGuid().ToString('N').Substring(0, 8) + ".ps1")
    $fetched = $false
    foreach ($base in $BaseUrls) {
        $scriptUrl = $base.TrimEnd('/') + '/api/v1/public/go-agent/install.ps1?download=1'
        try {
            Invoke-WebRequest -UseBasicParsing -TimeoutSec 60 -Uri $scriptUrl -OutFile $stageFile
            if ((Get-Item -LiteralPath $stageFile).Length -gt 1000) {
                $head = ''
                try { $head = (Get-Content -LiteralPath $stageFile -TotalCount 40 -ErrorAction Stop) -join "`n" } catch { }
                if ($head -match 'ObservatoryGo') {
                    $fetched = $true
                    break
                }
            }
        } catch { }
    }
    if (-not $fetched) {
        Write-Host '[go-agent] 所有线路都无法获取后台安装脚本'
        exit 1
    }
    $stageCmd = 'powershell.exe -NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File "{0}" -Stage2' -f $stageFile
    $effectiveEnroll = $EnrollCode
    if (-not $effectiveEnroll) { $effectiveEnroll = [string]$env:OBS_ENROLL_KEY }
    if ($effectiveEnroll) {
        $enrollFile = Join-Path $env:TEMP ("observatory-go-enroll-" + [guid]::NewGuid().ToString('N').Substring(0, 8) + ".tmp")
        [System.IO.File]::WriteAllText($enrollFile, [string]$effectiveEnroll, (New-Object System.Text.UTF8Encoding($false)))
        try {
            & icacls.exe $enrollFile /inheritance:r /grant:r "*S-1-5-18:(F)" "*S-1-5-32-544:(F)" | Out-Null
        } catch { }
        $stageCmd += ' -EnrollKeyFile "{0}"' -f $enrollFile
    }
    try {
        $created = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{ CommandLine = $stageCmd } -ErrorAction Stop
        if ($created.ReturnValue -ne 0) {
            throw ("Win32_Process.Create 返回 " + $created.ReturnValue)
        }
        Write-Host ("[go-agent] 已启动后台安装进程 pid={0}；服务将在数秒后重启为版本 {1}" -f $created.ProcessId, $GoVersion)
        exit 0
    } catch {
        Write-Host ("[go-agent] 启动后台安装进程失败：" + $_.Exception.Message)
        exit 1
    }
}

# stage2：给执行者留出把本次命令回执落盘并发出的时间，再停服替换。
Start-Sleep -Milliseconds 2000
if (-not $EnrollCode -and $EnrollKeyFile) {
    try {
        if (Test-Path -LiteralPath $EnrollKeyFile) {
            $EnrollCode = (Get-Content -LiteralPath $EnrollKeyFile -Raw -Encoding UTF8).Trim()
        }
    } catch {
        Write-Step "读取 EnrollKeyFile 失败（继续）：$($_.Exception.Message)"
    } finally {
        Remove-Item -LiteralPath $EnrollKeyFile -Force -ErrorAction SilentlyContinue
    }
}
# 本 stage2 脚本副本用后自删（由独立 cmd 延迟执行，避免占住当前脚本句柄）。
try {
    if ($PSCommandPath) {
        $selfDel = '/c ping 127.0.0.1 -n 3 >nul & del /f /q "' + $PSCommandPath + '"'
        Start-Process -FilePath "$env:SystemRoot\System32\cmd.exe" -ArgumentList $selfDel -WindowStyle Hidden -ErrorAction SilentlyContinue
    }
} catch { }
Write-Step "后台安装开始（版本 $GoVersion）"

# 1) 下载 Go 包并按嵌入的 sha256 校验（主备线路依次尝试）。
$tmpZip = Join-Path $env:TEMP "observatory-goagent-$GoVersion.zip"
$downloaded = $false
foreach ($base in $BaseUrls) {
    $url = $base.TrimEnd('/') + "/api/v1/public/go-agent/$GoVersion/package"
    try {
        Write-Step "下载 $url"
        Invoke-WebRequest -UseBasicParsing -TimeoutSec 180 -Uri $url -OutFile $tmpZip
        $downloaded = $true
        break
    } catch {
        Write-Step "线路失败：$($_.Exception.Message)"
    }
}
if (-not $downloaded) {
    Write-Host '[go-agent] 所有线路均无法下载 Go 包'
    exit 1
}
$hash = (Get-FileHash -LiteralPath $tmpZip -Algorithm SHA256).Hash.ToLower()
if ($hash -ne $GoSha256.ToLower()) {
    Write-Host "[go-agent] sha256 校验失败：$hash != $GoSha256"
    Remove-Item -LiteralPath $tmpZip -Force -ErrorAction SilentlyContinue
    exit 1
}

# 2) 先在独立 staging 解压并确认 exe（损坏包/杀软拦截不会先删掉旧服务）。
$staging = Join-Path $env:TEMP ("observatory-go-" + [guid]::NewGuid().ToString('N').Substring(0, 8))
New-Item -ItemType Directory -Path $staging -Force | Out-Null
try {
    Expand-Archive -LiteralPath $tmpZip -DestinationPath $staging -Force
    if (-not (Test-Path (Join-Path $staging $ExeName))) {
        $nested = Get-ChildItem -Path $staging -Recurse -Filter $ExeName | Select-Object -First 1
        if ($nested) { $staging = $nested.DirectoryName } else { throw "Go 包内找不到 $ExeName" }
    }

    # 3) 停掉旧的 Go 伴生服务/进程。只匹配安装目录下的进程，绝不误杀同名的
    #    Python 受控端（Program Files\Observatory\observatory-agent.exe）。
    $hadService = $false
    $svc = Get-Service -Name $ServiceName -ErrorAction SilentlyContinue
    if ($svc) {
        $hadService = $true
        if ($svc.Status -ne 'Stopped') {
            Write-Step '停止已有 ObservatoryAgentGo 服务'
            try { Stop-Service -Name $ServiceName -Force -ErrorAction Stop } catch { }
            for ($i = 0; $i -lt 40; $i++) {
                Start-Sleep -Milliseconds 500
                $svc.Refresh()
                if ($svc.Status -eq 'Stopped') { break }
            }
        }
        & sc.exe delete $ServiceName | Out-Null
    }
    $prefix = $InstallDir.TrimEnd('\') + '\'
    Get-Process -ErrorAction SilentlyContinue | Where-Object {
        $path = $null
        try { $path = $_.Path } catch { }
        $path -and $path.StartsWith($prefix, [System.StringComparison]::OrdinalIgnoreCase)
    } | ForEach-Object {
        try { Stop-Process -Id $_.Id -Force -ErrorAction Stop } catch { }
        Write-Step "已结束旧进程 pid=$($_.Id)"
    }
    Start-Sleep -Milliseconds 700

    # 4) 备份旧目录 → 替换安装目录；失败恢复旧目录（只动 ObservatoryGo）。
    $backupDir = $InstallDir + ".bak-" + [guid]::NewGuid().ToString('N').Substring(0, 8)
    $movedOld = $false
    try {
        if (Test-Path $InstallDir) {
            Move-Item -LiteralPath $InstallDir -Destination $backupDir -Force
            $movedOld = $true
        }
        New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
        Copy-Item -Path (Join-Path $staging '*') -Destination $InstallDir -Recurse -Force
        Write-Step "已安装到 $InstallDir"
    } catch {
        if ($movedOld -and (Test-Path $backupDir)) {
            Remove-Item -LiteralPath $InstallDir -Recurse -Force -ErrorAction SilentlyContinue
            Move-Item -LiteralPath $backupDir -Destination $InstallDir -Force -ErrorAction SilentlyContinue
            if ($hadService) {
                try {
                    $oldExe = Join-Path $InstallDir $ExeName
                    if (Test-Path $oldExe) {
                        & $oldExe --install --exe $oldExe | Out-Null
                        try { Start-Service -Name $ServiceName -ErrorAction Stop } catch { }
                    }
                } catch { }
            }
        }
        throw "替换安装目录失败（旧版本已恢复）：$($_.Exception.Message)"
    }
} finally {
    Remove-Item -LiteralPath $staging -Recurse -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $tmpZip -Force -ErrorAction SilentlyContinue
}

# 4) 部署准入密钥：显式 -EnrollCode / OBS_ENROLL_KEY 优先；否则复用现有
#    Python 受控端配置里的准入密钥（只读，不修改原配置）。
$enrollKey = $EnrollCode
if (-not $enrollKey -and $env:OBS_ENROLL_KEY) { $enrollKey = [string]$env:OBS_ENROLL_KEY }
if (-not $enrollKey) {
    foreach ($pyConfig in $PyConfigs) {
        if (-not (Test-Path -LiteralPath $pyConfig)) { continue }
        try {
            $py = Get-Content -LiteralPath $pyConfig -Raw -Encoding UTF8 | ConvertFrom-Json
            if ($py.enroll_key) { $enrollKey = [string]$py.enroll_key }
            break
        } catch {
            Write-Step "读取 $pyConfig 失败（继续）：$($_.Exception.Message)"
        }
    }
}

# 5) 写配置 + 注册服务 + 启动（Go 受控端自带 --install）。
#    准入密钥经子进程环境变量传入（Go --install 读取 OBS_ENROLL_KEY），不出现在命令行。
$exe = Join-Path $InstallDir $ExeName
$agentArgs = @('--install', '--exe', $exe)
foreach ($base in $BaseUrls) { $agentArgs += @('--base-url', $base) }
$hadEnrollEnv = $false
if ($enrollKey) {
    $env:OBS_ENROLL_KEY = [string]$enrollKey
    $hadEnrollEnv = $true
}
Write-Step "注册服务 $ServiceName"
& $exe @agentArgs
$installRc = $LASTEXITCODE
if ($hadEnrollEnv) { Remove-Item Env:OBS_ENROLL_KEY -ErrorAction SilentlyContinue }
if ($installRc -ne 0) {
    $rc = $installRc
    Write-Host "[go-agent] 安装失败（exit=$rc），尝试恢复旧版本"
    try {
        if (Test-Path $backupDir) {
            Remove-Item -LiteralPath $InstallDir -Recurse -Force -ErrorAction SilentlyContinue
            Move-Item -LiteralPath $backupDir -Destination $InstallDir -Force -ErrorAction SilentlyContinue
            $restoredExe = Join-Path $InstallDir $ExeName
            if ($hadService -and (Test-Path $restoredExe)) {
                & $restoredExe --install --exe $restoredExe | Out-Null
                try { Start-Service -Name $ServiceName -ErrorAction Stop } catch { }
            }
        }
    } catch { }
    exit $rc
}
if (Test-Path $backupDir) {
    Remove-Item -LiteralPath $backupDir -Recurse -Force -ErrorAction SilentlyContinue
}

# 6) 汇总（设备标识来自 ProgramData\ObservatoryGo\config.json）。
$goUid = '（见控制台）'
$goCfg = Join-Path $DataDir 'config.json'
if (Test-Path -LiteralPath $goCfg) {
    try {
        $cfg = Get-Content -LiteralPath $goCfg -Raw -Encoding UTF8 | ConvertFrom-Json
        if ($cfg.device_uid) { $goUid = [string]$cfg.device_uid }
    } catch { }
}
Write-Host "[go-agent] 部署完成：版本 $GoVersion，设备标识 $goUid，服务 $ServiceName"
exit 0