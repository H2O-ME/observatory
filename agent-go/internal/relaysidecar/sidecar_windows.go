//go:build windows

package relaysidecar

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
	"golang.org/x/sys/windows"
)

var (
	processAliveFn     = winproc.ProcessAlive
	stopManagedProcess = stopRelayProcess
	spawnRelayFn       = spawnRelayDetached
	findRelayProcessFn = findRelayProcess
)

// findRelayProcess 用 Toolhelp32 快照查找本机正在运行的受管 obs-relay-agent.exe。
// 严格比对完整可执行文件路径：只有成功读取镜像路径且规范化后等于托管目录内
// exe 完整路径时才认领；无法确认路径的同名进程只记录日志并拒绝接管，绝不乱杀。
func findRelayProcess(dir string) (int, bool) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(snap)

	wantFull := filepath.Join(dir, ExeName)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return 0, false
	}
	selfPID := uint32(os.Getpid())
	for {
		pid := pe.ProcessID
		exeName := strings.ToLower(windows.UTF16ToString(pe.ExeFile[:]))
		if pid != 0 && pid != selfPID && exeName == strings.ToLower(ExeName) {
			if matchProcessImage(pid, wantFull) {
				return int(pid), true
			}
		}
		pe.Size = uint32(unsafe.Sizeof(pe))
		if err := windows.Process32Next(snap, &pe); err != nil {
			break
		}
	}
	return 0, false
}

// normalizeProcessImagePath 规范化 Windows 镜像路径用于严格比较（去 \\?\ 前缀/绝对化/统一大小写）。
func normalizeProcessImagePath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, `\\?\`)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return strings.ToLower(filepath.Clean(p))
}

func matchProcessImage(pid uint32, wantFull string) bool {
	want := normalizeProcessImagePath(wantFull)
	if want == "" {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		log.Printf("[relaysidecar] 同名进程 pid=%d 无法打开句柄（%v），无法确认镜像路径，拒绝认领接管", pid, err)
		return false
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		log.Printf("[relaysidecar] 同名进程 pid=%d 查询完整镜像路径失败（%v），拒绝认领接管", pid, err)
		return false
	}
	full := normalizeProcessImagePath(windows.UTF16ToString(buf[:size]))
	return full != "" && full == want
}

// stopRelayProcess 终止由本守护器托管的推流进程并等待最多 timeout 退出。
func stopRelayProcess(pid int, timeout time.Duration) error {
	if pid <= 0 || !winproc.ProcessAlive(pid) {
		return nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|0x00100000, false, uint32(pid)) // SYNCHRONIZE
	if err != nil {
		if !winproc.ProcessAlive(pid) {
			return nil
		}
		return fmt.Errorf("打开进程句柄失败: %w", err)
	}
	defer windows.CloseHandle(h)
	if err := windows.TerminateProcess(h, 0); err != nil {
		if !winproc.ProcessAlive(pid) {
			return nil
		}
		return fmt.Errorf("终止进程失败: %w", err)
	}
	ms := uint32(timeout / time.Millisecond)
	if ms == 0 {
		ms = 1
	}
	ev, err := windows.WaitForSingleObject(h, ms)
	if err != nil {
		return fmt.Errorf("等待进程退出失败: %w", err)
	}
	if ev != 0 {
		return errors.New("等待托管推流进程退出超时")
	}
	return nil
}

// spawnRelayDetached 以独立后台进程拉起推流器。
// 配置只通过 env 注入，stdout/stderr 指向 DevNull（不落 relay.log 到磁盘）。
// 不挂入受控端 Job Object（尝试 CREATE_BREAKAWAY_FROM_JOB，失败自动降级）。
func spawnRelayDetached(exePath, workDir string, extraEnv []string) (int, error) {
	if !isRegularFile(workDir) {
		fi, err := os.Stat(workDir)
		if err != nil || !fi.IsDir() {
			return 0, fmt.Errorf("工作目录不可用: %w", err)
		}
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return 0, err
	}
	defer devNull.Close()

	tryStart := func(breakaway bool) (int, error) {
		cmd := exec.Command(exePath)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(), extraEnv...)
		cmd.Stdout = devNull
		cmd.Stderr = devNull
		cmd.Stdin = nil
		flags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW |
			windows.DETACHED_PROCESS | windows.CREATE_UNICODE_ENVIRONMENT)
		if breakaway {
			flags |= windows.CREATE_BREAKAWAY_FROM_JOB
		}
		cmd.SysProcAttr = &windows.SysProcAttr{
			CreationFlags: flags,
			HideWindow:    true,
		}
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		pid := cmd.Process.Pid
		// 后台持续监控/由 sidecar 巡检负责；这里释放 os.Process 句柄避免泄漏，也不用 Wait 阻塞。
		_ = cmd.Process.Release()
		return pid, nil
	}
	pid, err := tryStart(true)
	if err != nil {
		// Job 不允许 breakaway 时退化为普通 detached。
		pid, err = tryStart(false)
	}
	if err != nil {
		return 0, err
	}
	return pid, nil
}
