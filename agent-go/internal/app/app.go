// Package app 运行时装配：console 与 service 两种模式共用的执行体。
// 组装 config/state/link/command 并以 ctx 取消作为唯一停止信号。
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
	"github.com/H2O-ME/observatory/agent-go/internal/command"
	"github.com/H2O-ME/observatory/agent-go/internal/config"
	"github.com/H2O-ME/observatory/agent-go/internal/control"
	"github.com/H2O-ME/observatory/agent-go/internal/frameq"
	"github.com/H2O-ME/observatory/agent-go/internal/lifecycle"
	"github.com/H2O-ME/observatory/agent-go/internal/link"
	"github.com/H2O-ME/observatory/agent-go/internal/logging"
	"github.com/H2O-ME/observatory/agent-go/internal/netroute"
	"github.com/H2O-ME/observatory/agent-go/internal/relaysidecar"
	"github.com/H2O-ME/observatory/agent-go/internal/service"
	"github.com/H2O-ME/observatory/agent-go/internal/state"
	"github.com/H2O-ME/observatory/agent-go/internal/uninstall"
	"github.com/H2O-ME/observatory/agent-go/internal/update"
)

// FALLBACK_VERSION 与 Python version.py 保持一致；正常取 exe 旁的 VERSION 文件。
const FALLBACK_VERSION = "0.3.65"

var versionRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// ResolveVersion 读 exe 旁的 VERSION 文件（onedir 布局），非法/缺失回落默认值。
func ResolveVersion() string {
	exe, err := os.Executable()
	if err != nil {
		return FALLBACK_VERSION
	}
	blob, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "VERSION"))
	if err != nil {
		return FALLBACK_VERSION
	}
	text := strings.TrimSpace(string(blob))
	if len(text) > 64 {
		return FALLBACK_VERSION
	}
	if versionRE.MatchString(text) {
		return text
	}
	return FALLBACK_VERSION
}

// newBootID 每次进程运行一个随机 id（心跳 body 字段，服务端用于识别本次运行）。
func newBootID() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// App 装配好的运行时。Construct 失败时 Err 非 nil。
type App struct {
	Logger  *logging.Logger
	Config  *config.Config
	Paths   config.Paths
	Link    *link.Link
	Version string
	BootID  string

	disp   *command.Dispatcher
	worker *command.Worker
	client *link.Client
	auth   *link.AuthCoordinator

	captureEngine *capture.Engine
	frames        *frameq.Queue
	uploader      *netroute.Manager
	captureWake   chan struct{}
	controlMgr    *control.Manager
	updateMgr     *update.Manager
	uninstallMgr  *uninstall.Manager
	relaySidecar  *relaysidecar.Sidecar

	// mu 串行化配置读写/落盘（重注册与 welcome/config 推送可能并发）。
	mu sync.Mutex
	// sysMu/sysCache/sysCacheAt 缓存全量 sysinfo 静态字段，每 5 分钟刷新一次，
	// 避免 Go-only 运行后磁盘列表/CPU 型号停留在注册时刻。
	sysMu      sync.Mutex
	sysCache   map[string]any
	sysCacheAt time.Time
	// execEnabled 服务端下发的 exec_enabled 门控（原子读取，命令 worker 并发安全）。
	execEnabled atomic.Bool
	// fileWriteEnabled 服务端下发的 file_write_enabled 门控（files 写操作）。
	fileWriteEnabled atomic.Bool
	// captureScope atomic.Value(string)：采屏会话选择范围，避免 Grab 与配置推送互锁。
	captureScope atomic.Value
	// captureBackend atomic.Value(string)：capture_backend（auto/dxgi/gdi）。
	captureBackend atomic.Value
	// lockscreenCapture atomic.Bool：lockscreen_capture_enabled（默认 true）。
	lockscreenCapture atomic.Bool
	// autoUnlock atomic.Bool：auto_unlock_enabled（默认 true，锁屏自动空密码解锁）。
	autoUnlock atomic.Bool
	// autoUnlockMu/autoUnlockKey/autoUnlockRunning 保证一次锁屏只尝试一次。
	autoUnlockMu      sync.Mutex
	autoUnlockKey     string
	autoUnlockRunning bool
	// localSession 是否 console 本地调试模式（采屏与状态探针在当前会话执行）。
	localSession bool
	// liveControlMeta 控制流 helper 最近一次上报的真实采集元数据。
	liveControlMeta atomic.Pointer[capture.CaptureMeta]
	// hbReqMu / lastHBReq / hbReqPending 心跳立即上报防抖（突发会话事件合并）。
	hbReqMu      sync.Mutex
	lastHBReq    time.Time
	hbReqPending bool
	sessSnapMu   sync.Mutex
	sessSnapKey  string
	// controlActive 视频控制会话进行中（心跳 state.control_active 上报）。
	controlActive atomic.Bool
	// configDirty 配置落盘失败标记：后台定时重试 Save，不重复触发 enroll。
	configDirty atomic.Bool
	// updating 更新流程进行中（心跳 state.updating）。
	updating atomic.Bool
	// shutdownCh 进程内主动停服信号（update ready / uninstall 确认后）。
	shutdownCh   chan struct{}
	shutdownOnce sync.Once
	// maintenanceMu/maintenanceKind 进程级维护互斥：更新、卸载、重启任一时刻
	// 只允许一个进行，避免 swap 与 purge 互删目录 / 重启打断 helper。
	maintenanceMu   sync.Mutex
	maintenanceKind string
}

// Build 读取配置、初始化日志与链路。未注册（无 token）也会构建成功：
// 首条链路请求会以 401 走单飞重注册，这是零凭据设备的正常上线路径。
func Build(console bool) (*App, error) {
	paths := config.ResolvePaths("")
	// 先初始化日志再加载配置：配置损坏隔离 / .bak 恢复 / fallback 回补的诊断
	// 需要落进滚动日志（服务模式 stderr 不被 SCM 收集）。
	logger, err := logging.New(paths.LogsDir, console)
	if err != nil {
		return nil, fmt.Errorf("初始化日志失败: %w", err)
	}
	logger.BindStandardLog()
	cfg, err := config.Load(paths)
	if err != nil {
		logger.Close()
		return nil, fmt.Errorf("读配置失败: %w", err)
	}
	// 数据目录（状态/outbox/日志/帧队列）收紧到 SYSTEM+Administrators；
	// 对 OBS_PROGRAM_DATA/非生产路径自动跳过（Python A2 同语义）。
	config.HardenDataDir(paths)
	store, err := state.Open(paths.StatePath)
	if err != nil {
		logger.Close()
		return nil, fmt.Errorf("打开状态文件失败: %w", err)
	}

	version := ResolveVersion()
	bootID := newBootID()
	client := link.NewClient(cfg.BaseUrls, cfg.Token, version)
	clock := &link.Clock{}

	uploader := netroute.NewManager(netroute.Config{
		Enabled:          cfg.TruthySetting("route_upload_cf_enabled", true),
		CFBaseURL:        netroute.DefaultCFBaseURL,
		PreferredDomains: netroute.ParseList(cfg.StrSetting("route_cf_preferred_domains", netroute.DefaultPreferredDomain)),
		DoHURLs:          netroute.ParseList(cfg.StrSetting("route_doh_urls", netroute.DefaultDoHURL)),
		ECHMode:          netroute.NormalizeECHMode(cfg.StrSetting("route_ech_mode", netroute.ECHModeAuto)),
	}, link.TLSConfigFromEnv())
	client.SetFrameUploader(uploader)
	client.SetDohResolver(netroute.NewManager(netroute.Config{
		Enabled: true,
		DoHURLs: netroute.ParseList(cfg.StrSetting("route_doh_urls", netroute.DefaultDoHURL)),
	}, link.TLSConfigFromEnv()))
	client.SetEdgeMap(parseEdgeMap(cfg.StrSetting("route_edge_map", "")))

	a := &App{
		Logger:      logger,
		Config:      cfg,
		Paths:       paths,
		Version:     version,
		BootID:      bootID,
		client:      client,
		uploader:    uploader,
		captureWake: make(chan struct{}, 1),
		shutdownCh:  make(chan struct{}),
	}
	a.execEnabled.Store(cfg.ExecEnabled())
	a.fileWriteEnabled.Store(cfg.FileWriteEnabled())
	scopeInit, _ := cfg.Settings["capture_scope"].(string)
	a.captureScope.Store(scopeInit)
	backendInit, _ := cfg.Settings["capture_backend"].(string)
	a.captureBackend.Store(capture.NormalizeBackend(backendInit))
	a.lockscreenCapture.Store(settingBoolDefault(cfg.Settings, "lockscreen_capture_enabled", true))
	a.autoUnlock.Store(settingBoolDefault(cfg.Settings, "auto_unlock_enabled", true))
	a.localSession = console

	// 采屏 helper：console 模式在当前会话直接起子进程；服务模式跨会话拉进
	// 交互式桌面（SYSTEM/Session 0 看不到用户桌面）。
	exePath, _ := os.Executable()
	grabber := &capture.ProcessGrabber{
		ExePath: exePath,
		Local:   console,
		ScopeFn: func() string {
			v, _ := a.captureScope.Load().(string)
			return v
		},
		BackendFn: func() string {
			v, _ := a.captureBackend.Load().(string)
			return capture.NormalizeBackend(v)
		},
		LockscreenFn: func() bool {
			return a.lockscreenCapture.Load()
		},
	}
	a.captureEngine = capture.NewEngine(grabber.Grab, capture.SettingsFromMap(cfg.Settings), nil)
	a.captureEngine.SetGrabMetaProvider(func() capture.CaptureMeta {
		if cm := a.liveControlMeta.Load(); cm != nil && a.controlActive.Load() {
			return *cm
		}
		return grabber.LastMeta()
	})
	a.captureEngine.SetGrabAttemptMetaProvider(grabber.LastAttemptMeta)
	if frames, qerr := frameq.New(filepath.Join(paths.DataDir, "frames-pending"), frameq.DefaultMaxEntries); qerr != nil {
		log.Printf("帧队列目录不可用（截图/时间线上传禁用）: %v", qerr)
	} else {
		a.frames = frames
		a.captureEngine.SetOnFrame(func(frame capture.Frame) {
			frame.SessionID = grabber.SessionID()
			if err := frames.Enqueue(frame); err != nil {
				log.Printf("帧入队失败: %v", err)
				return
			}
			frames.Wake()
		})
	}

	a.controlMgr = control.NewManager(control.Options{
		ExePath:  exePath,
		Local:    console,
		Sender:   a,
		MaxWidth: a.controlMaxWidth,
		Enabled:  a.controlEnabled,
		Scope: func() string {
			v, _ := a.captureScope.Load().(string)
			return v
		},
		Carrier: func() string {
			if a.Link == nil {
				return ""
			}
			return a.Link.Carrier()
		},
		OnSessionChange: func(active, video bool) {
			// 视频控制流期间暂停周期采集：两次抓屏互相抢 CPU/带宽（与 Python
			// set_control_active 同语义）。会话结束立即唤醒采集循环重新评估。
			a.controlActive.Store(active && video)
			if !active {
				a.liveControlMeta.Store(nil)
			}
			if a.captureEngine == nil {
				return
			}
			a.captureEngine.SetControlActive(active && video)
			a.wakeCapture()
		},
		Backend: func() string {
			v, _ := a.captureBackend.Load().(string)
			return capture.NormalizeBackend(v)
		},
		LockscreenEnabled: func() bool { return a.lockscreenCapture.Load() },
		OnCaptureMeta:     a.onControlCaptureMeta,
	})

	auth := link.NewAuthCoordinator(a.reEnroll)
	a.auth = auth
	// 推流 sidecar 与主服务完全解耦：不持 maintenance lock、不触发主服务重启。
	// 直接平铺在受控端已有数据目录根，不新建目录、不落配置/日志文件。
	a.relaySidecar = relaysidecar.New(relaysidecar.Options{
		Dir:      paths.DataDir,
		Download: client.DownloadURLPackage,
	})
	// 心跳/轮询间隔来自 config.settings（服务端可远程调整）。
	linkOpts := link.Options{
		Client:           client,
		Store:            store,
		Clock:            clock,
		Auth:             auth,
		DeviceUID:        cfg.DeviceUID,
		HostUID:          cfg.HostUID,
		AgentImpl:        config.AgentImpl,
		AgentVersion:     version,
		BootID:           bootID,
		HeartbeatS:       cfg.HeartbeatIntervalS(),
		PollIntervalS:    cfg.PollIntervalS(),
		ProbeBaseS:       time.Duration(cfg.TransportReprobeS()) * time.Second,
		OnServerConfig:   a.applyServerConfig,
		HeartbeatPayload: a.heartbeatPayload,
		OnControl:        a.controlMgr.Submit,
		OnUpdateOffer:    a.handleUpdateOffer,
		OnRelayOffer:     a.relaySidecar.Offer,
		OnUninstall:      a.handleUninstallEnvelope,
		OnCarrierChange: func(previous, current, reason string) {
			if current != "ws" {
				// 二进制控制帧只能走 WS；载体降级时立即结束控制会话。
				a.controlMgr.SubmitStop("", "carrier_lost")
			}
		},
	}
	lk := link.New(linkOpts)
	a.Link = lk

	a.disp = command.NewDispatcher(1024)
	command.RegisterExec(a.disp, func() bool { return a.execEnabled.Load() })
	command.RegisterFiles(a.disp, func() bool { return a.fileWriteEnabled.Load() })
	command.RegisterSysinfo(a.disp, version)
	command.RegisterCapture(a.disp, a.captureEngine)

	a.updateMgr = update.NewManager(update.Options{
		CurrentVersion: version,
		InstallDir:     paths.InstallDir,
		StagingDir:     filepath.Join(paths.DataDir, "staging"),
		CurrentPID:     os.Getpid(),
		AutoUpdate:     a.autoUpdateEnabled,
		Fetch: func(ctx context.Context, targetVersion, destination string) error {
			return a.client.DownloadGoPackage(ctx, targetVersion, destination)
		},
		Emit:     a.updateEvent,
		Shutdown: a.Shutdown,
		TryLock:  func() bool { return a.tryMaintenance("update") },
		Unlock:   func() { a.releaseMaintenance("update") },
	})
	a.disp.Register("update", a.updateMgr.Handle)

	a.uninstallMgr = uninstall.NewManager(uninstall.Options{
		InstallDir: paths.InstallDir,
		DataDir:    paths.DataDir,
		CurrentPID: os.Getpid(),
		Emit:       a.SendEvent,
		Shutdown:   a.Shutdown,
		Ack:        a.uninstallAck,
		UplinkAck: func(ctx context.Context, commandID string) error {
			if a.Link == nil {
				return fmt.Errorf("链路未就绪")
			}
			body := map[string]any{"ok": true, "device_time_ms": time.Now().UnixMilli()}
			// 裸 uninstall 信封的内部 ID（env-uninstall-*）不在服务端 journal，
			// 省略 command_id 让服务端按本机唯一开放卸载任务结算。
			if commandID != "" && !strings.HasPrefix(commandID, "env-uninstall-") {
				body["command_id"] = commandID
			}
			return a.Link.SendWait(ctx, "uninstall_ack", body, 7*time.Second)
		},
		TryLock: func() bool { return a.tryMaintenance("uninstall") },
		Unlock:  func() { a.releaseMaintenance("uninstall") },
	})
	a.disp.Register("uninstall", a.uninstallMgr.Handle)

	// 生命周期命令（log_tail/reload_config/restart_agent/reboot/poweroff）：
	// Go-only 设备（无 Python 主机行）由 Go 自己执行；并存期服务端仍把
	// restart_agent 等路由给 Python 主机行，只有直发 -G 行或 Go-only 才到这里。
	lifecycle.Register(a.disp, lifecycle.Options{
		LogPath:        filepath.Join(paths.LogsDir, "agent.log"),
		ConfigSnapshot: a.configSnapshot,
		RestartBlocker: func() string {
			switch busy := a.maintenanceBusy(); busy {
			case "update":
				return "更新进行中，拒绝重启"
			case "uninstall":
				return "卸载进行中，拒绝重启"
			case "":
				return ""
			default:
				return "维护操作进行中，拒绝重启"
			}
		},
		CommitRestart: func() (lifecycle.RestartOutcome, error) {
			if !a.tryMaintenance("restart") {
				reason := "维护操作进行中，拒绝重启"
				switch busy := a.maintenanceBusy(); busy {
				case "update":
					reason = "更新进行中，拒绝重启"
				case "uninstall":
					reason = "卸载进行中，拒绝重启"
				case "restart":
					reason = "已有重启正在进行中"
				}
				return lifecycle.RestartOutcome{}, fmt.Errorf("%s", reason)
			}
			registered, recovery := service.CommitRestart()
			if !registered && !recovery {
				a.releaseMaintenance("restart")
			}
			return lifecycle.RestartOutcome{Registered: registered, Recovery: recovery}, nil
		},
		Exit: func(code int) {
			if a.Logger != nil {
				a.Logger.Close()
			}
			os.Exit(code)
		},
		Emit: a.SendEvent,
	})

	a.worker = command.NewWorker(store, a.disp, lk.Wake, version)
	return a, nil
}

// configSnapshot 返回当前生效设置快照（reload_config 回执用；持锁拷贝）。
func (a *App) configSnapshot() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]any, len(a.Config.Settings))
	for key, value := range a.Config.Settings {
		out[key] = value
	}
	return out
}

// tryMaintenance 进入进程级维护互斥（更新/卸载/重启）。失败返回 false。
func (a *App) tryMaintenance(kind string) bool {
	a.maintenanceMu.Lock()
	defer a.maintenanceMu.Unlock()
	if a.maintenanceKind != "" {
		log.Printf("维护操作互斥：%s 进行中，拒绝 %s", a.maintenanceKind, kind)
		return false
	}
	a.maintenanceKind = kind
	return true
}

// releaseMaintenance 释放维护互斥（仅当持有者是 kind）。
func (a *App) releaseMaintenance(kind string) {
	a.maintenanceMu.Lock()
	defer a.maintenanceMu.Unlock()
	if a.maintenanceKind == kind {
		a.maintenanceKind = ""
	}
}

// maintenanceBusy 返回当前维护动作类型（空 = 空闲）。
func (a *App) maintenanceBusy() string {
	a.maintenanceMu.Lock()
	defer a.maintenanceMu.Unlock()
	return a.maintenanceKind
}

// autoUpdateEnabled 读取 auto_update 开关（受 a.mu 保护）。
func (a *App) autoUpdateEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Config.TruthySetting("auto_update", true)
}

// Shutdown 请求运行时停止（幂等）。update_ready / uninstall 确认后调用；
// Run 关闭链路、取消上下文并返回，服务宿主据 SCM 状态退出。
func (a *App) Shutdown(reason string) {
	a.shutdownOnce.Do(func() {
		log.Printf("请求停止服务：%s", reason)
		close(a.shutdownCh)
	})
}

// updateEvent 更新流程事件：维护 state.updating 并上报服务端；update_ready
// 是停服前最后一个关键事件，等 outbox 确认（最多 3s）再交给 Shutdown。
func (a *App) updateEvent(name string, data map[string]any) {
	switch name {
	case "update_started", "update_downloading", "update_extracting", "update_precheck", "update_helper_started":
		a.updating.Store(true)
	case "update_failed", "update_ready":
		a.updating.Store(false)
	}
	if a.Link == nil {
		return
	}
	body := map[string]any{"event": name, "data": data}
	if name == "update_ready" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := a.Link.SendWait(ctx, "event", body, 3*time.Second); err != nil {
			log.Printf("事件 %s 上报未确认：%v", name, err)
		}
		return
	}
	if err := a.Link.Send("event", body); err != nil {
		log.Printf("更新事件 %s 入队失败: %v", name, err)
	}
}

// handleUninstallEnvelope 裸 uninstall 下行信封（无 command_id）：内部生成
// 一次性操作 id 交给唯一卸载处理器，不进入 pending 队列（对齐 Python runtime）。
func (a *App) handleUninstallEnvelope() {
	if a.disp == nil || a.uninstallMgr == nil {
		return
	}
	log.Printf("收到裸 uninstall 信封，内部派发给卸载处理器")
	cmd := &command.Command{
		ID:         "env-uninstall-" + newOpID(),
		Type:       "uninstall",
		Payload:    map[string]any{},
		ReceivedAt: time.Now().UnixMilli(),
	}
	a.disp.Dispatch(cmd)
}

// handleUpdateOffer 协议级 update_offer（含 welcome.update_offer）无回执内部
// 派发到 update 处理器——与 Python _dispatch_internal 同语义。
func (a *App) handleUpdateOffer(body map[string]any) {
	if a.disp == nil || len(body) == 0 {
		return
	}
	cmd := &command.Command{
		ID:         newOpID(),
		Type:       "update",
		Payload:    body,
		ReceivedAt: time.Now().UnixMilli(),
	}
	result := a.disp.Dispatch(cmd)
	if result == nil {
		return
	}
	if !result.OK {
		log.Printf("内部派发 update 未开始：%s（code=%s）", result.Error, result.ErrorCode)
		return
	}
	log.Printf("内部派发 update 已开始：%v", result.Result)
}

func newOpID() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// uninstallAck 远程卸载确认：POST /api/v1/agent/uninstall/ack（同步幂等；
// 设备数据目录即将被 purge helper 删除，不能依赖 outbox 补发）。
func (a *App) uninstallAck(ctx context.Context, commandID string, helperPID int) error {
	body := map[string]any{
		"stage":      "confirmed",
		"helper_pid": helperPID,
	}
	if commandID != "" {
		body["command_id"] = commandID
	}
	blob, err := json.Marshal(body)
	if err != nil {
		return err
	}
	post := func() (*link.Response, error) {
		return a.client.Request(
			ctx,
			http.MethodPost,
			"/api/v1/agent/uninstall/ack",
			blob,
			10*time.Second,
			map[string]string{"Content-Type": "application/json"},
		)
	}
	resp, err := post()
	if err != nil {
		return err
	}
	if statusErr := link.RaiseForStatus(resp, nil, "uninstall/ack"); statusErr != nil {
		if link.KindOf(statusErr) != link.KindAuth {
			return statusErr
		}
		// 令牌已轮换/过期（401）：先重新注册拿新令牌，再用新令牌重试确认。
		log.Printf("uninstall ack 鉴权失败，重新注册后重试: %v", statusErr)
		if rerr := a.reEnroll(ctx); rerr != nil {
			return fmt.Errorf("卸载回执重认证失败: %w", rerr)
		}
		resp, err = post()
		if err != nil {
			return err
		}
		if rerr := link.RaiseForStatus(resp, nil, "uninstall/ack"); rerr != nil {
			return rerr
		}
	}
	var parsed struct {
		Settled     bool `json:"settled"`
		Uninstalled bool `json:"uninstalled"`
	}
	unsettled := func() bool {
		return len(resp.Body) > 0 && json.Unmarshal(resp.Body, &parsed) == nil && !parsed.Settled && !parsed.Uninstalled
	}
	if unsettled() {
		// 服务端判定本次认证是旧令牌（轮转宽限期）：未结算也未标卸载。
		// 重新注册取得当前令牌后再确认一次，避免本地删了数据服务端却仍挂
		// running/unconfirmed 幽灵记录。
		log.Printf("uninstall ack 未被服务端接受（旧令牌？），重新注册后重试")
		if rerr := a.reEnroll(ctx); rerr != nil {
			return fmt.Errorf("卸载回执重认证失败: %w", rerr)
		}
		resp, err = post()
		if err != nil {
			return err
		}
		if rerr := link.RaiseForStatus(resp, nil, "uninstall/ack"); rerr != nil {
			return rerr
		}
		parsed = struct {
			Settled     bool `json:"settled"`
			Uninstalled bool `json:"uninstalled"`
		}{}
		if unsettled() {
			return fmt.Errorf("卸载回执未被服务端结算（设备未标记卸载）")
		}
	}
	return nil
}

// reEnroll 单飞重注册：enroll → 新令牌/线路原子写盘 → 广播载体重连。
func (a *App) reEnroll(ctx context.Context) error {
	si := command.CollectSysinfo(a.Version)
	result, err := a.client.Enroll(ctx, link.EnrollParams{
		DeviceUID:    a.Config.DeviceUID,
		HostUID:      a.Config.HostUID,
		AgentImpl:    config.AgentImpl,
		Hostname:     si.Hostname,
		OSName:       si.OSName,
		OSVersion:    si.OSVersion,
		Arch:         si.Arch,
		AgentVersion: a.Version,
		Sysinfo:      si.ToMap(),
		Sessions:     sessionsFromSysinfo(si.Sessions),
		Code:         a.Config.EnrollKey,
		BootID:       a.BootID,
	})
	if err != nil {
		return err
	}
	a.mu.Lock()
	if result.Token != "" {
		a.Config.Token = result.Token
	}
	if len(result.BaseURLs) > 0 {
		a.Config.BaseUrls = result.BaseURLs
	}
	if result.ServerVersion != "" {
		a.Config.ServerVersion = result.ServerVersion
	}
	if rawCfg, ok := result.Raw["config"].(map[string]any); ok {
		a.applyServerConfigLocked(rawCfg)
	}
	if err := a.Config.Save(a.Paths); err != nil {
		// 令牌已在内存/client 生效；写盘失败置 dirty 由后台重试，不返回错误
		// 触发反复 re-enroll（Python _save_dirty 同语义）。
		a.configDirty.Store(true)
		a.mu.Unlock()
		log.Printf("新令牌写盘失败（保留内存令牌，后台重试落盘）: %v", err)
		return nil
	}
	a.configDirty.Store(false)
	a.mu.Unlock()
	log.Printf("重新注册成功，新令牌已写盘")
	return nil
}

// sessionsFromSysinfo 把 sysinfo.sessions 规范为 enroll 请求的 []map[string]any。
func sessionsFromSysinfo(raw any) []map[string]any {
	switch v := raw.(type) {
	case []map[string]any:
		return v
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

// configFlushLoop 后台重试落盘失败的新令牌/服务端配置（15s 间隔）。
func (a *App) configFlushLoop(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !a.configDirty.Load() {
				continue
			}
			a.mu.Lock()
			err := a.Config.Save(a.Paths)
			if err == nil {
				a.configDirty.Store(false)
			}
			a.mu.Unlock()
			if err != nil {
				log.Printf("配置后台重试落盘失败: %v", err)
			}
		}
	}
}

// parseEdgeMap 解析服务端下发的 host=ESA,host2=Cloudflare 映射（不做域名猜测，未知 host 无徽标）。
func parseEdgeMap(raw string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == ' ' || r == '\t'
	}) {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) == 2 && strings.TrimSpace(kv[0]) != "" {
			out[strings.ToLower(strings.TrimSpace(kv[0]))] = strings.TrimSpace(kv[1])
		}
	}
	return out
}

// applyServerConfig 服务端 welcome/config 推送的生效设置：只接受已知设置键，
// 变更时刷新门控并原子落盘（服务端设置是唯一事实来源，覆盖本地默认）。
func (a *App) applyServerConfig(raw map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.applyServerConfigLocked(raw) {
		return
	}
	if err := a.Config.Save(a.Paths); err != nil {
		a.configDirty.Store(true)
		log.Printf("服务端配置写盘失败（内存已生效，后台重试）: %v", err)
	} else {
		a.configDirty.Store(false)
	}
}

// applyServerConfigLocked 调用方持 a.mu。返回是否有变更。
func (a *App) applyServerConfigLocked(raw map[string]any) bool {
	if len(raw) == 0 {
		return false
	}
	wasControlEnabled := a.Config.ControlEnabled()
	changed := false
	for key := range config.DefaultSettings() {
		value, ok := raw[key]
		if !ok {
			continue
		}
		if old, exists := a.Config.Settings[key]; !exists || !reflect.DeepEqual(old, value) {
			a.Config.Settings[key] = value
			changed = true
		}
	}
	if changed {
		a.execEnabled.Store(a.Config.ExecEnabled())
		a.fileWriteEnabled.Store(a.Config.FileWriteEnabled())
		if sv, ok := a.Config.Settings["capture_scope"].(string); ok {
			a.captureScope.Store(sv)
		}
		if bv, ok := a.Config.Settings["capture_backend"].(string); ok {
			a.captureBackend.Store(capture.NormalizeBackend(bv))
		}
		a.lockscreenCapture.Store(settingBoolDefault(a.Config.Settings, "lockscreen_capture_enabled", true))
		prevAutoUnlock := a.autoUnlock.Swap(settingBoolDefault(a.Config.Settings, "auto_unlock_enabled", true))
		if a.autoUnlock.Load() && !prevAutoUnlock {
			// 设置从关改开时若设备当前正锁屏，立即补一次自动解锁检查。
			go a.checkAutoUnlock()
		}
		if wasControlEnabled && !a.Config.ControlEnabled() && a.controlMgr != nil {
			// 管理员关闭实时控制：进行中的会话必须立刻结束（服务端同时撤销
			// grant 并关闭观看端；这里是受控端自己的纵深防御）。
			a.controlMgr.SubmitStop("", "control_disabled")
		}
		if a.captureEngine != nil {
			a.captureEngine.UpdateSettings(capture.SettingsFromMap(a.Config.Settings))
			a.wakeCapture()
		}
		if a.uploader != nil {
			a.uploader.UpdateConfig(netroute.Config{
				Enabled:          a.Config.TruthySetting("route_upload_cf_enabled", true),
				CFBaseURL:        netroute.DefaultCFBaseURL,
				PreferredDomains: netroute.ParseList(a.Config.StrSetting("route_cf_preferred_domains", netroute.DefaultPreferredDomain)),
				DoHURLs:          netroute.ParseList(a.Config.StrSetting("route_doh_urls", netroute.DefaultDoHURL)),
				ECHMode:          netroute.NormalizeECHMode(a.Config.StrSetting("route_ech_mode", netroute.ECHModeAuto)),
			})
			// 主链路（ESA）同样由受控端本机走下发 DoH 解析。
			dohOnly := netroute.NewManager(netroute.Config{
				Enabled: true,
				DoHURLs: netroute.ParseList(a.Config.StrSetting("route_doh_urls", netroute.DefaultDoHURL)),
			}, link.TLSConfigFromEnv())
			a.client.SetDohResolver(dohOnly)
			a.client.SetEdgeMap(parseEdgeMap(a.Config.StrSetting("route_edge_map", "")))
		}
	}
	return changed
}

// Run 阻塞运行直到 ctx 取消。心跳、命令 worker、链路循环并行，
// ctx 取消后全部退出并关闭日志。
func (a *App) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.worker.Run(runCtx)
	}()
	go a.Link.HeartbeatLoop(runCtx)
	go a.configFlushLoop(runCtx)
	// 清理 0.3.60 曾注册的周期计划任务（会触发 Defender 持久化驻留误报）；只走 SCM 原生保活。
	service.RemoveLegacyWatchdog()
	if a.relaySidecar != nil {
		go a.relaySidecar.Run(runCtx)
	}
	if a.captureEngine != nil {
		go a.captureLoop(runCtx)
	}
	if a.frames != nil {
		go a.frameUploadLoop(runCtx)
	}
	if a.controlMgr != nil {
		go a.controlMgr.Run(runCtx)
	}
	if a.captureEngine != nil {
		a.startSessionWatcher(runCtx)
		go a.autoUnlockLoop(runCtx)
	}
	go func() {
		select {
		case <-ctx.Done():
		case <-a.shutdownCh:
			a.Link.Close()
			cancel()
		}
	}()
	a.Link.Run(runCtx)
	// link 退出（含 410/4410 终态）即取消运行时上下文：否则 worker 仍阻塞在
	// 命令轮询上，进程永远不退（墓碑用例实证）。
	cancel()
	<-done
	return nil
}
