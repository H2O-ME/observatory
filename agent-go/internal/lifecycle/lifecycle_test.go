package lifecycle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/command"
)

func newDispatcher(opts Options) *command.Dispatcher {
	d := command.NewDispatcher(32)
	Register(d, opts)
	return d
}

func TestLogTailReturnsLastLinesAndValidatesRole(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "agent.log")
	var lines []string
	for i := 1; i <= 10; i++ {
		lines = append(lines, fmt.Sprintf("line-%d", i))
	}
	content := strings.Join(lines, "\r\n") + "\r\n"
	if err := os.WriteFile(logPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	d := newDispatcher(Options{LogPath: logPath})

	res := d.Dispatch(&command.Command{ID: "log-1", Type: "log_tail", Payload: map[string]any{"lines": int64(3)}})
	if !res.OK {
		t.Fatalf("log_tail 应成功: %+v", res)
	}
	got, _ := res.Result["lines"].([]string)
	if len(got) != 3 || got[0] != "line-8" || got[1] != "line-9" || got[2] != "line-10" {
		t.Fatalf("尾部行不符: %#v", got)
	}

	bad := d.Dispatch(&command.Command{ID: "log-2", Type: "log_tail", Payload: map[string]any{"role": "../secret"}})
	if bad.OK || bad.ErrorCode != command.ERROR_BAD_REQUEST || !strings.Contains(bad.Error, "非法的日志角色") {
		t.Fatalf("非法角色应 BAD_REQUEST: %+v", bad)
	}
	badSep := d.Dispatch(&command.Command{ID: "log-2b", Type: "log_tail", Payload: map[string]any{"role": `worker\1`}})
	if badSep.OK || badSep.ErrorCode != command.ERROR_BAD_REQUEST {
		t.Fatalf("含路径分隔符角色应 BAD_REQUEST: %+v", badSep)
	}
	other := d.Dispatch(&command.Command{ID: "log-2c", Type: "log_tail", Payload: map[string]any{"role": "update"}})
	if other.OK || other.ErrorCode != command.ERROR_BAD_REQUEST || !strings.Contains(other.Error, "不支持的日志角色") {
		t.Fatalf("其他非 agent 角色应明确 BAD_REQUEST: %+v", other)
	}

	// 隔离 SystemDrive，避免命中宿主真实用户 profile 下的 worker 日志。
	t.Setenv("SystemDrive", t.TempDir())
	worker := d.Dispatch(&command.Command{ID: "log-3", Type: "log_tail", Payload: map[string]any{"role": "worker-1"}})
	if !worker.OK {
		t.Fatalf("缺失 worker 日志应返回空列表: %+v", worker)
	}
	if got, _ := worker.Result["lines"].([]string); len(got) != 0 {
		t.Fatalf("worker 角色应返回空列表: %#v", got)
	}

	missing := newDispatcher(Options{LogPath: filepath.Join(dir, "nope.log")})
	resMissing := missing.Dispatch(&command.Command{ID: "log-4", Type: "log_tail", Payload: map[string]any{}})
	if !resMissing.OK {
		t.Fatalf("日志缺失应返回空而不是失败: %+v", resMissing)
	}
	if got, _ := resMissing.Result["lines"].([]string); len(got) != 0 {
		t.Fatalf("日志缺失应返回空列表: %#v", got)
	}
}

func TestLogTailWorkerRoleReadsUserProfileLog(t *testing.T) {
	drive := t.TempDir()
	logDir := filepath.Join(drive, "Users", "alice", "AppData", "Local", "Observatory", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	workerLog := filepath.Join(logDir, "worker-7.log")
	if err := os.WriteFile(workerLog, []byte("w-line-1\r\nw-line-2\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SystemDrive", drive)

	d := newDispatcher(Options{LogPath: filepath.Join(t.TempDir(), "agent.log")})
	res := d.Dispatch(&command.Command{ID: "log-worker-7", Type: "log_tail", Payload: map[string]any{
		"role": "worker-7", "lines": int64(1),
	}})
	if !res.OK {
		t.Fatalf("worker-7 日志应可读取: %+v", res)
	}
	got, _ := res.Result["lines"].([]string)
	if len(got) != 1 || got[0] != "w-line-2" {
		t.Fatalf("worker 日志尾部不符: %#v", got)
	}

	// 不存在的 worker-N：保持 Python 语义返回空列表（ok=true）。
	missing := d.Dispatch(&command.Command{ID: "log-worker-8", Type: "log_tail", Payload: map[string]any{"role": "worker-8"}})
	if !missing.OK {
		t.Fatalf("缺失 worker 日志应成功空列表: %+v", missing)
	}
	if lines, _ := missing.Result["lines"].([]string); len(lines) != 0 {
		t.Fatalf("缺失 worker 日志应返回空列表: %#v", lines)
	}

	// 非 worker-N 格式的 worker 角色（worker-abc）应 BAD_REQUEST。
	badWorker := d.Dispatch(&command.Command{ID: "log-worker-bad", Type: "log_tail", Payload: map[string]any{"role": "worker-abc"}})
	if badWorker.OK || badWorker.ErrorCode != command.ERROR_BAD_REQUEST {
		t.Fatalf("worker-abc 应 BAD_REQUEST: %+v", badWorker)
	}
}

func TestReadTailClampsLargeFileToTailBlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.log")
	var builder strings.Builder
	for i := 0; i < 20000; i++ {
		builder.WriteString("0123456789abcdef0123456789abcdef\n")
	}
	builder.WriteString("LAST-LINE\n")
	if err := os.WriteFile(path, []byte(builder.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadTail(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "LAST-LINE" {
		t.Fatalf("大文件尾部应为最后一行: %#v", got)
	}
}

func TestReloadConfigReturnsSnapshot(t *testing.T) {
	d := newDispatcher(Options{ConfigSnapshot: func() map[string]any {
		return map[string]any{"heartbeat_interval_s": int64(20), "exec_enabled": true}
	}})
	res := d.Dispatch(&command.Command{ID: "reload-1", Type: "reload_config", Payload: map[string]any{}})
	if !res.OK {
		t.Fatalf("reload_config 应成功: %+v", res)
	}
	cfg, _ := res.Result["config"].(map[string]any)
	if cfg["heartbeat_interval_s"] != int64(20) || cfg["exec_enabled"] != true {
		t.Fatalf("配置快照不符: %#v", cfg)
	}
}

func TestRestartAgentCommitsThenExitsNonZero(t *testing.T) {
	exitCh := make(chan int, 1)
	d := newDispatcher(Options{
		FlushWait: 20 * time.Millisecond,
		CommitRestart: func() (RestartOutcome, error) {
			return RestartOutcome{Registered: true, Recovery: true}, nil
		},
		Exit: func(code int) { exitCh <- code },
	})
	res := d.Dispatch(&command.Command{ID: "restart-1", Type: "restart_agent", Payload: map[string]any{}})
	if !res.OK {
		t.Fatalf("restart_agent 应成功: %+v", res)
	}
	if res.Result["restarting"] != true || res.Result["commit"] != true {
		t.Fatalf("restart 回执字段不符: %#v", res.Result)
	}
	mechs, _ := res.Result["mechanisms"].([]string)
	if len(mechs) != 2 || mechs[0] != "scm-recovery" || mechs[1] != "scm-start" {
		t.Fatalf("机制列表应为 scm-recovery+scm-start: %#v", mechs)
	}
	select {
	case code := <-exitCh:
		if code != 0 {
			t.Fatalf("安排 sc start 后退出码应为 0，得到 %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("提交成功后应延迟退出进程")
	}
}

func TestRestartAgentRejectedWhenBlocked(t *testing.T) {
	exitCalled := make(chan struct{}, 1)
	commitCalled := false
	d := newDispatcher(Options{
		RestartBlocker: func() string { return "更新进行中，拒绝重启" },
		CommitRestart: func() (RestartOutcome, error) {
			commitCalled = true
			return RestartOutcome{Registered: true, Recovery: true}, nil
		},
		Exit: func(int) { exitCalled <- struct{}{} },
	})
	res := d.Dispatch(&command.Command{ID: "restart-blocked", Type: "restart_agent", Payload: map[string]any{}})
	if res.OK || res.ErrorCode != command.ERROR_BAD_REQUEST || !strings.Contains(res.Error, "更新进行中") {
		t.Fatalf("更新中应 BAD_REQUEST 拒绝重启: %+v", res)
	}
	if commitCalled {
		t.Fatal("被阻止时不得登记重启机制")
	}
	select {
	case <-exitCalled:
		t.Fatal("被阻止时不得退出进程")
	case <-time.After(30 * time.Millisecond):
	}
}

func TestRestartAgentFailsWithoutAnyMechanism(t *testing.T) {
	exitCalled := make(chan struct{}, 1)
	d := newDispatcher(Options{
		FlushWait: 10 * time.Millisecond,
		CommitRestart: func() (RestartOutcome, error) {
			return RestartOutcome{}, nil
		},
		Exit: func(int) { exitCalled <- struct{}{} },
	})
	res := d.Dispatch(&command.Command{ID: "restart-2", Type: "restart_agent", Payload: map[string]any{}})
	if res.OK || res.ErrorCode != command.ERROR_INTERNAL || !strings.Contains(res.Error, "无法注册任何重启机制") {
		t.Fatalf("无机制时应报错: %+v", res)
	}
	select {
	case <-exitCalled:
		t.Fatal("提交失败不得退出进程")
	case <-time.After(60 * time.Millisecond):
	}
}

func TestPowerHandlersReportCommitAndFailure(t *testing.T) {
	var calls []bool
	fail := false
	emitted := make([]string, 0)
	d := newDispatcher(Options{
		RunPower: func(reboot bool, _ time.Duration) (string, error) {
			calls = append(calls, reboot)
			if fail {
				return "", errors.New("rc=5 拒绝访问")
			}
			return "", nil
		},
		Emit: func(event string, _ map[string]any) { emitted = append(emitted, event) },
		Now:  func() time.Time { return time.UnixMilli(1000) },
	})
	reboot := d.Dispatch(&command.Command{ID: "p1", Type: "reboot", Payload: map[string]any{}})
	if !reboot.OK || reboot.Result["reboot"] != true || reboot.Result["commit"] != true {
		t.Fatalf("reboot 回执不符: %+v", reboot)
	}
	poweroff := d.Dispatch(&command.Command{ID: "p2", Type: "poweroff", Payload: map[string]any{}})
	if !poweroff.OK || poweroff.Result["reboot"] != false {
		t.Fatalf("poweroff 回执不符: %+v", poweroff)
	}
	if len(calls) != 2 || calls[0] != true || calls[1] != false {
		t.Fatalf("reboot 标志传递不符: %#v", calls)
	}

	fail = true
	failed := d.Dispatch(&command.Command{ID: "p3", Type: "reboot", Payload: map[string]any{}})
	if failed.OK || failed.ErrorCode != command.ERROR_INTERNAL || !strings.Contains(failed.Error, "重启提交失败") {
		t.Fatalf("失败回执不符: %+v", failed)
	}
	if len(emitted) != 1 || emitted[0] != "power_failed" {
		t.Fatalf("失败应上报 power_failed 事件: %#v", emitted)
	}
}
