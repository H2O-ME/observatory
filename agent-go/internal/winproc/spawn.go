// 进程辅助：存活/等待退出、detached 启动（更新/卸载 helper 用）与重启时删除。
// 与 Python tasks/update.py、tasks/uninstall.py 的同名能力对齐；Windows 专用。
package winproc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ProcessAlive 保守查询 pid 是否仍在运行：只有明确打不开（ERROR_INVALID_PARAMETER，
// 进程不存在）才判 false；权限不足或查询失败一律按存活处理，避免误判 helper 已死。
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err != windows.ERROR_INVALID_PARAMETER
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return true
	}
	return code == stillActive
}

// WaitForProcessExit 等待 pid 退出；超时返回 false。pid 不存在视为已退出。
func WaitForProcessExit(pid int, timeout time.Duration) bool {
	if pid <= 0 {
		return true
	}
	const (
		synchronize   = 0x00100000
		waitObject0   = 0x00000000
		infiniteMilli = 0xFFFFFFFF
	)
	h, err := windows.OpenProcess(synchronize|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return true // 进程已不存在
	}
	defer windows.CloseHandle(h)
	ms := uint32(infiniteMilli)
	if timeout >= 0 {
		ms = uint32(timeout / time.Millisecond)
		if ms == infiniteMilli {
			ms--
		}
	}
	event, err := windows.WaitForSingleObject(h, ms)
	if err != nil {
		return false
	}
	return event == waitObject0
}

// SpawnDetached 以独立进程启动 exe（不在调用方 Job Object 内），stdout/stderr
// 重定向到 logPath，返回子进程 pid。用于 update helper / purge helper：
// 调用方（服务进程）随后退出也不会连带杀死 helper。
func SpawnDetached(exe string, args []string, cwd, logPath string) (int, error) {
	if exe == "" {
		return 0, fmt.Errorf("可执行文件路径为空")
	}
	if dir := filepath.Dir(logPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return 0, fmt.Errorf("创建 helper 日志目录失败: %w", err)
		}
	}
	var sa windows.SecurityAttributes
	sa.Length = uint32(unsafe.Sizeof(sa))
	sa.InheritHandle = 1

	logName, err := windows.UTF16PtrFromString(logPath)
	if err != nil {
		return 0, fmt.Errorf("日志路径非法: %w", err)
	}
	logHandle, err := windows.CreateFile(
		logName,
		windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		&sa,
		windows.CREATE_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return 0, fmt.Errorf("打开 helper 日志失败: %w", err)
	}
	defer windows.CloseHandle(logHandle)

	nulName, _ := windows.UTF16PtrFromString("NUL")
	nulHandle, err := windows.CreateFile(
		nulName,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		&sa,
		windows.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		return 0, fmt.Errorf("打开 NUL 失败: %w", err)
	}
	defer windows.CloseHandle(nulHandle)

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return 0, fmt.Errorf("创建属性列表失败: %w", err)
	}
	defer attrList.Delete()
	stdHandles := []windows.Handle{nulHandle, logHandle}
	if err := attrList.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&stdHandles[0]), uintptr(len(stdHandles))*unsafe.Sizeof(stdHandles[0])); err != nil {
		return 0, fmt.Errorf("配置句柄继承失败: %w", err)
	}
	var siw windows.StartupInfoEx
	siw.Cb = uint32(unsafe.Sizeof(siw))
	siw.Flags = windows.STARTF_USESTDHANDLES
	siw.StdInput = nulHandle
	siw.StdOutput = logHandle
	siw.StdErr = logHandle
	siw.ProcThreadAttributeList = attrList.List()

	cmdLineStr := windows.ComposeCommandLine(append([]string{exe}, args...))
	cmdLine, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		return 0, fmt.Errorf("构造命令行失败: %w", err)
	}
	appName, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return 0, fmt.Errorf("可执行文件路径非法: %w", err)
	}
	var cwdPtr *uint16
	if cwd != "" {
		cwdPtr, err = windows.UTF16PtrFromString(cwd)
		if err != nil {
			return 0, fmt.Errorf("工作目录非法: %w", err)
		}
	}
	var pi windows.ProcessInformation
	flags := uint32(windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP |
		windows.CREATE_NO_WINDOW | windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT)
	// 尽量脱离调用方 Job Object：DETACHED_PROCESS 本身不脱离 Job，若服务宿主
	// 被放进带 KILL_ON_JOB_CLOSE 的 Job，父进程退出会连 helper 一起杀掉。
	// CREATE_BREAKAWAY_FROM_JOB 在 Job 不允许 breakaway 时返回 ACCESS_DENIED，
	// 此时退回普通 detached 启动（保持旧行为而不是完全失败）。
	if err := windows.CreateProcess(appName, cmdLine, nil, nil, true, flags|windows.CREATE_BREAKAWAY_FROM_JOB, nil, cwdPtr, &siw.StartupInfo, &pi); err != nil {
		var retryErr error
		if retryErr = windows.CreateProcess(appName, cmdLine, nil, nil, true, flags, nil, cwdPtr, &siw.StartupInfo, &pi); retryErr != nil {
			return 0, fmt.Errorf("启动 helper 失败: %w", err)
		}
	}
	pid := int(pi.ProcessId)
	_ = windows.CloseHandle(pi.Thread)
	_ = windows.CloseHandle(pi.Process)
	return pid, nil
}

// SameVolume 判断两个路径是否位于同一卷（目录 rename 的前提）。
func SameVolume(first, second string) bool {
	a, err := filepath.Abs(first)
	if err != nil {
		return false
	}
	b, err := filepath.Abs(second)
	if err != nil {
		return false
	}
	va := filepath.VolumeName(a)
	vb := filepath.VolumeName(b)
	if va == "" || vb == "" {
		return false
	}
	return strings.EqualFold(va, vb)
}

// scheduledDelete 同进程内已登记的延迟删除路径（防 removeTree 与调用方
// 重复登记同一批 PendingFileRenameOperations 项）。
var scheduledDelete sync.Map

// ScheduleDeleteTree 把目录/文件登记为"重启时删除"（MoveFileExW
// MOVEFILE_DELAY_UNTIL_REBOOT）。用于 helper 清理自己的 staging 与删不掉的残留。
func ScheduleDeleteTree(root string) {
	if root == "" {
		return
	}
	const moveFileDelayUntilReboot = 0x4
	var paths []string
	if info, err := os.Stat(root); err == nil && info.IsDir() {
		_ = filepath.Walk(root, func(path string, fi os.FileInfo, walkErr error) error {
			if path == root {
				return nil
			}
			// 遍历失败的子树（权限/占用）也要登记路径本身，否则重启后父目录
			// 因残留子项非空而删不掉。
			paths = append(paths, path)
			return nil
		})
		paths = append(paths, root)
	} else {
		paths = append(paths, root)
	}
	// 反转：先文件后目录（Walk 是先父后子，倒序保证子项先被登记）。
	for i, j := 0, len(paths)-1; i < j; i, j = i+1, j-1 {
		paths[i], paths[j] = paths[j], paths[i]
	}
	for _, candidate := range paths {
		key := strings.ToLower(filepath.Clean(candidate))
		if _, loaded := scheduledDelete.LoadOrStore(key, struct{}{}); loaded {
			continue
		}
		namePtr, err := windows.UTF16PtrFromString(candidate)
		if err != nil {
			continue
		}
		_ = windows.MoveFileEx(namePtr, nil, moveFileDelayUntilReboot)
	}
}

// DiskFreeBytes 返回目录所在卷的剩余字节数。
func DiskFreeBytes(directory string) (uint64, error) {
	ptr, err := windows.UTF16PtrFromString(directory)
	if err != nil {
		return 0, err
	}
	var freeAvailable, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeAvailable, &total, &totalFree); err != nil {
		return 0, err
	}
	return freeAvailable, nil
}

// RunExe 运行一个 exe（参数列表，不经 shell），返回合并输出与退出码。
// 用于 icacls 等内部工具调用；超时杀整棵进程树。
func RunExe(exe string, args []string, timeout time.Duration) (string, int, error) {
	stdout, stderr, code, err := runCaptured(exe, args, timeout)
	if err != nil {
		return strings.TrimSpace(stdout + "\n" + stderr), code, err
	}
	return strings.TrimSpace(stdout + "\n" + stderr), code, nil
}

// ExeVersion 运行 `<exe> --version` 并返回去空白后的 stdout；超时/非 0 退出返回错误。
// 独立成函数便于 helper/测试注入。
func ExeVersion(exe string, timeout time.Duration) (string, error) {
	if _, err := os.Stat(exe); err != nil {
		return "", fmt.Errorf("可执行文件不存在: %s", exe)
	}
	stdout, stderr, code, err := runCaptured(exe, []string{"--version"}, timeout)
	if err != nil {
		return "", err
	}
	stdout = strings.TrimSpace(stdout)
	if code != 0 {
		stderr = strings.TrimSpace(stderr)
		if len(stderr) > 200 {
			stderr = stderr[:200]
		}
		return stdout, fmt.Errorf("新版本退出码 %d（stderr=%s）", code, stderr)
	}
	return stdout, nil
}

func runCaptured(exe string, args []string, timeout time.Duration) (string, string, int, error) {
	if _, err := os.Stat(exe); err != nil {
		return "", "", -1, fmt.Errorf("可执行文件不存在: %s", exe)
	}
	stdoutP, err := newPipe()
	if err != nil {
		return "", "", -1, fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	stderrP, err := newPipe()
	if err != nil {
		stdoutP.close()
		return "", "", -1, fmt.Errorf("创建 stderr 管道失败: %w", err)
	}
	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		stdoutP.close()
		stderrP.close()
		return "", "", -1, fmt.Errorf("创建属性列表失败: %w", err)
	}
	defer attrList.Delete()
	stdHandles := []windows.Handle{stdoutP.write, stderrP.write}
	if err := attrList.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&stdHandles[0]), uintptr(len(stdHandles))*unsafe.Sizeof(stdHandles[0])); err != nil {
		stdoutP.close()
		stderrP.close()
		return "", "", -1, fmt.Errorf("配置句柄继承失败: %w", err)
	}
	var siw windows.StartupInfoEx
	siw.Cb = uint32(unsafe.Sizeof(siw))
	siw.Flags = windows.STARTF_USESTDHANDLES
	siw.StdOutput = stdoutP.write
	siw.StdErr = stderrP.write
	siw.ProcThreadAttributeList = attrList.List()

	cmdLineStr := windows.ComposeCommandLine(append([]string{exe}, args...))
	cmdLine, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		stdoutP.close()
		stderrP.close()
		return "", "", -1, fmt.Errorf("构造命令行失败: %w", err)
	}
	appName, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		stdoutP.close()
		stderrP.close()
		return "", "", -1, fmt.Errorf("可执行文件路径非法: %w", err)
	}
	var pi windows.ProcessInformation
	// 不挂起创建（挂起创建 + 恢复线程会留下进程镂空启发式特征）；
	// 创建后立即入 Job，入 Job 失败按 TerminateProcess 兜底。
	flags := uint32(windows.CREATE_NO_WINDOW | windows.EXTENDED_STARTUPINFO_PRESENT)
	if err := windows.CreateProcess(appName, cmdLine, nil, nil, true, flags, nil, nil, &siw.StartupInfo, &pi); err != nil {
		stdoutP.close()
		stderrP.close()
		return "", "", -1, fmt.Errorf("无法启动进程: %w", err)
	}
	defer func() {
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(pi.Thread)
	}()
	job, err := newKillOnCloseJob()
	if err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		stdoutP.close()
		stderrP.close()
		return "", "", -1, fmt.Errorf("创建 Job Object 失败: %w", err)
	}
	defer windows.CloseHandle(job)
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		stdoutP.close()
		stderrP.close()
		return "", "", -1, fmt.Errorf("入 Job Object 失败: %w", err)
	}
	stdoutP.closeWrite()
	stderrP.closeWrite()

	var stdoutBuf, stderrBuf truncBuffer
	stdoutH := &cancelableHandle{h: stdoutP.takeRead()}
	stderrH := &cancelableHandle{h: stderrP.takeRead()}
	doneReading := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); stdoutBuf.drain(stdoutH, 8192) }()
		go func() { defer wg.Done(); stderrBuf.drain(stderrH, 8192) }()
		wg.Wait()
		close(doneReading)
	}()

	waitDone := make(chan struct{})
	go func() {
		_, _ = windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		close(waitDone)
	}()
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	timedOut := false
	select {
	case <-waitDone:
	case <-time.After(timeout):
		timedOut = true
		_ = windows.TerminateJobObject(job, 1)
		_ = windows.TerminateProcess(pi.Process, 1)
		// 杀子进程后最多再等 5s；内核句柄/驱动阻塞导致进程退不掉时绝不永久挂死更新流程。
		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
		}
	}
	select {
	case <-doneReading:
	case <-time.After(3 * time.Second):
		_ = windows.TerminateJobObject(job, 1)
		select {
		case <-doneReading:
		case <-time.After(2 * time.Second):
			stdoutH.cancel()
			stderrH.cancel()
			select {
			case <-doneReading:
			case <-time.After(200 * time.Millisecond):
				stdoutH.cancel()
				stderrH.cancel()
				select {
				case <-doneReading:
				case <-time.After(800 * time.Millisecond):
				}
			}
		}
	}
	if timedOut {
		return stdoutBuf.result(), stderrBuf.result(), -1, fmt.Errorf("执行超时（%s）", timeout)
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(pi.Process, &exitCode); err != nil {
		return stdoutBuf.result(), stderrBuf.result(), -1, fmt.Errorf("读取退出码失败: %w", err)
	}
	return stdoutBuf.result(), stderrBuf.result(), int(exitCode), nil
}
