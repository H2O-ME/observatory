package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const usage = `obs — Observatory 控制台命令行工具（Go 单文件版）

用法:
  obs auth --key <API_KEY>                  把控制台 API Key 缓存到 ~/.obsctl.json（也可用环境变量 OBS_API_KEY）
  obs config                                查看当前生效的 Base URL 与脱敏 Key
  obs devices                               设备列表（备注名/UID/实现/在线/载具/版本）
  obs status <设备>                          设备详情（含 capabilities 与 capture 会话/锁屏状态）

  obs exec <设备> [命令...] [--ps 脚本 | --file 本地.ps1] [--timeout 60] [--dry-run] [--async]
  obs run <设备> <本地脚本.ps1/.bat> [--timeout 60]
  obs push-exec <设备> <本地exe路径> [-- <参数...>] [--timeout 120] [--keep]

  obs put <设备> <本地文件> <远端路径> [--append]
  obs get <设备> <远端路径> [本地文件名]
  obs ls  <设备> [远端目录]

  obs shot <设备> [--out 文件名.webp]
  obs logs <设备> [--role agent] [--lines 100]
  obs ps  <设备> [进程名过滤]
  obs sessions <设备>
  obs sysinfo <设备>
  obs settings [--set k=v]...

通用选项:
  --go           定位到该设备的 Go 伴生端（默认定位 Python 主机行，命令按服务端归属自动路由）
  --host         强制定位 Python 主机端
  --json         输出原始 JSON（机器可读）
  --base <url>   覆盖控制台地址（也可用环境变量 OBS_API_BASE）
  设备参数支持备注名/房号子串（如 "mr"、"八班"），不用手抄 UID。`

type cliCtx struct {
	c        *Client
	jsonMode bool
	goOnly   bool
	hostOnly bool
}

func main() {
	os.Exit(run())
}

func run() int {
	args := os.Args[1:]
	globalBase := ""
	filtered := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--base" && i+1 < len(args) {
			globalBase = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--base=") {
			globalBase = strings.TrimPrefix(a, "--base=")
			continue
		}
		filtered = append(filtered, a)
	}
	if len(filtered) == 0 || filtered[0] == "-h" || filtered[0] == "--help" || filtered[0] == "help" {
		fmt.Println(usage)
		return 0
	}
	cmd := filtered[0]
	rest := filtered[1:]

	afterDash := []string{}
	if idx := indexOf(rest, "--"); idx >= 0 {
		afterDash = rest[idx+1:]
		rest = rest[:idx]
	}

	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	_ = fs.String("key", "", "API Key（也可用环境变量 OBS_API_KEY）")
	var (
		fGo      = fs.Bool("go", false, "Go 伴生端")
		fHost    = fs.Bool("host", false, "Python 主机端")
		fJSON    = fs.Bool("json", false, "JSON 输出")
		fTimeout = fs.Int("timeout", 60, "远端超时秒数 5..600")
		fWait    = fs.Float64("wait", 0, "服务端单次最长等待秒数")
		fAsync   = fs.Bool("async", false, "异步下发立即返回 command_id")
		fDry     = fs.Bool("dry-run", false, "只打印请求不执行")
		fPS      = fs.String("ps", "", "PowerShell 脚本原文")
		fFile    = fs.String("file", "", "本地脚本文件路径")
		fKeep    = fs.Bool("keep", false, "push-exec 后保留远端 exe")
		fAppend  = fs.Bool("append", false, "put 追加到远端末尾（默认覆盖 truncate）")
		fOut     = fs.String("out", "", "shot 输出文件名（仅当前目录）")
		fRole    = fs.String("role", "agent", "logs 日志角色")
		fLines   = fs.Int("lines", 100, "logs 行数")
		fSets    multiFlag
	)
	fs.Var(&fSets, "set", "设置项 k=v（可重复）")

	posArgs, parseErr := parseFlexArgs(fs, rest)
	if parseErr != nil {
		fmt.Fprintln(os.Stderr, "参数错误:", parseErr)
		return 2
	}

	cfg := loadConfig()
	if globalBase != "" {
		cfg.BaseURL = globalBase
	}

	switch cmd {
	case "auth":
		// 凭证仅来自显式参数或环境变量，不在工具内内置其他获取途径
		restPos, err := parseFlexArgs(fs, rest)
		_ = restPos
		_ = err
		key := strings.TrimSpace(os.Getenv("OBS_API_KEY"))
		for i := 0; i < len(rest); i++ {
			if (rest[i] == "--key" || rest[i] == "-key") && i+1 < len(rest) {
				key = strings.TrimSpace(rest[i+1])
			}
		}
		if key == "" {
			fmt.Fprintln(os.Stderr, "请用 --key <API_KEY> 或环境变量 OBS_API_KEY 提供控制台密钥（在控制台「Agent 接入」页生成）")
			return 2
		}
		cfg.APIKey = key
		if err := saveConfig(cfg); err != nil {
			fmt.Fprintln(os.Stderr, "保存失败:", err)
			return 5
		}
		fmt.Printf("已保存凭证到 %s（base=%s，key 长度 %d）\n", configPath(), cfg.BaseURL, len(key))
		return 0
	case "config":
		masked := ""
		if len(cfg.APIKey) > 10 {
			masked = cfg.APIKey[:5] + "****" + cfg.APIKey[len(cfg.APIKey)-4:]
		} else if cfg.APIKey != "" {
			masked = "(已设置)"
		}
		fmt.Printf("base_url : %s\napi_key  : %s\n配置文件 : %s\n", cfg.BaseURL, masked, configPath())
		return 0
	}

	cli, err := newClient(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	ctx := &cliCtx{c: cli, jsonMode: *fJSON, goOnly: *fGo, hostOnly: *fHost}
	if *fGo && *fHost {
		fmt.Fprintln(os.Stderr, "--go 与 --host 不能同时用")
		return 2
	}

	dev := func(idx int) (Device, error) {
		if idx >= len(posArgs) {
			return Device{}, fmt.Errorf("缺少设备参数（备注名或 UID）")
		}
		d, err := cli.resolveDevice(posArgs[idx], false, ctx.hostOnly)
		if err != nil {
			return Device{}, err
		}
		if ctx.goOnly {
			d = cli.withGoTarget(d)
		}
		return d, nil
	}

	switch cmd {
	case "devices":
		devs, err := cli.listDevices()
		if err != nil {
			return reportErr(err)
		}
		if ctx.jsonMode {
			printJSON(devs)
			return 0
		}
		fmt.Printf("%-24s  %-22s  %-6s  %-8s  %-6s  %s\n", "备注名", "UID", "实现", "状态", "载具", "版本")
		for _, d := range devs {
			impl := "python"
			if d.isGo() {
				impl = "go"
			}
			name := d.label()
			if d.isGo() {
				name = "  - " + name + " [Go]"
			}
			fmt.Printf("%-24s  %-22s  %-6s  %-8s  %-6s  %s\n", truncateRunes(name, 24), d.UID, impl, d.state(), d.transport(), d.AgentVer)
		}
		return 0

	case "status":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		data, _, err := cli.call("GET", "/api/v1/devices/"+url.PathEscape(d.UID), nil, 30*time.Second)
		if err != nil {
			return reportErr(err)
		}
		if ctx.jsonMode {
			fmt.Println(string(data))
			return 0
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if inner, ok := m["device"].(map[string]any); ok {
			m = inner
		}
		ver := firstNonNil(m["agent_version"], d.AgentVer)
		pres, _ := m["presence"].(map[string]any)
		st := d.state()
		if pres != nil {
			if s := fmt.Sprint(pres["state"]); s != "" && s != "<nil>" {
				st = s
			}
		}
		fmt.Printf("备注名: %s\nUID: %s\n版本: %v\n在线状态: %s\n", d.label(), d.UID, ver, st)
		if g, ok := m["go"].(map[string]any); ok {
			b, _ := json.Marshal(g)
			fmt.Println("Go 伴生端:", string(b))
		}
		if cap, ok := m["capabilities"]; ok {
			b, _ := json.Marshal(cap)
			fmt.Println("capabilities:", string(b))
		}
		return 0

	case "exec":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		timeoutS := clampTimeout(*fTimeout)
		var cmdline, stagedFile string
		switch {
		case *fPS != "" && len(posArgs) > 1:
			return reportErr(fmt.Errorf("--ps 与位置命令文本只能二选一"))
		case *fPS != "":
			if *fDry {
				cmdline = "powershell.exe -NoProfile -ExecutionPolicy Bypass -File <暂存.ps1>"
			} else {
				cmdline, stagedFile, err = cli.stagePS(d.UID, *fPS)
			}
		case *fFile != "":
			raw, rerr := readLocalFile(*fFile)
			if rerr != nil {
				return reportErr(rerr)
			}
			ext := strings.ToLower(filepathExt(*fFile))
			if ext == ".ps1" || ext == ".psm1" {
				if *fDry {
					cmdline = "powershell.exe -NoProfile -ExecutionPolicy Bypass -File <暂存.ps1>"
				} else {
					cmdline, stagedFile, err = cli.stagePS(d.UID, strings.TrimPrefix(string(raw), "\ufeff"))
				}
			} else {
				cmdline, stagedFile, err = uploadBatch(cli, d.UID, raw, ext, *fDry)
			}
		default:
			if len(posArgs) < 2 {
				return reportErr(fmt.Errorf("用法: obs exec <设备> <命令> 或 --ps / --file"))
			}
			cmdline = strings.Join(posArgs[1:], " ")
		}
		if err != nil {
			return reportErr(err)
		}
		if *fDry {
			printJSON(map[string]any{"device": d.label(), "uid": d.UID, "command": cmdline, "timeout_s": timeoutS})
			return 0
		}
		fmt.Fprintf(os.Stderr, "[下发] 目标=%s (%s) 超时=%ds\n", d.label(), d.UID, timeoutS)
		row, err := cli.submitAndWait(d.UID, "exec", map[string]any{"command": cmdline, "timeout_s": timeoutS}, timeoutS, *fWait, *fAsync)
		if stagedFile != "" {
			_, _ = cli.submitAndWait(d.UID, "exec", map[string]any{"command": `del /f /q "` + stagedFile + `"`, "timeout_s": 15}, 15, 25, true)
		}
		if err != nil {
			return reportErr(err)
		}
		if *fAsync {
			fmt.Printf("command_id=%s status=%s\n", row.ID, row.Status)
			return 0
		}
		if e := printExecResult(row, ctx.jsonMode); e != nil {
			return exitCodeOf(e, 4)
		}
		return 0

	case "run":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		if len(posArgs) < 2 {
			return reportErr(fmt.Errorf("用法: obs run <设备> <本地脚本.ps1/.bat>"))
		}
		raw, err := readLocalFile(posArgs[1])
		if err != nil {
			return reportErr(err)
		}
		ext := strings.ToLower(filepathExt(posArgs[1]))
		timeoutS := clampTimeout(*fTimeout)
		var cmdline, stagedFile string
		if ext == ".ps1" || ext == ".psm1" {
			script := strings.TrimPrefix(string(raw), "\ufeff")
			if len(posArgs) > 2 {
				script = fmt.Sprintf("$args = @(%s)\n%s", psQuoteArgs(posArgs[2:]), script)
			}
			cmdline, stagedFile, err = cli.stagePS(d.UID, script)
		} else {
			cmdline, stagedFile, err = uploadBatch(cli, d.UID, raw, ext, false)
		}
		if err != nil {
			return reportErr(err)
		}
		row, err := cli.submitAndWait(d.UID, "exec", map[string]any{"command": cmdline, "timeout_s": timeoutS}, timeoutS, *fWait, false)
		if stagedFile != "" {
			_, _ = cli.submitAndWait(d.UID, "exec", map[string]any{"command": `del /f /q "` + stagedFile + `"`, "timeout_s": 15}, 15, 25, true)
		}
		if err != nil {
			return reportErr(err)
		}
		if e := printExecResult(row, ctx.jsonMode); e != nil {
			return exitCodeOf(e, 4)
		}
		return 0

	case "push-exec":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		if len(posArgs) < 2 {
			return reportErr(fmt.Errorf("用法: obs push-exec <设备> <本地exe路径> [-- 参数...]"))
		}
		raw, err := readLocalFile(posArgs[1])
		if err != nil {
			return reportErr(err)
		}
		origName := baseNameRemote(strings.ReplaceAll(posArgs[1], "\\", "/"))
		remoteDir := `C:\Users\Public\obs_bin_` + fmt.Sprintf("%d", time.Now().UnixNano()%100000000)
		exePath := remoteDir + `\` + origName
		fmt.Fprintf(os.Stderr, "[上传] %d 字节 → %s\n", len(raw), exePath)
		_, _ = cli.fileOp(d.UID, "mkdir", remoteDir)
		if _, err := cli.uploadFile(d.UID, exePath, raw, false); err != nil {
			return reportErr(err)
		}
		cmdline := `"` + exePath + `"`
		if len(afterDash) > 0 {
			cmdline += " " + strings.Join(afterDash, " ")
		}
		timeoutS := clampTimeout(*fTimeout)
		if *fTimeout == 60 {
			timeoutS = 120
		}
		row, err := cli.submitAndWait(d.UID, "exec", map[string]any{"command": cmdline, "timeout_s": timeoutS}, timeoutS, *fWait, false)
		if !*fKeep {
			_, _ = cli.submitAndWait(d.UID, "exec", map[string]any{"command": `rd /s /q "` + remoteDir + `"`, "timeout_s": 15}, 15, 25, true)
		} else {
			fmt.Fprintf(os.Stderr, "[远端保留] %s\n", exePath)
		}
		if err != nil {
			return reportErr(err)
		}
		if e := printExecResult(row, ctx.jsonMode); e != nil {
			return exitCodeOf(e, 4)
		}
		return 0

	case "put":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		if len(posArgs) < 3 {
			return reportErr(fmt.Errorf("用法: obs put <设备> <本地文件> <远端路径>"))
		}
		p, perr := localReadPath(posArgs[1])
		if perr != nil {
			return reportErr(perr)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return reportErr(err)
		}
		written, err := cli.uploadFile(d.UID, posArgs[2], raw, *fAppend)
		if err != nil {
			return reportErr(err)
		}
		remoteSz, _ := cli.remoteFileSize(d.UID, posArgs[2])
		fmt.Printf("已上传 %s → %s（本次 %d 字节，远端总大小 %d 字节，一致=%v）\n", posArgs[1], posArgs[2], len(raw), remoteSz, int64(remoteSz) == written)
		return 0

	case "get":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		if len(posArgs) < 2 {
			return reportErr(fmt.Errorf("用法: obs get <设备> <远端路径> [本地文件名]"))
		}
		name := baseNameRemote(posArgs[1])
		if len(posArgs) >= 3 {
			name = posArgs[2]
		}
		outPath, oerr := localOutPath(name)
		if oerr != nil {
			return reportErr(oerr)
		}
		n, err := cli.downloadFileTo(d.UID, posArgs[1], outPath)
		if err != nil {
			return reportErr(err)
		}
		fmt.Printf("已下载 %s（%d 字节）\n", name, n)
		return 0

	case "ls":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		path := ""
		if len(posArgs) >= 2 {
			path = posArgs[1]
		}
		var out map[string]any
		if path == "" {
			out, err = cli.fileOp(d.UID, "drives", "")
		} else {
			out, err = cli.fileOp(d.UID, "list", path)
		}
		if err != nil {
			return reportErr(err)
		}
		if ctx.jsonMode {
			printJSON(out)
			return 0
		}
		entries, _ := out["entries"].([]any)
		drives, _ := out["drives"].([]any)
		list := entries
		if len(list) == 0 {
			list = drives
		}
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name := fmt.Sprint(firstNonNil(m["name"], m["path"]))
			fmt.Printf("%-40s  size=%-12v  dir=%v\n", name, m["size"], m["is_dir"])
		}
		if len(list) == 0 {
			printJSON(out)
		}
		return 0

	case "shot":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		_, sentMS, err := cli.call("POST", "/api/v1/devices/"+url.PathEscape(d.UID)+"/commands",
			map[string]any{"type": "screenshot", "payload": map[string]any{}, "confirm": true, "wait_s": 45}, 75*time.Second)
		if err != nil {
			return reportErr(err)
		}
		deadline := time.Now().Add(35 * time.Second)
		var frameID any
		for time.Now().Before(deadline) {
			raw, _, err := cli.call("GET", "/api/v1/devices/"+url.PathEscape(d.UID)+"/frames/latest", nil, 20*time.Second)
			if err == nil {
				var wrap map[string]any
				_ = json.Unmarshal(raw, &wrap)
				fm, _ := wrap["frame"].(map[string]any)
				if fm == nil {
					fm = wrap
				}
				var tsMS int64
				switch v := fm["ts_ms"].(type) {
				case float64:
					tsMS = int64(v)
				}
				if tsMS > sentMS && fm["id"] != nil {
					frameID = fm["id"]
					break
				}
			}
			time.Sleep(2 * time.Second)
		}
		if frameID == nil {
			return reportErr(fmt.Errorf("35s 内未拿到新帧（设备锁屏/安全桌面时可能无新帧）"))
		}
		name := *fOut
		if name == "" {
			name = time.Now().Format("20060102-150405") + "_" + sanitizeFilename(d.label()) + ".webp"
		}
		outPath, oerr := localOutPath(name)
		if oerr != nil {
			return reportErr(oerr)
		}
		frameURL := fmt.Sprintf("/api/v1/devices/%s/frames/%v?variant=full", url.PathEscape(d.UID), frameID)
		_, _, b, err := cli.raw("GET", frameURL, nil, "", 45*time.Second)
		if err != nil {
			return reportErr(err)
		}
		if err := os.WriteFile(outPath, b, 0644); err != nil {
			return reportErr(err)
		}
		fmt.Printf("已保存新帧 %s（%d 字节）\n", name, len(b))
		return 0

	case "logs":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		printLogs(cli, d.UID, *fRole, *fLines)
		return 0

	case "ps":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		filter := ""
		if len(posArgs) > 1 {
			filter = posArgs[1]
		}
		script := "Get-CimInstance Win32_Process"
		if filter != "" {
			safe := strings.Map(func(r rune) rune {
				if strings.ContainsRune(`'";$&|`, r) {
					return -1
				}
				return r
			}, filter)
			script += fmt.Sprintf(" -Filter \"Name like '%%%s%%'\"", safe)
		}
		script += " | Select-Object ProcessId,SessionId,Name,ExecutablePath | Format-Table -AutoSize | Out-String -Width 300"
		row, err := cli.runPS(d.UID, script, 40, 55, false)
		if err != nil {
			return reportErr(err)
		}
		if e := printExecResult(row, ctx.jsonMode); e != nil {
			return exitCodeOf(e, 4)
		}
		return 0

	case "sessions":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		script := "query session | Out-String; quser 2>&1 | Out-String; " +
			"Get-CimInstance Win32_Process -Filter \"Name='LogonUI.exe' or Name='observatory-agent.exe'\" | Select-Object ProcessId,SessionId,Name | Format-Table -AutoSize | Out-String"
		row, err := cli.runPS(d.UID, script, 40, 55, false)
		if err != nil {
			return reportErr(err)
		}
		if e := printExecResult(row, ctx.jsonMode); e != nil {
			return exitCodeOf(e, 4)
		}
		return 0

	case "sysinfo":
		d, err := dev(0)
		if err != nil {
			return reportErr(err)
		}
		row, err := cli.submitAndWait(d.UID, "sysinfo", map[string]any{}, 60, 75, false)
		if err != nil {
			return reportErr(err)
		}
		printJSON(row.Result)
		return 0

	case "settings":
		if len(fSets) > 0 {
			vals := parseKeyVals(fSets)
			data, _, err := cli.call("PATCH", "/api/v1/settings", map[string]any{"values": vals}, 30*time.Second)
			if err != nil {
				return reportErr(err)
			}
			printJSON(data)
			return 0
		}
		data, _, err := cli.call("GET", "/api/v1/settings", nil, 30*time.Second)
		if err != nil {
			return reportErr(err)
		}
		printJSON(data)
		return 0
	}

	fmt.Printf("未知子命令 %q\n\n%s\n", cmd, usage)
	return 2
}

func uploadBatch(cli *Client, deviceUID string, raw []byte, ext string, dry bool) (string, string, error) {
	if ext != ".bat" && ext != ".cmd" {
		ext = ".bat"
	}
	name := fmt.Sprintf("obs_run_%d%s", time.Now().UnixNano()%100000000, ext)
	remote := `C:\Users\Public\` + name
	if dry {
		return `cmd.exe /c "` + remote + `"`, remote, nil
	}
	if _, err := cli.uploadFile(deviceUID, remote, raw, false); err != nil {
		return "", "", fmt.Errorf("脚本上传失败: %w", err)
	}
	return `cmd.exe /c "` + remote + `"`, remote, nil
}

func printLogs(cli *Client, deviceUID, role string, lines int) {
	row, err := cli.submitAndWait(deviceUID, "log_tail", map[string]any{"role": role, "lines": lines}, 30, 40, false)
	if err != nil {
		fmt.Fprintln(os.Stderr, "拉取日志失败:", err)
		return
	}
	var m map[string]any
	if json.Unmarshal(row.Result, &m) == nil {
		for _, k := range []string{"text", "log", "content", "tail"} {
			if s, ok := m[k].(string); ok {
				fmt.Print(s)
				return
			}
		}
		if arr, ok := m["lines"].([]any); ok {
			for _, l := range arr {
				fmt.Println(l)
			}
			return
		}
	}
	fmt.Println(string(row.Result))
}

func firstNonNil(vals ...any) any {
	for _, v := range vals {
		if v != nil && fmt.Sprint(v) != "" {
			return v
		}
	}
	return ""
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func filepathExt(p string) string {
	i := strings.LastIndexByte(p, '.')
	if i < 0 {
		return ""
	}
	return p[i:]
}

func indexOf(s []string, target string) int {
	for i, v := range s {
		if v == target {
			return i
		}
	}
	return -1
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

// parseFlexArgs 支持 flag 与位置参数混排（Go 标准 flag 默认遇到位置参数就停止解析 flag）。
func parseFlexArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		trimmed := strings.TrimLeft(a, "-")
		name, val, hasEq := strings.Cut(trimmed, "=")
		f := fs.Lookup(name)
		if f == nil {
			return nil, fmt.Errorf("未知参数 -%s", name)
		}
		isBool := false
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			isBool = true
		}
		if hasEq {
			if err := fs.Set(name, val); err != nil {
				return nil, err
			}
		} else if isBool {
			if err := fs.Set(name, "true"); err != nil {
				return nil, err
			}
		} else {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("参数 -%s 缺少值", name)
			}
			i++
			if err := fs.Set(name, args[i]); err != nil {
				return nil, err
			}
		}
	}
	return pos, nil
}

func printJSON(v any) {
	switch t := v.(type) {
	case json.RawMessage:
		var pretty any
		if json.Unmarshal(t, &pretty) == nil {
			b, _ := json.MarshalIndent(pretty, "", "  ")
			fmt.Println(string(b))
			return
		}
		fmt.Println(string(t))
	default:
		b, _ := json.MarshalIndent(v, "", "  ")
		fmt.Println(string(b))
	}
}

func reportErr(err error) int {
	fmt.Fprintln(os.Stderr, "错误:", err)
	return exitCodeOf(err, 5)
}
