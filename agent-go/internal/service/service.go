// Package service SCM 控制器与宿主（win/service.py 的移植）。
// 语义对齐 Python 版：
//   - install：CreateService(AUTO_START) 已存在则 ChangeServiceConfig 更新，
//     再配描述/延迟自启/失败恢复（5s/15s/60s，ResetPeriod 86400s）。
//   - start：6 次尝试，RUNNING 后额外确认 3s 仍在运行（SCM settling 竞态）。
//   - stop：已停止/不存在视为成功，60s 内等到 STOPPED。
//   - remove：不存在视为成功；DeleteService。
package service

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// 服务身份常量。Go 版与 Python 版同机并存：必须用不同的服务名
// （ObservatoryAgent 已被 Python 版占用），否则安装时 ChangeServiceConfig
// 会把正在运行的 Python 服务改成指向 Go exe。
const (
	Name        = "ObservatoryAgentGo"
	DisplayName = "Observatory 受控端 (Go)"
	Description = "Observatory Go 受控端：与现有受控端并存，按授权接受控制台指令。"
)

// 失败恢复参数（service.py:84-85）：A2 主机制。
var RecoveryDelays = []time.Duration{5 * time.Second, 15 * time.Second, 60 * time.Second}

const recoveryResetPeriodS = 86400

// start 重试参数（service.py:88-91）。
const (
	StartAttempts = 6
	StartSettleS  = 25 * time.Second
	StartConfirmS = 3 * time.Second
	StartBackoffS = 3 * time.Second
)

// StopTimeoutS 停止等待预算（service.py:87）。
const StopTimeoutS = 60 * time.Second

// errNotExist 统一的服务不存在错误（调用方按"成功"处理）。
var errNotExist = errors.New("服务不存在")

func openService(access uint32) (*mgr.Service, func(), error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, nil, fmt.Errorf("打开服务管理器失败（需要管理员权限）: %w", err)
	}
	s, err := m.OpenService(Name)
	if err != nil {
		m.Disconnect()
		return nil, nil, errNotExist
	}
	return s, func() {
		s.Close()
		m.Disconnect()
	}, nil
}

// Install 注册（或更新）服务并写失败恢复。
func Install(exePath string) error {
	if exePath == "" {
		return errors.New("可执行文件路径为空")
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("打开服务管理器失败（需要管理员权限）: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(Name)
	if err != nil {
		// 不存在 → 创建。
		cfg := mgr.Config{
			StartType:        mgr.StartAutomatic,
			DisplayName:      DisplayName,
			Description:      Description,
			DelayedAutoStart: true,
		}
		s, err = m.CreateService(Name, exePath, cfg)
		if err != nil {
			return fmt.Errorf("创建服务失败: %w", err)
		}
	} else {
		// 已存在 → 更新配置（安装器重装路径）。
		cfg := mgr.Config{
			StartType:        mgr.StartAutomatic,
			DisplayName:      DisplayName,
			Description:      Description,
			DelayedAutoStart: true,
		}
		if err := s.UpdateConfig(cfg); err != nil {
			s.Close()
			return fmt.Errorf("更新已有服务失败: %w", err)
		}
	}
	defer s.Close()
	return configureRecovery(s)
}

// configureRecovery 失败动作 = 立即重启（A2 主机制）；失败只降级不致命。
func configureRecovery(s *mgr.Service) error {
	actions := make([]mgr.RecoveryAction, 0, len(RecoveryDelays))
	for _, d := range RecoveryDelays {
		actions = append(actions, mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: d})
	}
	if err := s.SetRecoveryActions(actions, recoveryResetPeriodS); err != nil {
		return fmt.Errorf("设置失败恢复动作: %w", err)
	}
	return nil
}

// Status 返回服务当前状态；不存在时返回 exists=false。
// 只需要 CONNECT/QUERY_STATUS 权限（Python status 非 admin 也能查），
// 不走 mgr.Connect（它申请 ALL_ACCESS，非 admin 直接拒绝）。
func Status() (svc.Status, bool, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return svc.Status{}, false, fmt.Errorf("打开服务管理器失败: %w", err)
	}
	defer windows.CloseServiceHandle(scm)
	namePtr, _ := windows.UTF16PtrFromString(Name)
	h, err := windows.OpenService(scm, namePtr, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return svc.Status{}, false, nil // 不存在按未安装处理
	}
	defer windows.CloseServiceHandle(h)
	var info windows.SERVICE_STATUS_PROCESS
	var need uint32
	if err := windows.QueryServiceStatusEx(h, windows.SC_STATUS_PROCESS_INFO,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), &need); err != nil {
		return svc.Status{}, true, fmt.Errorf("查询服务状态失败: %w", err)
	}
	st := svc.Status{
		State:         svc.State(info.CurrentState),
		ProcessId:     info.ProcessId,
		Win32ExitCode: info.Win32ExitCode,
	}
	return st, true, nil
}

// Start 启动服务并在 RUNNING 后额外确认 3s 仍在运行；带 6 次重试。
func Start() error {
	s, cleanup, err := openService(windows.SERVICE_ALL_ACCESS)
	if err != nil {
		if errors.Is(err, errNotExist) {
			return errors.New("服务未安装")
		}
		return err
	}
	defer cleanup()

	for attempt := 1; attempt <= StartAttempts; attempt++ {
		st, err := s.Query()
		if err == nil && st.State == svc.Running {
			return nil
		}
		if err != nil || st.State == svc.Stopped {
			if err := s.Start(); err != nil {
				// 已在跑则不算失败。
				if !errors.Is(err, errAlreadyRunning) {
					time.Sleep(StartBackoffS * time.Duration(attempt))
					continue
				}
			}
		}
		// settle：等待 RUNNING。
		deadline := time.Now().Add(StartSettleS)
		for time.Now().Before(deadline) {
			time.Sleep(500 * time.Millisecond)
			st, err := s.Query()
			if err != nil {
				break
			}
			if st.State == svc.Running {
				// 确认期：SCM settling/杀软扫描后可能马上掉下来。
				time.Sleep(StartConfirmS)
				st2, err := s.Query()
				if err == nil && st2.State == svc.Running {
					return nil
				}
				break
			}
			if st.State == svc.Stopped {
				break
			}
		}
		time.Sleep(StartBackoffS * time.Duration(attempt))
	}
	return errors.New("服务多次尝试后仍未进入 RUNNING")
}

var errAlreadyRunning = errors.New("服务已在运行")

// Stop 停止服务；已停止/不存在视为成功。返回是否最终 STOPPED。
func Stop() (bool, error) {
	s, cleanup, err := openService(windows.SERVICE_ALL_ACCESS)
	if err != nil {
		if errors.Is(err, errNotExist) {
			return true, nil
		}
		return false, err
	}
	defer cleanup()
	st, err := s.Query()
	if err != nil {
		return false, fmt.Errorf("查询服务状态失败: %w", err)
	}
	if st.State == svc.Stopped {
		return true, nil
	}
	if _, err := s.Control(svc.Stop); err != nil {
		return false, fmt.Errorf("停止服务失败: %w", err)
	}
	deadline := time.Now().Add(StopTimeoutS)
	for time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
		st, err := s.Query()
		if err != nil {
			return false, fmt.Errorf("查询服务状态失败: %w", err)
		}
		if st.State == svc.Stopped {
			return true, nil
		}
	}
	return false, errors.New("服务在 60s 内未到达 STOPPED")
}

// Remove 删除服务注册；不存在视为成功。不负责停止（调用方先 Stop）。
func Remove() (bool, error) {
	s, cleanup, err := openService(windows.SERVICE_ALL_ACCESS)
	if err != nil {
		if errors.Is(err, errNotExist) {
			return true, nil
		}
		return false, err
	}
	defer cleanup()
	if err := s.Delete(); err != nil {
		return false, fmt.Errorf("删除服务失败: %w", err)
	}
	return true, nil
}

// IsWindowsService 判断当前进程是否由 SCM 拉起。
func IsWindowsService() (bool, error) {
	return svc.IsWindowsService()
}

// Host 以服务身份运行：handler 是 SCM 回调，run 是业务主循环。
// 停止请求到达后给 run 最多 30s 收尾（Python SvcStop 30s 预算语义），
// 超时后直接返回 Stopped，由 SCM 决定是否强杀。
func Host(run func(ctx *StopContext) error) error {
	return svc.Run(Name, hostHandler{run: run})
}

// hostHandler 实现 svc.Handler 接口。
type hostHandler struct {
	run func(ctx *StopContext) error
}

func (h hostHandler) Execute(args []string, req <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending}
	runCtx := NewStopContext()
	// 通知 SCM 我们接受 Stop/Shutdown。
	changes <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}

	runDone := make(chan error, 1)
	go func() { runDone <- h.run(runCtx) }()

	// 停止等待期心跳（checkPoint 递增，WaitHint 展示 30s 预算）。
	checkPoint := uint32(1)
	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				runCtx.Cancel()
				changes <- svc.Status{State: svc.StopPending, CheckPoint: checkPoint, WaitHint: uint32((30 * time.Second).Milliseconds())}
				// 30s 预算：等业务收尾。
				select {
				case <-runDone:
				case <-time.After(30 * time.Second):
				}
				checkPoint++
				changes <- svc.Status{State: svc.Stopped, CheckPoint: checkPoint}
				return false, 0
			default:
				continue
			}
		case <-runDone:
			// 业务自行退出（例如 410 终态）。
			changes <- svc.Status{State: svc.Stopped, CheckPoint: checkPoint}
			return false, 0
		case <-time.After(3 * time.Second):
			if runCtx.Expired() {
				checkPoint++
				changes <- svc.Status{State: svc.StopPending, CheckPoint: checkPoint}
			}
		}
	}
}
