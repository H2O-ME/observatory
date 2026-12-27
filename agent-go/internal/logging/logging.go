// Package logging 受控端日志：滚动文件（2MiB×3）+ 控制台双写。
// 位置 %ProgramData%\ObservatoryGo\logs\agent.log（OBS_PROGRAM_DATA 覆盖根）；
// --console 模式下控制台也输出，服务模式只写文件（COMPATIBILITY.md §2/§14）。
package logging

import (
	"fmt"
	"io"
	stdlog "log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
)

// MaxSizeMB / MaxBackups 与 Python logging 配置对齐（2MiB × 3 个旧文件）。
const (
	MaxSizeMB  = 2
	MaxBackups = 3
)

// Level 日志级别（对齐 Python INFO 默认）。
type Level int

const (
	Debug Level = iota
	Info
	Warn
	Error
)

var levelNames = map[Level]string{Debug: "DEBUG", Info: "INFO", Warn: "WARN", Error: "ERROR"}

// Logger 线程安全的双写日志器。
type Logger struct {
	mu      sync.Mutex
	writers []io.Writer
	min     atomic.Int32
}

// New 构建日志器：文件滚动 + 可选控制台；日志目录/文件不可用时降级为
// console/stderr 输出而不是终止进程（对齐 Python core/logging.py）。
// 调用方负责 Close（仅控制台模式无需）。
func New(logsDir string, console bool) (*Logger, error) {
	l := &Logger{}
	l.min.Store(int32(Info))
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OBS_LOG_LEVEL"))) {
	case "debug":
		l.SetLevel(Debug)
	case "warn", "warning":
		l.SetLevel(Warn)
	case "error":
		l.SetLevel(Error)
	}
	fileReady := false
	if logsDir != "" {
		if err := os.MkdirAll(logsDir, 0o700); err != nil {
			fmt.Fprintf(os.Stderr, "警告：创建日志目录失败，降级为仅 stderr 输出：%v\n", err)
		} else {
			logPath := filepath.Join(logsDir, "agent.log")
			// 预检打开（不截断）：失败时 New 不报错，降级为 console/stderr。
			probe, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
			if err != nil {
				fmt.Fprintf(os.Stderr, "警告：无法创建日志文件 %s，降级为仅 stderr 输出：%v\n", logPath, err)
			} else {
				_ = probe.Close()
				l.writers = append(l.writers, &fallbackWriter{inner: &lumberjack.Logger{
					Filename:   logPath,
					MaxSize:    MaxSizeMB,
					MaxBackups: MaxBackups,
					Compress:   false,
				}})
				fileReady = true
			}
		}
	}
	if console {
		l.writers = append(l.writers, plainWriter{os.Stdout})
	}
	if !fileReady && !console {
		// 文件日志不可用时至少输出到 stderr，保证现场可观测性。
		l.writers = append(l.writers, plainWriter{os.Stderr})
	}
	return l, nil
}

// plainWriter 包装标准输出/错误，避免 Close 把进程级 stdout/stderr 关掉。
type plainWriter struct{ w io.Writer }

func (p plainWriter) Write(b []byte) (int, error) { return p.w.Write(b) }

// fallbackWriter 写入滚动文件；首次写入失败后告警一次并永久降级到 stderr。
type fallbackWriter struct {
	inner  io.Writer
	failed atomic.Bool
}

func (w *fallbackWriter) Write(p []byte) (int, error) {
	if !w.failed.Load() {
		if _, err := w.inner.Write(p); err == nil {
			return len(p), nil
		} else if w.failed.CompareAndSwap(false, true) {
			fmt.Fprintf(os.Stderr, "警告：日志文件写入失败，降级为 stderr 输出：%v\n", err)
		}
	}
	_, _ = os.Stderr.Write(p)
	return len(p), nil
}

func (w *fallbackWriter) Close() error {
	if closer, ok := w.inner.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// SetLevel 调整输出门槛（OBS_LOG_LEVEL 在 New 中解析；并发安全）。
func (l *Logger) SetLevel(level Level) { l.min.Store(int32(level)) }

// secretValueRE 对齐 Python core/logging.py SecretScrubber：落盘前兜底脱敏
// "token=…" / "enroll_code": "…" 之类敏感值，避免错误文本回显导致泄漏。
var secretValueRE = regexp.MustCompile(
	`(?i)\b(install_token|device_token|access_token|token|authorization|secret|password|enroll_code)(\s*['"]?\s*[:=]\s*['"]?)([^\s'",;)\]}]+)`,
)

// bearerRE 匹配 Authorization: Bearer <token> 里的实际令牌（上面的键值正则
// 遇到空格只截到 "Bearer" 本身）。
var bearerRE = regexp.MustCompile(`(?i)\b(bearer\s+)([A-Za-z0-9._~+/=-]{6,})`)

func scrubSecrets(message string) string {
	if !strings.Contains(strings.ToLower(message), "token") &&
		!strings.Contains(strings.ToLower(message), "secret") &&
		!strings.Contains(strings.ToLower(message), "password") &&
		!strings.Contains(strings.ToLower(message), "code") &&
		!strings.Contains(strings.ToLower(message), "authorization") &&
		!strings.Contains(strings.ToLower(message), "bearer") {
		return message
	}
	out := secretValueRE.ReplaceAllStringFunc(message, func(match string) string {
		parts := secretValueRE.FindStringSubmatch(match)
		if len(parts) < 4 {
			return match
		}
		value := parts[3]
		redacted := "***"
		if len(value) > 4 {
			redacted = value[:2] + "***" + value[len(value)-2:]
		}
		return parts[1] + parts[2] + redacted
	})
	return bearerRE.ReplaceAllString(out, "${1}***")
}

// BindStandardLog 把标准库 log.Printf 的输出接到本日志器。受控端各包用
// log.Printf 输出诊断（控制会话起停、采集失败、上传重试等）；服务模式下
// stderr 不被 Windows SCM 收集，不接线这些日志会全部丢失。
func (l *Logger) BindStandardLog() {
	stdlog.SetFlags(0)
	stdlog.SetOutput(&stdWriter{l: l})
}

type stdWriter struct{ l *Logger }

func (w *stdWriter) Write(p []byte) (int, error) {
	msg := strings.TrimRight(string(p), "\r\n")
	if msg != "" {
		w.l.logf(Info, "%s", msg)
	}
	return len(p), nil
}

// Close 关闭底层文件句柄（Windows 下不关会导致文件被锁无法删除）。
func (l *Logger) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.writers {
		if c, ok := w.(io.Closer); ok {
			_ = c.Close()
		}
	}
	l.writers = nil
}

func (l *Logger) logf(level Level, format string, args ...any) {
	if int32(level) < l.min.Load() {
		return
	}
	now := time.Now()
	message := scrubSecrets(fmt.Sprintf(format, args...))
	line := fmt.Sprintf("%s [%s] %s\n", now.Format("2006-01-02 15:04:05.000"), levelNames[level], message)
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.writers {
		_, _ = io.WriteString(w, line)
	}
}

func (l *Logger) Debugf(format string, args ...any) { l.logf(Debug, format, args...) }
func (l *Logger) Infof(format string, args ...any)  { l.logf(Info, format, args...) }
func (l *Logger) Warnf(format string, args ...any)  { l.logf(Warn, format, args...) }
func (l *Logger) Errorf(format string, args ...any) { l.logf(Error, format, args...) }
