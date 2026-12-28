//go:build windows

package capture

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/H2O-ME/observatory/agent-go/internal/session"
	"golang.org/x/sys/windows"
)

// sessionProc 跨会话拉起的子进程句柄集合。
// 所有权约定：Process/Thread 与父端管道句柄移交调用方关闭；子端管道句柄已关闭。
type sessionProc struct {
	Process         windows.Handle
	Thread          windows.Handle
	StdinW          windows.Handle // 仅 StdinPipe=true 时非 0
	StdoutR         windows.Handle
	StderrR         windows.Handle
	SessionID       uint32
	UsedSystemToken bool
}

type sessionLaunchOptions struct {
	ExePath             string
	Args                []string
	SessionID           uint32
	Scope               string
	StdinPipe           bool
	PreferSystemDesktop bool
}

// CloseProcess 关闭进程/线程句柄（不动管道，管道由各自读者关闭）。
func (p *sessionProc) CloseProcess() {
	if p == nil {
		return
	}
	if p.Process != 0 {
		_ = windows.CloseHandle(p.Process)
		p.Process = 0
	}
	if p.Thread != 0 {
		_ = windows.CloseHandle(p.Thread)
		p.Thread = 0
	}
}

func enableProcessPrivileges(names ...string) {
	var tok windows.Token
	if err := windows.OpenProcessToken(
		windows.CurrentProcess(),
		windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY,
		&tok,
	); err != nil {
		return
	}
	defer tok.Close()
	for _, name := range names {
		np, err := windows.UTF16PtrFromString(name)
		if err != nil {
			continue
		}
		var luid windows.LUID
		if err := windows.LookupPrivilegeValue(nil, np, &luid); err != nil {
			continue
		}
		tp := windows.Tokenprivileges{PrivilegeCount: 1}
		tp.Privileges[0].Luid = luid
		tp.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
		_ = windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil)
	}
}

// duplicateSystemTokenForSession 复制本进程 SYSTEM 令牌并把 TokenSessionId 切到目标会话。
// 使子进程落在目标 Session N 的 WinSta0 里（而不是服务所在的 Session 0），
// 因此能 SetThreadDesktop 到 Winlogon（锁屏/登录界面）或 Default。
func duplicateSystemTokenForSession(sessionID uint32) (windows.Token, error) {
	enableProcessPrivileges("SeTcbPrivilege", "SeAssignPrimaryTokenPrivilege", "SeIncreaseQuotaPrivilege")
	var base windows.Token
	if err := windows.OpenProcessToken(
		windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY,
		&base,
	); err != nil {
		return 0, fmt.Errorf("OpenProcessToken 失败: %w", err)
	}
	defer windows.CloseHandle(windows.Handle(base))

	var dup windows.Token
	if err := windows.DuplicateTokenEx(
		base, 0x02000000 /*MAXIMUM_ALLOWED*/, nil,
		windows.SecurityImpersonation, windows.TokenPrimary, &dup,
	); err != nil {
		return 0, fmt.Errorf("DuplicateTokenEx(SYSTEM) 失败: %w", err)
	}
	sid := sessionID
	if err := windows.SetTokenInformation(
		dup, windows.TokenSessionId, (*byte)(unsafe.Pointer(&sid)), uint32(unsafe.Sizeof(sid)),
	); err != nil {
		windows.CloseHandle(windows.Handle(dup))
		return 0, fmt.Errorf("SetTokenInformation(TokenSessionId=%d) 失败: %w", sessionID, err)
	}
	return dup, nil
}

func duplicateUserTokenForSession(sessionID uint32) (windows.Token, error) {
	userToken, err := queryUserToken(sessionID)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(windows.Handle(userToken))
	var dup windows.Token
	if err := windows.DuplicateTokenEx(
		userToken, 0x02000000, nil,
		windows.SecurityImpersonation, windows.TokenPrimary, &dup,
	); err != nil {
		return 0, fmt.Errorf("DuplicateTokenEx(user) 失败: %w", err)
	}
	return dup, nil
}

// launchInSession 在目标会话启动子进程。
// PreferSystemDesktop=true 时优先 SYSTEM 令牌 + winsta0\winlogon（helper 内部跟随输入桌面，
// 可覆盖用户桌面/锁屏/登录界面）；失败回退用户令牌 + winsta0\default。
func launchInSession(opts sessionLaunchOptions) (*sessionProc, error) {
	if opts.ExePath == "" {
		return nil, errors.New("采屏/控制 helper 路径为空")
	}
	sessionID := opts.SessionID
	if sessionID == 0 {
		snap, err := session.TargetSession(opts.Scope)
		if err != nil {
			return nil, fmt.Errorf("%w: 枚举会话失败: %v", ErrNoSession, err)
		}
		if snap.SessionID == 0 {
			return nil, fmt.Errorf("%w: 当前没有活动桌面或登录界面会话", ErrNoSession)
		}
		sessionID = snap.SessionID
	}

	var sysErr, userErr error
	if opts.PreferSystemDesktop {
		tok, err := duplicateSystemTokenForSession(sessionID)
		if err == nil {
			proc, serr := spawnWithToken(tok, `winsta0\winlogon`, sessionID, opts)
			windows.CloseHandle(windows.Handle(tok))
			if serr == nil {
				proc.UsedSystemToken = true
				return proc, nil
			}
			sysErr = serr
		} else {
			sysErr = err
		}
	}

	tok, err := duplicateUserTokenForSession(sessionID)
	if err != nil {
		userErr = err
		if sysErr != nil {
			return nil, fmt.Errorf("%w: SYSTEM 令牌启动失败(%v)；用户令牌获取失败(%v)", ErrNoSession, sysErr, userErr)
		}
		return nil, fmt.Errorf("%w: 会话 %d 无法取得用户令牌: %v", ErrNoSession, sessionID, err)
	}
	defer windows.CloseHandle(windows.Handle(tok))
	proc, serr := spawnWithToken(tok, `winsta0\default`, sessionID, opts)
	if serr != nil {
		if sysErr != nil {
			return nil, fmt.Errorf("跨会话启动失败（SYSTEM: %v；用户: %w）", sysErr, serr)
		}
		return nil, serr
	}
	proc.SessionID = sessionID
	proc.UsedSystemToken = false
	return proc, nil
}

func spawnWithToken(tok windows.Token, desktop string, sessionID uint32, opts sessionLaunchOptions) (*sessionProc, error) {
	var env *uint16
	if err := windows.CreateEnvironmentBlock(&env, tok, false); err == nil && env != nil {
		defer windows.DestroyEnvironmentBlock(env)
	} else {
		env = nil
	}

	var (
		stdinParentW, stdinChildR windows.Handle
		nulIn                     windows.Handle
		err                       error
	)
	if opts.StdinPipe {
		stdinParentW, stdinChildR, err = makeChildReadPipe()
		if err != nil {
			return nil, fmt.Errorf("创建 stdin 管道失败: %w", err)
		}
	} else {
		nulIn, err = openNulInput()
		if err != nil {
			return nil, fmt.Errorf("打开 NUL 句柄失败: %w", err)
		}
	}
	stdoutR, stdoutW, err := makeInheritablePipe()
	if err != nil {
		if opts.StdinPipe {
			_ = windows.CloseHandle(stdinParentW)
			_ = windows.CloseHandle(stdinChildR)
		} else {
			_ = windows.CloseHandle(nulIn)
		}
		return nil, fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	stderrR, stderrW, err := makeInheritablePipe()
	if err != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stdoutW)
		if opts.StdinPipe {
			_ = windows.CloseHandle(stdinParentW)
			_ = windows.CloseHandle(stdinChildR)
		} else {
			_ = windows.CloseHandle(nulIn)
		}
		return nil, fmt.Errorf("创建 stderr 管道失败: %w", err)
	}

	stdinChildHandle := nulIn
	if opts.StdinPipe {
		stdinChildHandle = stdinChildR
	}

	startup := windows.StartupInfo{}
	startup.Cb = uint32(unsafe.Sizeof(startup))
	desktopPtr, _ := windows.UTF16PtrFromString(desktop)
	startup.Desktop = desktopPtr
	startup.Flags = startfUseShowWindow | startfUseStdHandles
	startup.ShowWindow = swHide
	startup.StdInput = stdinChildHandle
	startup.StdOutput = stdoutW
	startup.StdErr = stderrW

	cmdLineStr := windows.ComposeCommandLine(append([]string{opts.ExePath}, opts.Args...))
	cmdLine, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		closeLaunchHandles(opts.StdinPipe, stdinParentW, stdinChildR, nulIn, stdoutR, stdoutW, stderrR, stderrW)
		return nil, fmt.Errorf("构造命令行失败: %w", err)
	}
	appName, _ := windows.UTF16PtrFromString(opts.ExePath)

	var pi windows.ProcessInformation
	creationFlags := uint32(windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW)
	err = windows.CreateProcessAsUser(
		tok, appName, cmdLine, nil, nil, true,
		creationFlags, env, nil, &startup, &pi,
	)
	// 无论成败，父进程都不再保留子端句柄（stdinChildHandle 与 nulIn/stdinChildR 同值，只关一次）。
	_ = windows.CloseHandle(stdoutW)
	_ = windows.CloseHandle(stderrW)
	if stdinChildHandle != 0 {
		_ = windows.CloseHandle(stdinChildHandle)
	}
	if err != nil {
		_ = windows.CloseHandle(stdoutR)
		_ = windows.CloseHandle(stderrR)
		if opts.StdinPipe && stdinParentW != 0 {
			_ = windows.CloseHandle(stdinParentW)
		}
		return nil, fmt.Errorf("CreateProcessAsUser(%s, 会话 %d) 失败: %w", desktop, sessionID, err)
	}

	proc := &sessionProc{
		Process:   pi.Process,
		Thread:    pi.Thread,
		StdoutR:   stdoutR,
		StderrR:   stderrR,
		SessionID: sessionID,
	}
	if opts.StdinPipe {
		proc.StdinW = stdinParentW
	}
	return proc, nil
}

func closeLaunchHandles(stdinPipe bool, stdinW, stdinR, nulIn, stdoutR, stdoutW, stderrR, stderrW windows.Handle) {
	for _, h := range []windows.Handle{stdinW, stdinR, nulIn, stdoutR, stdoutW, stderrR, stderrW} {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
	}
}
