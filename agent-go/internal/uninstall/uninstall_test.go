package uninstall

import (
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
