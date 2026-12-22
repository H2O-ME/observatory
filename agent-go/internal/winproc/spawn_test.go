package winproc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProcessAliveAndWait(t *testing.T) {
	if !ProcessAlive(os.Getpid()) {
		t.Fatal("当前进程应存活")
	}
	if ProcessAlive(0) || ProcessAlive(1 << 30) {
		t.Fatal("无效 pid 应判不存活")
	}
	if WaitForProcessExit(os.Getpid(), 50*time.Millisecond) {
		t.Fatal("当前进程 50ms 内不应退出")
	}
	if !WaitForProcessExit(0, time.Millisecond) {
		t.Fatal("pid=0 应视为已退出")
	}
}

func TestSameVolume(t *testing.T) {
	a := filepath.Join(t.TempDir(), "a")
	b := filepath.Join(t.TempDir(), "b")
	if !SameVolume(a, b) {
		t.Fatal("同一测试盘符应视为同卷")
	}
	if SameVolume(`C:\x`, `D:\y`) {
		t.Fatal("不同盘符不得视为同卷")
	}
}

func TestExeVersionAndRunExe(t *testing.T) {
	// 用 cmd.exe 验证 runCaptured：/c echo 走参数列表而非 shell 拼接。
	systemDrive := os.Getenv("SystemDrive")
	if systemDrive == "" {
		systemDrive = "C:"
	}
	cmdExe := filepath.Join(systemDrive, `Windows\System32\cmd.exe`)
	out, code, err := RunExe(cmdExe, []string{"/c", "echo", "hello-winproc"}, 10*time.Second)
	if err != nil || code != 0 {
		t.Fatalf("RunExe 失败: code=%d err=%v out=%q", code, err, out)
	}
	if !strings.Contains(out, "hello-winproc") {
		t.Fatalf("输出不符: %q", out)
	}
}