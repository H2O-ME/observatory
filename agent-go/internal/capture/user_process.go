// 长驻用户会话子进程：实时控制 helper 需要双向 stdio（stdin 输入事件、
// stdout 控制帧），与 --capture-once 的一次性 stdout 采集区分开。
package capture

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// UserProcess 一个在用户会话（或 console 模式本地会话）运行的长驻子进程。
type UserProcess struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Stderr io.ReadCloser

	done        chan struct{}
	exitErr     error
	killFn      func()
	stdinMu     sync.Mutex
	stdinHandle windows.Handle
}

// AbortStdin 取消 stdin 句柄上阻塞中的写操作（CancelIoEx）。控制会话结束时
// 若 inputWriter 正卡在写满的管道上（helper 不再读 stdin），用它打破僵局；
// 不关闭句柄——关闭者仍唯一是 inputWriter，且 CloseStdin 与 CancelIoEx 都
// 受 stdinMu 串行化，避免对已关闭/复用的句柄 CancelIoEx。
func (p *UserProcess) AbortStdin() {
	if p == nil {
		return
	}
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	if p.stdinHandle != 0 {
		_ = windows.CancelIoEx(p.stdinHandle, nil)
	}
}

// CloseStdin 是 stdin 的唯一关闭入口（空值化句柄与 AbortStdin 互斥）。
func (p *UserProcess) CloseStdin() error {
	if p == nil || p.Stdin == nil {
		return nil
	}
	p.stdinMu.Lock()
	p.stdinHandle = 0
	p.stdinMu.Unlock()
	return p.Stdin.Close()
}

// Done 进程退出后关闭。
func (p *UserProcess) Done() <-chan struct{} { return p.done }

// Err 退出错误（exit code 非 0 时非 nil）；需在 Done 关闭后读取。
func (p *UserProcess) Err() error { return p.exitErr }

// Kill 强制结束进程（幂等、并发安全）。
func (p *UserProcess) Kill() {
	if p != nil && p.killFn != nil {
		p.killFn()
	}
}

// StartUserProcess 启动长驻子进程；local=true 时在当前会话直接启动（console
// 调试/测试），否则提升到交互式桌面会话运行（默认 session 采屏范围）。
func StartUserProcess(exePath string, args []string, local bool) (*UserProcess, error) {
	return StartUserProcessScope(exePath, args, local, "")
}

// StartUserProcessScope 与 StartUserProcess 相同，但支持 capture_scope
// （"session" 或 "console"；空值回落 "session"）。
func StartUserProcessScope(exePath string, args []string, local bool, scope string) (*UserProcess, error) {
	if local {
		return startLocalUserProcess(exePath, args)
	}
	return startSessionUserProcessScope(exePath, args, scope)
}

func startLocalUserProcess(exePath string, args []string) (*UserProcess, error) {
	cmd := exec.Command(exePath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 stdin 管道失败: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("创建 stderr 管道失败: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, fmt.Errorf("启动控制 helper 失败: %w", err)
	}
	p := &UserProcess{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
		done:   make(chan struct{}),
	}
	if f, ok := stdin.(*os.File); ok {
		p.stdinHandle = windows.Handle(f.Fd())
	}
	p.killFn = func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	go func() {
		p.exitErr = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func makeChildReadPipe() (parentWrite, childRead windows.Handle, err error) {
	sa := windows.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		InheritHandle: 1,
	}
	if err := windows.CreatePipe(&childRead, &parentWrite, &sa, 0); err != nil {
		return 0, 0, err
	}
	if err := windows.SetHandleInformation(parentWrite, handleFlagInherit, 0); err != nil {
		_ = windows.CloseHandle(childRead)
		_ = windows.CloseHandle(parentWrite)
		return 0, 0, err
	}
	return parentWrite, childRead, nil
}

func startSessionUserProcess(exePath string, args []string) (*UserProcess, error) {
	return startSessionUserProcessScope(exePath, args, "session")
}

func startSessionUserProcessScope(exePath string, args []string, scope string) (*UserProcess, error) {
	scope = strings.TrimSpace(strings.ToLower(scope))
	if scope == "" {
		scope = "session"
	}
	sessionID, err := pickCapturableSessionScope(scope)
	if err != nil {
		return nil, err
	}
	userToken, err := queryUserToken(sessionID)
	if err != nil {
		return nil, fmt.Errorf("%w: 会话 %d 无法取得用户令牌: %v", ErrNoSession, sessionID, err)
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
		return nil, fmt.Errorf("DuplicateTokenEx 失败: %w", err)
	}
	defer windows.CloseHandle(windows.Handle(dup))

	var env *uint16
	if err := windows.CreateEnvironmentBlock(&env, dup, false); err != nil {
		return nil, fmt.Errorf("CreateEnvironmentBlock 失败: %w", err)
	}
	defer windows.DestroyEnvironmentBlock(env)

	stdinParentWrite, stdinChildRead, err := makeChildReadPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 stdin 管道失败: %w", err)
	}
	stdoutR, stdoutChildWrite, err := makeInheritablePipe()
	if err != nil {
		_ = windows.CloseHandle(stdinParentWrite)
		_ = windows.CloseHandle(stdinChildRead)
		return nil, fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	stderrR, stderrChildWrite, err := makeInheritablePipe()
	if err != nil {
		_ = windows.CloseHandle(stdinParentWrite)
		_ = windows.CloseHandle(stdinChildRead)
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stdoutChildWrite)
		return nil, fmt.Errorf("创建 stderr 管道失败: %w", err)
	}
	closeAll := func() {
		for _, h := range []windows.Handle{
			stdinParentWrite, stdinChildRead, stdoutR, stdoutChildWrite, stderrR, stderrChildWrite,
		} {
			if h != 0 {
				_ = windows.CloseHandle(h)
			}
		}
	}

	startup := windows.StartupInfo{}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	desktop, _ := windows.UTF16PtrFromString(`winsta0\default`)
	startup.Desktop = desktop
	startup.Flags = startfUseShowWindow | startfUseStdHandles
	startup.ShowWindow = swHide
	startup.StdInput = stdinChildRead
	startup.StdOutput = stdoutChildWrite
	startup.StdErr = stderrChildWrite

	cmdLineStr := windows.ComposeCommandLine(append([]string{exePath}, args...))
	cmdLine, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("构造命令行失败: %w", err)
	}
	appName, _ := windows.UTF16PtrFromString(exePath)

	var pi windows.ProcessInformation
	creationFlags := uint32(windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW)
	if err := windows.CreateProcessAsUser(
		dup, appName, cmdLine, nil, nil, true, creationFlags, env, nil, &startup, &pi,
	); err != nil {
		closeAll()
		return nil, fmt.Errorf("CreateProcessAsUser 失败: %w", err)
	}
	// 父进程关闭子端句柄，只保留自己这一端。
	_ = windows.CloseHandle(stdinChildRead)
	_ = windows.CloseHandle(stdoutChildWrite)
	_ = windows.CloseHandle(stderrChildWrite)

	p := &UserProcess{
		Stdin:       os.NewFile(uintptr(stdinParentWrite), "control-stdin"),
		Stdout:      os.NewFile(uintptr(stdoutR), "control-stdout"),
		Stderr:      os.NewFile(uintptr(stderrR), "control-stderr"),
		done:        make(chan struct{}),
		stdinHandle: stdinParentWrite,
	}
	var procMu sync.Mutex
	procClosed := false
	p.killFn = func() {
		procMu.Lock()
		defer procMu.Unlock()
		if !procClosed {
			_ = windows.TerminateProcess(pi.Process, 1)
		}
	}
	go func() {
		defer close(p.done)
		_, _ = windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		var code uint32
		if err := windows.GetExitCodeProcess(pi.Process, &code); err == nil && code != 0 {
			p.exitErr = fmt.Errorf("helper exit code %d", code)
		}
		procMu.Lock()
		procClosed = true
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(pi.Thread)
		procMu.Unlock()
	}()
	return p, nil
}
