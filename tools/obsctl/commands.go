package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type CommandRow struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Status    string          `json:"status"`
	Payload   json.RawMessage `json:"payload"`
	Result    json.RawMessage `json:"result"`
	Error     any             `json:"error"`
	ErrorCode string          `json:"error_code"`
}

type ExecResult struct {
	ExitCode         int    `json:"exit_code"`
	Stdout           string `json:"stdout"`
	Stderr           string `json:"stderr"`
	StdoutTruncated  bool   `json:"stdout_truncated"`
	StderrTruncated  bool   `json:"stderr_truncated"`
	DurationMS       int64  `json:"duration_ms"`
	TimedOut         bool   `json:"timed_out"`
}

func clampTimeout(t int) int {
	if t < 5 {
		return 5
	}
	if t > 600 {
		return 600
	}
	return t
}

// runPS 把 PowerShell 脚本作为明文 UTF-8 BOM .ps1 上传到 C:\Users\Public\ 下，
// 用 powershell -NoProfile -ExecutionPolicy Bypass -File 执行，完成后清理脚本文件。
// 不使用 -EncodedCommand 混淆编码（规避启发式误报，脚本内容在杀软与审计日志里透明可见）。
func (c *Client) runPS(deviceUID, script string, timeoutS int, waitS float64, async bool) (CommandRow, error) {
	name := fmt.Sprintf("obs_ps_%d.ps1", time.Now().UnixNano()%1000000000)
	remote := `C:\Users\Public\` + name
	payload := append([]byte{0xEF, 0xBB, 0xBF}, []byte(script)...)
	if _, err := c.uploadFile(deviceUID, remote, payload, false); err != nil {
		return CommandRow{}, fmt.Errorf("PowerShell 脚本上传失败: %w", err)
	}
	cmdline := "powershell.exe -NoProfile -ExecutionPolicy Bypass -File \"" + remote + "\""
	row, err := c.submitAndWait(deviceUID, "exec", map[string]any{"command": cmdline, "timeout_s": timeoutS}, timeoutS, waitS, async)
	// 顺手清理脚本本体（不阻塞主流程报错）
	cleanup := fmt.Sprintf("del /f /q \"%s\"", remote)
	_, _ = c.submitAndWait(deviceUID, "exec", map[string]any{"command": cleanup, "timeout_s": 15}, 15, 25, true)
	return row, err
}

// submitAndWait 下发命令并等终态：优先用服务端 wait_s，立即返回非终态时本地 2s 轮询兜底。
func (c *Client) submitAndWait(deviceUID, typ string, payload any, timeoutS int, waitS float64, async bool) (CommandRow, error) {
	if timeoutS <= 0 {
		timeoutS = 60
	}
	if waitS <= 0 {
		waitS = float64(timeoutS + 15)
		if waitS > 240 {
			waitS = 240
		}
	}
	body := map[string]any{"type": typ, "payload": payload, "confirm": true}
	if !async {
		body["wait_s"] = waitS
	}
	data, _, err := c.call("POST", fmt.Sprintf("/api/v1/devices/%s/commands", url.PathEscape(deviceUID)), body, time.Duration(waitS+40)*time.Second)
	if err != nil {
		return CommandRow{}, err
	}
	var row CommandRow
	if err := json.Unmarshal(data, &row); err != nil {
		return row, err
	}
	if async || terminalStatuses[row.Status] {
		return row, nil
	}
	return c.waitCommand(deviceUID, row.ID, float64(timeoutS+45))
}

func (c *Client) waitCommand(deviceUID, commandID string, budgetS float64) (CommandRow, error) {
	deadline := time.Now().Add(time.Duration(budgetS) * time.Second)
	var row CommandRow
	for time.Now().Before(deadline) {
		slice := 30.0
		if rem := time.Until(deadline).Seconds(); rem < slice {
			slice = rem
		}
		if slice < 1 {
			slice = 1
		}
		p := fmt.Sprintf("/api/v1/devices/%s/commands/%s?wait_s=%d", url.PathEscape(deviceUID), url.PathEscape(commandID), int(slice))
		t0 := time.Now()
		data, _, err := c.call("GET", p, nil, time.Duration(slice+35)*time.Second)
		if err == nil {
			if err := json.Unmarshal(data, &row); err == nil && terminalStatuses[row.Status] {
				return row, nil
			}
		}
		if time.Since(t0) < 1500*time.Millisecond {
			time.Sleep(2 * time.Second)
		}
	}
	if row.ID == "" {
		return row, fmt.Errorf("命令 %s 轮询超时", commandID)
	}
	return row, nil
}

func printExecResult(row CommandRow, jsonMode bool) error {
	res := ExecResult{}
	_ = json.Unmarshal(row.Result, &res)
	if jsonMode {
		b, _ := json.MarshalIndent(row, "", "  ")
		fmt.Println(string(b))
	} else {
		if res.Stdout != "" {
			fmt.Print(res.Stdout)
			if !strings.HasSuffix(res.Stdout, "\n") {
				fmt.Println()
			}
		}
		if res.Stderr != "" {
			fmt.Fprintln(os.Stderr, "[stderr]", res.Stderr)
		}
		if row.Status != "ok" {
			fmt.Fprintf(os.Stderr, "-- status=%s error=%v error_code=%s\n", row.Status, row.Error, row.ErrorCode)
		} else {
			fmt.Fprintf(os.Stderr, "-- status=ok exit=%d duration_ms=%d%s\n", res.ExitCode, res.DurationMS, boolTag(res.StdoutTruncated, " [stdout已截断]"))
		}
	}
	if row.Status != "ok" {
		return exitCodeErr{4}
	}
	if res.ExitCode != 0 {
		code := res.ExitCode
		if code < 0 || code > 255 {
			code = 4
		}
		return exitCodeErr{code}
	}
	return nil
}

func boolTag(b bool, s string) string {
	if b {
		return s
	}
	return ""
}

type exitCodeErr struct{ code int }

func (e exitCodeErr) Error() string { return fmt.Sprintf("exit %d", e.code) }

func exitCodeOf(err error, fallback int) int {
	var ec exitCodeErr
	if errors.As(err, &ec) {
		return ec.code
	}
	return fallback
}

// stagePS 上传明文 UTF-8 BOM .ps1 并返回 powershell -File 命令行（调用方负责执行或自删）。
func (c *Client) stagePS(deviceUID, script string) (string, string, error) {
	name := fmt.Sprintf("obs_ps_%d.ps1", time.Now().UnixNano()%1000000000)
	remote := `C:\Users\Public\` + name
	payload := append([]byte{0xEF, 0xBB, 0xBF}, []byte(script)...)
	if _, err := c.uploadFile(deviceUID, remote, payload, false); err != nil {
		return "", "", fmt.Errorf("PowerShell 脚本上传失败: %w", err)
	}
	cmdline := "powershell.exe -NoProfile -ExecutionPolicy Bypass -File \"" + remote + "\""
	return cmdline, remote, nil
}

func psQuoteArgs(args []string) string {
	var out []string
	for _, a := range args {
		a = strings.ReplaceAll(a, "'", "''")
		out = append(out, "'"+a+"'")
	}
	return strings.Join(out, " ")
}

func parseKeyVals(pairs []string) map[string]any {
	m := map[string]any{}
	for _, kv := range pairs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch strings.ToLower(v) {
		case "true":
			m[k] = true
		case "false":
			m[k] = false
		default:
			if n, err := strconv.Atoi(v); err == nil {
				m[k] = n
			} else {
				m[k] = v
			}
		}
	}
	return m
}

func sanitizeFilename(s string) string {
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"/\|?*`, r) || r < 32 {
			return '_'
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func baseNameRemote(p string) string {
	p = strings.TrimRight(strings.ReplaceAll(p, "/", "\\"), "\\")
	if i := strings.LastIndexByte(p, '\\'); i >= 0 {
		return p[i+1:]
	}
	return filepath.Base(p)
}
