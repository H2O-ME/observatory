// Package app 运行时装配：console 与 service 两种模式共用的执行体。
// 组装 config/state/link/command 并以 ctx 取消作为唯一停止信号。
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"

	"github.com/H2O-ME/observatory/agent-go/internal/command"
	"github.com/H2O-ME/observatory/agent-go/internal/config"
	"github.com/H2O-ME/observatory/agent-go/internal/link"
	"github.com/H2O-ME/observatory/agent-go/internal/logging"
	"github.com/H2O-ME/observatory/agent-go/internal/state"
)

// FALLBACK_VERSION 与 Python version.py 保持一致；正常取 exe 旁的 VERSION 文件。
const FALLBACK_VERSION = "0.3.26"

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
	text := string(blob)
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
}

// Build 读取配置、初始化日志与链路。未注册（无 token）也会构建成功：
// 首条链路请求会以 401 走单飞重注册，这是零凭据设备的正常上线路径。
func Build(console bool) (*App, error) {
	paths := config.ResolvePaths("")
	cfg, err := config.Load(paths)
	if err != nil {
		return nil, fmt.Errorf("读配置失败: %w", err)
	}
	logger, err := logging.New(paths.LogsDir, console)
	if err != nil {
		return nil, fmt.Errorf("初始化日志失败: %w", err)
	}
	store, err := state.Open(paths.StatePath)
	if err != nil {
		logger.Close()
		return nil, fmt.Errorf("打开状态文件失败: %w", err)
	}

	version := ResolveVersion()
	bootID := newBootID()
	client := link.NewClient(cfg.BaseUrls, cfg.Token, version)
	clock := &link.Clock{}

	a := &App{
		Logger:  logger,
		Config:  cfg,
		Paths:   paths,
		Version: version,
		BootID:  bootID,
		client:  client,
	}

	auth := link.NewAuthCoordinator(a.reEnroll)
	// 心跳/轮询间隔来自 config.settings（服务端可远程调整）。
	linkOpts := link.Options{
		Client:        client,
		Store:         store,
		Clock:         clock,
		Auth:          auth,
		DeviceUID:     cfg.DeviceUID,
		HostUID:       cfg.HostUID,
		AgentImpl:     config.AgentImpl,
		AgentVersion:  version,
		BootID:        bootID,
		HeartbeatS:    cfg.HeartbeatIntervalS(),
		PollIntervalS: cfg.IntSetting("poll_interval_s", 5),
	}
	lk := link.New(linkOpts)
	a.Link = lk

	a.disp = command.NewDispatcher(1024)
	command.RegisterExec(a.disp, cfg.ExecEnabled)
	command.RegisterSysinfo(a.disp, version)
	a.worker = command.NewWorker(store, a.disp, lk.Wake, version)
	return a, nil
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
		Code:         a.Config.EnrollKey,
		BootID:       a.BootID,
	})
	if err != nil {
		return err
	}
	if result.Token != "" {
		a.Config.Token = result.Token
	}
	if len(result.BaseURLs) > 0 {
		a.Config.BaseUrls = result.BaseURLs
	}
	if result.ServerVersion != "" {
		a.Config.ServerVersion = result.ServerVersion
	}
	if err := a.Config.Save(a.Paths); err != nil {
		// 令牌写盘失败是 0.3.10 级别事故：宁可让本轮重注册标记失败重试，
		// 也不能让内存 token 当作已持久化继续跑。
		a.client.SetToken("")
		return fmt.Errorf("新令牌写盘失败: %w", err)
	}
	log.Printf("重新注册成功，新令牌已写盘")
	return nil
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
	go func() {
		<-ctx.Done()
		a.Link.Close()
	}()
	a.Link.Run(runCtx)
	// link 退出（含 410/4410 终态）即取消运行时上下文：否则 worker 仍阻塞在
	// 命令轮询上，进程永远不退（墓碑用例实证）。
	cancel()
	<-done
	return nil
}
