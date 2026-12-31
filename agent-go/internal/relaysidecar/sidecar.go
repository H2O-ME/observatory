// Package relaysidecar 托管校内推流器组件（obs-relay-agent.exe）：
// 接收服务端 relay_offer → 下载验 sha256 → 流式解出单个 exe 到受控端**已有**数据目录根 →
// detached 拉起并巡检。与主服务更新完全解耦：绝不重启主服务、不碰 maintenance lock。
//
// 敏感行为最小化约束（防杀软/EDR 拦截）：
//   - 不新建任何安装子目录/日志目录/临时解压目录：复用 %ProgramData%\ObservatoryGo。
//   - 磁盘上只新增一个 obs-relay-agent.exe（包内 zip 下载到系统 %TEMP%，用完即删）。
//   - 绝不落 relay-config.json（避免账号/token 写盘），配置只通过子进程环境变量注入。
//   - 绝不释放/下载/复制 ffmpeg.exe（推流器纯 Go 拉流，不依赖 ffmpeg）。
//   - 绝不落 relay.log 或状态文件（stdout/stderr 指向 os.DevNull，状态纯内存）。
//   - 进程自己定时从云端拉 DSS 账号，因此 config 变更无需重启进程，只更新内存状态。
package relaysidecar

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// ExeName 推流器可执行文件名（组件 zip 根目录直接包含）。
	ExeName = "obs-relay-agent.exe"
	// VersionFile 组件版本标记文件名（仅用于校验 zip 内容，不落盘到受控端目录）。
	VersionFile = "VERSION"
	// URLPrefix 组件下载白名单前缀（拒绝任意外部 URL）。
	URLPrefix = "/api/v1/public/relay-agent/"

	maxZipEntries       = 64
	maxZipEntryBytes    = int64(64 * 1024 * 1024) // 单文件 <= 64MB（纯 Go exe 仅 ~8MB）
	maxVersionFileBytes = 128
	copyBufSz           = 64 * 1024
)

var (
	versionRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	sha256RE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// DefaultInstallDir 返回推流器存放目录：优先 OBS_RELAY_DIR（测试覆盖），
// 否则复用受控端已有的 %ProgramData%\ObservatoryGo 数据目录（不新建目录）。
func DefaultInstallDir() string {
	if dir := strings.TrimSpace(os.Getenv("OBS_RELAY_DIR")); dir != "" {
		return dir
	}
	pd := strings.TrimSpace(os.Getenv("ProgramData"))
	if pd == "" {
		pd = `C:\ProgramData`
	}
	return filepath.Join(pd, "ObservatoryGo")
}

type offerSpec struct {
	Enabled    bool
	Version    string
	SHA256     string
	URL        string
	Config     map[string]any
	ConfigJSON []byte
	ConfigHash string
}

func parseOffer(body map[string]any) (offerSpec, error) {
	if body == nil {
		return offerSpec{Enabled: false}, nil
	}
	enabled, ok := body["enabled"].(bool)
	if !ok || !enabled {
		return offerSpec{Enabled: false}, nil
	}
	version, _ := body["version"].(string)
	if !versionRE.MatchString(version) {
		return offerSpec{}, errors.New("非法推流器版本号")
	}
	sha, _ := body["sha256"].(string)
	if !sha256RE.MatchString(sha) {
		return offerSpec{}, errors.New("sha256 必须为 64 位小写 hex")
	}
	relURL, _ := body["url"].(string)
	if !strings.HasPrefix(relURL, URLPrefix) || strings.HasPrefix(relURL, "//") ||
		strings.Contains(relURL, "..") || strings.ContainsAny(relURL, "?#\\") {
		return offerSpec{}, errors.New("url 不在允许的推流组件前缀内")
	}
	cfg, ok := body["config"].(map[string]any)
	if !ok || cfg == nil {
		return offerSpec{}, errors.New("缺少 config 对象")
	}
	cfgCopy := deepCopyMap(cfg)
	blob, err := json.Marshal(cfgCopy)
	if err != nil {
		return offerSpec{}, fmt.Errorf("config 序列化失败: %w", err)
	}
	sum := sha256.Sum256(blob)
	return offerSpec{
		Enabled: true, Version: version, SHA256: sha, URL: relURL,
		Config: cfgCopy, ConfigJSON: blob, ConfigHash: hex.EncodeToString(sum[:]),
	}, nil
}

func deepCopyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		switch x := v.(type) {
		case map[string]any:
			out[k] = deepCopyMap(x)
		case []any:
			cp := make([]any, len(x))
			for i, item := range x {
				if m, ok := item.(map[string]any); ok {
					cp[i] = deepCopyMap(m)
				} else {
					cp[i] = item
				}
			}
			out[k] = cp
		default:
			out[k] = v
		}
	}
	return out
}

type stateFile struct {
	Enabled      bool
	Version      string
	SHA256       string
	ConfigSHA256 string
	PID          int
	Owned        bool // true=本守护器拉起的进程（允许停止/升级）
}

func sameTarget(o offerSpec, st stateFile) bool {
	return st.Enabled && o.Enabled &&
		st.Version == o.Version && st.SHA256 == o.SHA256 && st.ConfigSHA256 == o.ConfigHash
}

func redactConfig(cfg map[string]any) map[string]any {
	out := make(map[string]any, len(cfg))
	for k, v := range cfg {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "token") || strings.Contains(lk, "password") ||
			strings.Contains(lk, "secret") || strings.Contains(lk, "passwd") {
			out[k] = "***"
			continue
		}
		switch x := v.(type) {
		case map[string]any:
			out[k] = redactConfig(x)
		default:
			out[k] = v
		}
	}
	return out
}

// safeZipTarget 仅用于确认条目位于 zip 根、无路径穿越。
func safeZipTarget(rootAbs, name string) (string, error) {
	if strings.ContainsRune(name, '\\') || strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("非法 zip 条目路径: %q", name)
	}
	if len(name) >= 2 && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) && name[1] == ':' {
		return "", fmt.Errorf("非法 zip 盘符路径: %q", name)
	}
	clean := filepath.Clean(filepath.FromSlash(name))
	if clean == "." || clean == ".." {
		return "", fmt.Errorf("非法 zip 条目路径: %q", name)
	}
	for _, seg := range strings.Split(filepath.ToSlash(clean), "/") {
		if seg == ".." {
			return "", fmt.Errorf("zip 路径包含 .. 穿越: %q", name)
		}
	}
	// 推流包只需根目录 exe 与 VERSION，忽略其它非目录小文件（如 README）。
	if strings.Contains(clean, string(filepath.Separator)) {
		return "", nil
	}
	return filepath.Join(rootAbs, clean), nil
}

// extractExeBytes 在内存中校验 zip 并读取根目录 obs-relay-agent.exe 与 VERSION 字节。
// 不创建任何解压目录，单文件上限 64MB。
func extractExeBytes(archive, wantVersion string) (exeBytes []byte, err error) {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return nil, fmt.Errorf("打开组件 zip 失败: %w", err)
	}
	defer reader.Close()
	if len(reader.File) > maxZipEntries {
		return nil, errors.New("zip 条目过多")
	}
	rootAbs := filepath.Dir(archive)
	var exeF, verF *zip.File
	for _, f := range reader.File {
		target, err := safeZipTarget(rootAbs, f.Name)
		if err != nil {
			return nil, err
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 || f.Mode()&os.ModeDevice != 0 {
			return nil, fmt.Errorf("zip 含非普通文件: %s", f.Name)
		}
		if f.UncompressedSize64 > uint64(maxZipEntryBytes) {
			return nil, fmt.Errorf("zip 单文件超过上限: %s", f.Name)
		}
		switch target {
		case filepath.Join(rootAbs, ExeName):
			exeF = f
		case filepath.Join(rootAbs, VersionFile):
			verF = f
		}
	}
	if exeF == nil || verF == nil {
		return nil, errors.New("组件 zip 根目录缺少 exe 或 VERSION")
	}
	_, vdata, err := readZipFile(verF)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(vdata)) != wantVersion {
		return nil, fmt.Errorf("组件 VERSION=%q 与目标 %q 不一致", strings.TrimSpace(string(vdata)), wantVersion)
	}
	_, data, err := readZipFile(exeF)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func readZipFile(f *zip.File) (int64, []byte, error) {
	rc, err := f.Open()
	if err != nil {
		return 0, nil, err
	}
	defer rc.Close()
	var buf strings.Builder
	_ = buf
	out := make([]byte, 0, f.UncompressedSize64+16)
	tmp := make([]byte, copyBufSz)
	var n int64
	for {
		rn, rerr := rc.Read(tmp)
		if rn > 0 {
			n += int64(rn)
			if n > maxZipEntryBytes {
				return n, nil, errors.New("zip 文件实际解压超出大小上限")
			}
			out = append(out, tmp[:rn]...)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return n, nil, rerr
		}
	}
	return n, out, nil
}

func readSmallFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	blob, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(blob)) > maxBytes {
		return nil, errors.New("文件内容超过预期大小")
	}
	return blob, nil
}

func isRegularFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, copyBufSz)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeTempExe(dir string, data []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, ".obs-relay-*.tmp")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func renameReplace(src, dst string) error {
	err := os.Rename(src, dst)
	for i := 0; err != nil && i < 5; i++ {
		time.Sleep(100 * time.Millisecond)
		err = os.Rename(src, dst)
	}
	return err
}

func replaceRelayExeBytes(data []byte, dst string) error {
	// 临时文件与目标同目录（复用同一卷，保证 Rename 原子且跨权限目录不失败）。
	tmp, err := writeTempExe(filepath.Dir(dst), data)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	if err := renameReplace(tmp, dst); err == nil {
		return nil
	}
	// Windows 允许重命名运行中的 exe：先挪成 .old 再改名，成功后尽力删除 .old。
	oldPath := dst + ".old"
	_ = os.Remove(oldPath)
	if err := renameReplace(dst, oldPath); err != nil {
		return fmt.Errorf("旧 exe 被占用且无法重命名: %w", err)
	}
	if err := renameReplace(tmp, dst); err != nil {
		_ = renameReplace(oldPath, dst)
		return err
	}
	_ = os.Remove(oldPath)
	return nil
}

type Options struct {
	// Dir 存放 exe 的目录；为空取 DefaultInstallDir()（即受控端已有数据目录根）。
	Dir string
	// PollInterval 巡检间隔；<=0 默认 60s。
	PollInterval time.Duration
	// Download 下载函数（签名同 link.Client.DownloadURLPackage）。
	Download func(ctx context.Context, relURL, destination string) error
}

type Sidecar struct {
	mu       sync.Mutex
	dir      string
	poll     time.Duration
	download func(context.Context, string, string) error

	desired       *offerSpec
	state         stateFile
	managedOwned  bool
	externalNoted bool
	missingBase   bool

	failCount    int
	backoffUntil time.Time
	lastOfferErr string

	wakeCh chan struct{}
}

func New(opts Options) *Sidecar {
	dir := opts.Dir
	if strings.TrimSpace(dir) == "" {
		dir = DefaultInstallDir()
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 60 * time.Second
	}
	return &Sidecar{dir: dir, poll: poll, download: opts.Download, wakeCh: make(chan struct{}, 1)}
}

func (s *Sidecar) Dir() string { return s.dir }

func (s *Sidecar) Offer(body map[string]any) {
	spec, err := parseOffer(body)
	if err != nil {
		s.mu.Lock()
		s.lastOfferErr = err.Error()
		s.mu.Unlock()
		log.Printf("[relaysidecar] 拒绝非法 relay_offer: %v", err)
		return
	}
	s.mu.Lock()
	if !spec.Enabled {
		s.desired = &offerSpec{Enabled: false}
		s.failCount = 0
		s.backoffUntil = time.Time{}
		s.missingBase = false
		s.mu.Unlock()
		s.signal()
		return
	}
	if s.desired != nil && s.desired.Enabled &&
		s.desired.Version == spec.Version && s.desired.SHA256 == spec.SHA256 &&
		s.desired.ConfigHash == spec.ConfigHash {
		s.mu.Unlock()
		return
	}
	s.desired = &spec
	s.backoffUntil = time.Time{}
	s.failCount = 0
	s.missingBase = false
	s.mu.Unlock()
	log.Printf("[relaysidecar] 收到推流器目标: version=%s sha256=%.12s…", spec.Version, spec.SHA256)
	s.signal()
}

func (s *Sidecar) signal() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Sidecar) Run(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[relaysidecar] Run 捕获 panic（已恢复退出）: %v", r)
		}
	}()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.wakeCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		s.safeTick(ctx, time.Now())
		s.mu.Lock()
		delay := s.nextDelayLocked(time.Now())
		s.mu.Unlock()
		timer.Reset(delay)
	}
}

func (s *Sidecar) safeTick(ctx context.Context, now time.Time) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[relaysidecar] 巡检异常已兜底: %v", r)
			s.mu.Lock()
			s.noteFailureLocked(now)
			s.mu.Unlock()
		}
	}()
	s.tick(ctx, now)
}

func (s *Sidecar) nextDelayLocked(now time.Time) time.Duration {
	d := s.poll
	if !s.backoffUntil.IsZero() && now.Before(s.backoffUntil) {
		if rem := s.backoffUntil.Sub(now); rem < d {
			d = rem
		}
	}
	if d < 100*time.Millisecond {
		d = 100 * time.Millisecond
	}
	return d
}

func (s *Sidecar) noteFailureLocked(now time.Time) time.Duration {
	steps := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 300 * time.Second}
	idx := s.failCount
	if idx >= len(steps) {
		idx = len(steps) - 1
	}
	d := steps[idx]
	s.failCount++
	s.backoffUntil = now.Add(d)
	return d
}

func (s *Sidecar) updateMemState(st stateFile) {
	s.mu.Lock()
	s.state = st
	s.managedOwned = st.Owned
	s.mu.Unlock()
}

func (s *Sidecar) tick(ctx context.Context, now time.Time) {
	s.mu.Lock()
	des := s.desired
	backoff := !s.backoffUntil.IsZero() && now.Before(s.backoffUntil)
	s.mu.Unlock()
	if des == nil {
		return // 从未启用：零磁盘零进程快照，直接睡。
	}

	if !des.Enabled {
		s.mu.Lock()
		pid, owned := s.state.PID, s.managedOwned
		s.mu.Unlock()
		if owned && pid > 0 && processAliveFn(pid) {
			if err := stopManagedProcess(pid, 10*time.Second); err != nil {
				return
			}
		}
		s.mu.Lock()
		s.state = stateFile{}
		s.managedOwned = false
		s.externalNoted = false
		s.mu.Unlock()
		return
	}

	s.mu.Lock()
	st := s.state
	owned := s.managedOwned
	s.mu.Unlock()

	// 配置由推流进程自行从云端拉取，版本+包 sha 不变时无需因 config 变化重启进程。
	sameBinary := st.Enabled && st.Version == des.Version && st.SHA256 == des.SHA256
	if sameTarget(*des, st) || (sameBinary && (owned || st.PID > 0)) {
		if st.PID > 0 && processAliveFn(st.PID) {
			if !sameTarget(*des, st) {
				st.ConfigSHA256 = des.ConfigHash
				s.updateMemState(st)
			}
			return
		}
	}

	if backoff {
		return
	}
	// 本机已有同名进程在跑：优先认领避免双开（受控端重启后内存 PID 清零时也能找回）。
	// 只有明确收到不同版本包、需要升级时才会走下方替换流程。
	if !owned {
		if existing, found := findRelayProcessFn(s.dir); found {
			if st.Version == des.Version || st.Version == "" {
				st = stateFile{Enabled: true, Version: des.Version, SHA256: des.SHA256, ConfigSHA256: des.ConfigHash, PID: existing, Owned: false}
				s.updateMemState(st)
				if !s.externalNotedFlag() {
					log.Printf("[relaysidecar] 认领本机已在运行的推流进程 pid=%d", existing)
					s.mu.Lock()
					s.externalNoted = true
					s.mu.Unlock()
				}
				return
			}
		}
	}

	// 缺少 base_url 且环境变量也未提供时，不下载/不拉起：避免推流器用空 base_url
	// 拼出畸形 URL 乱发请求，只记一次日志等待服务端下发合法配置。
	if effectiveBaseURL(des.Config) == "" {
		s.mu.Lock()
		first := !s.missingBase
		s.missingBase = true
		s.mu.Unlock()
		if first {
			log.Printf("[relaysidecar] 配置缺少 base_url 且 OBS_DSS_BASE_URL 为空，暂不启动推流器")
		}
		return
	}

	// 仅当本地 exe 缺失或版本不符时才下载部署；纯拉起失败不写盘。
	dstExe := filepath.Join(s.dir, ExeName)
	needInstall := !st.Enabled || st.Version != des.Version || st.SHA256 != des.SHA256 || !isRegularFile(dstExe)
	if needInstall {
		if s.download == nil {
			return
		}
		if err := s.applyOffer(ctx, *des, now); err != nil {
			s.mu.Lock()
			d := s.noteFailureLocked(now)
			s.mu.Unlock()
			log.Printf("[relaysidecar] 更新/部署推流器 version=%s 失败（%s 后重试）: %v", des.Version, d, err)
		}
		return
	}

	if err := s.launchManaged(*des); err != nil {
		s.mu.Lock()
		d := s.noteFailureLocked(now)
		s.mu.Unlock()
		log.Printf("[relaysidecar] 拉起推流进程失败（%s 后重试）: %v", d, err)
	}
}

func (s *Sidecar) externalNotedFlag() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.externalNoted
}

// targetConfig 返回传给子进程的配置 map（不落盘，仅用于环境变量编码与测试断言）。
func (s *Sidecar) targetConfig(des offerSpec) map[string]any {
	return deepCopyMap(des.Config)
}

// effectiveBaseURL 返回生效的 DSS base_url：优先 offer config 的 base_url，其次
// 子进程将继承的 OBS_DSS_BASE_URL 环境变量；都为空则返回 ""。
func effectiveBaseURL(cfg map[string]any) string {
	if v, _ := cfg["base_url"].(string); strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return strings.TrimSpace(os.Getenv("OBS_DSS_BASE_URL"))
}

// buildEnv 把配置编码为 OBS_RELAY_* 环境变量（绝不包含 DSS 账号密码，账号由进程自己从云端拉）。
func buildEnv(cfg map[string]any) []string {
	env := []string{}
	strField := func(key, envKey, def string) {
		val, _ := cfg[key].(string)
		if strings.TrimSpace(val) == "" {
			val = def
		}
		if val != "" {
			env = append(env, envKey+"="+val)
		}
	}
	strField("relay_url", "OBS_RELAY_URL", "")
	strField("relay_token", "OBS_RELAY_TOKEN", "")
	strField("cloud_url", "OBS_RELAY_CLOUD_CONFIG_URL", "")
	// 不内置任何默认内网地址：未下发 base_url 时留空，由 sidecar 启动前校验拦截。
	strField("base_url", "OBS_DSS_BASE_URL", "")
	lanes := 4
	switch v := cfg["lanes"].(type) {
	case float64:
		if int(v) > 0 {
			lanes = int(v)
		}
	case int:
		if v > 0 {
			lanes = v
		}
	}
	env = append(env, "OBS_RELAY_LANES="+strconv.Itoa(lanes))
	return env
}

func (s *Sidecar) launchManaged(des offerSpec) error {
	exePath := filepath.Join(s.dir, ExeName)
	if pid, found := findRelayProcessFn(s.dir); found {
		st := s.state
		st.PID = pid
		st.Owned = false
		s.updateMemState(st)
		return nil
	}
	if effectiveBaseURL(des.Config) == "" {
		return errors.New("配置缺少 base_url 且未设置 OBS_DSS_BASE_URL，拒绝启动推流器")
	}
	pid, err := spawnRelayFn(exePath, s.dir, buildEnv(des.Config))
	if err != nil {
		return err
	}
	s.updateMemState(stateFile{
		Enabled: true, Version: des.Version, SHA256: des.SHA256, ConfigSHA256: des.ConfigHash, PID: pid, Owned: true,
	})
	s.mu.Lock()
	s.failCount = 0
	s.backoffUntil = time.Time{}
	s.externalNoted = false
	s.missingBase = false
	s.mu.Unlock()
	log.Printf("[relaysidecar] 已启动推流进程 pid=%d version=%s", pid, des.Version)
	return nil
}

// applyOffer 下载 zip 到系统 %TEMP% → 验 sha256 → 内存读出 exe 字节 → 停托管进程并原子替换 →
// 立即删除临时 zip。全程不创建任何目录、不写配置/日志/状态文件。
func (s *Sidecar) applyOffer(ctx context.Context, des offerSpec, now time.Time) error {
	_ = now
	if effectiveBaseURL(des.Config) == "" {
		return errors.New("配置缺少 base_url 且未设置 OBS_DSS_BASE_URL，拒绝部署推流器")
	}
	tmpZip, err := os.CreateTemp("", "obs-relay-pkg-*.zip")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	zipPath := tmpZip.Name()
	tmpZip.Close()
	defer os.Remove(zipPath)

	// download 期望目标路径（部分实现自行写 .part 再 rename），因此给一个干净的临时路径。
	_ = os.Remove(zipPath)
	if err := s.download(ctx, des.URL, zipPath); err != nil {
		return fmt.Errorf("下载失败: %w", err)
	}
	sum, err := sha256File(zipPath)
	if err != nil || sum != des.SHA256 {
		return errors.New("组件包 sha256 校验不匹配，已丢弃坏包")
	}
	exeData, err := extractExeBytes(zipPath, des.Version)
	if err != nil {
		return fmt.Errorf("解压校验失败: %w", err)
	}

	s.mu.Lock()
	curState, curOwned := s.state, s.managedOwned
	s.mu.Unlock()
	if curOwned && curState.PID > 0 && processAliveFn(curState.PID) {
		if err := stopManagedProcess(curState.PID, 10*time.Second); err != nil {
			return fmt.Errorf("停止托管推流进程失败，放弃本次替换: %w", err)
		}
	}

	dstExe := filepath.Join(s.dir, ExeName)
	if err := replaceRelayExeBytes(exeData, dstExe); err != nil {
		return fmt.Errorf("替换 %s 失败: %w", ExeName, err)
	}

	s.updateMemState(stateFile{
		Enabled: true, Version: des.Version, SHA256: des.SHA256, ConfigSHA256: des.ConfigHash,
	})
	if err := s.launchManaged(des); err != nil {
		return fmt.Errorf("新版本已部署但拉起失败: %w", err)
	}
	return nil
}

var _ = readSmallFile
