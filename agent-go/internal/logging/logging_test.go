package logging

import (
	"errors"
	stdlog "log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func captureStderr(t *testing.T) func() string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = f
	t.Cleanup(func() {
		os.Stderr = old
		_ = f.Close()
	})
	return func() string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
}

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

func TestSecretScrubberRedactsSensitiveValues(t *testing.T) {
	dir := t.TempDir()
	l, err := New(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	secret := "abcde" + "12345"
	l.Infof("request failed token=%s", secret)
	l.Warnf(`{"enroll_code": "ZZ998877"} normal=keep`)
	raw, err := os.ReadFile(filepath.Join(dir, "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.Contains(s, secret) || strings.Contains(s, "ZZ998877") {
		t.Fatalf("敏感值未脱敏: %q", s)
	}
	if !strings.Contains(s, "token=ab***45") || !strings.Contains(s, "normal=keep") {
		t.Fatalf("脱敏格式或普通字段不符: %q", s)
	}
}

func TestLogLevelFromEnvAndSetLevel(t *testing.T) {
	t.Setenv("OBS_LOG_LEVEL", "debug")
	dir := t.TempDir()
	l, err := New(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	l.Debugf("debug line")
	l.SetLevel(Error)
	l.Infof("info should be filtered")
	raw, _ := os.ReadFile(filepath.Join(dir, "agent.log"))
	s := string(raw)
	if !strings.Contains(s, "debug line") || strings.Contains(s, "info should be filtered") {
		t.Fatalf("级别过滤不符: %q", s)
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

func TestNewFallsBackToStderrWhenLogsDirUnusable(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	readStderr := captureStderr(t)
	l, err := New(blocker, false)
	if err != nil {
		t.Fatalf("日志目录不可用不应让 New 返回错误: %v", err)
	}
	l.Infof("fallback-line %d", 7)
	l.Close()
	out := readStderr()
	if !strings.Contains(out, "警告") || !strings.Contains(out, "fallback-line 7") {
		t.Fatalf("应告警并降级输出到 stderr: %q", out)
	}
}

func TestNewFallsBackToStderrWhenLogFileUnopenable(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "agent.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	readStderr := captureStderr(t)
	l, err := New(dir, false)
	if err != nil {
		t.Fatalf("日志文件无法打开不应让 New 返回错误: %v", err)
	}
	l.Warnf("still works")
	l.Close()
	out := readStderr()
	if !strings.Contains(out, "警告") || !strings.Contains(out, "still works") {
		t.Fatalf("应告警并降级输出到 stderr: %q", out)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestFallbackWriterDegradesOnWriteError(t *testing.T) {
	readStderr := captureStderr(t)
	w := &fallbackWriter{inner: failingWriter{err: errors.New("disk full")}}
	if n, err := w.Write([]byte("hello")); err != nil || n != 5 {
		t.Fatalf("降级写入应返回成功: n=%d err=%v", n, err)
	}
	if n, err := w.Write([]byte("again")); err != nil || n != 5 {
		t.Fatalf("二次写入应继续降级: n=%d err=%v", n, err)
	}
	out := readStderr()
	if strings.Count(out, "警告") != 1 {
		t.Fatalf("写入失败只应告警一次: %q", out)
	}
	if !strings.Contains(out, "hello") || !strings.Contains(out, "again") {
		t.Fatalf("降级后内容应输出到 stderr: %q", out)
	}
}
