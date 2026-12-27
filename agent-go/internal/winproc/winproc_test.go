package winproc

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestRunEcho(t *testing.T) {
	out := Run("echo hello", 10*time.Second)
	if out.TimedOut || out.ExitCode == nil || *out.ExitCode != 0 {
		t.Fatalf("echo 失败: %+v", out)
	}
	if !strings.Contains(out.Stdout, "hello") {
		t.Fatalf("stdout 不符: %q", out.Stdout)
	}
	if out.StdoutTruncated || out.StderrTruncated {
		t.Fatalf("不应截断")
	}
}

func TestRunNestedQuotes(t *testing.T) {
	cmd := `"C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -Command "Write-Output ok-quoted"`
	out := Run(cmd, 15*time.Second)
	if out.TimedOut || out.ExitCode == nil || *out.ExitCode != 0 {
		t.Fatalf("带嵌套引号命令失败: %+v", out)
	}
	if !strings.Contains(out.Stdout, "ok-quoted") {
		t.Fatalf("stdout 未包含预期输出: %q (stderr=%q)", out.Stdout, out.Stderr)
	}
}

func TestRunExitCode(t *testing.T) {
	out := Run("exit 7", 10*time.Second)
	if out.ExitCode == nil || *out.ExitCode != 7 {
		t.Fatalf("exit code 不符: %+v", out)
	}
}

// 超时强杀：60s 的 ping 只给 2s 预算。
func TestRunTimeoutKillsTree(t *testing.T) {
	out := Run("ping -n 60 127.0.0.1", 2*time.Second)
	if !out.TimedOut {
		t.Fatalf("应标记超时: %+v", out)
	}
	if out.ExitCode != nil {
		t.Fatalf("超时路径 exit_code 应为 null: %+v", out.ExitCode)
	}
	if out.DurationMS < 1500 || out.DurationMS > 9000 {
		t.Fatalf("超时时长不符: %dms", out.DurationMS)
	}
}

// 0.3.20 语义：根进程秒退但孙进程握着管道 → EOF 兜底杀树，不永久挂死。
func TestRunGrandchildPipeNotStuck(t *testing.T) {
	// start /b 派生常驻孙进程后根 cmd 立即退出；孙进程持有 stdout。
	start := time.Now()
	out := Run("start /b cmd /c ping -n 60 127.0.0.1", 30*time.Second)
	elapsed := time.Since(start)
	if elapsed > 15*time.Second {
		t.Fatalf("孙进程握管道导致挂死（%.0fs）: %+v", elapsed.Seconds(), out)
	}
}

// CancelIoEx 必须能解除阻塞中的同步 ReadFile，drain goroutine 才能收尾。
func TestCancelableHandleUnblocksRead(t *testing.T) {
	var r, w windows.Handle
	if err := windows.CreatePipe(&r, &w, nil, 0); err != nil {
		t.Fatalf("CreatePipe: %v", err)
	}
	defer windows.CloseHandle(w)
	h := &cancelableHandle{h: r}
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		var n uint32
		err := windows.ReadFile(h.raw(), buf, &n, nil)
		h.close()
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	h.cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("取消后的 ReadFile 应返回错误或 EOF")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("CancelIoEx 未能解除 ReadFile 阻塞")
	}
	if h.raw() != 0 {
		t.Fatal("drain 退出后句柄应已关闭")
	}
}

// 输出截断：>256KiB 输出 → stdout 截到 256KiB 且 truncated=true。
func TestRunStdoutTruncation(t *testing.T) {
	out := Run("for /l %i in (1,1,50000) do @echo abcdefghijklmn", 30*time.Second)
	if !out.StdoutTruncated {
		t.Fatalf("应截断: len=%d", len(out.Stdout))
	}
	blob := []byte(out.Stdout)
	if len(blob) > StdoutLimit {
		t.Fatalf("截断后仍超限: %d", len(blob))
	}
}
