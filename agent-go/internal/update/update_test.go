package update

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/command"
)

func TestCleanupStagingSkipsWhenHelperAlive(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "apply-1.2.3-1.pid")
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(dir, "payload-1.2.3")
	if err := os.MkdirAll(payload, 0o755); err != nil {
		t.Fatal(err)
	}
	part := filepath.Join(dir, "pkg.zip.part")
	archive := filepath.Join(dir, "pkg.zip")
	logFile := filepath.Join(dir, "apply-1.2.3-1.log")
	for _, path := range []string{part, archive, logFile} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cleanupStaging(dir)
	for _, path := range []string{pidPath, payload, part, archive, logFile} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("存活 helper 期间不应清理 %s: %v", path, err)
		}
	}
	if err := os.Remove(pidPath); err != nil {
		t.Fatal(err)
	}
	cleanupStaging(dir)
	for _, path := range []string{payload, part, archive} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("无存活 helper 后应清理 %s: err=%v", path, err)
		}
	}
	if _, err := os.Stat(logFile); err != nil {
		t.Fatalf("最近一份 helper 日志应保留: %v", err)
	}
}

func TestValidateSHA256(t *testing.T) {
	valid := strings.Repeat("a", 64)
	got, err := ValidateSHA256(strings.ToUpper(valid))
	if err != nil || got != valid {
		t.Fatalf("合法摘要应归一化为小写: got=%q err=%v", got, err)
	}
	if _, err := ValidateSHA256(""); err == nil || !strings.Contains(err.Error(), "缺少 sha256") {
		t.Fatalf("空 sha256 必须拒绝: %v", err)
	}
	if _, err := ValidateSHA256("xyz"); err == nil {
		t.Fatalf("非法 sha256 必须拒绝")
	}
}

func TestVersionCompareAndParse(t *testing.T) {
	cases := []struct {
		candidate, than string
		want            bool
	}{
		{"0.3.38", "0.3.37", true},
		{"0.3.37", "0.3.37", false},
		{"0.3.36", "0.3.37", false},
		{"0.4.0", "0.3.99", true},
		{"bad", "0.3.37", false},
	}
	for _, tc := range cases {
		if got := IsNewer(tc.candidate, tc.than); got != tc.want {
			t.Fatalf("IsNewer(%q,%q)=%v want %v", tc.candidate, tc.than, got, tc.want)
		}
	}
	if !IsValidVersion("0.3.37") || IsValidVersion("../0.3.37") || IsValidVersion("0.3") {
		t.Fatal("版本号白名单校验失败")
	}
}

func makeZip(t *testing.T, files map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pkg.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadPackageVersionAndExtractPayload(t *testing.T) {
	archive := makeZip(t, map[string]string{
		ExeName:     "fake-exe",
		VersionFile: "0.3.38\n",
		MarkerFile:  "observatory-goagent\n",
	})
	if got := ReadPackageVersion(archive); got != "0.3.38" {
		t.Fatalf("包内版本读取错误: %q", got)
	}
	dest := filepath.Join(t.TempDir(), "payload")
	root, err := ExtractPayload(archive, dest, 100, 1<<20)
	if err != nil {
		t.Fatalf("解压失败: %v", err)
	}
	if root != dest {
		t.Fatalf("payload 根目录不符: %s != %s", root, dest)
	}
	if raw, err := os.ReadFile(filepath.Join(root, ExeName)); err != nil || string(raw) != "fake-exe" {
		t.Fatalf("解压内容不符: %q err=%v", raw, err)
	}
}

func TestExtractPayloadRejectsTraversal(t *testing.T) {
	archive := makeZip(t, map[string]string{
		"../evil.txt": "x",
		ExeName:       "fake-exe",
	})
	if _, err := ExtractPayload(archive, filepath.Join(t.TempDir(), "p"), 100, 1<<20); err == nil {
		t.Fatal("必须拒绝路径穿越条目")
	}
}

func TestExtractPayloadFindsNestedRoot(t *testing.T) {
	archive := makeZip(t, map[string]string{
		"bundle/" + ExeName:    "fake-exe",
		"bundle/" + MarkerFile: "observatory-goagent\n",
	})
	root, err := ExtractPayload(archive, filepath.Join(t.TempDir(), "p"), 100, 1<<20)
	if err != nil {
		t.Fatalf("解压失败: %v", err)
	}
	if filepath.Base(root) != "bundle" {
		t.Fatalf("应返回嵌套 exe 所在目录: %s", root)
	}
}

func TestExtractPayloadRequiresGoMarker(t *testing.T) {
	cases := []map[string]string{
		{ExeName: "fake-exe", VersionFile: "0.3.38"},
		{"bundle/" + ExeName: "fake-exe", MarkerFile: "observatory-goagent\n"},
	}
	for i, files := range cases {
		archive := makeZip(t, files)
		if _, err := ExtractPayload(archive, filepath.Join(t.TempDir(), "p"), 100, 1<<20); err == nil || !strings.Contains(err.Error(), MarkerFile) {
			t.Fatalf("case %d: 缺少同目录 GOAGENT 标记必须拒绝: %v", i, err)
		}
	}
}

func TestApplyRejectsUnavailableStagingWithoutTempFallback(t *testing.T) {
	root := t.TempDir()
	// 模拟 TEMP/TMP/LOCALAPPDATA 均存在且可写：旧实现会回退到这些目录执行。
	tempDir := filepath.Join(root, "Users", "CurrentUser", "AppData", "Local", "Temp")
	localAppData := filepath.Dir(tempDir)
	if err := os.MkdirAll(tempDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEMP", tempDir)
	t.Setenv("TMP", tempDir)
	t.Setenv("LOCALAPPDATA", localAppData)

	stagingDir := filepath.Join(root, "ProgramData", "ObservatoryGo", "staging")
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 预占探针路径为目录，使 staging 探针写入失败（模拟 ProgramData 下 staging 不可用）。
	if err := os.MkdirAll(filepath.Join(stagingDir, avProbeName), 0o700); err != nil {
		t.Fatal(err)
	}
	installDir := filepath.Join(root, "Program Files", "ObservatoryGo")
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := Apply(context.Background(), ApplyOptions{
		Version:    "0.3.38",
		SHA256:     strings.Repeat("d", 64),
		InstallDir: installDir,
		StagingDir: stagingDir,
		CurrentPID: os.Getpid(),
		Fetch: func(context.Context, string, string) error {
			t.Fatal("staging 不可用时不得开始下载")
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "staging 目录不可用") {
		t.Fatalf("ProgramData staging 不可用必须返回明确错误而非降级: %v", err)
	}
	for _, candidate := range []string{
		filepath.Join(tempDir, "ObservatoryGo-staging"),
		filepath.Join(localAppData, "Temp", "ObservatoryGo-staging"),
	} {
		if _, statErr := os.Stat(candidate); !os.IsNotExist(statErr) {
			t.Fatalf("不得回退到临时目录 staging: %s", candidate)
		}
	}
}

func TestVerifyPackageMismatchDeletesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pkg.zip")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPackage(path, strings.Repeat("0", 64)); err == nil {
		t.Fatal("摘要不匹配必须报错")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("坏包应被删除")
	}
	digest := sha256.Sum256([]byte("hello"))
	if _, err := VerifyPackage(path, hex.EncodeToString(digest[:])); err == nil {
		t.Fatal("文件已删除应报不存在")
	}
}

func TestManagerValidation(t *testing.T) {
	manager := NewManager(Options{
		CurrentVersion: "0.3.37",
		AutoUpdate:     func() bool { return true },
	})
	validSHA := strings.Repeat("b", 64)

	cases := []struct {
		name    string
		payload map[string]any
		code    string
		want    string
	}{
		{"missing-sha", map[string]any{"version": "0.3.38"}, command.ERROR_BAD_REQUEST, "sha256"},
		{"missing-version", map[string]any{"sha256": validSHA}, command.ERROR_BAD_REQUEST, "version"},
		{"invalid-version", map[string]any{"version": "../0.3.38", "sha256": validSHA}, command.ERROR_BAD_REQUEST, "非法更新版本号"},
		{"downgrade", map[string]any{"version": "0.3.36", "sha256": validSHA}, command.ERROR_BAD_REQUEST, "拒绝降级"},
	}
	for _, tc := range cases {
		result := manager.Handle(&command.Command{ID: tc.name, Type: "update", Payload: tc.payload})
		if result.OK || result.ErrorCode != tc.code || !strings.Contains(result.Error, tc.want) {
			t.Fatalf("%s: 回执不符: %+v", tc.name, result)
		}
	}
	if manager.running.Load() {
		t.Fatal("校验失败不得置 running 标志")
	}

	disabled := NewManager(Options{
		CurrentVersion: "0.3.37",
		AutoUpdate:     func() bool { return false },
	})
	result := disabled.Handle(&command.Command{
		ID:      "auto-off",
		Type:    "update",
		Payload: map[string]any{"version": "0.3.38", "sha256": validSHA},
	})
	if result.OK || !strings.Contains(result.Error, "auto_update 已关闭") {
		t.Fatalf("auto_update 关闭必须拒绝: %+v", result)
	}
	// forced 跳过版本比较但仍受 auto_update 管辖。
	forced := disabled.Handle(&command.Command{
		ID:      "forced-off",
		Type:    "update",
		Payload: map[string]any{"version": "0.3.36", "sha256": validSHA, "forced": true},
	})
	if forced.OK || !strings.Contains(forced.Error, "auto_update 已关闭") {
		t.Fatalf("forced 仍受 auto_update 管辖: %+v", forced)
	}
}

func TestManagerRejectsWhenMaintenanceBusy(t *testing.T) {
	manager := NewManager(Options{
		CurrentVersion: "0.3.37",
		AutoUpdate:     func() bool { return true },
		TryLock:        func() bool { return false },
	})
	result := manager.Handle(&command.Command{
		ID:      "busy",
		Type:    "update",
		Payload: map[string]any{"version": "0.3.38", "sha256": strings.Repeat("c", 64)},
	})
	if result.OK || result.ErrorCode != command.ERROR_BAD_REQUEST || !strings.Contains(result.Error, "已有更新、卸载或重启在进行中") {
		t.Fatalf("维护互斥拒绝回执不符: %+v", result)
	}
	if manager.running.Load() {
		t.Fatal("互斥拒绝后 running 标志必须复位")
	}
}

func TestPlanSwapValidation(t *testing.T) {
	root := t.TempDir()
	install := filepath.Join(root, "ObservatoryGo")
	payload := filepath.Join(root, "payload")
	if err := os.MkdirAll(install, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install, ExeName), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(payload, 0o755); err != nil {
		t.Fatal(err)
	}
	plan, err := planSwap(install, payload, 12345)
	if err != nil {
		t.Fatalf("同卷规划应成功: %v", err)
	}
	if plan.BackupDir != filepath.Join(root, "ObservatoryGo.old-12345") {
		t.Fatalf("备份目录名不符: %s", plan.BackupDir)
	}
	if _, err := planSwap(filepath.Join(root, "missing"), payload, 1); err == nil {
		t.Fatal("缺少安装标记必须拒绝")
	}
}

func TestApplyRejectsBadInputs(t *testing.T) {
	emitted := map[string]bool{}
	opts := ApplyOptions{
		Version:    "0.3.38",
		SHA256:     strings.Repeat("c", 64),
		InstallDir: t.TempDir(),
		StagingDir: t.TempDir(),
		CurrentPID: os.Getpid(),
		Fetch: func(context.Context, string, string) error {
			t.Fatal("不应开始下载")
			return nil
		},
		Emit: func(name string, _ map[string]any) { emitted[name] = true },
	}
	if _, err := Apply(context.Background(), ApplyOptions{
		Version: "", SHA256: opts.SHA256, InstallDir: opts.InstallDir, StagingDir: opts.StagingDir,
	}); err == nil {
		t.Fatal("缺 version 必须拒绝")
	}
	if _, err := Apply(context.Background(), ApplyOptions{
		Version: "../x", SHA256: opts.SHA256, InstallDir: opts.InstallDir, StagingDir: opts.StagingDir,
	}); err == nil {
		t.Fatal("非法版本号必须拒绝")
	}
	if len(emitted) != 0 {
		t.Fatalf("预校验失败不应发事件: %v", emitted)
	}
}

func TestApplyDownloadFailureEmitsNoHelper(t *testing.T) {
	staging := t.TempDir()
	install := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	_, err := Apply(context.Background(), ApplyOptions{
		Version:    "0.3.38",
		SHA256:     strings.Repeat("d", 64),
		InstallDir: install,
		StagingDir: staging,
		CurrentPID: os.Getpid(),
		Now:        func() time.Time { return now },
		Fetch: func(_ context.Context, version, dest string) error {
			if version != "0.3.38" {
				t.Fatalf("下载版本不符: %s", version)
			}
			return os.WriteFile(dest, []byte("not a real zip"), 0o600)
		},
	})
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("坏包必须被摘要校验拒绝: %v", err)
	}
}
