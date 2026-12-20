package logging

import (
	stdlog "log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileAndConsoleOutput(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	l.Infof("hello %s", "world")
	l.Debugf("不该出现")
	// lumberjack 异步性弱（同步写），直接读回。
	raw, err := os.ReadFile(filepath.Join(dir, "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, "[INFO] hello world") || strings.Contains(s, "不该出现") {
		t.Fatalf("日志内容不符: %q", s)
	}
}

func TestBindStandardLogCapturesLogPrintf(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	oldWriter := stdlog.Writer()
	oldFlags := stdlog.Flags()
	t.Cleanup(func() {
		stdlog.SetOutput(oldWriter)
		stdlog.SetFlags(oldFlags)
	})
	l.BindStandardLog()
	stdlog.Printf("实时控制流开始 fps=%d", 5)
	raw, err := os.ReadFile(filepath.Join(dir, "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "[INFO] 实时控制流开始 fps=5") {
		t.Fatalf("标准 log 输出未进入日志文件: %q", string(raw))
	}
}

func TestRotationConfig(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	// 控制台模式不因 stdout 校验内容，仅确认文件写入器已挂上。
	l.Warnf("warn line")
	raw, _ := os.ReadFile(filepath.Join(dir, "agent.log"))
	if !strings.Contains(string(raw), "[WARN] warn line") {
		t.Fatalf("WARN 未落盘")
	}
}
