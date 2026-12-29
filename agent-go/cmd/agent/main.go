// observatory-agent Go 版入口（阶段 1：协议兼容最小原型）。
//
//	(no args)        SCM 拉起 → 服务模式；前台执行 → console 模式
//	--console        前台运行（调试）
//	--install        安装/更新服务注册（需要管理员；--base-url/--enroll-code 落盘）
//	--uninstall      本地卸载：停服务、删注册、删安装文件（保留数据目录）
//	--purge          与 --uninstall 连用：连数据目录（config/状态/日志）一起删
//	--start/--stop   启动/停止服务
//	--status         服务状态
//	--version/--doctor  不依赖 SCM 状态的现场诊断
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows/svc"

	"github.com/H2O-ME/observatory/agent-go/internal/app"
	"github.com/H2O-ME/observatory/agent-go/internal/capture"
	"github.com/H2O-ME/observatory/agent-go/internal/config"
	"github.com/H2O-ME/observatory/agent-go/internal/control"
	"github.com/H2O-ME/observatory/agent-go/internal/service"
	"github.com/H2O-ME/observatory/agent-go/internal/uninstall"
	"github.com/H2O-ME/observatory/agent-go/internal/update"
	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
)

func main() {
	version := flag.Bool("version", false, "显示版本号")
	console := flag.Bool("console", false, "前台运行（调试用）")
	install := flag.Bool("install", false, "安装/更新服务注册（需要管理员）")
	uninstallLocal := flag.Bool("uninstall", false, "本地卸载（需要管理员）")
	purge := flag.Bool("purge", false, "卸载时连数据目录一起删除")
	start := flag.Bool("start", false, "启动服务")
	stop := flag.Bool("stop", false, "停止服务")
	status := flag.Bool("status", false, "查看服务状态")
	doctor := flag.Bool("doctor", false, "打印诊断信息")
	captureOnce := flag.Bool("capture-once", false, "（内部）抓一帧 JPEG 写到 stdout，由服务跨会话拉起")
	captureQuality := flag.Int("capture-quality", 80, "（内部）截图 JPEG 质量")
	captureMaxWidth := flag.Int("capture-max-width", 1600, "（内部）截图最长边像素")
	captureBackend := flag.String("capture-backend", "auto", "（内部）采集后端：auto / dxgi / gdi")
	captureLockscreen := flag.Bool("capture-lockscreen", true, "（内部）允许采集锁屏/登录界面（Winlogon 安全桌面）")
	controlHelper := flag.Bool("control-helper", false, "（内部）实时控制 helper：stdin 输入事件 / stdout JPEG 帧")
	controlFPS := flag.Int("control-fps", 8, "（内部）控制流帧率")
	controlQuality := flag.Int("control-quality", 40, "（内部）控制帧 JPEG 质量")
	controlMaxWidth := flag.Int("control-max-width", 1024, "（内部）控制帧最长边像素")
	controlVideo := flag.Bool("control-video", true, "（内部）是否采集控制画面（触控板模式为 false）")
	controlDelta := flag.Bool("control-delta", false, "（内部）是否输出分块增量控制帧")
	controlLeaseMS := flag.Int64("control-lease-ms", 600000, "（内部）控制租约毫秒（兜底自动释放按键）")
	unlockOnce := flag.Bool("unlock-once", false, "（内部）锁屏空密码自动解锁 helper：向安全桌面发送回车")
	// 更新/卸载 helper（内部参数；由 agent 自身 detached 拉起）。
	updateHelper := flag.String("update-helper", "", "（内部）待应用的更新目录")
	applyUpdate := flag.String("apply-update", "", "（内部）待应用的更新目录（兼容别名）")
	targetDir := flag.String("target", "", "（内部）安装目录")
	waitPID := flag.Int("pid", 0, "（内部）等待退出的进程 pid")
	versionName := flag.String("version-name", "", "（内部）目标版本")
	purgeHelper := flag.Bool("purge-helper", false, "（内部）卸载助手模式")
	waitPIDFlag := flag.Int("wait-pid", 0, "（内部）卸载助手等待退出的进程 pid")
	installDirFlag := flag.String("install-dir", "", "（内部）卸载助手安装目录")
	dataDirFlag := flag.String("data-dir", "", "（内部）卸载助手数据目录")
	confirmFileFlag := flag.String("confirm-file", "", "（内部）卸载助手确认文件")
	baseURLs := urlFlag("base-url", "服务器地址（可多次）")
	enrollCode := flag.String("enroll-code", "", "部署准入密钥（可选；对应服务端 OBS_ENROLL_KEY）")
	exePath := flag.String("exe", "", "注册服务时使用的可执行文件路径")
	flag.Parse()

	if *controlHelper {
		err := control.RunHelper(control.HelperOptions{
			FPS:               *controlFPS,
			Quality:           *controlQuality,
			MaxWidth:          *controlMaxWidth,
			Video:             *controlVideo,
			LeaseMS:           *controlLeaseMS,
			Delta:             *controlDelta,
			Backend:           *captureBackend,
			DisableLockscreen: !*captureLockscreen,
		}, os.Stdin, os.Stdout, os.Stderr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "控制 helper 退出：%v\n", err)
			os.Exit(1)
		}
		return
	}
	if *captureOnce {
		if err := capture.RunOnce(*captureQuality, *captureMaxWidth, *captureBackend, *captureLockscreen, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "采屏失败：%v\n", err)
			os.Exit(1)
		}
		return
	}
	if *unlockOnce {
		if err := control.RunUnlockOnce(os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "解锁 helper 失败：%v\n", err)
			os.Exit(1)
		}
		return
	}
	payloadRoot := *updateHelper
	if payloadRoot == "" {
		payloadRoot = *applyUpdate
	}
	if payloadRoot != "" {
		os.Exit(update.RunHelperFromArgs(payloadRoot, *targetDir, *waitPID, *versionName))
	}
	if *purgeHelper {
		os.Exit(uninstall.RunPurgeHelper(*waitPIDFlag, *installDirFlag, *dataDirFlag, *confirmFileFlag))
	}
	if *version {
		fmt.Println(app.ResolveVersion())
		return
	}
	if *doctor {
		os.Exit(runDoctor())
	}
	if *install {
		os.Exit(runInstall(*baseURLs, *enrollCode, *exePath))
	}
	if *uninstallLocal {
		os.Exit(runUninstall(*purge))
	}
	if *start || *stop || *status {
		os.Exit(runServiceAction(*start, *stop))
	}

	if *console {
		os.Exit(runConsole())
	}
	// 裸启动：SCM 拉起 → 服务模式；否则回退 console（Python 同语义）。
	if isSvc, err := service.IsWindowsService(); err == nil && isSvc {
		os.Exit(runAsService())
	}
	os.Exit(runConsole())
}

// runAgent 构建并阻塞运行 App（console/服务共用）。
func runAgent(ctx context.Context, console bool) error {
	a, err := app.Build(console)
	if err != nil {
		return err
	}
	defer a.Logger.Close()
	a.Logger.Infof("agent 启动（版本 %s，boot %s，console=%v）", a.Version, a.BootID, console)
	return a.Run(ctx)
}

func runConsole() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runAgent(ctx, true); err != nil {
		fmt.Fprintf(os.Stderr, "运行失败：%v\n", err)
		return 1
	}
	return 0
}

func runAsService() int {
	done := make(chan int, 1)
	err := service.Host(func(sc *service.StopContext) error {
		if aerr := runAgent(sc.Context(), false); aerr != nil && sc.Context().Err() == nil {
			done <- 1
			return aerr
		}
		done <- 0
		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "服务宿主失败：%v\n", err)
		return 1
	}
	// Host 也可能因 30s 停止超时而返回（SCM 已收到 Stopped，但 runAgent 还在
	// 收尾）；此时不能无条件阻塞在 done 上，否则进程残留且服务无法重启。
	select {
	case code := <-done:
		return code
	case <-time.After(5 * time.Second):
		return 0
	}
}

func runInstall(baseURLs []string, enrollCode, exePath string) int {
	paths := config.ResolvePaths("")
	cfg, err := config.Load(paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "安装失败：读配置 %v\n", err)
		return 1
	}
	changed := false
	if len(baseURLs) > 0 {
		cfg.BaseUrls = baseURLs
		changed = true
	}
	code := trimSpace(enrollCode)
	if code == "" {
		// 安装脚本通过子进程环境变量传递准入密钥，避免明文出现在进程命令行/审计日志里。
		code = trimSpace(os.Getenv("OBS_ENROLL_KEY"))
	}
	if code != "" {
		cfg.EnrollKey = code
		changed = true
	}
	if changed {
		if err := cfg.Save(paths); err != nil {
			fmt.Fprintf(os.Stderr, "安装失败：写配置 %v\n", err)
			return 1
		}
	}
	target := exePath
	if target == "" {
		self, err := os.Executable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "安装失败：%v\n", err)
			return 1
		}
		target, _ = filepath.Abs(self)
	}
	if err := service.Install(target); err != nil {
		fmt.Fprintf(os.Stderr, "安装服务失败：%v\n", err)
		return 1
	}
	started := false
	if serr := service.Start(); serr != nil {
		fmt.Fprintf(os.Stderr, "服务已注册但启动失败：%v\n", serr)
	} else {
		started = true
	}
	fmt.Printf("版本：%s\n", app.ResolveVersion())
	fmt.Printf("设备标识：%s\n", cfg.DeviceUID)
	fmt.Printf("服务器：%s\n", joinURLs(cfg.BaseUrls))
	fmt.Printf("服务启动：%s\n", boolText(started, "成功", "未确认（请查看服务状态）"))
	if !started {
		return 1
	}
	return 0
}

// runUninstall 阶段 1 简版（COMPATIBILITY.md 偏离项）：stop → remove → 删安装文件。
// --purge 连数据目录一起删（对齐 install.ps1 卸载行为：无条件删 $DataDir）。
func runUninstall(purge bool) int {
	paths := config.ResolvePaths("")
	installDir := paths.InstallDir
	if installDir == "" {
		if exe, exeErr := os.Executable(); exeErr == nil {
			installDir, _ = filepath.Abs(filepath.Dir(exe))
		}
	}
	cleanDir := filepath.Clean(installDir)
	if cleanDir == "." {
		fmt.Fprintln(os.Stderr, "卸载失败：无法确定安装目录")
		return 1
	}
	if info, err := os.Stat(filepath.Join(cleanDir, uninstall.ExeName)); err != nil || info.IsDir() {
		fmt.Fprintf(os.Stderr, "卸载失败：%s 不像 Go 受控端安装目录（缺少 %s），拒绝删除\n", cleanDir, uninstall.ExeName)
		return 1
	}
	if filepath.Dir(cleanDir) == cleanDir || strings.EqualFold(cleanDir, filepath.Clean(os.TempDir())) {
		fmt.Fprintf(os.Stderr, "卸载失败：拒绝删除卷根或临时目录 %s\n", cleanDir)
		return 1
	}
	service.SetMaintenancePause(true)
	if ok, err := service.Stop(); err != nil {
		fmt.Fprintf(os.Stderr, "停止服务失败：%v\n", err)
	} else if !ok {
		fmt.Fprintln(os.Stderr, "服务未在 60s 内停止，继续卸载")
	}
	removed, err := service.Remove()
	if err != nil {
		fmt.Fprintf(os.Stderr, "删除服务失败：%v\n", err)
		return 1
	}
	_ = removed

	// 本 CLI 进程自身就在安装目录里运行（exe 无法删除正在使用的自己）：
	// 删不掉的残留登记为重启时删除，并如实告知结果。
	installRemoved := removeTree(cleanDir)
	if !installRemoved {
		winproc.ScheduleDeleteTree(installDir)
	}
	dataRemoved := true
	if purge {
		dataRemoved = removeTree(paths.DataDir)
		if !dataRemoved {
			winproc.ScheduleDeleteTree(paths.DataDir)
		}
	}
	if !installRemoved || !dataRemoved {
		fmt.Printf("服务已卸载；部分文件被占用，已登记重启后删除（安装目录 %s）\n", installDir)
		return 0
	}
	fmt.Printf("已卸载（安装目录 %s%s）\n", installDir, boolText(purge, "，数据目录已一并删除", ""))
	return 0
}

func runServiceAction(doStart, doStop bool) int {
	switch {
	case doStart:
		if err := service.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "启动失败：%v\n", err)
			return 1
		}
		fmt.Println("服务已启动")
		return 0
	case doStop:
		ok, err := service.Stop()
		if err != nil {
			fmt.Fprintf(os.Stderr, "停止失败：%v\n", err)
			return 1
		}
		if ok {
			fmt.Println("服务已停止")
			return 0
		}
		return 1
	default:
		st, exists, err := service.Status()
		if err != nil {
			fmt.Fprintf(os.Stderr, "查询失败：%v\n", err)
			return 1
		}
		fmt.Printf("版本：%s\n", app.ResolveVersion())
		if !exists {
			fmt.Println("服务状态：未安装")
			return 0
		}
		fmt.Printf("服务状态：%s\n", stateName(st.State))
		fmt.Printf("服务 PID：%d\n", st.ProcessId)
		return 0
	}
}

func runDoctor() int {
	paths := config.ResolvePaths("")
	cfg, err := config.Load(paths)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读配置失败：%v\n", err)
		return 1
	}
	exe, _ := os.Executable()
	dataExists := true
	if _, err := os.Stat(paths.DataDir); err != nil {
		dataExists = false
	}
	fmt.Printf("版本            : %s\n", app.ResolveVersion())
	fmt.Printf("可执行文件      : %s\n", exe)
	fmt.Printf("安装目录        : %s\n", paths.InstallDir)
	fmt.Printf("数据目录        : %s (存在=%v)\n", paths.DataDir, dataExists)
	fmt.Printf("配置文件        : %s\n", paths.ConfigPath)
	fmt.Printf("设备标识        : %s\n", cfg.DeviceUID)
	fmt.Printf("已注册          : %s\n", boolText(cfg.Token != "", "是", "否"))
	fmt.Printf("准入密钥        : %s\n", boolText(cfg.EnrollKey != "", "已配置", "未配置（服务端开放注册）"))
	fmt.Printf("服务器地址      : %s\n", joinURLs(cfg.BaseUrls))
	fmt.Printf("心跳间隔        : %ds\n", cfg.HeartbeatIntervalS())
	st, exists, serr := service.Status()
	if serr != nil {
		fmt.Printf("服务状态        : 读取失败: %v\n", serr)
	} else if !exists {
		fmt.Println("服务状态        : 未安装")
	} else {
		fmt.Printf("服务状态        : state=%d pid=%d\n", st.State, st.ProcessId)
	}
	return 0
}

// ---- 小工具 -------------------------------------------------------------

func removeTree(root string) bool {
	if root == "" {
		return true
	}
	// 给刚退出的服务进程留一点释放句柄的时间。
	for i := 0; i < 10; i++ {
		if err := os.RemoveAll(root); err == nil {
			return true
		}
		time.Sleep(time.Second)
	}
	return false
}

func stateName(s svc.State) string {
	switch s {
	case svc.Stopped:
		return "已停止"
	case svc.StartPending:
		return "启动中"
	case svc.StopPending:
		return "停止中"
	case svc.Running:
		return "运行中"
	case svc.ContinuePending:
		return "恢复中"
	case svc.PausePending:
		return "暂停中"
	case svc.Paused:
		return "已暂停"
	default:
		return fmt.Sprintf("state=%d", uint32(s))
	}
}

func boolText(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}

// urlFlag 支持重复出现的字符串选项（flag 包原生没有 multi-value）。
type urlList []string

func (l *urlList) String() string { return strings.Join(*l, ", ") }

func (l *urlList) Set(v string) error {
	if v = trimSpace(v); v != "" {
		*l = append(*l, v)
	}
	return nil
}

func urlFlag(name, help string) *urlList {
	l := new(urlList)
	flag.Var(l, name, help)
	return l
}

func joinURLs(urls []string) string {
	out := ""
	for i, u := range urls {
		if i > 0 {
			out += ", "
		}
		out += u
	}
	return out
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && isSpace(s[start]) {
		start++
	}
	for end > start && isSpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}
