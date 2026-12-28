// 跨会话采屏 helper 启动：服务进程（SYSTEM/Session 0）优先以 SYSTEM 令牌切到目标
// 会话启动本 exe 的 --capture-once（winsta0\winlogon 附加 + OpenInputDesktop 跟随），
// 因此用户桌面、锁屏界面、登录界面均可采集；SYSTEM 令牌路径失败时回退 WTSQueryUserToken。
package capture

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procWTSQueryUserToken = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQueryUserToken")

const (
	createNoWindow        = 0x08000000
	handleFlagInherit     = 0x1
	startfUseShowWindow   = 0x00000001
	startfUseStdHandles   = 0x00000100
	swHide                = 0
	maxCaptureOutputBytes = 16 * 1024 * 1024
	maxCapturedStderr     = 8 * 1024
)

// ProcessGrabber 通过独立 helper 进程采屏。Local=true 时在当前会话直接起子
// 进程（console 调试/单机测试）；否则跨会话拉进交互式桌面。
type ProcessGrabber struct {
	ExePath string
	Local   bool
	// ScopeFn 返回 capture_scope（"session" 或 "console"），nil 默认 session。
	ScopeFn func() string
	// BackendFn 返回 capture_backend（auto/dxgi/gdi），nil 默认 auto。
	BackendFn func() string
	// LockscreenFn 返回 lockscreen_capture_enabled，nil 默认 true。
	LockscreenFn func() bool
	Timeout      time.Duration
	// lastSession 最近一次跨会话采屏选中的 WTS 会话 id（随帧上传 session_id）。
	lastSession     atomic.Int64
	lastMeta        atomic.Pointer[CaptureMeta]
	lastAttemptMeta atomic.Pointer[CaptureMeta]
}

// SessionID 返回最近一次抓屏选中的 WTS 会话 id（0 表示未知/本地模式）。
func (g *ProcessGrabber) SessionID() int { return int(g.lastSession.Load()) }

// LastMeta 最近一次成功抓屏 helper 上报的真实元数据（后端/输入桌面/会话状态）。
func (g *ProcessGrabber) LastMeta() CaptureMeta {
	if p := g.lastMeta.Load(); p != nil {
		return *p
	}
	return CaptureMeta{}
}

// LastAttemptMeta 最近一次抓屏尝试（含失败）的元数据，用于失败原因分类。
func (g *ProcessGrabber) LastAttemptMeta() CaptureMeta {
	if p := g.lastAttemptMeta.Load(); p != nil {
		return *p
	}
	return CaptureMeta{}
}

// recordMeta 记录一次抓屏尝试的元数据：失败尝试只更新 lastAttemptMeta，
// 不覆盖成功帧的 lastMeta，避免锁屏失败元数据污染健康快照或反之。
func (g *ProcessGrabber) recordMeta(meta CaptureMeta, ok, success bool) {
	if !ok {
		return
	}
	g.lastAttemptMeta.Store(&meta)
	if meta.SessionID != 0 {
		g.lastSession.Store(int64(meta.SessionID))
	}
	if success {
		g.lastMeta.Store(&meta)
	}
}

func (g *ProcessGrabber) backendPref() string {
	if g.BackendFn == nil {
		return BackendAuto
	}
	return NormalizeBackend(g.BackendFn())
}

func (g *ProcessGrabber) lockscreenEnabled() bool {
	if g.LockscreenFn == nil {
		return true
	}
	return g.LockscreenFn()
}

// Grab 抓一帧 JPEG；无交互式会话/登录界面会话时返回包装了 ErrNoSession 的错误。
func (g *ProcessGrabber) Grab(quality, maxWidth int) ([]byte, int, int, error) {
	if strings.TrimSpace(g.ExePath) == "" {
		return nil, 0, 0, errors.New("采屏 helper 路径为空")
	}
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	args := []string{
		"--capture-once",
		"--capture-quality", strconv.Itoa(quality),
		"--capture-max-width", strconv.Itoa(maxWidth),
		"--capture-backend", g.backendPref(),
		"--capture-lockscreen=" + strconv.FormatBool(g.lockscreenEnabled()),
	}
	var (
		data   []byte
		stderr string
		err    error
	)
	if g.Local {
		data, stderr, err = runLocalHelper(g.ExePath, args, timeout)
	} else {
		scope := "session"
		if g.ScopeFn != nil {
			scope = strings.TrimSpace(strings.ToLower(g.ScopeFn()))
		}
		data, stderr, err = runSessionHelperScopeID(g.ExePath, args, timeout, scope, &g.lastSession)
	}
	meta, hasMeta := parseOnceMeta(stderr)
	if err != nil {
		g.recordMeta(meta, hasMeta, false)
		return nil, 0, 0, err
	}
	cfg, cfgErr := jpeg.DecodeConfig(bytes.NewReader(data))
	if cfgErr != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		g.recordMeta(meta, hasMeta, false)
		return nil, 0, 0, fmt.Errorf("采屏 helper 输出不是有效 JPEG: %v", cfgErr)
	}
	g.recordMeta(meta, hasMeta, true)
	return data, cfg.Width, cfg.Height, nil
}

func parseOnceMeta(stderr string) (CaptureMeta, bool) {
	var found CaptureMeta
	ok := false
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		var m CaptureMeta
		if ParseMetaLine(line, OnceMetaPrefix, &m) {
			found = m
			ok = true
		}
	}
	return found, ok
}

// capBuffer 上限缓冲：超出部分丢弃但继续报告写入成功（避免子进程写阻塞）。
type capBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *capBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 || b.buf.Len() < b.limit {
		remain := len(p)
		if b.limit > 0 && b.buf.Len()+remain > b.limit {
			remain = b.limit - b.buf.Len()
			if remain < 0 {
				remain = 0
			}
		}
		_, _ = b.buf.Write(p[:remain])
	}
	return len(p), nil
}

func (b *capBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func runLocalHelper(exePath string, args []string, timeout time.Duration) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exePath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	stdout := &capBuffer{limit: maxCaptureOutputBytes}
	stderr := &capBuffer{limit: maxCapturedStderr}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, string(stderr.Bytes()), fmt.Errorf("%w: 采屏 helper 超时（%s）", ErrHelperTimeout, timeout)
	}
	if err != nil {
		return nil, string(stderr.Bytes()), fmt.Errorf("采屏 helper 执行失败: %w", err)
	}
	data := stdout.Bytes()
	if len(data) == 0 {
		return nil, string(stderr.Bytes()), errors.New("采屏 helper 没有输出图像")
	}
	return data, string(stderr.Bytes()), nil
}

func queryUserToken(sessionID uint32) (windows.Token, error) {
	var token windows.Handle
	r, _, err := procWTSQueryUserToken.Call(uintptr(sessionID), uintptr(unsafe.Pointer(&token)))
	if r == 0 || token == 0 {
		return 0, fmt.Errorf("WTSQueryUserToken(%d) 失败: %v", sessionID, err)
	}
	return windows.Token(token), nil
}

// ErrHelperTimeout 采屏 helper 超时。
var ErrHelperTimeout = errors.New("采屏 helper 超时")

func makeInheritablePipe() (read, write windows.Handle, err error) {
	sa := windows.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		InheritHandle: 1,
	}
	if err := windows.CreatePipe(&read, &write, &sa, 0); err != nil {
		return 0, 0, err
	}
	if err := windows.SetHandleInformation(read, handleFlagInherit, 0); err != nil {
		_ = windows.CloseHandle(read)
		_ = windows.CloseHandle(write)
		return 0, 0, err
	}
	return read, write, nil
}

func openNulInput() (windows.Handle, error) {
	sa := windows.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		InheritHandle: 1,
	}
	name, _ := windows.UTF16PtrFromString("NUL")
	handle, err := windows.CreateFile(
		name,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		&sa,
		windows.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		return 0, err
	}
	return handle, nil
}

type captureReadHandle struct {
	mu sync.Mutex
	h  windows.Handle
}

func (c *captureReadHandle) raw() windows.Handle {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.h
}

func (c *captureReadHandle) cancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.h != 0 {
		_ = windows.CancelIoEx(c.h, nil)
	}
}

func (c *captureReadHandle) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.h != 0 {
		_ = windows.CloseHandle(c.h)
		c.h = 0
	}
}

func readHandleLimited(rh *captureReadHandle, limit int) ([]byte, error) {
	defer rh.close()
	data := make([]byte, 0, min(limit, 64*1024))
	buf := make([]byte, 32*1024)
	for {
		var n uint32
		err := windows.ReadFile(rh.raw(), buf, &n, nil)
		if n > 0 && len(data) < limit {
			take := int(n)
			if len(data)+take > limit {
				take = limit - len(data)
			}
			data = append(data, buf[:take]...)
		}
		if err != nil {
			if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_HANDLE_EOF) {
				return data, nil
			}
			return data, err
		}
	}
}

func readAllLimited(r io.Reader, limit int) ([]byte, error) {
	data := make([]byte, 0, min(limit, 64*1024))
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 && len(data) < limit {
			take := n
			if len(data)+take > limit {
				take = limit - len(data)
			}
			data = append(data, buf[:take]...)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return data, nil
			}
			return data, err
		}
	}
}

func runSessionHelperScopeID(exePath string, args []string, timeout time.Duration, scope string, sessionOut *atomic.Int64) ([]byte, string, error) {
	proc, err := launchInSession(sessionLaunchOptions{
		ExePath:             exePath,
		Args:                args,
		Scope:               scope,
		StdinPipe:           false,
		PreferSystemDesktop: true,
	})
	if err != nil {
		return nil, "", err
	}
	defer proc.CloseProcess()
	if sessionOut != nil {
		sessionOut.Store(int64(proc.SessionID))
	}

	stdoutHandle := &captureReadHandle{h: proc.StdoutR}
	stderrHandle := &captureReadHandle{h: proc.StderrR}
	type readResult struct {
		data []byte
		err  error
	}
	stdoutCh := make(chan readResult, 1)
	stderrCh := make(chan readResult, 1)
	go func() {
		data, rerr := readHandleLimited(stdoutHandle, maxCaptureOutputBytes)
		stdoutCh <- readResult{data: data, err: rerr}
	}()
	go func() {
		data, rerr := readHandleLimited(stderrHandle, maxCapturedStderr)
		stderrCh <- readResult{data: data, err: rerr}
	}()

	waitCh := make(chan struct{}, 1)
	go func() {
		_, _ = windows.WaitForSingleObject(proc.Process, windows.INFINITE)
		waitCh <- struct{}{}
	}()
	timedOut := false
	select {
	case <-waitCh:
	case <-time.After(timeout):
		timedOut = true
		_ = windows.TerminateProcess(proc.Process, 1)
		<-waitCh
	}
	var stdoutRes, stderrRes readResult
	stdoutDone, stderrDone := false, false
	select {
	case stdoutRes = <-stdoutCh:
		stdoutDone = true
	case <-time.After(3 * time.Second):
		stdoutRes = readResult{err: errors.New("读取 stdout 超时")}
		stdoutHandle.cancel()
	}
	select {
	case stderrRes = <-stderrCh:
		stderrDone = true
	case <-time.After(time.Second):
		stderrRes = readResult{}
		stderrHandle.cancel()
	}
	for _, wait := range []struct {
		done bool
		ch   <-chan readResult
	}{{stdoutDone, stdoutCh}, {stderrDone, stderrCh}} {
		if wait.done {
			continue
		}
		select {
		case <-wait.ch:
		case <-time.After(200 * time.Millisecond):
			stdoutHandle.cancel()
			stderrHandle.cancel()
		}
	}
	stderrText := strings.TrimSpace(string(stderrRes.data))
	if timedOut {
		return nil, stderrText, fmt.Errorf("%w（%s）", ErrHelperTimeout, timeout)
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(proc.Process, &exitCode); err == nil && exitCode != 0 {
		msg := extractHelperErrorLine(stderrText)
		if msg == "" {
			msg = fmt.Sprintf("退出码 %d", exitCode)
		}
		return nil, stderrText, errors.New(clipText(msg, 400))
	}
	if len(stdoutRes.data) == 0 {
		msg := extractHelperErrorLine(stderrText)
		if msg == "" {
			msg = "没有输出图像"
		}
		return nil, stderrText, errors.New(clipText(msg, 400))
	}
	if stdoutRes.err != nil {
		return nil, stderrText, fmt.Errorf("读取采屏输出失败: %w", stdoutRes.err)
	}
	return stdoutRes.data, stderrText, nil
}

// extractHelperErrorLine 从 stderr 提取可读错误行（忽略 OBS_CAP_META 元数据行）。
func extractHelperErrorLine(stderr string) string {
	lines := strings.Split(stderr, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" || strings.HasPrefix(l, OnceMetaPrefix) {
			continue
		}
		// main.go 统一以「采屏失败：」前缀打印，原样返回便于用户直接看到根因。
		return l
	}
	return ""
}

func clipText(text string, limit int) string {
	text = strings.TrimSpace(text)
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}
