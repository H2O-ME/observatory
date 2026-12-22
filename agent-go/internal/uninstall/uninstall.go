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

func stageHelper(installDir string, now time.Time) (string, error) {
	if !dirExists(installDir) {
		return "", fmt.Errorf("安装目录不存在: %s", installDir)
	}
	source := filepath.Join(installDir, ExeName)
	if !fileExists(source) {
		return "", fmt.Errorf("安装目录缺少 %s: %s", ExeName, installDir)
	}
	stagingRoot := filepath.Join(os.TempDir(), "ObservatoryGo-purge")
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		return "", fmt.Errorf("创建 staging 根目录失败: %w", err)
	}
	staged := filepath.Join(stagingRoot, fmt.Sprintf("purge-%07d", now.UnixMilli()%10_000_000))
	if err := os.RemoveAll(staged); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("清理旧 staging 失败: %w", err)
	}
	if err := os.MkdirAll(staged, 0o700); err != nil {
		return "", fmt.Errorf("创建 staging 目录失败: %w", err)
	}
	if err := copyFile(source, filepath.Join(staged, ExeName)); err != nil {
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
	_ = os.Remove(statusPath) // 丢弃上次可能残留的 ok=true
	staged, err := stageHelper(opts.InstallDir, now())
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
	logPath := staged + ".log"
	pid, err := winproc.SpawnDetached(filepath.Join(staged, ExeName), args, staged, logPath)
	if err != nil {
		return 0, fmt.Errorf("无法启动卸载 helper: %w", err)
	}
	log.Printf("uninstall helper started pid=%d (log %s)", pid, logPath)
	if err := awaitConfirmation(ctx, statusPath, pid, logPath, ConfirmationS); err != nil {
		return 0, err
	}
	log.Printf("uninstall helper confirmed pid=%d status=%s", pid, statusPath)
	if opts.Ack != nil {
		ackCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := opts.Ack(ackCtx, commandID, pid)
		cancel()
		if err != nil {
			// 网络问题不能阻止已确认的卸载：记录后继续停服，服务端会在
			// ACK 超时后标 unconfirmed（与 Python _uninstall_ack 一致）。
			log.Printf("卸载回执发送失败：%v", err)
		}
	}
	return pid, nil
}

func awaitConfirmation(ctx context.Context, statusPath string, helperPID int, logPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return statusError("wait_for_ready_status", "卸载 helper 等待被取消: %v", ctx.Err())
		default:
		}
		doc, err := ReadStatus(statusPath, helperPID)
		if err != nil {
			return err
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
	Now        func() time.Time
	// TryLock/Unlock 进程级维护互斥（更新/卸载/重启只能有一个在进行）。
	TryLock func() bool
	Unlock  func()
}

// Manager uninstall 命令处理器（并发保护 + 后台任务）。
type Manager struct {
	opts    Options
	running atomic.Bool
}

func NewManager(opts Options) *Manager { return &Manager{opts: opts} }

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
	pid, err := PerformRemote(context.Background(), PerformOptions{
		InstallDir: m.opts.InstallDir,
		DataDir:    m.opts.DataDir,
		CurrentPID: m.opts.CurrentPID,
		Ack:        m.opts.Ack,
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
	ExitProcess func(int) // 测试注入；nil = 直接返回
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
	if !removeTree(opts.InstallDir, sleep) {
		status = RC_REMOVE_FAILED
	}
	if !removeTree(opts.DataDir, sleep) {
		status = RC_REMOVE_FAILED
	}
	if status != RC_OK {
		message := fmt.Sprintf("卸载清理未完全成功（rc=%d），详见系统日志与临时目录 purge 日志", status)
		_ = WriteStatus(opts.ConfirmFile, StatusDocument{
			OK: false, PID: pid, TSMS: now().UnixMilli(), Error: &message,
		})
	}
	// 自己的 staging（临时目录）在运行中删不掉：登记重启时删除。
	if exe, err := os.Executable(); err == nil {
		winproc.ScheduleDeleteTree(filepath.Dir(exe))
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
