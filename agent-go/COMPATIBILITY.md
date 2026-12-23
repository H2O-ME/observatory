# agent-go COMPATIBILITY — Go 受控端与 Python 0.3.x / 服务端的契约清单

> 本文档是 Go 受控端（阶段 1）的**唯一实现依据**。所有条目均从现有源码核实
> （标注出处），实现与本文冲突时以本文为准；本文与 Python 源码冲突时以源码
> 为准并回改本文。阶段 1 范围外（截图/phash/时间线/files 读写/worker 管道/
> 完整更新器）一律回 `UNSUPPORTED` 或忽略，见 §16 偏离项。

原则：简单、透明、可诊断。**不 UPX、不混淆、不反调试、不进程隐藏、不自我
复制、不自动重建被隔离文件、不做任何对抗安全软件的驻留机制。**

---

## 1. 设备身份（并存形态，2026-12 起）

出处：`agent/observatory_agent/core/config.py:294-333`，短期并存约定。

老 Python 受控端与 Go 受控端**同机并存**，互不共用设备记录：

- **host_uid**：读 `HKLM\SOFTWARE\Microsoft\Cryptography\MachineGuid`
  （64 位视图），去掉全部 `-`，转大写，取前 12 位，前缀 `OBS-`（`OBS-XXXXXXXXXXXX`）。
  MachineGuid 缺失时回退 `OBS-` + 12 位随机大写 hex（阶段 1 不允许走到回退，
  回退仅用于非 Windows 开发环境测试）。
- **device_uid**：并存形态固定为 `host_uid + "-G"`（`OBS-XXXXXXXXXXXX-G`）。
  Python 版继续用主机 uid `OBS-XXXXXXXXXXXX`；两者是服务端两条独立设备记录，
  各自签发/轮换令牌、各自持有链路会话，不会互相顶掉或触发令牌轮换打架。
  旧配置（`device_uid` 仍为主机 uid）加载时会切到 `-G` 并丢弃旧 token。
- **agent_impl**：Go 版恒为 `"go"`（enroll/hello/heartbeat 上报）；服务端落库
  `devices.agent_impl='go'`，不参与鉴权，只用于能力位收敛（阶段 1 无截图/
  控制/文件/时间线/更新/卸载）、排除 Python 更新包 offer、以及控制台 go 标签。
- **boot_id**：每次进程启动生成 `uuid4().hex`（32 字符），**绝不持久化、绝不
  读回**。服务端靠它识别重启（日志 `agent.rebooted`）。
- **hostname**：`COMPUTERNAME`（GetComputerNameW）。os_name=`Windows`，
  os_version=版本号字符串，arch=`AMD64`。

## 2. config.json

出处：`core/config.py`（路径/落盘 `:103-135,571-608`，schema `:576-589`，
默认值 `:256-290`）。

- 主路径 `%ProgramData%\ObservatoryGo\config.json`（并存隔离目录；env
  `OBS_PROGRAM_DATA` 可整体替换 ProgramData 根——**测试钩子，必须保留**）。
  Python 版仍用 `%ProgramData%\Observatory`，互不覆盖。
- 回退路径 `<安装目录>\observatory-config.json`：主路径不可写时使用；加载时
  从回退文件合并 `token/enroll_key/device_uid/base_urls`。
- 完整 schema（保存时写全，多余键忽略）：

```json
{
  "device_uid": "OBS-...-G",
  "host_uid": "OBS-...（主机身份，服务端折叠 go 卡片摘要用）",
  "token": "...",
  "base_urls": ["https://control.tianhw.top", "https://observatory.123423.xyz"],
  "server_version": "0.3.26",
  "settings": { "...": "服务端推送的生效设置" },
  "last_server_time_ms": 0,
  "device_time_offset_ms": 0,
  "protocol": 3,
  "enroll_key": "（仅非空时写）",
  "last_ack_id": "（Go 扩展键：下行游标，见 §7）"
}
```

- 默认 base_urls = 上面两行；env `OBS_BASE_URLS`（逗号分隔）覆盖。
- 默认 settings（键=服务端 `agent_view` 推送，agent 端只在缺失时用默认）：
  `heartbeat_interval_s=20`（钳 5..300）、`poll_interval_s=5`、
  `transport_reprobe_s=120`、`exec_enabled=false`、`auto_update=true`、
  `file_write_enabled=true`、`file_upload_max_mb=512`。
  敏感键白名单外不持久化（Python `SECRET_KEYS` 语义：含
  `archive_token/secret_key/password/github_token/api_token` 子串的键跳过）。
- 原子写：`config.json.tmp` → 写全 + Flush → `config.json.bak` 轮换（先删旧
  bak → 现文件 rename 成 bak → tmp rename 成现文件）。损坏文件隔离为
  `config.json.corrupt-<unix_ms>` 后按空配置重建。
- ACL：icacls 将 config.json/agent-state.json 限 SYSTEM+Administrators
  （Python `:186-249` 同语义）；**绝不给 Users 写权限**。

## 3. 协议 v3 信封（与 `core/envelope.py` 同构）

出处：`core/envelope.py`（全文核对）。

- 信封：`{"v":3, "id":"<uuid4>", "t":"<type>", "ts_ms":<int 毫秒>, "body":{}}`。
  `v` 必须 === 3；`id`/`t` 非空字符串；`ts_ms` 非负整数（布尔拒绝）。
- 上行类型：`hello heartbeat result event control_frame uninstall_ack pong`。
- 下行类型：`welcome config command control ping pong uninstall update_offer`。
- 未知 `t` = 合法帧：记日志后忽略（忽略也算"消化"，可推进游标）。
- 上限：单信封 JSON ≤ 1 MiB；HTTP 批 ≤ 64 条。
- HTTP 批次（`POST /api/v1/agent/link`）：
  - 请求 `{"v":3, "last_ack_id":"<下行游标|''>", "items":[信封…]}`（≤64）
  - 响应 `{"v":3, "ack_id":"<上行确认锚点|''>", "server_time_ms":int, "items":[信封…]}`
  - 单个坏帧：抛错整批重试（与 Python 一致——静默丢下行比重试危险）。
- JSON 键序不是语义；字段名/类型/数值/编码必须一致。`ensure_ascii=False`
  等价于 Go 直接 UTF-8 输出；分隔符紧凑与否不影响服务端解析。
- 二进制帧（控制画面）：阶段 1 不实现（不发送、不解析，收到 binary 帧 =
  记日志丢弃）。

## 4. 端点与请求头

出处：`core/link.py:69-75`、`server/observatory/link/*`、`console/enroll.py`。

| 端点 | 方法 | 认证 | 用途 |
|---|---|---|---|
| `/api/v1/agent/enroll` | POST | 无（proof 用头或 body.prev_token） | 首次注册/重认证/换 token |
| `/api/v1/agent/link` | POST | `X-Device-Token` | HTTP 长轮询载体（≤20s hold） |
| `/api/v1/agent/link` | WS 升级 | `X-Device-Token` 握手头 | WebSocket 载体 |
| `/api/v1/agent/frames` | POST | `X-Device-Token` | 截图上传（阶段 1 不用） |
| `/api/v1/public/agent/{version}/package` | GET | 无 | 包下载（阶段 1 不用） |

- 全部 agent 路由：**只**需要 `X-Device-Token` 头（无 UA 要求、无子协议、无
  Bearer）。`User-Agent: ObservatoryAgent/<version>` 建议带上（对齐 Python，
  便于服务端日志辨识）。
- 错误响应扁平：`{code, message, retryable, server_time_ms}`；HTTP 码
  401=AUTH、410=GONE、422=BAD_REQUEST/UNSUPPORTED、429=RATE（带
  `Retry-After`）、504=TIMEOUT、500=INTERNAL。
- WS 无子协议协商；服务端立即 accept 后凭握手头认证，失败按关闭码关闭（§9）。

## 5. enroll

出处：`core/link.py:857-918`、`console/enroll.py`。

- 请求 body：`{uid, hostname, os_name, os_version, arch, agent_version,
  sysinfo?, sessions, boot_id, agent_impl?, host_uid?, code?}`。`code` = 部署
  准入密钥（config 里 `enroll_key`；为空则**不发**该字段=零凭据注册）。
  `sessions` 阶段 1 恒 `[]`。并存形态固定带 `agent_impl:"go"` 与
  `host_uid:OBS-XXXXXXXXXXXX`；服务端只在请求显式携带时覆写这两个字段
  （不带字段的旧客户端轮换不会清掉它们）。
- 响应：`{device_uid, token, config, base_urls, server_version,
  server_time_ms, heartbeat_interval_s}`——**每次成功 enroll 都轮换 token**，
  必须原子写盘后再继续。
- 重认证：任何 401/WS 4401 → 单飞（§8）重新 enroll，带 `prev_token`
  （body 字段，当前 token；服务端在宽限窗内接受旧 token 证明身份）。
- 终态：HTTP 410 / WS 4410/4002 = 设备已删除/注销 → **停止一切重连**，进程
  可退出（服务模式退出由 SCM 决定重启；记录日志后正常 stop）。

## 6. hello / 心跳 / pong

出处：`core/link.py:1082-1096,1415-1444,1518-1529`、`runtime.py:584-602`。

- WS 连接后**第一帧**必须 `hello`：
  `{agent_version, protocol:3, boot_id, device_uid, last_ack_id, device_time_ms,
  agent_impl?, host_uid?}`。
- 心跳：每 `heartbeat_interval_s` 一条 `heartbeat` 信封，body =
  `{agent_version, boot_id, last_ack_id, device_time_ms, sysinfo:{…}, state:{…},
  agent_impl?, host_uid?}`。`agent_impl`/`host_uid` 在 Go 版必带（服务端老版本
  按未知字段忽略；新版本用于落库/兜底修复 device 行标记）。
  **每条上行都要带 `last_ack_id`**（WS 没有响应体可回带游标）。
- `ping`（下行 `{server_time_ms}`）→ 回 `pong` `{device_time_ms, last_ack_id}`。
- `sysinfo`（gopsutil 组装，字段名对齐 Python `runtime.py` 现有输出）：
  `collected_at_ms, cpu_percent, cpu_count, cpu_physical, cpu_model,
  mem_total, mem_available, mem_percent, swap_total, swap_percent,
  disks:[{device,mount,fstype,total,used,free,percent}], uptime_s`。
- `state`：`{transport:"ws"|"http", connected:bool, sessions:0, spool:0,
  control:null, updating:false, uptime_s:int, capture:null}`。
- 载荷生成失败 → 降级为最小心跳（不带 sysinfo/state），**不得停发**。

## 7. 下行处理、双游标与持久化状态

出处：`core/link.py:1449-1515`（F32/F33）、`core/outbox.py`、
`core/commands.py`。阶段 1 用**单文件 `agent-state.json`**（与 config.json
同目录）替代 SQLite outbox，保证游标/待执行命令/待发结果三者原子一致。

```json
{
  "down_cursor": "<最后处理的下行信封 id>",
  "pending_commands": [ { "envelope_id": "...", "command": {...}, "received_at_monotonic_note": "..." } ],
  "outbox": [ { "id": "<上行信封 id>", "t": "result|event|...", "ts_ms": 0, "body": {...} } ],
  "last_ack_id": "<最近一次服务端确认过的下行 id（诊断用）>"
}
```

- 原子提交：`agent-state.json.tmp` → 写 + Flush → rename。所有涉及
  down_cursor/pending/outbox 的变更必须在**同一提交**内完成。
- **命令处理时序**（P0 修正项）：
  1. 收到 `command` 信封
  2. 同一提交：pending_commands 加入该命令 + down_cursor 推进
  3. 执行（§11）
  4. 同一提交：结果信封写入 outbox + 从 pending_commands 移除
  5. 发送（HTTP 批 / WS 文本帧；ack 前 outbox 条目不删）
  6. 收到 `ack_id`（HTTP 响应或 WS pong body）→ 删除 outbox 中该 id 及其
     之前全部条目（FIFO `ack_through` 语义，`outbox.py:684`）
- **非命令下行**：welcome/config/ping/pong/update_offer/未知类型 → 处理或
  忽略 + down_cursor 推进（同一提交）。ping 先回 pong 再推进。
- **交付失败回滚**（F32）：处理中发生致命错误导致无法消化 → down_cursor 回
  滚到处理前的值，等服务端重投（命令信封按 id 幂等，服务端去重）。
- **重启恢复**：
  - pending_commands 非空 → 逐条重新执行（结果先入 outbox 再发送）。
    执行中崩溃导致重复执行是**已接受边界**（Python 回执缓存同为内存 LRU，
    行为等价）。
  - outbox 非空 → 按序补发。结果**先落盘再发送**，不静默丢失。
  - down_cursor 过期（服务端已清游标）无害：服务端按信封 id 去重。
- 上限：outbox 256 条 / 溢出丢最旧（丢到 last_ack_id 锚点时锚点清空，
  `outbox.py:608-611` 语义）；单条超限直接拒收并回 `INTERNAL` 类失败。

## 8. AuthCoordinator（单飞重认证）

P0 修正项。HTTP 401 与 WS 4401 共享一个协调器：

- 同一时刻最多一个 re-enroll 在跑（互斥；后来的等待者直接复用结果）。
- 成功：新 token 原子写 config.json（§2）→ 通知两个载具用新 token 重连。
- 失败：退避 15s × 2ⁿ 封顶 3600s（`link.py:1620-1678` 语义）。
- 旧 token 永远不能覆盖新 token（写盘以协调器结果为准）。
- 终态（410/4410/4002）不走重认证，直接停止（§5）。

## 9. WS 关闭码与 HTTP 状态映射（`link.py:97-102` 照抄）

| 信号 | Go 行为 |
|---|---|
| WS 4401 | 单飞重认证 |
| WS 4410 / 4002（legacy gone） | 终态停止 |
| WS 4429 | 按 Retry-After（缺省 60s）退避后重连 |
| WS 4000 / 4408 | 立即重连（走载具策略） |
| WS 4400 | 记 WARN（协议版本错，不该发生）后重连 |
| WS 其余关闭码 / 网络错误 | 按 §10 载具策略退避 |
| HTTP 401 | 单飞重认证 |
| HTTP 410 | 终态停止 |
| HTTP 422 | 丢弃本批（记日志），继续 |
| HTTP 429 | Retry-After（≤60s）退避 |
| HTTP 5xx / 网络错误 | 按 §10 退避 + base_url 轮换 |

载具切换：**HTTP 与 WS 不得并发处理同一命令**——阶段 1 单 dispatcher 串行
消费（channel），天然满足。

## 10. 载具策略（`core/link.py:179-221` 照抄）

- WS 优先；任何 WS 失败 → 立即回落 HTTP 长轮询。
- HTTP 重连退避：2, 5, 10, 20, 30, 60, 120s（封顶 120）。
- 稳定在 HTTP 后探测 WS：120s 起步 ×2 封顶 1800s；探测 = 打开 WS→发
  hello→立即正常关闭（成功即切回 WS 载具）。
- HTTP 客户端：整体超时 **35s**（服务端 hold ≤20s + 余量，契约测试钉死
  client ≥30s）；请求带 context，服务停止时取消。
- base_url 轮换只在**连接级失败**时进行（401/422/429 不轮换）。
- 服务端时钟校准：welcome/任何带 `server_time_ms` 的下行 → 更新
  `device_time_offset_ms`（存 config）。阶段 1 只用于诊断/显示，**不参与
  deadline 计算**（§11）。

## 11. 命令契约

出处：`core/commands.py`（全文核对）、`runtime.py:1071-1131`。

- 下行 `command` body：`{command_id, type, payload{}, deadline_ms?}`。
  `command_id` 可用 `id` 键兜底；结构错误 → `result` 回
  `error_code=BAD_REQUEST`。
- **deadline_ms 是相对毫秒预算，不是绝对时间戳**（`commands.py:50`）。
  Go：`receivedAt=time.Now()`；`elapsed=time.Since(receivedAt)`。
  - `elapsed ≥ deadline_ms` → 不执行，直接回
    `error_code=TIMEOUT`，error 文案对齐：
    `命令超出执行预算（deadline_ms=<X>），未执行；如仍需执行请重新下发命令`
  - 小剩余时间**不钳回下限**。
  - 无 deadline_ms / 非法（≤0/非整数）→ 不限 deadline。
- 回执（上行 `result` 信封 body，逐字段对齐 `commands.py:145-160`）：
  `{command_id, ok, result, error, error_code, elapsed_ms, device_time_ms}`。
  error_code 集合：`UNSUPPORTED / BAD_REQUEST / INTERNAL / TIMEOUT / IN_FLIGHT`。
- 幂等：回执缓存按 `command_id`（LRU 1024，阶段 1 不持久化——重启后重复
  执行为已接受边界）；执行中重复收到同一 id → 回 `IN_FLIGHT`；
  缓存命中 → 原回执重发。
- 处理器（按版本补齐，0.3.38 起命令面已对齐 Python）：
  - `exec`（§12）、`sysinfo`（§6 的 sysinfo 组装复用）。
  - `files`（0.3.31）、`screenshot`/`collect_now`（0.3.32）、`update`/`uninstall`
    （0.3.37）。
  - `log_tail`/`reload_config`/`restart_agent`/`reboot`/`poweroff`（0.3.38）：
    - `log_tail`：读 `%ProgramData%\ObservatoryGo\logs\agent.log` 尾部（最多
      256KiB 回看，返回 `{"lines": [...]}`）；`role` 合法字符白名单对齐
      Python，只支持 `agent`（`worker-N` 按缺失文件返回空列表）。
    - `reload_config`：返回当前生效设置快照 `{"config": {...}}`（Python 同语义）。
    - `restart_agent`：先登记重启机制（SCM failure recovery + 一次性计划任务
      `ObservatoryAgentGo-Restart`，`sc.exe start ObservatoryAgentGo`，StartBoundary
      +10s、TTL 2min）；至少一个成功才回 ok；等回执发出（1.5s）后以退出码 1
      退出进程，交给 SCM recovery 重启。机制全失败回 INTERNAL 并保持运行。
    - `reboot`/`poweroff`：同步执行 `shutdown.exe /r|/s /t 5`（不带 `/f`，与
      Python `_shutdown_machine` 一致），按真实退出码回执 `{ok, reboot, commit}`；
      失败回 INTERNAL 并上报 `power_failed` 事件。
  - 未知类型 → `UNSUPPORTED`：error 文案 `该版本的受控端不支持此命令（<type>）`。

## 12. exec 契约（`tasks/exec.py` 语义 + P0 修正项）

- 门控：settings `exec_enabled=false` → `UNSUPPORTED`（`远程执行未开启`）。
- payload：`{command:<shell 字符串>, timeout_s?:int}`；`timeout_s` 缺失/非法
  → 默认 60；合法值钳 5..600。
- 有效预算 = `min(钳后 timeout_s 秒, deadline_ms 剩余毫秒/1000)`（§11）。
- 进程：`internal/winproc` 封装：
  1. `CreateProcessW(cmd /c <command>)`，flags：`CREATE_SUSPENDED |
     CREATE_NO_WINDOW`；
  2. `CreateJobObject` + `SetInformationJobObject(JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)`；
  3. `AssignProcessToJobObject`（失败 → 终止进程 + 清理句柄 → 回 INTERNAL）；
  4. `ResumeThread` 主线程，关闭线程句柄；
  5. stdout/stderr **并发流式读取**，各自流式截断 256 KiB / 64 KiB
     （UTF-8，非法字节用替换符——对齐 Python mbcs fallback 语义：Go 统一
     UTF-8 即可，无需 mbcs）；
  6. 超时/停止 → `TerminateJobObject`（杀全树，含孙进程）→ 等待退出 ≤5s →
     回执 `timed_out=true, error_code=TIMEOUT`（带已捕获的部分输出）；
  7. 服务停止（SCM stop）→ 同样终止 job，回执照常入 outbox。
- 回执字段：`{exit_code, stdout, stderr, stdout_truncated, stderr_truncated,
  duration_ms, timed_out}`（成功 `ok=true`）。

## 13. Windows 服务（SCM）

出处：`win/service.py:84-85,193-335,589-696`。

- 名 `ObservatoryAgentGo`（**并存隔离**：`ObservatoryAgent` 已被 Python 版占用，
  同名会让 Go 安装把 Python 服务改成指向 Go exe）；显示名
  `Observatory 受控端 (Go)`；描述
  `Observatory Go 受控端：与现有受控端并存，按授权接受控制台指令。`。
  安装脚本的看门狗任务名同步为 `ObservatoryGo`，进程清理按安装目录过滤，
  不误杀同名 `ObservatoryAgent` 服务进程。
- `CreateService`：WIN32_OWN_PROCESS + AUTO_START + ERROR_NORMAL，
  binPath = `"<exe>"`（带引号）；已存在（1073）→ ChangeServiceConfig 更新。
- `ChangeServiceConfig2`：描述；`DelayedAutostart=true`；失败恢复
  `SC_ACTION_RESTART` ×3（5000/15000/60000 ms），ResetPeriod=86400。
- 运行：SCM 宿主内直接跑 app；收到 STOP/SHUTDOWN → 30s 预算内优雅停止
  （载具 context 取消、job 终止、state 落盘）→ 报 STOPPED。
- 删除：停止 → `DeleteService` → 轮询查询直到脱离 MARKED_FOR_DELETE（≤10s，
  超时只警告）。
- 重启提交（0.3.38 `restart_agent`）：`CommitRestart` 同时登记一次性计划任务
  （`schtasks.exe /Create /XML`，SYSTEM + HighestAvailable，`sc.exe start
  ObservatoryAgentGo`，StartBoundary now+10s / EndBoundary +2m /
  DeleteExpiredTaskAfter PT2M）与 SCM failure recovery；提交结果回执后进程以
  退出码 1 退出（不向 SCM 报 STOPPED），由恢复动作或计划任务把服务拉起。
- 服务模式不弹控制台；winerror 1063（非 SCM 启动）→ 走 console 模式。

## 14. CLI 面（`main.py:39-134` 子集）

| 参数 | 行为 |
|---|---|
| `--version` | 打印版本（读 exe 旁 `VERSION` 文件，`^\d+\.\d+\.\d+$`；缺失回退编译期常量） |
| `--install --exe <p> --base-url <u> [--enroll-code K]` | 写 config → 注册服务（§13）→ 启动服务；exit 0 必须 ≤60s；打印版本/uid/base_urls |
| `--start` / `--stop` / `--status` | SCM 操作（status 打印状态） |
| `--console` | 前台运行（集成测试入口；env 钩子配合） |
| `--doctor` | 只读诊断：路径/uid/boot_id/token 存在与否/enroll key/心跳间隔/服务状态 |
| `--uninstall [--purge]` | 见 §15 |
| `--install-token` | `--enroll-code` 别名 |

不实现（相对 Python CLI 的差异）：`--worker`（Go 单进程无 worker 管道）、
`--log-tail`（日志读取改走 command `log_tail`）。内部 helper 参数
`--update-helper`/`--purge-helper` 见 §16。

## 15. 卸载语义（源码修正：`install.ps1:896-901` 无条件删 `$InstallDir`+`$DataDir`）

| 操作 | 安装目录 | config/token | 日志 | 备注 |
|---|---|---|---|---|
| install.ps1 卸载流程 | 删 | **删（安装器既有行为）** | 删 | 与 agent 无关，行为不变 |
| agent `--uninstall` | 删安装文件 | 保留 | 保留 | 停+删服务（等 MARKED_FOR_DELETE 消失） |
| agent `--uninstall --purge` | 删安装文件 | 删 | 删 | 独立调用时才可控数据 |

## 16. 偏离项（阶段 1 已知差异，全部有意为之）

| 偏离 | 理由 / 等价性 |
|---|---|
| 设备身份 `-G` 后缀 + `host_uid`、服务名 `ObservatoryAgentGo`、数据/安装目录 `ObservatoryGo` | 与 Python 受控端**同机并存**的短期隔离：不共设备记录/令牌/会话/服务名；服务端把 Go 行折叠为 Python 主机卡片的 `go` 摘要（无主机记录时独立展示） |
| 无 worker 会话管道 | 会话类命令回 `UNSUPPORTED`（合法协议路径，`runtime.py:1552` 语义）；Go 自有截图/时间线/控制/文件/更新/卸载链路按版本逐个补齐（0.3.31 files / 0.3.32 screenshot+timeline / 0.3.33 control / 0.3.37 update+uninstall） |
| 无 SQLite，改 `agent-state.json` | 单文件原子提交（§7）；256 条/溢出策略对齐 |
| 更新为单 exe 形态 | 0.3.37 起支持 `update` 命令与 `update_offer`：下载 Go 包（`/api/v1/public/go-agent/{version}/package`）→ sha256+VERSION 校验 → 解压预检 → detached `--update-helper` 等待旧进程退出 → 停服/整目录 swap/启动/失败回滚；事件名与 Python 一致（`update_*`） |
| `--uninstall` 无 staged helper | 0.3.37 起远程 `uninstall` 走 staging 副本 + `--purge-helper` + `uninstall-status.json` 确认 + `POST /api/v1/agent/uninstall/ack`；helper 停/删服务、删安装/数据目录并登记重启自删；本地 `--uninstall` 仍为简版 |
| 生命周期命令（`log_tail`/`reload_config`/`restart_agent`/`reboot`/`poweroff`） | 0.3.38 起 Go 实现；并存期服务端仍把主机命令路由给 Python 行，Go-only 设备（或直发 `-G` 行）由 Go 执行。`log_tail` 只有 `agent` 角色（无 worker 管道）；`restart_agent` 用 SCM recovery + 一次性计划任务双机制，提交结果进回执 |
| Go 独立安装（无 Python 裸机） | `go-agent/install.ps1` 支持 `-EnrollCode` 参数与 `OBS_ENROLL_KEY` 环境变量（服务端启用部署准入密钥时）；有 Python 配置时仍自动复用其 `enroll_key`（优先级：显式参数/环境变量 > Python 配置） |
| 回执缓存不持久化 | 与 Python 等价（同为内存 LRU）；重复执行为已接受边界 |
| sysinfo 字段子集 | gopsutil 提供 §6 列出的全部键；缺省键不发（服务端容忍缺键） |
| 可靠性/安全强化（0.3.39/0.3.40/0.3.41） | 配置保存后读回校验失败回落安装目录 fallback；Load 支持损坏隔离后 `.bak` 恢复、权限/IO 读失败时只读 `.bak`/fallback 回补 token·enroll_key；数据目录整树与保留到安装目录的回退配置收紧 ACL 到 SYSTEM+Administrators；update/uninstall/restart 进程级互斥（更新/卸载中拒绝 restart_agent，提交成功后才回 ok）；下载 `.part` 续传遇 416 立即丢弃整包重下；outbox 增加 32MiB 字节上限（丢最旧）；命令处理器 panic 恢复为 INTERNAL 回执；0.3.40：WS 文本帧 10s 写截止 + 读写上限 16MiB + 读截止 max(90s, 3×心跳) 自愈半开连接；worker 命令处理器看门狗 660s（对齐 Python 0.3.21），挂死回 TIMEOUT 且后续命令继续；0.3.41（独立审查修复）：sysinfo 内存每次实时采样；布尔门控/轮询/探测间隔容错与钳制；files 拒 truncate 大 offset 稀疏洞、junction 删除/搜索回归；control stdin 阻塞写用 CancelIoEx 解套 + 按键释放重试；采屏输出超限继续 drain；Client 线路轮换加锁、HTTP 410 直接终态、命令下行同步内存游标、游标先落盘后前进、看门狗放弃后缓存 TIMEOUT 防重投 IN_FLIGHT、worker/载体响应 ctx 取消、winproc 截断标志加锁、WS flush 同 HTTP 批量/尺寸上限；uninstall 状态文件瞬时读错误重试；service.Stop 容忍 SCM 停止竞态；重启互斥报错区分、延迟删除去重、本地卸载失败登记重启自删；service.Start 正确识别 ERROR_SERVICE_ALREADY_RUNNING 防误回滚、SCM 权限错误不再伪装不存在、helper 启动尝试脱离 Job Object；winproc/采屏管道读超时用 CancelIoEx 解除阻塞防 goroutine/句柄泄漏；outbox 溢出/Discard 命中锚点清空；envelope 严格拒绝尾随括号；日志敏感值脱敏与 OBS_LOG_LEVEL；更新解压流式字节上限与回滚目录清理；本地卸载目录安全校验；服务端卸载 ACK 仅由真实卸载证据推进生命周期（防重装后旧 ACK 重放误踢活设备）、卸载创建按主机族加锁、更新失败冷却按版本、/commands 返回真实 deadline_ms、obs CLI files rename/copy/move 改用 target |

## 17. 安装器兼容（已源码核实，`install.ps1:314-610`）

- `Test-AgentPackageZip` 仅要求 zip 内存在 `observatory-agent.exe`（根或任意
  子目录）；`Install-Files` 解压后整体拷贝；**全文零 `_internal` 引用、无
  文件数/结构检查** → Go zip（`observatory-agent.exe` + `VERSION`）无需改
  安装器结构。
- **并存实验盘**的 `install.ps1` 已按 §13/§16 改为 `ObservatoryGo` 三件套隔离
  （服务名/安装目录/数据目录/看门狗任务名），`install.cmd` 改为本地 `-Offline`
  入口；进程清理按安装目录路径过滤，绝不误杀 `Program Files\Observatory` 下
  同名的 Python 受控端。
- 安装器调用面：`--install --exe --base-url [--enroll-code]`（exit 0 ≤60s，
  60s 有界不 kill）、`--start`（30s 有界）、`--uninstall`（90s 等待进程退出）、
  `--version`（包版本核对）、`--doctor`。
- exe 必须是 console 子系统（安装器读 stdout）。

## 18. 版本与自动更新边界

- `VERSION` 文件随 exe 分发（zip 根），启动解析失败→回退编译期常量。
- 0.3.37 起 Go 受控端实现更新器与远程卸载：`update` 命令 / `update_offer`
  （welcome 或心跳下行）统一走同一处理器，校验版本号/sha256/auto_update/
  不降级（forced 可跳过版本比较）；服务端只在 `go_features=update` 归属 Go
  时向 Go 伴生发 Go 包 offer，Python 主机不再被 Python 包 offer。
- 服务端能力位：Go `update/uninstall` 要求 `agent_version >= 0.3.37`；旧版 Go
  仍为 false 且不路由。
- `agent_version` 上报格式与 Python 一致（`x.y.z`），保证服务端
  `can_self_update`/`is_newer` 逻辑不受影响。
