// Package uninstall 远程卸载（tasks/uninstall.py 的 Go 对齐）：
// staging 复制自身 → detached purge helper → helper 先写 uninstall-status.json
// (ok=true) 确认存活 → agent 确认后 POST /api/v1/agent/uninstall/ack 并停服 →
// helper 等旧进程退出后停/删服务、删安装/数据目录并登记重启自删。
package uninstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/command"
	"github.com/H2O-ME/observatory/agent-go/internal/service"
	"github.com/H2O-ME/observatory/agent-go/internal/winacl"
	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
)

const (
	ExeName     = "observatory-agent.exe"
	VersionFile = "VERSION"
	StatusFile  = "uninstall-status.json"

	RC_OK             = 0
	RC_CONFIRM_FAILED = 2
	RC_SERVICE_FAILED = 3
	RC_REMOVE_FAILED  = 4
	ConfirmationS     = 90 * time.Second
	ConfirmationPollS = 100 * time.Millisecond
	WaitPIDTimeoutS   = 120 * time.Second
	RemoveAttempts    = 6
	RemoveBackoffS    = time.Second
	purgeLogTailLimit = 800
)

// StatusDocument uninstall-status.json 的固定契约。
type StatusDocument struct {
	OK    bool    `json:"ok"`
	PID   int     `json:"pid"`
	TSMS  int64   `json:"ts_ms"`
	Error *string `json:"error"`
}

// StatusError 状态文件缺失/损坏/来自别的 helper。
type StatusError struct {
	Message string
	Step    string
}

func (e *StatusError) Error() string { return e.Message }

func statusError(step, format string, args ...any) error {
	return &StatusError{Message: fmt.Sprintf(format, args...), Step: step}
}

// WriteStatus 原子写状态文件（临时文件 + rename），避免读到半截 JSON。
func WriteStatus(path string, doc StatusDocument) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	blob, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	tmp := strings.TrimSuffix(path, filepath.Ext(path)) + ".json.part"
	if err := os.WriteFile(tmp, blob, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadStatus 读取并校验状态文件；尚未写入返回 (nil, nil)。
func ReadStatus(path string, expectedPID int) (*StatusDocument, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var doc StatusDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, statusError("parse_status", "状态文件不是合法 JSON: %v", err)
	}
	if doc.PID <= 0 {
		return nil, statusError("parse_status", "状态文件缺少 pid")
	}
	if expectedPID > 0 && doc.PID != expectedPID {
		return nil, statusError("parse_status", "状态文件来自其它 helper（pid=%d，期望 %d）", doc.PID, expectedPID)
	}
	if doc.TSMS <= 0 {
		return nil, statusError("parse_status", "状态文件缺少 ts_ms")
	}
	return &doc, nil
}

func readLogTail(path string, limit int) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("<无法读取日志 %s: %v>", path, err)
	}
	if len(raw) > limit {
		raw = raw[len(raw)-limit:]
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "<空>"
	}
	return text
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func hardenStagingDir(dir string) error {
	if err := winacl.HardenDir(dir); err != nil {
		return fmt.Errorf("收紧卸载 staging ACL 失败: %w", err)
	}
	return nil
}

// purgeStagingRoot 返回 ProgramData 下与 DataDir 同级的独立 purge staging 根目录。
// 绝不放 %TEMP% / os.TempDir()（沙箱 dropper 特征）；也不能放 DataDir 或 InstallDir
// 内：helper 运行期锁住自身 exe，会导致被删目录 RemoveAll 失败并误报
// RC_REMOVE_FAILED。同级目录不受安装目录/数据目录删除影响，helper 自身 staging
// 仍由 ScheduleDeleteTree 走 MoveFileEx 延迟删除。
func purgeStagingRoot(dataDir string) string {
	programData := strings.TrimRight(strings.TrimSpace(os.Getenv("ProgramData")), `\/`)
	if programData == "" {
		programData = `C:\ProgramData`
	}
	cleaned := strings.TrimRight(strings.TrimSpace(dataDir), `\/`)
	if cleaned == "" {
		return filepath.Join(programData, "ObservatoryGo-purge-staging")
	}
	parent := filepath.Dir(filepath.Clean(cleaned))
	base := filepath.Base(filepath.Clean(cleaned))
	if parent == "" || parent == "." || base == "" || base == "." || base == string(filepath.Separator) {
		return filepath.Join(programData, "ObservatoryGo-purge-staging")
	}
	return filepath.Join(parent, base+"-purge-staging")
}

func stageHelper(installDir, dataDir string, now time.Time) (string, error) {
	if !dirExists(installDir) {
		return "", fmt.Errorf("安装目录不存在: %s", installDir)
	}
	source := filepath.Join(installDir, ExeName)
	if !fileExists(source) {
		return "", fmt.Errorf("安装目录缺少 %s: %s", ExeName, installDir)
	}
	// 每次在 ProgramData 独立根目录下用 MkdirTemp 建新目录（防预建/撞名），并在
	// 复制 exe 前收紧 ACL 到 SYSTEM+Administrators，避免本地用户可写的目录里运行
	// SYSTEM helper（TOCTOU 提权面）。
	stagingRootBase := purgeStagingRoot(dataDir)
	if err := os.MkdirAll(stagingRootBase, 0o700); err != nil {
		return "", fmt.Errorf("创建 purge staging 根目录失败: %w", err)
	}
	if err := hardenStagingDir(stagingRootBase); err != nil {
		return "", err
	}
	stagingRoot, err := os.MkdirTemp(stagingRootBase, fmt.Sprintf("ObservatoryGo-purge-%07d-", now.UnixMilli()%10_000_000))
	if err != nil {
		return "", fmt.Errorf("创建 staging 根目录失败: %w", err)
	}
	if err := hardenStagingDir(stagingRoot); err != nil {
		_ = os.RemoveAll(stagingRoot)
		return "", err
	}
	staged := stagingRoot
	if err := copyFile(source, filepath.Join(staged, ExeName)); err != nil {
		_ = os.RemoveAll(staged)
		return "", fmt.Errorf("复制卸载 helper 失败: %w", err)
	}
	versionSrc := filepath.Join(installDir, VersionFile)
	if fileExists(versionSrc) {
		_ = copyFile(versionSrc, filepath.Join(staged, VersionFile))
	}
	if !fileExists(filepath.Join(staged, ExeName)) {
		return "", errors.New("复制后的 staging 目录缺少可执行文件")
	}
	log.Printf("uninstall helper staged: %s", staged)
	return staged, nil
}

// PerformOptions 远程卸载准备阶段的注入面。
type PerformOptions struct {
	InstallDir string
	DataDir    string
	CurrentPID int
	Ack        func(ctx context.Context, commandID string, helperPID int) error
	UplinkAck  func(ctx context.Context, commandID string) error
	Now        func() time.Time
}

// PerformRemote 远程卸载唯一入口：stage → 起 helper → 等 ok=true → ack。
// 返回 helper pid；任何失败都返回错误（调用方上报 uninstall_failed 并保持服务在线）。
func PerformRemote(ctx context.Context, opts PerformOptions, commandID string) (int, error) {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if opts.InstallDir == "" || opts.DataDir == "" {
		return 0, errors.New("安装目录或数据目录未配置")
	}
	statusPath := filepath.Join(opts.DataDir, StatusFile)
	if err := os.Remove(statusPath); err != nil && !os.IsNotExist(err) {
		// 旧状态文件删不掉会导致后续 helper 永远被 expectedPID 校验拒掉。
		return 0, fmt.Errorf("清理旧卸载状态文件失败: %w", err)
	}
	staged, err := stageHelper(opts.InstallDir, opts.DataDir, now())
	if err != nil {
		return 0, err
	}
	args := []string{
		"--purge-helper",
		"--wait-pid", strconv.Itoa(opts.CurrentPID),
		"--install-dir", opts.InstallDir,
		"--data-dir", opts.DataDir,
		"--confirm-file", statusPath,
	}
	logPath := filepath.Join(staged, "purge.log")
	pid, err := spawnUninstallHelper(filepath.Join(staged, ExeName), args, staged, logPath)
	if err != nil {
		return 0, fmt.Errorf("无法启动卸载 helper: %w", err)
	}
	log.Printf("uninstall helper started pid=%d (log %s)", pid, logPath)
	if err := confirmUninstallHelper(ctx, statusPath, pid, logPath, ConfirmationS); err != nil {
		return 0, err
	}
	log.Printf("uninstall helper confirmed pid=%d status=%s", pid, statusPath)
	if err := acknowledgeUninstall(opts.Ack, opts.UplinkAck, commandID, pid, time.Sleep); err != nil {
		// 中止已等待中的 helper：否则它在 WaitPIDTimeoutS 超时后仍会按原逻辑
		// “继续清理”停服删目录，造成未获服务端确认的幽灵机。
		if termErr := terminateHelperProcess(pid); termErr != nil {
			log.Printf("终止未获服务端确认的卸载 helper pid=%d 失败: %v", pid, termErr)
		}
		return 0, err
	}
	return pid, nil
}

// acknowledgeUninstall 先 HTTP ack（最多 3 次，1s/2s 退避），失败再走 UplinkAck
// 兜底。两者最终都失败时必须返回 error 中止停服，绝不在服务端未确认时把设备
// 清空成幽灵机（先确认再停服铁律）。
func acknowledgeUninstall(
	ack func(ctx context.Context, commandID string, helperPID int) error,
	uplinkAck func(ctx context.Context, commandID string) error,
	commandID string,
	helperPID int,
	sleep func(time.Duration),
) error {
	var httpErr error
	if ack == nil {
		httpErr = errors.New("卸载 HTTP 回执函数未配置")
	} else {
		for attempt := 1; attempt <= 3; attempt++ {
			ackCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			httpErr = ack(ackCtx, commandID, helperPID)
			cancel()
			if httpErr == nil {
				return nil
			}
			log.Printf("卸载 HTTP 回执第 %d 次失败：%v", attempt, httpErr)
			if attempt < 3 && sleep != nil {
				sleep(time.Duration(attempt) * time.Second)
			}
		}
	}
	if uplinkAck != nil {
		upCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		uerr := uplinkAck(upCtx, commandID)
		cancel()
		if uerr == nil {
			log.Printf("卸载上行信封兜底回执已送达")
			return nil
		}
		log.Printf("卸载上行信封兜底回执也失败：%v", uerr)
		return fmt.Errorf("卸载服务端确认失败（HTTP 回执与上行信封均失败，已中止停服）：HTTP=%v；Uplink=%w", httpErr, uerr)
	}
	return fmt.Errorf("卸载 HTTP 回执失败且无可用上行信封兜底，已中止停服：%w", httpErr)
}

// readStatusForConfirm 状态文件读取入口（单测可注入以覆盖瞬时 IO 错误重试）。
var (
	readStatusForConfirm   = ReadStatus
	spawnUninstallHelper   = winproc.SpawnDetached
	confirmUninstallHelper = awaitConfirmation
	terminateHelperProcess = func(pid int) error {
		proc, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		return proc.Kill()
	}
)

func awaitConfirmation(ctx context.Context, statusPath string, helperPID int, logPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return statusError("wait_for_ready_status", "卸载 helper 等待被取消: %v", ctx.Err())
		default:
		}
		doc, err := readStatusForConfirm(statusPath, helperPID)
		if err != nil {
			var statusErr *StatusError
			if errors.As(err, &statusErr) {
				return err // 损坏/来自其它 helper：确定性失败，重试无意义
			}
			// 原子替换瞬间/杀软短暂锁文件等瞬时 IO 错误：与 Python 一致，下一轮再读。
			log.Printf("读取卸载状态文件瞬时失败（下一轮重试）: %v", err)
			doc = nil
		}
		if doc != nil {
			if doc.OK {
				return nil
			}
			msg := "卸载 helper 报告失败"
			if doc.Error != nil && *doc.Error != "" {
				msg = *doc.Error
			}
			return statusError("wait_for_ready_status", "%s", msg)
		}
		if !winproc.ProcessAlive(helperPID) {
			return statusError(
				"wait_for_ready_status",
				"卸载 helper 在确认前退出（pid=%d，日志尾部：%s）",
				helperPID,
				readLogTail(logPath, purgeLogTailLimit),
			)
		}
		time.Sleep(ConfirmationPollS)
	}
	return statusError(
		"wait_for_ready_status",
		"卸载 helper 在 %.0fs 内未确认（status=%s，日志尾部：%s）",
		timeout.Seconds(),
		statusPath,
		readLogTail(logPath, purgeLogTailLimit),
	)
}

// ---------------------------------------------------------------- manager ---

// Options 卸载管理器装配参数。
type Options struct {
	InstallDir string
	DataDir    string
	CurrentPID int
	Emit       func(event string, data map[string]any)
	Shutdown   func(reason string)
	Ack        func(ctx context.Context, commandID string, helperPID int) error
	UplinkAck  func(ctx context.Context, commandID string) error
	Now        func() time.Time
	// TryLock/Unlock 进程级维护互斥（更新/卸载/重启只能有一个在进行）。
	TryLock func() bool
	Unlock  func()
}

// Manager uninstall 命令处理器（并发保护 + 后台任务）。
type Manager struct {
	opts    Options
	running atomic.Bool
	perform func(context.Context, PerformOptions, string) (int, error)
}

func NewManager(opts Options) *Manager { return &Manager{opts: opts, perform: PerformRemote} }

// Handle 立即返回 {started:true}，后台执行远程卸载；失败上报 uninstall_failed。
func (m *Manager) Handle(cmd *command.Command) *command.Result {
	if cmd == nil {
		return &command.Result{OK: false, Error: "命令为空", ErrorCode: command.ERROR_BAD_REQUEST}
	}
	if !m.running.CompareAndSwap(false, true) {
		return &command.Result{OK: false, Error: "已有卸载在进行中", ErrorCode: command.ERROR_BAD_REQUEST}
	}
	if m.opts.TryLock != nil && !m.opts.TryLock() {
		m.running.Store(false)
		return &command.Result{OK: false, Error: "已有更新、卸载或重启在进行中", ErrorCode: command.ERROR_BAD_REQUEST}
	}
	commandID := cmd.ID
	go m.run(commandID)
	return &command.Result{OK: true, Result: map[string]any{"started": true}}
}

func (m *Manager) run(commandID string) {
	defer func() {
		m.running.Store(false)
		if m.opts.Unlock != nil {
			m.opts.Unlock()
		}
	}()
	perform := m.perform
	if perform == nil {
		perform = PerformRemote
	}
	pid, err := perform(context.Background(), PerformOptions{
		InstallDir: m.opts.InstallDir,
		DataDir:    m.opts.DataDir,
		CurrentPID: m.opts.CurrentPID,
		Ack:        m.opts.Ack,
		UplinkAck:  m.opts.UplinkAck,
		Now:        m.opts.Now,
	}, commandID)
	if err != nil {
		log.Printf("uninstall aborted, service stays online: %v", err)
		if m.opts.Emit != nil {
			m.opts.Emit("uninstall_failed", map[string]any{"reason": err.Error()})
		}
		return
	}
	log.Printf("uninstall helper confirmed pid=%d; shutting down service", pid)
	if m.opts.Shutdown != nil {
		m.opts.Shutdown("uninstall")
	}
}

// ---------------------------------------------------------------- helper ----

// PurgeOptions purge helper 参数（--purge-helper）。
type PurgeOptions struct {
	WaitPID     int
	InstallDir  string
	DataDir     string
	ConfirmFile string
	Service     serviceOps
	RunCommand  commandRunner // 测试注入；nil = 默认外部命令执行
	ExitProcess func(int)     // 测试注入；nil = 直接返回
	Now         func() time.Time
	Sleep       func(time.Duration)
}

// serviceOps 服务控制注入面（生产为 internal/service，测试可替换）。
type serviceOps interface {
	Stop() (bool, error)
	Remove() (bool, error)
	Exists() (bool, error)
}

type realService struct{}

func (realService) Stop() (bool, error)   { return service.Stop() }
func (realService) Remove() (bool, error) { return service.Remove() }
func (realService) Exists() (bool, error) {
	_, exists, err := service.Status()
	return exists, err
}

// RunPurgeHelper 是 --purge-helper 的真实入口，返回 RC_* 退出码。
func RunPurgeHelper(waitPID int, installDir, dataDir, confirmFile string) int {
	return runPurgeHelper(PurgeOptions{
		WaitPID:     waitPID,
		InstallDir:  installDir,
		DataDir:     dataDir,
		ConfirmFile: confirmFile,
		Now:         time.Now,
		Sleep:       time.Sleep,
	})
}

func runPurgeHelper(opts PurgeOptions) int {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	pid := os.Getpid()
	log.Printf("[purge-helper pid=%d] start install_dir=%s data_dir=%s status=%s wait_pid=%d",
		pid, opts.InstallDir, opts.DataDir, opts.ConfirmFile, opts.WaitPID)
	okDoc := StatusDocument{OK: true, PID: pid, TSMS: now().UnixMilli()}
	if err := WriteStatus(opts.ConfirmFile, okDoc); err != nil {
		log.Printf("could not write uninstall status file: %v", err)
		return RC_CONFIRM_FAILED
	}
	log.Printf("[purge-helper pid=%d] status ok=true 已写入", pid)

	if !winproc.WaitForProcessExit(opts.WaitPID, WaitPIDTimeoutS) {
		log.Printf("旧服务进程 %d 在 %.0fs 内未退出，继续清理", opts.WaitPID, WaitPIDTimeoutS.Seconds())
	}

	svc := opts.Service
	if svc == nil {
		svc = realService{}
	}
	status := RC_OK
	if ok, err := svc.Stop(); err != nil || !ok {
		log.Printf("stop service failed: ok=%v err=%v", ok, err)
		status = RC_SERVICE_FAILED
	}
	if removed, err := svc.Remove(); err != nil || !removed {
		log.Printf("remove service failed: removed=%v err=%v", removed, err)
		status = RC_SERVICE_FAILED
	} else {
		// DeleteService 是异步的：等它脱离服务表（最多 10s）。
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if exists, serr := svc.Exists(); serr == nil && !exists {
				break
			}
			sleep(500 * time.Millisecond)
		}
	}
	removeFootprint(opts.InstallDir, opts.DataDir, opts.RunCommand)
	removeSiblingLeftovers(opts.InstallDir, opts.DataDir, sleep)
	if !removeTree(opts.InstallDir, sleep) {
		status = RC_REMOVE_FAILED
	}
	if !removeTree(opts.DataDir, sleep) {
		status = RC_REMOVE_FAILED
	}
	if status != RC_OK {
		message := fmt.Sprintf("卸载清理未完全成功（rc=%d），详见系统日志与临时目录 purge 日志", status)
		// 数据目录可能已被成功删除：此时再写状态文件会把它重新建出来，只在
		// 确认目录仍存在时回写 ok=false。
		if dirExists(filepath.Dir(opts.ConfirmFile)) {
			_ = WriteStatus(opts.ConfirmFile, StatusDocument{
				OK: false, PID: pid, TSMS: now().UnixMilli(), Error: &message,
			})
		} else {
			log.Printf("数据目录已删除，跳过回写失败状态（%s）", message)
		}
	}
	// 自己的 staging（ProgramData 下独立 purge 目录）在运行中删不掉：登记重启时删除。
	// 同时登记 purge-staging 父目录（此时其子项均已排入删除队列，重启后会变空目录）。
	if exe, err := os.Executable(); err == nil {
		helperDir := filepath.Dir(exe)
		winproc.ScheduleDeleteTree(helperDir)
		parent := filepath.Dir(helperDir)
		if strings.EqualFold(filepath.Base(parent), "ObservatoryGo-purge-staging") || parent == purgeStagingRoot(opts.DataDir) {
			winproc.ScheduleDeleteTree(parent)
		}
	}
	if dirExists(opts.DataDir) {
		winproc.ScheduleDeleteTree(opts.DataDir)
	}
	if dirExists(opts.InstallDir) {
		winproc.ScheduleDeleteTree(opts.InstallDir)
	}
	log.Printf("uninstall finished (status=%d)", status)
	log.Printf("[purge-helper pid=%d] finished status=%d", pid, status)
	if opts.ExitProcess != nil {
		opts.ExitProcess(status)
	}
	return status
}

// commandRunner 执行外部命令；超时通过 ctx 与 RunExe 双重限制，防止清理卡死。
type commandRunner func(ctx context.Context, exe string, args ...string) (string, error)

func defaultFootprintCommandRunner(ctx context.Context, exe string, args ...string) (string, error) {
	timeout := 20 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 && remaining < timeout {
			timeout = remaining
		}
	}
	out, code, err := winproc.RunExe(exe, args, timeout)
	if err != nil {
		return out, err
	}
	if code != 0 {
		return out, fmt.Errorf("退出码 %d: %s", code, out)
	}
	return out, nil
}

func psSingleQuoted(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func powershellPath() string {
	systemRoot := strings.TrimRight(os.Getenv("SystemRoot"), "\\/")
	if systemRoot == "" {
		systemRoot = "C:\\Windows"
	}
	return filepath.Join(systemRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
}

// removeFootprint 清理 Go 安装器/运行期留下的防火墙、Defender 排除项和注册表键。
// 每一步均 best-effort（失败只记日志），单步 20s 超时防卡死。
func removeFootprint(installDir, dataDir string, run commandRunner) {
	if run == nil {
		run = defaultFootprintCommandRunner
	}
	psExe := powershellPath()
	steps := []struct {
		name   string
		script string
	}{
		{
			// 只匹配 ObservatoryGo，避免并存部署时误删 Python 主机端的 Observatory 规则。
			name: "firewall rules",
			script: "Get-NetFirewallRule -ErrorAction SilentlyContinue | " +
				"Where-Object { $_.DisplayName -like '*ObservatoryGo*' -or $_.Name -like '*ObservatoryGo*' } | " +
				"Remove-NetFirewallRule -ErrorAction SilentlyContinue",
		},
		{
			// 仅当排除路径精确等于 Go InstallDir/DataDir（忽略大小写与末尾斜杠）时移除，
			// 绝不按 Observatory 模糊匹配，避免误删 Python 版或其它目录排除项。
			name: "defender exclusions",
			script: "$targets = @(" + psSingleQuoted(installDir) + ", " + psSingleQuoted(dataDir) + ") | " +
				"Where-Object { $_ -and $_.Length -gt 3 }; " +
				"$prefs = Get-MpPreference -ErrorAction SilentlyContinue; " +
				"foreach ($p in @($prefs.ExclusionPath)) { if ($p) { $norm = $p.TrimEnd([char]92); " +
				"foreach ($t in $targets) { if ($norm -ieq $t.TrimEnd([char]92)) { " +
				"Remove-MpPreference -ExclusionPath $p -ErrorAction SilentlyContinue } } } }",
		},
		{
			name: "registry keys",
			script: "Remove-Item -LiteralPath 'HKLM:\\SOFTWARE\\ObservatoryGo' -Recurse -Force -ErrorAction SilentlyContinue; " +
				"Remove-Item -LiteralPath 'HKLM:\\SOFTWARE\\WOW6432Node\\ObservatoryGo' -Recurse -Force -ErrorAction SilentlyContinue",
		},
	}
	for _, step := range steps {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		out, err := run(ctx, psExe, "-NoProfile", "-NonInteractive", "-Command", step.script)
		cancel()
		if err != nil {
			log.Printf("purge footprint cleanup (%s) failed (best-effort): %v %s", step.name, err, strings.TrimSpace(out))
		}
	}
}

func removeTree(root string, sleep func(time.Duration)) bool {
	if root == "" {
		return true
	}
	for attempt := 1; attempt <= RemoveAttempts; attempt++ {
		if !dirExists(root) {
			return true
		}
		_ = os.RemoveAll(root)
		if !dirExists(root) {
			log.Printf("removed %s", root)
			return true
		}
		sleep(time.Duration(attempt) * RemoveBackoffS)
	}
	log.Printf("could not remove %s after %d attempts (rescheduled for reboot)", root, RemoveAttempts)
	winproc.ScheduleDeleteTree(root)
	return false
}

// removeSiblingLeftovers 清理更新/安装/推流器留下的兄弟残留目录与 %TEMP% 临时包。
// 全部限定在精确的 ObservatoryGo 前缀模式，绝不触碰 Python 端目录。
func removeSiblingLeftovers(installDir, dataDir string, sleep func(time.Duration)) {
	patterns := make([]string, 0, 6)
	dataClean := strings.TrimRight(strings.TrimSpace(dataDir), `\/`)
	if dataClean != "" {
		parent := filepath.Dir(dataClean)
		patterns = append(patterns,
			filepath.Join(parent, "ObservatoryGo.old-*"),
			filepath.Join(parent, "ObservatoryGo.failed-*"),
		)
	}
	installClean := strings.TrimRight(strings.TrimSpace(installDir), `\/`)
	if installClean != "" {
		patterns = append(patterns, filepath.Join(filepath.Dir(installClean), "ObservatoryGo.bak-*"))
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			_ = removeTree(match, sleep)
		}
	}
	// %TEMP%\obs-relay-pkg-*.zip 与安装目录旁的 obs-relay-agent.exe.old（若存在）
	if tempDir := strings.TrimSpace(os.TempDir()); tempDir != "" {
		if zips, err := filepath.Glob(filepath.Join(tempDir, "obs-relay-pkg-*.zip")); err == nil {
			for _, z := range zips {
				_ = os.Remove(z)
				if fileExists(z) {
					winproc.ScheduleDeleteTree(z)
				}
			}
		}
	}
	if installClean != "" {
		oldRelay := filepath.Join(installClean, "obs-relay-agent.exe.old")
		if fileExists(oldRelay) {
			_ = os.Remove(oldRelay)
			if fileExists(oldRelay) {
				winproc.ScheduleDeleteTree(oldRelay)
			}
		}
	}
}

// CleanupLocalFootprint 供本地 --uninstall 清理防火墙、Defender 排除项、注册表与兄弟残留目录。
func CleanupLocalFootprint(installDir, dataDir string) {
	removeFootprint(installDir, dataDir, nil)
	removeSiblingLeftovers(installDir, dataDir, time.Sleep)
}
