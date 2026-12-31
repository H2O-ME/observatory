# obs — Observatory 控制台 Go 命令行工具

纯标准库编译的单文件 CLI，不依赖 Python 环境。所有通信只走控制台公开 HTTPS API，
不内置任何服务器地址、密钥或后台直连通道。

## 构建

```bash
cd tools/obsctl
go build -o obs.exe .
```

## 配置（凭证只存本地用户目录）

按优先级读取：

1. 环境变量 `OBS_API_BASE` / `OBS_API_KEY`
2. 本地配置文件 `~/.obsctl.json`（`{"base_url": "...", "api_key": "..."}`，0600 权限）

首次保存凭证（Key 在控制台「Agent 接入」页生成）：

```bash
obs auth --key <你的API_KEY> --base https://<你的控制台域名>
```

## 常用命令

所有设备参数都支持**备注名/房号子串**（如 `mr`、`八班`），不必手抄 UID；
`--go` 定位同机的 Go 伴生端（`<uid>-G`），`--host` 强制定位 Python 主机端。

```bash
obs devices                                   # 设备列表（备注名/在线/载具/版本）
obs status <设备>                             # 详情、capabilities、Go 伴生状态
obs exec <设备> whoami                        # 执行 cmd 命令，服务端 wait_s 等到终态
obs exec <设备> --ps "Get-Date; hostname"      # PowerShell 脚本（暂存 UTF-8 BOM .ps1 执行，自动清理）
obs exec <设备> --file job.ps1 --timeout 60    # 本地脚本下发
obs run <设备> local.bat --timeout 60          # 上传 .bat/.cmd 执行后清理远端临时文件
obs push-exec <设备> ./tool.exe -- arg1 arg2   # 上传二进制到远端临时目录执行，回传输出后清理
obs put <设备> local.txt "C:\\a\\local.txt"    # 分片上传（默认 truncate 覆盖；--append 才追加）
obs get <设备> "C:\\a.log" saved.log           # 分片下载
obs ls <设备> "C:\\Windows\\Temp"             # 目录列表（空路径列盘符）
obs shot <设备>                               # 下发截图并等到新帧，存为「时间_备注名.webp」
obs logs <设备> --lines 100                    # 拉取 agent 日志尾部
obs ps <设备> python                          # 按名称过滤进程
obs sessions <设备>                           # 会话/锁屏状态一览
```

通用选项：`--json`（原始 JSON 输出）、`--timeout`（远端超时秒数）、`--wait`（服务端单次最长等待秒数，上限 240）、`--async`（只下发不等结果）。
