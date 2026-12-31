package uninstall

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/command"
)

func TestWriteAndReadStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), StatusFile)
	if doc, err := ReadStatus(path, 0); err != nil || doc != nil {
		t.Fatalf("不存在应返回 nil,nil: doc=%v err=%v", doc, err)
	}
	pid := os.Getpid()
	if err := WriteStatus(path, StatusDocument{OK: true, PID: pid, TSMS: time.Now().UnixMilli()}); err != nil {
		t.Fatalf("写状态失败: %v", err)
	}
	doc, err := ReadStatus(path, pid)
	if err != nil {
		t.Fatalf("读状态失败: %v", err)
	}
	if doc == nil || !doc.OK || doc.PID != pid {
		t.Fatalf("状态内容不符: %+v", doc)
	}
	if _, err := ReadStatus(path, pid+1); err == nil || !strings.Contains(err.Error(), "其它 helper") {
		t.Fatalf("pid 不匹配必须拒绝: %v", err)
	}
}

func TestReadStatusRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), StatusFile)
	if err := os.WriteFile(path, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadStatus(path, 0); err == nil {
		t.Fatal("损坏的 JSON 必须报错")
	}
	if err := os.WriteFile(path, []byte(`{"ok":true,"pid":0,"ts_ms":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadStatus(path, 0); err == nil {
		t.Fatal("缺 pid 必须报错")
	}
}

func TestAwaitConfirmationImmediateOK(t *testing.T) {
	path := filepath.Join(t.TempDir(), StatusFile)
	pid := os.Getpid()
	if err := WriteStatus(path, StatusDocument{OK: true, PID: pid, TSMS: time.Now().UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	if err := awaitConfirmation(t.Context(), path, pid, path+".log", 2*time.Second); err != nil {
		t.Fatalf("ok=true 应立即通过: %v", err)
	}
}

func TestAwaitConfirmationFailureReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), StatusFile)
	pid := os.Getpid()
	message := "helper 起不来"
	if err := WriteStatus(path, StatusDocument{OK: false, PID: pid, TSMS: time.Now().UnixMilli(), Error: &message}); err != nil {
		t.Fatal(err)
	}
	err := awaitConfirmation(t.Context(), path, pid, path+".log", 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "helper 起不来") {
		t.Fatalf("ok=false 应带错误原因: %v", err)
	}
}

func TestAwaitConfirmationRetriesTransientReadError(t *testing.T) {
	original := readStatusForConfirm
	t.Cleanup(func() { readStatusForConfirm = original })
	pid := os.Getpid()
	calls := 0
	readStatusForConfirm = func(path string, expected int) (*StatusDocument, error) {
		calls++
		if calls <= 2 {
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
		}
		return &StatusDocument{OK: true, PID: pid, TSMS: time.Now().UnixMilli()}, nil
	}
	if err := awaitConfirmation(t.Context(), "ignored", pid, "ignored.log", 2*time.Second); err != nil {
		t.Fatalf("瞬时读错误应重试直到成功: %v", err)
	}
	if calls != 3 {
		t.Fatalf("应重试 2 次后成功，实际读取 %d 次", calls)
	}
}

func TestAwaitConfirmationMalformedStatusFailsFast(t *testing.T) {
	path := filepath.Join(t.TempDir(), StatusFile)
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := awaitConfirmation(t.Context(), path, os.Getpid(), path+".log", 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "JSON") {
		t.Fatalf("损坏状态文件应立即失败: %v", err)
	}
}

func TestManagerRejectsConcurrent(t *testing.T) {
	manager := NewManager(Options{})
	if !manager.running.CompareAndSwap(false, true) {
		t.Fatal("初始应为空闲")
	}
	result := manager.Handle(&command.Command{ID: "u1", Type: "uninstall"})
	if result.OK || !strings.Contains(result.Error, "已有卸载在进行中") {
		t.Fatalf("并发卸载必须拒绝: %+v", result)
	}
}

func TestPurgeHelperWritesStatusAndCleans(t *testing.T) {
	root := t.TempDir()
	install := filepath.Join(root, "install")
	data := filepath.Join(root, "data")
	staged := filepath.Join(root, "staged")
	for _, dir := range []string{install, data, staged} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	confirm := filepath.Join(data, StatusFile)
	code := runPurgeHelper(PurgeOptions{
		WaitPID:     0,
		InstallDir:  install,
		DataDir:     data,
		ConfirmFile: confirm,
		Service:     fakeService{},
		RunCommand:  func(context.Context, string, ...string) (string, error) { return "", nil },
		Now:         time.Now,
		Sleep:       func(time.Duration) {},
	})
	if code != RC_OK {
		t.Fatalf("清理应成功: rc=%d", code)
	}
	for _, dir := range []string{install, data} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("目录应已删除: %s", dir)
		}
	}
}

type fakeService struct{}

func (fakeService) Stop() (bool, error)   { return true, nil }
func (fakeService) Remove() (bool, error) { return true, nil }
func (fakeService) Exists() (bool, error) { return false, nil }

func TestAcknowledgeUninstallSemantics(t *testing.T) {
	sleep := func(time.Duration) {}
	t.Run("both fail returns error", func(t *testing.T) {
		httpCalls, upCalls := 0, 0
		err := acknowledgeUninstall(
			func(context.Context, string, int) error { httpCalls++; return errors.New("http 401") },
			func(context.Context, string) error { upCalls++; return errors.New("uplink down") },
			"cmd-1", 123, sleep,
		)
		if err == nil || !strings.Contains(err.Error(), "已中止停服") {
			t.Fatalf("全部 ack 失败必须返回明确中止错误: %v", err)
		}
		if httpCalls != 3 || upCalls != 1 {
			t.Fatalf("调用次数不符: http=%d uplink=%d", httpCalls, upCalls)
		}
	})
	t.Run("uplink fallback succeeds", func(t *testing.T) {
		err := acknowledgeUninstall(
			func(context.Context, string, int) error { return errors.New("http down") },
			func(context.Context, string) error { return nil },
			"cmd-1", 123, sleep,
		)
		if err != nil {
			t.Fatalf("UplinkAck 成功应放行: %v", err)
		}
	})
	t.Run("no uplink and http fails returns error", func(t *testing.T) {
		if err := acknowledgeUninstall(func(context.Context, string, int) error { return errors.New("x") }, nil, "c", 1, sleep); err == nil {
			t.Fatal("无兜底且 HTTP 失败必须返回 error")
		}
		if err := acknowledgeUninstall(nil, nil, "c", 1, sleep); err == nil {
			t.Fatal("Ack 为 nil 且无兜底必须返回 error")
		}
	})
}

func TestPerformRemoteAckFailureTerminatesHelperAndAborts(t *testing.T) {
	origSpawn, origConfirm, origTerm := spawnUninstallHelper, confirmUninstallHelper, terminateHelperProcess
	t.Cleanup(func() {
		spawnUninstallHelper, confirmUninstallHelper, terminateHelperProcess = origSpawn, origConfirm, origTerm
	})
	t.Setenv("OBS_SKIP_ACL_HARDEN", "1")
	install := t.TempDir()
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(install, ExeName), []byte("fake-exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	const fakePID = 424242
	spawnUninstallHelper = func(string, []string, string, string) (int, error) { return fakePID, nil }
	confirmUninstallHelper = func(context.Context, string, int, string, time.Duration) error { return nil }
	terminated := 0
	terminateHelperProcess = func(pid int) error {
		if pid != fakePID {
			t.Fatalf("终止 pid 不符: %d", pid)
		}
		terminated++
		return nil
	}
	_, err := PerformRemote(context.Background(), PerformOptions{
		InstallDir: install,
		DataDir:    data,
		CurrentPID: os.Getpid(),
		Ack:        func(context.Context, string, int) error { return errors.New("401 unauthorized") },
		UplinkAck:  func(context.Context, string) error { return errors.New("ws closed") },
	}, "cmd-ack-fail")
	if err == nil {
		t.Fatal("ack 全失败时 PerformRemote 必须返回 error")
	}
	if terminated != 1 {
		t.Fatalf("ack 全失败时必须终止已启动的 purge helper（终止次数=%d）", terminated)
	}
}

func TestPurgeStagingRootUsesProgramDataSibling(t *testing.T) {
	t.Setenv("ProgramData", `C:\ProgramData`)
	dataDir := filepath.Join(`C:\ProgramData`, "ObservatoryGo")
	got := purgeStagingRoot(dataDir)
	want := filepath.Join(`C:\ProgramData`, "ObservatoryGo-purge-staging")
	if got != want {
		t.Fatalf("purge staging 根目录不符: got=%s want=%s", got, want)
	}
	if rel, err := filepath.Rel(dataDir, got); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("purge staging 不得位于 DataDir 内: %s", got)
	}
	if empty := purgeStagingRoot(""); empty != want {
		t.Fatalf("空 DataDir 应回退到 ProgramData 根: got=%s want=%s", empty, want)
	}
}

func TestStageHelperStagesOutsideDataDirAndTemp(t *testing.T) {
	t.Setenv("OBS_SKIP_ACL_HARDEN", "1")
	root := t.TempDir()
	tempDir := filepath.Join(root, "temp")
	install := filepath.Join(root, "install")
	data := filepath.Join(root, "ObservatoryGo")
	for _, dir := range []string{tempDir, install, data} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TEMP", tempDir)
	t.Setenv("TMP", tempDir)
	if err := os.WriteFile(filepath.Join(install, ExeName), []byte("fake-exe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install, VersionFile), []byte("0.3.60"), 0o600); err != nil {
		t.Fatal(err)
	}

	staged, err := stageHelper(install, data, time.Now())
	if err != nil {
		t.Fatalf("stageHelper 失败: %v", err)
	}
	base := filepath.Join(root, "ObservatoryGo-purge-staging")
	rel, err := filepath.Rel(base, staged)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("staging 应位于 DataDir 同级的 ProgramData purge 根下: staged=%s base=%s", staged, base)
	}
	if rel, err := filepath.Rel(data, staged); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("staging 不得位于 DataDir 内（helper 会锁住自身 exe 阻塞删除）: %s", staged)
	}
	if _, err := os.Stat(filepath.Join(staged, ExeName)); err != nil {
		t.Fatalf("staging 缺少 helper exe: %v", err)
	}
	if entries, err := os.ReadDir(tempDir); err != nil || len(entries) != 0 {
		t.Fatalf("不得使用 TEMP 作为 staging: entries=%v err=%v", entries, err)
	}
}

func TestManagerRunAbortsAndEmitsFailureWhenPerformFails(t *testing.T) {
	emitted := []string{}
	shutdownCalls := 0
	manager := NewManager(Options{
		Emit:     func(event string, _ map[string]any) { emitted = append(emitted, event) },
		Shutdown: func(string) { shutdownCalls++ },
	})
	manager.perform = func(context.Context, PerformOptions, string) (int, error) {
		return 0, errors.New("卸载服务端确认失败")
	}
	manager.run("cmd-fail")
	if shutdownCalls != 0 {
		t.Fatalf("perform 失败绝不允许 Shutdown（调用 %d 次）", shutdownCalls)
	}
	if len(emitted) != 1 || emitted[0] != "uninstall_failed" {
		t.Fatalf("perform 失败必须 emit uninstall_failed: %v", emitted)
	}
}

func TestRemoveFootprintTargetsOnlyGoFootprintBestEffort(t *testing.T) {
	installDir := `C:\Program Files\ObservatoryGo`
	dataDir := `C:\ProgramData\ObservatoryGo`
	type call struct {
		exe  string
		args []string
	}
	var calls []call
	run := func(_ context.Context, exe string, args ...string) (string, error) {
		calls = append(calls, call{exe: exe, args: args})
		return "", errors.New("simulated failure") // 全部失败也不影响返回
	}
	removeFootprint(installDir, dataDir, run)
	if len(calls) != 3 {
		t.Fatalf("应依次尝试防火墙/Defender/注册表 3 步清理，实际 %d 次", len(calls))
	}
	for i, c := range calls {
		joined := strings.Join(c.args, " ")
		if !strings.HasSuffix(strings.ToLower(c.exe), "powershell.exe") || !strings.Contains(joined, "-NonInteractive") {
			t.Fatalf("第 %d 步应调用非交互 PowerShell: exe=%s args=%v", i, c.exe, c.args)
		}
	}
	fwScript := strings.Join(calls[0].args, " ")
	if !strings.Contains(fwScript, "*ObservatoryGo*") || strings.Contains(fwScript, "'*Observatory*'") || !strings.Contains(fwScript, "Remove-NetFirewallRule") {
		t.Fatalf("防火墙清理必须只匹配 ObservatoryGo 规则，不能误删 Python 端规则: %s", fwScript)
	}
	defScript := strings.Join(calls[1].args, " ")
	if !strings.Contains(defScript, "Remove-MpPreference") || !strings.Contains(defScript, installDir) || !strings.Contains(defScript, dataDir) {
		t.Fatalf("Defender 清理必须针对 Go InstallDir/DataDir: %s", defScript)
	}
	regScript := strings.Join(calls[2].args, " ")
	if !strings.Contains(regScript, `HKLM:\SOFTWARE\ObservatoryGo`) || strings.Contains(regScript, `HKLM:\SOFTWARE\Observatory'`) {
		t.Fatalf("注册表清理只能删 ObservatoryGo 键，绝不能删 Python 的 Observatory 键: %s", regScript)
	}
}
