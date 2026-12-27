// 跨会话采屏 helper 启动：服务进程（SYSTEM/Session 0）用 WTSQueryUserToken
// 取得交互式会话用户令牌，DuplicateTokenEx(TokenPrimary) → CreateProcessAsUser
// 在 winsta0\default 桌面启动本 exe 的 --capture-once，stdout 管道收回 JPEG。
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

const (
	createNoWindow        = 0x08000000
	handleFlagInherit     = 0x1
	startfUseShowWindow   = 0x00000001
	startfUseStdHandles   = 0x00000100
	swHide                = 0
	wtsInfoUserName       = 5
	wtsStateActive        = 0
	wtsStateDisconnected  = 4
	maxCaptureOutputBytes = 16 * 1024 * 1024
	maxCapturedStderr     = 8 * 1024
)

var (
	procWTSGetActiveConsoleSessionId = windows.NewLazySystemDLL("kernel32.dll").NewProc("WTSGetActiveConsoleSessionId")
	procWTSEnumerateSessionsW        = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSEnumerateSessionsW")
	procWTSFreeMemory                = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSFreeMemory")
	procWTSQuerySessionInformationW  = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")
	procWTSQueryUserToken            = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQueryUserToken")
)

type wtsSessionInfoW struct {
	SessionID      uint32
	WinStationName *uint16
	State          uint32
}

// ProcessGrabber 通过独立 helper 进程采屏。Local=true 时在当前会话直接起子
// 进程（console 调试/单机测试）；否则跨会话拉进交互式桌面。
type ProcessGrabber struct {
	ExePath string
	Local   bool
	// ScopeFn 返回 capture_scope（"session" 或 "console"），nil 默认 session。
	ScopeFn func() string
	Timeout time.Duration
	// lastSession 最近一次跨会话采屏选中的 WTS 会话 id（随帧上传 session_id）。
	lastSession atomic.Int64
}

// SessionID 返回最近一次抓屏选中的 WTS 会话 id（0 表示未知/本地模式）。
func (g *ProcessGrabber) SessionID() int { return int(g.lastSession.Load()) }

// Grab 抓一帧 JPEG；无交互式会话时返回包装了 ErrNoSession 的错误。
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
	if err != nil {
		if strings.TrimSpace(stderr) != "" {
			return nil, 0, 0, fmt.Errorf("%v: %s", err, clipText(stderr, 400))
		}
		return nil, 0, 0, err
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, 0, 0, fmt.Errorf("采屏 helper 输出不是有效 JPEG: %v", err)
	}
	return data, cfg.Width, cfg.Height, nil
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
		return nil, string(stderr.Bytes()), fmt.Errorf("采屏 helper 超时（%s）", timeout)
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

// listWTSSessions 枚举 WTS 会话（跳过 Session 0）。
type wtsSession struct {
	ID    uint32
	State uint32
	User  string
}

func listWTSSessions() ([]wtsSession, error) {
	var pInfo *wtsSessionInfoW
	var count uint32
	r, _, err := procWTSEnumerateSessionsW.Call(0, 0, 1, uintptr(unsafe.Pointer(&pInfo)), uintptr(unsafe.Pointer(&count)))
	if r == 0 {
		return nil, fmt.Errorf("WTSEnumerateSessionsW 失败: %v", err)
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(pInfo)))
	if pInfo == nil || count == 0 {
		return nil, nil
	}
	raw := unsafe.Slice(pInfo, int(count))
	sessions := make([]wtsSession, 0, len(raw))
	for _, item := range raw {
		info := wtsSession{ID: item.SessionID, State: item.State}
		if info.ID != 0 {
			info.User = wtsUserName(info.ID)
		}
		sessions = append(sessions, info)
	}
	return sessions, nil
}

func wtsUserName(sessionID uint32) string {
	var pBuf *uint16
	var bytesReturned uint32
	r, _, _ := procWTSQuerySessionInformationW.Call(
		0,
		uintptr(sessionID),
		wtsInfoUserName,
		uintptr(unsafe.Pointer(&pBuf)),
		uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if r == 0 || pBuf == nil {
		return ""
	}
	defer procWTSFreeMemory.Call(uintptr(unsafe.Pointer(pBuf)))
	return strings.TrimSpace(windows.UTF16PtrToString(pBuf))
}

// pickCapturableSession 选择采屏会话（默认 session 策略：优先交互用户会话）。
func pickCapturableSession() (uint32, error) {
	return pickCapturableSessionScope("session")
}

// pickCapturableSessionScope 按 capture_scope 选择：console 优先物理控制台会话；
// session 优先非控制台交互会话、没有则退回控制台会话（与 Python _select_target 对齐）。
func pickCapturableSessionScope(scope string) (uint32, error) {
	sessions, err := listWTSSessions()
	if err != nil {
		return 0, err
	}
	consoleID, _, _ := procWTSGetActiveConsoleSessionId.Call()
	console := uint32(consoleID)
	candidates := make([]uint32, 0, len(sessions))
	for _, s := range sessions {
		if s.ID == 0 || strings.TrimSpace(s.User) == "" {
			continue
		}
		if s.State != wtsStateActive && s.State != wtsStateDisconnected {
			continue
		}
		candidates = append(candidates, s.ID)
	}
	if len(candidates) == 0 {
		return 0, fmt.Errorf("%w: 没有已登录的交互式桌面会话", ErrNoSession)
	}
	if scope == "console" {
		for _, id := range candidates {
			if id == console {
				return id, nil
			}
		}
		return candidates[0], nil
	}
	for _, id := range candidates {
		if id != console {
			return id, nil
		}
	}
	return candidates[0], nil
}

func queryUserToken(sessionID uint32) (windows.Token, error) {
	var token windows.Handle
	r, _, err := procWTSQueryUserToken.Call(uintptr(sessionID), uintptr(unsafe.Pointer(&token)))
	if r == 0 || token == 0 {
		return 0, fmt.Errorf("WTSQueryUserToken(%d) 失败: %v", sessionID, err)
	}
	return windows.Token(token), nil
}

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

// readAllLimited 读取至多 limit 字节作为返回值，但到达上限后继续丢弃式
// drain 到 EOF：读端提前关闭会让仍在写管道的子进程收到 broken pipe 或阻塞。
// captureReadHandle 串行化 helper 管道读句柄与 CancelIoEx；读取线程自行关闭句柄。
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

// readHandleLimited 直接读 pipe 句柄（不经 os.File/netpoller），到上限后继续
// 排空丢弃；EOF/管道破裂/取消时返回已有数据。句柄所有权交给调用者。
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

func runSessionHelper(exePath string, args []string, timeout time.Duration) ([]byte, string, error) {
	return runSessionHelperScope(exePath, args, timeout, "session")
}

func runSessionHelperScope(exePath string, args []string, timeout time.Duration, scope string) ([]byte, string, error) {
	return runSessionHelperScopeID(exePath, args, timeout, scope, nil)
}

func runSessionHelperScopeID(exePath string, args []string, timeout time.Duration, scope string, sessionOut *atomic.Int64) ([]byte, string, error) {
	sessionID, err := pickCapturableSessionScope(scope)
	if err != nil {
		return nil, "", err
	}
	if sessionOut != nil {
		sessionOut.Store(int64(sessionID))
	}
	userToken, err := queryUserToken(sessionID)
	if err != nil {
		return nil, "", fmt.Errorf("%w: 会话 %d 无法取得用户令牌: %v", ErrNoSession, sessionID, err)
	}
	defer windows.CloseHandle(windows.Handle(userToken))

	var dup windows.Token
	if err := windows.DuplicateTokenEx(
		userToken,
		0x02000000, // MAXIMUM_ALLOWED
		nil,
		windows.SecurityImpersonation,
		windows.TokenPrimary,
		&dup,
	); err != nil {
		return nil, "", fmt.Errorf("DuplicateTokenEx 失败: %w", err)
	}
	defer windows.CloseHandle(windows.Handle(dup))

	var env *uint16
	if err := windows.CreateEnvironmentBlock(&env, dup, false); err != nil {
		return nil, "", fmt.Errorf("CreateEnvironmentBlock 失败: %w", err)
	}
	defer windows.DestroyEnvironmentBlock(env)

	stdoutR, stdoutW, err := makeInheritablePipe()
	if err != nil {
		return nil, "", fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	stderrR, stderrW, err := makeInheritablePipe()
	if err != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stdoutW)
		return nil, "", fmt.Errorf("创建 stderr 管道失败: %w", err)
	}
	nulIn, err := openNulInput()
	if err != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stdoutW)
		_ = windows.CloseHandle(stderrR)
		_ = windows.CloseHandle(stderrW)
		return nil, "", fmt.Errorf("打开 NUL 句柄失败: %w", err)
	}

	startup := windows.StartupInfo{}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	desktop, _ := windows.UTF16PtrFromString(`winsta0\default`)
	startup.Desktop = desktop
	startup.Flags = startfUseShowWindow | startfUseStdHandles
	startup.ShowWindow = swHide
	startup.StdInput = nulIn
	startup.StdOutput = stdoutW
	startup.StdErr = stderrW

	cmdLineStr := windows.ComposeCommandLine(append([]string{exePath}, args...))
	cmdLine, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stdoutW)
		_ = windows.CloseHandle(stderrR)
		_ = windows.CloseHandle(stderrW)
		_ = windows.CloseHandle(nulIn)
		return nil, "", fmt.Errorf("构造命令行失败: %w", err)
	}
	appName, _ := windows.UTF16PtrFromString(exePath)

	var pi windows.ProcessInformation
	creationFlags := uint32(windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW)
	if err := windows.CreateProcessAsUser(
		dup,
		appName,
		cmdLine,
		nil,
		nil,
		true,
		creationFlags,
		env,
		nil,
		&startup,
		&pi,
	); err != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stdoutW)
		_ = windows.CloseHandle(stderrR)
		_ = windows.CloseHandle(stderrW)
		_ = windows.CloseHandle(nulIn)
		return nil, "", fmt.Errorf("CreateProcessAsUser 失败: %w", err)
	}
	// 父进程立刻关闭子端写句柄：辅助进程退出后管道才能见到 EOF。
	_ = windows.CloseHandle(stdoutW)
	_ = windows.CloseHandle(stderrW)
	_ = windows.CloseHandle(nulIn)
	defer windows.CloseHandle(pi.Process)
	defer windows.CloseHandle(pi.Thread)

	stdoutHandle := &captureReadHandle{h: stdoutR}
	stderrHandle := &captureReadHandle{h: stderrR}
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
		_, _ = windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		waitCh <- struct{}{}
	}()
	timedOut := false
	select {
	case <-waitCh:
	case <-time.After(timeout):
		timedOut = true
		_ = windows.TerminateProcess(pi.Process, 1)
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
	// 取消后让读 goroutine 有机会自行关闭句柄，避免函数返回后仍滞留。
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
	stderrText := string(stderrRes.data)
	if timedOut {
		return nil, stderrText, fmt.Errorf("采屏 helper 超时（%s）", timeout)
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(pi.Process, &exitCode); err == nil && exitCode != 0 {
		return nil, stderrText, fmt.Errorf("采屏 helper 退出码 %d", exitCode)
	}
	if len(stdoutRes.data) == 0 {
		msg := strings.TrimSpace(stderrText)
		if msg == "" {
			msg = "没有输出图像"
		}
		return nil, stderrText, fmt.Errorf("采屏 helper 失败: %s", clipText(msg, 400))
	}
	if stdoutRes.err != nil {
		return nil, stderrText, fmt.Errorf("读取采屏输出失败: %w", stdoutRes.err)
	}
	return stdoutRes.data, stderrText, nil
}

func clipText(text string, limit int) string {
	text = strings.TrimSpace(text)
	runes := []rune(text)
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return text
}
