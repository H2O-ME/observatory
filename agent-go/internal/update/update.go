// Package update 受控端更新链路（tasks/update.py 的 Go 对齐）：
// 校验 sha256 → 下载 → 解压 → 预检新版本 → detached helper 等待旧进程退出 →
// 停服/整目录 swap/启动/失败回滚。Go 版是单 exe，staging/helper 逻辑比
// PyInstaller onedir 简单，但失败可观测（事件 + helper 日志）与不降级/不绕过
// sha256 的门槛与 Python 版一致。
package update

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/command"
	"github.com/H2O-ME/observatory/agent-go/internal/service"
	"github.com/H2O-ME/observatory/agent-go/internal/winproc"
)

// 契约常量（与 agent/observatory_agent/tasks/update.py 对齐）。
const (
	ExeName     = "observatory-agent.exe"
	VersionFile = "VERSION"
	MarkerFile  = "GOAGENT"

	RC_OK               = 0
	RC_PAYLOAD_MISSING  = 2
	RC_SWAP_FAILED      = 3
	RC_PRECHECK_FAILED  = 4
	RC_ROLLED_BACK      = 5
	RC_ROLLBACK_FAILED  = 6
	RC_TARGET_INVALID   = 7
	RC_INTERRUPTED      = 8
	RC_OLD_PID_ALIVE    = 9
	HelperGraceS        = 20 * time.Second
	SwapWaitS           = 120 * time.Second
	helperPollInterval  = 150 * time.Millisecond
	maxArchiveEntries   = 50_000
	maxExtractedBytes   = int64(2 * 1024 * 1024 * 1024)
	avProbeName         = "api-ms-win-core-console-l1-1-0.dll"
	stagingFallbackName = "ObservatoryGo-staging"
)

var (
	sha256RE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
)

// ValidateSHA256 校验并归一化 sha256；空/非法一律拒绝（A3）。
func ValidateSHA256(value string) (string, error) {
	text := strings.ToLower(strings.TrimSpace(value))
	if text == "" {
		return "", errors.New("更新请求缺少 sha256，已拒绝（A3）")
	}
	if !sha256RE.MatchString(text) {
		return "", fmt.Errorf("sha256 非法（长度/字符不合法）: %s…", text[:min(16, len(text))])
	}
	return text, nil
}

// IsValidVersion 只认 x.y.z（参与路径/日志名，防路径穿越）。
func IsValidVersion(version string) bool {
	return versionRE.MatchString(strings.TrimSpace(version))
}

func parseVersion(version string) ([3]int, bool) {
	var out [3]int
	text := strings.TrimSpace(version)
	if !versionRE.MatchString(text) {
		return out, false
	}
	parts := strings.Split(text, ".")
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// IsNewer candidate 是否严格高于 than（任一解析失败返回 false）。
func IsNewer(candidate, than string) bool {
	a, okA := parseVersion(candidate)
	b, okB := parseVersion(than)
	if !okA || !okB {
		return false
	}
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func sha256File(path string) (string, error) {
	handle, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer handle.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, handle); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// VerifyPackage 校验安装包摘要；不一致删除坏包并返回错误。
func VerifyPackage(path, expected string) (string, error) {
	want, err := ValidateSHA256(expected)
	if err != nil {
		return "", err
	}
	if _, statErr := os.Stat(path); statErr != nil {
		return "", fmt.Errorf("安装包不存在: %s", path)
	}
	actual, err := sha256File(path)
	if err != nil {
		return "", fmt.Errorf("读取安装包失败: %w", err)
	}
	if actual != want {
		_ = os.Remove(path)
		return "", fmt.Errorf("安装包 SHA-256 不匹配：实际 %s… 期望 %s…", actual[:12], want[:12])
	}
	return actual, nil
}

// ReadPackageVersion 读 zip 根部 VERSION；损坏/缺失返回空串。
func ReadPackageVersion(archive string) string {
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return ""
	}
	defer reader.Close()
	for _, f := range reader.File {
		if f.Name == VersionFile {
			rc, err := f.Open()
			if err != nil {
				return ""
			}
			blob, err := io.ReadAll(io.LimitReader(rc, 128))
			rc.Close()
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(blob))
		}
	}
	return ""
}

// ExtractPayload 解压安装包并返回含 exe 的根目录；拒绝路径穿越与 zip 炸弹。
func ExtractPayload(archive, destination string, maxEntries int, maxBytes int64) (string, error) {
	if maxEntries <= 0 {
		maxEntries = maxArchiveEntries
	}
	if maxBytes <= 0 {
		maxBytes = maxExtractedBytes
	}
	reader, err := zip.OpenReader(archive)
	if err != nil {
		return "", fmt.Errorf("安装包无法打开: %w", err)
	}
	defer reader.Close()
	// 防错包互换：Python onedir 包与 Go 包同名 observatory-agent.exe、同名
	// VERSION，--version/--update-helper 也都存在，若误把 Python 包塞给 Go
	// 会把整个目录换成 Python 运行时。Python 包必含 _internal/ 或 .pyd /
	// python3xx.dll，直接拒绝；Go 包必须与 exe 同目录携带 GOAGENT 标识文件。
	for _, f := range reader.File {
		norm := strings.ToLower(strings.TrimPrefix(filepath.ToSlash(f.Name), "./"))
		base := filepath.Base(norm)
		if strings.Contains(norm, "_internal/") || strings.HasSuffix(base, ".pyd") ||
			(strings.HasPrefix(base, "python3") && strings.HasSuffix(base, ".dll")) {
			return "", fmt.Errorf("安装包是 Python 受控端包，不能用于升级 Go 受控端（拒绝 %s）", f.Name)
		}
	}
	if len(reader.File) > maxEntries {
		return "", fmt.Errorf("安装包条目过多（%d > %d）", len(reader.File), maxEntries)
	}
	var total uint64
	for _, f := range reader.File {
		// 防 UncompressedSize64 累加溢出：任何单条或累计超过上限都直接拒绝。
		if f.UncompressedSize64 > uint64(maxBytes) || total > uint64(maxBytes)-f.UncompressedSize64 {
			return "", fmt.Errorf("安装包解压体积过大（超过 %d 字节）", maxBytes)
		}
		total += f.UncompressedSize64
	}
	if err := os.RemoveAll(destination); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("清理旧 payload 失败: %w", err)
	}
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return "", fmt.Errorf("创建 payload 目录失败: %w", err)
	}
	rootAbs, err := filepath.Abs(destination)
	if err != nil {
		return "", err
	}
	var extracted int64
	for _, f := range reader.File {
		name := filepath.FromSlash(f.Name)
		if strings.Contains(name, "..") || filepath.IsAbs(name) || strings.HasPrefix(f.Name, "/") {
			return "", fmt.Errorf("安装包包含非法路径: %s", f.Name)
		}
		target := filepath.Join(rootAbs, name)
		rel, err := filepath.Rel(rootAbs, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("安装包包含非法路径: %s", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", err
			}
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("安装包包含符号链接: %s", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return "", err
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			rc.Close()
			return "", err
		}
		remaining := int64(maxBytes) - extracted
		if remaining < 0 {
			remaining = 0
		}
		// 不能只信 zip header 的 UncompressedSize64（可伪造）：流式限制实际写出字节数。
		n, copyErr := io.Copy(out, io.LimitReader(rc, remaining+1))
		closeErr := out.Close()
		rc.Close()
		if copyErr != nil {
			return "", copyErr
		}
		if closeErr != nil {
			return "", closeErr
		}
		if n > remaining {
			_ = os.Remove(target)
			return "", fmt.Errorf("安装包实际解压体积超过上限（%d 字节）", maxBytes)
		}
		extracted += n
	}
	if fileExists(filepath.Join(rootAbs, ExeName)) {
		return checkedGoRoot(rootAbs)
	}
	entries, _ := os.ReadDir(rootAbs)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		candidate := filepath.Join(rootAbs, entry.Name())
		if fileExists(filepath.Join(candidate, ExeName)) {
			return checkedGoRoot(candidate)
		}
	}
	return "", fmt.Errorf("安装包里找不到 %s", ExeName)
}

// checkedGoRoot 要求与 exe 同目录存在 GOAGENT 标记（CI 与 build.ps1 均写入），
// 防止不含 _internal/.pyd/python3*.dll 的纯 zip 包与 Go 包互换。
func checkedGoRoot(root string) (string, error) {
	if !fileExists(filepath.Join(root, MarkerFile)) {
		return "", fmt.Errorf("安装包缺少 Go 标记文件 %s，拒绝升级", MarkerFile)
	}
	return root, nil
}

// ---------------------------------------------------------------- staging ----

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func readPidFile(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0
	}
	return pid
}

func liveHelperPids(directory string) []int {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	var live []int
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "apply-") || !strings.HasSuffix(name, ".pid") {
			continue
		}
		pid := readPidFile(filepath.Join(directory, name))
		if pid > 0 && winproc.ProcessAlive(pid) {
			live = append(live, pid)
		}
	}
	return live
}

// cleanupStaging 清理上一次更新残留（保留最近一份 helper 日志；有存活 helper 时跳过
// payload/apply 目录，防止删掉正在 swap 的源目录）。
func cleanupStaging(directory string) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return
	}
	live := liveHelperPids(directory)
	if len(live) > 0 {
		// 有存活 helper 时完全不清理：payload/apply 是它的工作目录，刚下载的
		// .part/.zip 与 helper 日志（失败取证）也可能属于并发/上一轮流程。
		log.Printf("staging 仍有存活的 update helper（pid=%v），跳过本次 staging 清理", live)
		return
	}
	type logEntry struct {
		path string
		mod  time.Time
	}
	var logs []logEntry
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "apply-") || !strings.HasSuffix(name, ".log") {
			continue
		}
		if info, err := entry.Info(); err == nil {
			logs = append(logs, logEntry{filepath.Join(directory, name), info.ModTime()})
		}
	}
	sort.Slice(logs, func(i, j int) bool { return logs[i].mod.Before(logs[j].mod) })
	staleLogs := map[string]bool{}
	if len(logs) > 1 {
		for _, item := range logs[:len(logs)-1] {
			staleLogs[item.path] = true
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		full := filepath.Join(directory, name)
		switch {
		case entry.IsDir() && (strings.HasPrefix(name, "payload-") || strings.HasPrefix(name, "apply-")):
			if len(live) == 0 {
				_ = os.RemoveAll(full)
			}
		case strings.HasSuffix(name, ".part"):
			_ = os.Remove(full)
		case strings.HasSuffix(name, ".zip"):
			_ = os.Remove(full)
		case staleLogs[full]:
			_ = os.Remove(full)
		case strings.HasSuffix(name, ".pid") && strings.HasPrefix(name, "apply-") && len(live) == 0:
			_ = os.Remove(full)
		}
	}
}

func stagingFallbacks(primary, installDir string) []string {
	if installDir == "" {
		installDir = primary
	}
	seen := map[string]bool{}
	var candidates []string
	add := func(path string) {
		if path == "" || seen[path] || !winproc.SameVolume(path, installDir) {
			return
		}
		seen[path] = true
		candidates = append(candidates, path)
	}
	for _, envName := range []string{"TEMP", "TMP"} {
		if value := strings.TrimSpace(os.Getenv(envName)); value != "" {
			add(filepath.Join(value, stagingFallbackName))
		}
	}
	if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
		add(filepath.Join(local, "Temp", stagingFallbackName))
	}
	// 只使用本进程/当前账户 TEMP、LOCALAPPDATA\Temp 与系统 Windows\Temp。
	// 绝不枚举其他用户 Profile 下的 Temp：SYSTEM 更新若落入普通用户可写
	// 目录会形成本地提权面。
	systemDrive := strings.TrimRight(os.Getenv("SystemDrive"), `\/`)
	if systemDrive == "" {
		systemDrive = `C:`
	}
	add(systemDrive + `\Windows\Temp\` + stagingFallbackName)
	return candidates
}

func probeStagingWritable(directory string) bool {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return false
	}
	probe := filepath.Join(directory, avProbeName)
	if err := os.WriteFile(probe, []byte("probe"), 0o600); err != nil {
		return false
	}
	_ = os.Remove(probe)
	return true
}

func isPermissionError(err error) bool {
	if err == nil {
		return false
	}
	return os.IsPermission(err) || errors.Is(err, os.ErrPermission)
}

// ---------------------------------------------------------------- precheck --

func precheck(payloadRoot, version string) (string, error) {
	exe := filepath.Join(payloadRoot, ExeName)
	if !fileExists(exe) {
		return "", fmt.Errorf("payload 缺少 %s", ExeName)
	}
	reported, err := winproc.ExeVersion(exe, 60*time.Second)
	if err != nil {
		return "", err
	}
	if version != "" && reported != version {
		return "", fmt.Errorf("新版本自称 %q，期望 %q", reported, version)
	}
	return reported, nil
}

// ---------------------------------------------------------------- helper ----

type helperHandle struct {
	PID     int
	WorkDir string
	LogPath string
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target)
	})
}

func spawnHelper(payloadRoot, installDir, stagingDir, version string, currentPID int, now time.Time) (helperHandle, error) {
	if !IsValidVersion(version) {
		return helperHandle{}, fmt.Errorf("非法更新版本号: %q", version)
	}
	if strings.Contains(filepath.ToSlash(stagingDir), "../") {
		return helperHandle{}, errors.New("staging 路径非法（含 .. 段）")
	}
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return helperHandle{}, fmt.Errorf("创建 staging 失败: %w", err)
	}
	workName := fmt.Sprintf("apply-%s-%d-%d", version, currentPID, now.UnixMilli())
	workDir := filepath.Join(stagingDir, workName)
	if err := os.RemoveAll(workDir); err != nil && !os.IsNotExist(err) {
		return helperHandle{}, fmt.Errorf("清理旧 helper 目录失败: %w", err)
	}
	if err := copyTree(payloadRoot, workDir); err != nil {
		return helperHandle{}, fmt.Errorf("复制 update helper 失败: %w", err)
	}
	helperExe := filepath.Join(workDir, ExeName)
	if !fileExists(helperExe) {
		entries, _ := os.ReadDir(workDir)
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(strings.ToLower(entry.Name()), ".exe") {
				helperExe = filepath.Join(workDir, entry.Name())
				break
			}
		}
		if !fileExists(helperExe) {
			return helperHandle{}, fmt.Errorf("payload 里没有可执行文件: %s", workDir)
		}
	}
	logPath := filepath.Join(stagingDir, workName+".log")
	args := []string{
		"--update-helper", payloadRoot,
		"--target", installDir,
		"--pid", strconv.Itoa(currentPID),
		"--version-name", version,
	}
	pid, err := winproc.SpawnDetached(helperExe, args, workDir, logPath)
	if err != nil {
		return helperHandle{}, fmt.Errorf("无法启动 update helper: %w", err)
	}
	log.Printf("update helper started pid=%d for %s (log %s)", pid, version, logPath)
	pidPath := filepath.Join(stagingDir, workName+".pid")
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		log.Printf("could not write helper pid file %s: %v", pidPath, err)
	}
	return helperHandle{PID: pid, WorkDir: workDir, LogPath: logPath}, nil
}

func readLogTail(path string, limit int) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("<无法读取日志 %s: %v>", path, err)
	}
	if len(raw) > limit {
		raw = raw[len(raw)-limit:]
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "<空>"
	}
	return text
}

func verifyHelperAlive(handle helperHandle, grace time.Duration) error {
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !winproc.ProcessAlive(handle.PID) {
			return fmt.Errorf("update helper 启动即退出（pid=%d，日志尾部：%s）", handle.PID, readLogTail(handle.LogPath, 800))
		}
		time.Sleep(helperPollInterval)
	}
	if !winproc.ProcessAlive(handle.PID) {
		return fmt.Errorf("update helper 在确认窗口内退出（pid=%d，日志尾部：%s）", handle.PID, readLogTail(handle.LogPath, 800))
	}
	return nil
}

// ---------------------------------------------------------------- apply -----

// ApplyOptions 一次更新准备阶段（下载/校验/解压/预检/起 helper）的输入。
type ApplyOptions struct {
	Version    string
	SHA256     string
	SizeBytes  int64
	InstallDir string
	StagingDir string
	CurrentPID int
	Fetch      func(ctx context.Context, version, destination string) error
	Emit       func(event string, data map[string]any)
	Now        func() time.Time
}

func (o ApplyOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o ApplyOptions) emit(name string, data map[string]any) {
	if o.Emit != nil {
		o.Emit(name, data)
	}
}

// Apply 下载并准备更新，返回已确认存活的 helper 句柄 pid。任何一步失败
// 都返回错误且不改动当前安装目录/服务。
func Apply(ctx context.Context, opts ApplyOptions) (int, error) {
	checksum, err := ValidateSHA256(opts.SHA256)
	if err != nil {
		return 0, err
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		return 0, errors.New("更新请求缺少 version")
	}
	if !IsValidVersion(version) {
		return 0, fmt.Errorf("非法更新版本号: %q", version)
	}
	if opts.Fetch == nil {
		return 0, errors.New("下载组件不可用")
	}
	primary := opts.StagingDir
	if primary == "" {
		return 0, errors.New("staging 目录未配置")
	}
	if err := os.MkdirAll(primary, 0o700); err != nil {
		return 0, fmt.Errorf("创建 staging 目录失败: %w", err)
	}
	cleanupStaging(primary)
	fallbacks := stagingFallbacks(primary, opts.InstallDir)
	for _, candidate := range fallbacks {
		if dirExists(candidate) {
			cleanupStaging(candidate)
		}
	}
	staging := primary
	if opts.InstallDir != "" && !probeStagingWritable(primary) {
		probeFound := false
		for _, candidate := range fallbacks {
			if probeStagingWritable(candidate) {
				staging = candidate
				log.Printf("staging 目录不可写，改用回退目录 %s", candidate)
				probeFound = true
				break
			}
		}
		if !probeFound {
			log.Printf("staging 目录探针失败，仍尝试使用 %s", primary)
		}
	}
	if opts.SizeBytes > 0 {
		if opts.SizeBytes > 1<<62 {
			return 0, fmt.Errorf("size_bytes 超出合理范围: %d", opts.SizeBytes)
		}
		if free, err := winproc.DiskFreeBytes(staging); err == nil {
			required := uint64(opts.SizeBytes) * 3
			if free < required {
				return 0, fmt.Errorf("磁盘剩余空间不足：更新需要约 %d 字节（3× 包大小），仅剩 %d", required, free)
			}
		} else {
			log.Printf("无法读取磁盘剩余空间，跳过更新空间预检: %v", err)
		}
	}
	archive := filepath.Join(staging, fmt.Sprintf("observatory-goagent-%s.zip", version))
	opts.emit("update_downloading", map[string]any{"version": version})
	if err := opts.Fetch(ctx, version, archive); err != nil {
		return 0, err
	}
	if _, err := VerifyPackage(archive, checksum); err != nil {
		return 0, err
	}
	if actual := ReadPackageVersion(archive); actual == "" {
		_ = os.Remove(archive)
		return 0, errors.New("安装包缺少根目录 VERSION，拒绝升级")
	} else if actual != version {
		_ = os.Remove(archive)
		return 0, fmt.Errorf("安装包自称版本 %q 与目标 %q 不一致，拒绝升级", actual, version)
	}
	opts.emit("update_extracting", map[string]any{"version": version})

	extractCandidates := append([]string{staging}, fallbacks...)
	var extractionErrors []string
	payloadRoot := ""
	for _, candidate := range extractCandidates {
		destination := filepath.Join(candidate, "payload-"+version)
		root, err := ExtractPayload(archive, destination, maxArchiveEntries, maxExtractedBytes)
		if err == nil {
			payloadRoot = root
			staging = candidate
			break
		}
		if !isPermissionError(err) {
			return 0, err
		}
		extractionErrors = append(extractionErrors, fmt.Sprintf("%s: %v", candidate, err))
		_ = os.RemoveAll(destination)
		log.Printf("解压被文件防护拦截（%v），尝试下一个 staging 目录", err)
	}
	if payloadRoot == "" {
		return 0, fmt.Errorf("解压被文件防护持续拦截（已尝试回退目录）：%s", strings.Join(extractionErrors, " | "))
	}
	if err := os.WriteFile(filepath.Join(payloadRoot, VersionFile), []byte(version), 0o644); err != nil {
		return 0, fmt.Errorf("写入 VERSION 失败: %w", err)
	}
	opts.emit("update_precheck", map[string]any{"version": version})
	if _, err := precheck(payloadRoot, version); err != nil {
		return 0, err
	}
	handle, err := spawnHelper(payloadRoot, opts.InstallDir, staging, version, opts.CurrentPID, opts.now())
	if err != nil {
		return 0, err
	}
	if err := verifyHelperAlive(handle, HelperGraceS); err != nil {
		return 0, err
	}
	opts.emit("update_helper_started", map[string]any{"version": version, "pid": handle.PID})
	return handle.PID, nil
}

// ---------------------------------------------------------------- manager ---

// Options 更新管理器装配参数（由 App 注入）。
type Options struct {
	CurrentVersion string
	InstallDir     string
	StagingDir     string
	CurrentPID     int
	AutoUpdate     func() bool
	Fetch          func(ctx context.Context, version, destination string) error
	Emit           func(event string, data map[string]any)
	Shutdown       func(reason string)
	Now            func() time.Time
	// TryLock/Unlock 进程级维护互斥（更新/卸载/重启只能有一个在进行）。
	TryLock func() bool
	Unlock  func()
}

// Manager update 命令处理器（并发保护 + 后台任务 + 事件上报）。
type Manager struct {
	opts    Options
	running atomic.Bool
}

func NewManager(opts Options) *Manager {
	return &Manager{opts: opts}
}

// Handle 实现 command.Handler 语义：校验通过立即返回 started，后台执行。
func (m *Manager) Handle(cmd *command.Command) *command.Result {
	if cmd == nil {
		return &command.Result{OK: false, Error: "命令为空", ErrorCode: command.ERROR_BAD_REQUEST}
	}
	version := strings.TrimSpace(stringValue(cmd.Payload["version"]))
	if m.running.Load() {
		return &command.Result{
			OK:        false,
			Result:    map[string]any{"version": version},
			Error:     "已有更新在进行中",
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	checksum, err := ValidateSHA256(stringValue(cmd.Payload["sha256"]))
	if err != nil {
		return &command.Result{
			OK:        false,
			Result:    map[string]any{"version": version},
			Error:     err.Error(),
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	if version == "" {
		return &command.Result{OK: false, Error: "更新命令缺少 version", ErrorCode: command.ERROR_BAD_REQUEST}
	}
	if !IsValidVersion(version) {
		return &command.Result{
			OK:        false,
			Result:    map[string]any{"version": version},
			Error:     fmt.Sprintf("非法更新版本号: %q", version),
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	forced := boolValue(cmd.Payload["forced"])
	if !forced && m.opts.CurrentVersion != "" && !IsNewer(version, m.opts.CurrentVersion) {
		return &command.Result{
			OK:        false,
			Result:    map[string]any{"version": version},
			Error:     fmt.Sprintf("拒绝降级到 %s（当前 %s；强制降级需 forced=true）", version, m.opts.CurrentVersion),
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	if m.opts.AutoUpdate != nil && !m.opts.AutoUpdate() {
		return &command.Result{
			OK:        false,
			Result:    map[string]any{"version": version},
			Error:     "auto_update 已关闭，拒绝自动更新（forced=true 亦受此开关管辖）",
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	if !m.running.CompareAndSwap(false, true) {
		return &command.Result{
			OK:        false,
			Result:    map[string]any{"version": version},
			Error:     "已有更新在进行中",
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	if m.opts.TryLock != nil && !m.opts.TryLock() {
		m.running.Store(false)
		return &command.Result{
			OK:        false,
			Result:    map[string]any{"version": version},
			Error:     "已有更新、卸载或重启在进行中",
			ErrorCode: command.ERROR_BAD_REQUEST,
		}
	}
	sizeBytes := int64Value(cmd.Payload["size_bytes"])
	go m.run(version, checksum, sizeBytes)
	return &command.Result{OK: true, Result: map[string]any{"started": true, "version": version}}
}

func (m *Manager) run(version, checksum string, sizeBytes int64) {
	defer func() {
		m.running.Store(false)
		if m.opts.Unlock != nil {
			m.opts.Unlock()
		}
	}()
	m.emit("update_started", map[string]any{"version": version})
	pid, err := Apply(context.Background(), ApplyOptions{
		Version:    version,
		SHA256:     checksum,
		SizeBytes:  sizeBytes,
		InstallDir: m.opts.InstallDir,
		StagingDir: m.opts.StagingDir,
		CurrentPID: m.opts.CurrentPID,
		Fetch:      m.opts.Fetch,
		Emit:       m.emit,
		Now:        m.opts.Now,
	})
	if err != nil {
		log.Printf("update to %s failed: %v", version, err)
		m.emit("update_failed", map[string]any{"version": version, "error": err.Error()})
		return
	}
	log.Printf("update helper confirmed pid=%d version=%s", pid, version)
	m.emit("update_ready", map[string]any{"version": version, "pid": pid})
	if m.opts.Shutdown != nil {
		m.opts.Shutdown("update:" + version)
	}
}

func (m *Manager) emit(event string, data map[string]any) {
	if m.opts.Emit != nil {
		m.opts.Emit(event, data)
	}
}

func stringValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func boolValue(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "1", "true", "yes", "on":
			return true
		}
	case float64:
		return t != 0
	case int64:
		return t != 0
	case int:
		return t != 0
	}
	return false
}

func int64Value(v any) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case int64:
		return t
	case int:
		return int64(t)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n
	}
	return 0
}

// ---------------------------------------------------------------- helper ----

type serviceOps interface {
	Stop() (bool, error)
	Start() error
}

type realService struct{}

func (realService) Stop() (bool, error) { return service.Stop() }
func (realService) Start() error        { return service.Start() }

type swapPlan struct {
	InstallDir string
	Payload    string
	BackupDir  string
	FailedDir  string
}

func planSwap(installDir, payloadRoot string, timestampMS int64) (swapPlan, error) {
	if !fileExists(filepath.Join(installDir, ExeName)) {
		return swapPlan{}, fmt.Errorf("%s 不像安装根（缺少 %s），拒绝替换", installDir, ExeName)
	}
	if !dirExists(payloadRoot) {
		return swapPlan{}, fmt.Errorf("payload 目录不存在: %s", payloadRoot)
	}
	if !winproc.SameVolume(installDir, payloadRoot) {
		return swapPlan{}, errors.New("staging 与安装目录不在同一卷，目录替换不可用")
	}
	parent := filepath.Dir(installDir)
	name := filepath.Base(installDir)
	if timestampMS <= 0 {
		timestampMS = time.Now().UnixMilli()
	}
	return swapPlan{
		InstallDir: installDir,
		Payload:    payloadRoot,
		BackupDir:  filepath.Join(parent, fmt.Sprintf("%s.old-%d", name, timestampMS)),
		FailedDir:  filepath.Join(parent, fmt.Sprintf("%s.failed-%d", name, timestampMS)),
	}, nil
}

func preserveConfig(plan swapPlan) {
	for _, name := range []string{"observatory-config.json", "config.json", "config.json.bak"} {
		source := filepath.Join(plan.InstallDir, name)
		if !fileExists(source) {
			continue
		}
		if err := copyFile(source, filepath.Join(plan.Payload, name)); err != nil {
			log.Printf("保留 %s 失败（忽略）：%v", name, err)
		} else {
			log.Printf("已保留 %s 进新安装目录", name)
		}
	}
}

func resetInstallACL(path string) {
	systemRoot := strings.TrimRight(os.Getenv("SystemRoot"), `\/`)
	if systemRoot == "" {
		systemRoot = `C:\Windows`
	}
	icacls := filepath.Join(systemRoot, "System32", "icacls.exe")
	out, code, err := winproc.RunExe(icacls, []string{path, "/reset", "/t", "/c"}, 60*time.Second)
	if err != nil || code != 0 {
		log.Printf("icacls /reset %s 失败（rc=%d）：%v %s", path, code, err, strings.TrimSpace(out))
	}
}

// hardenInstallConfigs 对保留到新安装目录的配置/回退配置重新收紧 ACL：
// icacls /reset 会重置整棵安装树 DACL，而回退配置里含设备令牌/准入密钥，
// 不能让本地 Users 通过 Program Files 默认权限读到。
func hardenInstallConfigs(installDir string) {
	systemRoot := strings.TrimRight(os.Getenv("SystemRoot"), `\/`)
	if systemRoot == "" {
		systemRoot = `C:\Windows`
	}
	icacls := filepath.Join(systemRoot, "System32", "icacls.exe")
	for _, name := range []string{"observatory-config.json", "config.json", "config.json.bak"} {
		path := filepath.Join(installDir, name)
		if !fileExists(path) {
			continue
		}
		out, code, err := winproc.RunExe(icacls, []string{
			path, "/inheritance:r", "/grant:r", "SYSTEM:(F)", "/grant:r", "Administrators:(F)",
		}, 30*time.Second)
		if err != nil || code != 0 {
			log.Printf("harden preserved config %s failed: rc=%d %v %s", path, code, err, strings.TrimSpace(out))
		}
	}
}

func swapDirectories(plan swapPlan) (bool, error) {
	if err := os.RemoveAll(plan.BackupDir); err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("清理旧备份失败: %w", err)
	}
	moved := false
	if dirExists(plan.InstallDir) {
		if err := os.Rename(plan.InstallDir, plan.BackupDir); err != nil {
			return false, fmt.Errorf("目录替换失败: %w", err)
		}
		moved = true
	}
	if err := os.Rename(plan.Payload, plan.InstallDir); err != nil {
		rolledBack := false
		if moved && !dirExists(plan.InstallDir) {
			if rbErr := os.Rename(plan.BackupDir, plan.InstallDir); rbErr == nil {
				rolledBack = true
				log.Printf("swap failed, previous build restored")
			} else {
				log.Printf("swap failed and rollback failed as well: %v", rbErr)
			}
		}
		return rolledBack, fmt.Errorf("目录替换失败: %w", err)
	}
	log.Printf("swap complete: %s -> %s", plan.Payload, plan.InstallDir)
	resetInstallACL(plan.InstallDir)
	hardenInstallConfigs(plan.InstallDir)
	return false, nil
}

func removeTreeWithRetries(path string, attempts int, sleep func(time.Duration)) bool {
	if attempts <= 0 {
		attempts = 5
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		if !dirExists(path) {
			return true
		}
		_ = os.RemoveAll(path)
		if !dirExists(path) {
			return true
		}
		sleep(time.Duration(attempt) * 1500 * time.Millisecond)
	}
	log.Printf("could not remove %s after %d attempts (will be cleaned on next update)", path, attempts)
	return false
}

func cleanupFailedDirs(installDir string, keep int) {
	parent := filepath.Dir(installDir)
	prefix := filepath.Base(installDir) + ".failed-"
	entries, err := os.ReadDir(parent)
	if err != nil {
		log.Printf("could not list failed dirs under %s: %v", parent, err)
		return
	}
	var failed []string
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), prefix) {
			failed = append(failed, filepath.Join(parent, entry.Name()))
		}
	}
	sort.Strings(failed)
	if keep < 0 {
		keep = 0
	}
	if len(failed) > keep {
		for _, path := range failed[:len(failed)-keep] {
			_ = os.RemoveAll(path)
			log.Printf("removed old failed dir %s", path)
		}
	}
}

func replaceWithRetries(source, destination string, attempts int, sleep func(time.Duration)) error {
	if attempts <= 0 {
		attempts = 3
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := os.Rename(source, destination); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if attempt < attempts {
			log.Printf("os.Rename %s -> %s failed (attempt %d/%d): %v", source, destination, attempt, attempts, lastErr)
			sleep(time.Second)
		}
	}
	return lastErr
}

func rollback(plan swapPlan, svc serviceOps, sleep func(time.Duration)) bool {
	if ok, err := svc.Stop(); err != nil {
		log.Printf("service.stop() raised before rollback; continuing: %v", err)
	} else if !ok {
		log.Printf("service.stop() reported failure before rollback; continuing")
	}
	if dirExists(plan.InstallDir) {
		// 目标名可能恰好残留（同一毫秒/重试）：先清掉，否则 Windows 上非空目录
		// rename 会直接失败，回滚走不下去。
		_ = os.RemoveAll(plan.FailedDir)
		if err := replaceWithRetries(plan.InstallDir, plan.FailedDir, 3, sleep); err != nil {
			log.Printf("rollback after failed start did not work (move failed): %v", err)
			return false
		}
	}
	if dirExists(plan.BackupDir) {
		if err := replaceWithRetries(plan.BackupDir, plan.InstallDir, 3, sleep); err != nil {
			log.Printf("rollback after failed start did not work (restore failed): %v", err)
			return false
		}
	}
	if err := svc.Start(); err != nil {
		log.Printf("previous build did not start either; manual attention required: %v", err)
		return false
	}
	log.Printf("rolled back to the previous build; update abandoned")
	return true
}

// HelperOptions update helper 进程参数。
type HelperOptions struct {
	PayloadRoot string
	TargetDir   string
	WaitPID     int
	Version     string
	Service     serviceOps
	Sleep       func(time.Duration)
	Now         func() time.Time
}

// RunHelperFromArgs 是 --update-helper 的真实执行入口，返回 RC_* 退出码。
func RunHelperFromArgs(payloadRoot, targetDir string, waitPID int, version string) int {
	return applyNow(HelperOptions{
		PayloadRoot: payloadRoot,
		TargetDir:   targetDir,
		WaitPID:     waitPID,
		Version:     version,
		Service:     realService{},
		Sleep:       time.Sleep,
		Now:         time.Now,
	})
}

func applyNow(opts HelperOptions) int {
	svc := opts.Service
	if svc == nil {
		svc = realService{}
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if !dirExists(opts.PayloadRoot) {
		log.Printf("payload directory missing: %s", opts.PayloadRoot)
		return RC_PAYLOAD_MISSING
	}
	plan, err := planSwap(opts.TargetDir, opts.PayloadRoot, now().UnixMilli())
	if err != nil {
		log.Printf("refusing to swap: %v", err)
		return RC_TARGET_INVALID
	}
	if _, err := precheck(opts.PayloadRoot, opts.Version); err != nil {
		log.Printf("payload precheck failed, keeping current build: %v", err)
		return RC_PRECHECK_FAILED
	}
	if !winproc.WaitForProcessExit(opts.WaitPID, SwapWaitS) {
		log.Printf("old service pid %s still alive after %.0fs; aborting without stopping the service", strconv.Itoa(opts.WaitPID), SwapWaitS.Seconds())
		return RC_OLD_PID_ALIVE
	}
	// 暂停周期看门狗，避免 helper 停服 swap 的几秒里被外部 sc start 抢跑旧 exe。
	service.SetMaintenancePause(true)
	defer service.SetMaintenancePause(false)
	if ok, err := svc.Stop(); err != nil || !ok {
		log.Printf("could not stop the service before swapping: ok=%v err=%v", ok, err)
		if serr := svc.Start(); serr != nil {
			log.Printf("恢复旧服务调用返回（可能仍在运行）: %v", serr)
		}
		return RC_SWAP_FAILED
	}
	// 确保新版本注册进 SCM 的看门狗在更新后依然有效。
	preserveConfig(plan)
	rolledBack, swapErr := swapDirectories(plan)
	if swapErr != nil {
		log.Printf("swap failed (rolled_back=%v): %v", rolledBack, swapErr)
		_ = svc.Start() // 尽力把旧版本拉起来
		if rolledBack {
			return RC_ROLLED_BACK
		}
		return RC_SWAP_FAILED
	}
	if err := svc.Start(); err != nil {
		log.Printf("new build did not come up; rolling back: %v", err)
		if rollback(plan, svc, sleep) {
			return RC_ROLLED_BACK
		}
		return RC_ROLLBACK_FAILED
	}
	service.InstallWatchdog("")
	removeTreeWithRetries(plan.BackupDir, 5, sleep)
	cleanupFailedDirs(opts.TargetDir, 1)
	log.Printf("update to %s finished", opts.Version)
	return RC_OK
}
