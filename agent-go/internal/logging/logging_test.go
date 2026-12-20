package logging

import (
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
