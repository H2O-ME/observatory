package relaysidecar

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func validOfferBody() map[string]any {
	return map[string]any{
		"enabled":    true,
		"version":    "0.3.60",
		"url":        "/api/v1/public/relay-agent/0.3.60/package",
		"sha256":     strings.Repeat("a", 64),
		"size_bytes": 12345,
		"config": map[string]any{
			"relay_url":   "wss://relay.example/ws",
			"relay_token": "super-secret-token",
			"cloud_url":   "https://relay.example/api/v1/dss-relay/config",
			"base_url":    "https://dss.example",
			"lanes":       4,
		},
	}
}

func TestParseOfferValidation(t *testing.T) {
	valid := validOfferBody()
	spec, err := parseOffer(valid)
	if err != nil || !spec.Enabled {
		t.Fatalf("合法 offer 应通过校验: spec=%+v err=%v", spec, err)
	}
	if spec.ConfigHash == "" || spec.Version != "0.3.60" {
		t.Fatalf("解析结果字段异常: %+v", spec)
	}

	cases := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{"sha256_too_short", func(m map[string]any) { m["sha256"] = "abcd" }},
		{"sha256_uppercase_hex", func(m map[string]any) { m["sha256"] = strings.Repeat("A", 64) }},
		{"sha256_non_hex", func(m map[string]any) { m["sha256"] = strings.Repeat("g", 64) }},
		{"sha256_wrong_type", func(m map[string]any) { m["sha256"] = 123 }},
		{"version_two_parts", func(m map[string]any) { m["version"] = "0.3" }},
		{"version_prefix_v", func(m map[string]any) { m["version"] = "v0.3.60" }},
		{"version_path_traversal", func(m map[string]any) { m["version"] = "../0.3.60" }},
		{"version_prerelease", func(m map[string]any) { m["version"] = "0.3.60-rc1" }},
		{"url_external_https", func(m map[string]any) { m["url"] = "https://evil.example/package.zip" }},
		{"url_scheme_relative", func(m map[string]any) { m["url"] = "//evil.example/package" }},
		{"url_wrong_prefix", func(m map[string]any) { m["url"] = "/api/v1/public/go-agent/0.3.60/package" }},
		{"url_traversal", func(m map[string]any) { m["url"] = "/api/v1/public/relay-agent/../../secret" }},
		{"url_query_smuggling", func(m map[string]any) { m["url"] = "/api/v1/public/relay-agent/0.3.60/package?x=1" }},
		{"config_missing", func(m map[string]any) { delete(m, "config") }},
		{"config_not_object", func(m map[string]any) { m["config"] = "bad" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := deepCopyMap(valid)
			tc.mutate(m)
			if _, err := parseOffer(m); err == nil {
				t.Fatalf("非法 offer (%s) 应被拒绝", tc.name)
			}
		})
	}

	// enabled:false（包括其它字段缺失/乱填）必须是合法的禁用指令，且不触发版本/url 校验。
	for _, body := range []map[string]any{
		{"enabled": false},
		{"enabled": false, "version": "garbage", "url": "https://evil.example"},
		{"enabled": "yes"}, // 非布尔 true 一律视为未启用，不误开推流
		nil,
	} {
		got, err := parseOffer(body)
		if err != nil || got.Enabled {
			t.Fatalf("enabled!=true 应按禁用处理: got=%+v err=%v body=%v", got, err, body)
		}
	}
}

func TestRedactConfigHidesSecrets(t *testing.T) {
	cfg, err := parseOffer(validOfferBody())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Config["password"] = "topsecret"
	red := redactConfig(cfg.Config)
	blob, _ := json.Marshal(red)
	s := string(blob)
	if strings.Contains(s, "super-secret-token") || strings.Contains(s, "topsecret") {
		t.Fatalf("脱敏配置泄露了 token/password: %s", s)
	}
	if !strings.Contains(s, "relay.example") {
		t.Fatalf("脱敏不应抹掉非敏感字段: %s", s)
	}
}

func TestOfferInvalidDoesNotClobberDesired(t *testing.T) {
	s := New(Options{Dir: t.TempDir()})
	good := validOfferBody()
	s.Offer(good)
	bad := validOfferBody()
	bad["version"] = "999.999.999" // 合法版本格式但先改坏 sha
	bad["sha256"] = "bad"
	s.Offer(bad)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.desired == nil || s.desired.Version != "0.3.60" {
		t.Fatalf("非法 offer 不应覆盖已生效的合法期望状态: %+v", s.desired)
	}
}

func TestZipExtractionRejectsTraversalAndBomb(t *testing.T) {
	baseDir := t.TempDir()

	makeZip := func(entries map[string]string) string {
		p := filepath.Join(baseDir, "test.zip")
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for name, content := range entries {
			w, err := zw.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	badNames := []string{
		"../evil",
		"sub/../../evil",
		"..\\evil",
		"/abs/evil",
		`C:\evil.exe`,
		`C:/evil.exe`,
	}
	for _, bad := range badNames {
		t.Run("reject_"+strings.Map(func(r rune) rune {
			if r == '\\' || r == '/' || r == ':' {
				return '_'
			}
			return r
		}, bad), func(t *testing.T) {
			archive := makeZip(map[string]string{
				ExeName:     "binary",
				VersionFile: "0.3.60\n",
				bad:         "evil-payload",
			})
			if _, err := extractExeBytes(archive, "0.3.60"); err == nil {
				t.Fatalf("包含 %q 的 zip 必须被拒绝", bad)
			}
		})
	}
	// VERSION 与目标不一致应拒绝。
	archiveWrongV := makeZip(map[string]string{ExeName: "x", VersionFile: "0.3.59"})
	if _, err := extractExeBytes(archiveWrongV, "0.3.60"); err == nil {
		t.Fatal("VERSION 不一致应拒绝")
	}
	// 缺少 exe 应拒绝。
	archiveNoExe := makeZip(map[string]string{VersionFile: "0.3.60"})
	if _, err := extractExeBytes(archiveNoExe, "0.3.60"); err == nil {
		t.Fatal("缺少 obs-relay-agent.exe 应拒绝")
	}

	// 合法 zip（纯内存读出 exe 字节，不创建任何解压目录）。
	archiveOK := makeZip(map[string]string{
		ExeName:     "fake-exe-content",
		VersionFile: "0.3.60\n",
	})
	exeData, err := extractExeBytes(archiveOK, "0.3.60")
	if err != nil || string(exeData) != "fake-exe-content" {
		t.Fatalf("合法 zip 内存解压失败: data=%q err=%v", exeData, err)
	}

	// zip 炸弹：篡改中央目录 uncompressed size 为 0xFFFFFFFF (>64MB)，预检即拒绝。
	bombPath := filepath.Join(baseDir, "bomb.zip")
	archive := makeZip(map[string]string{ExeName: "small", VersionFile: "0.3.60"})
	blob, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	idx := bytes.Index(blob, []byte{0x50, 0x4b, 0x01, 0x02})
	if idx < 0 {
		t.Fatal("找不到中央目录头")
	}
	patched := append([]byte(nil), blob...)
	binary.LittleEndian.PutUint32(patched[idx+24:idx+28], 0xFFFFFFFF)
	if err := os.WriteFile(bombPath, patched, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := extractExeBytes(bombPath, "0.3.60"); err == nil {
		t.Fatal("超大解压体积（zip 炸弹）必须被拒绝")
	}
}

func TestSafeZipTargetBoundary(t *testing.T) {
	root := filepath.Join(t.TempDir(), "dest")
	for _, name := range []string{"obs-relay-agent.exe", "./VERSION"} {
		if _, err := safeZipTarget(root, name); err != nil {
			t.Fatalf("合法条目 %q 被误拒: %v", name, err)
		}
	}
	for _, name := range []string{"", ".", "..", "a/.."} {
		if _, err := safeZipTarget(root, name); err == nil {
			t.Fatalf("异常条目 %q 未被拒", name)
		}
	}
}

// stubPlatform 替换平台函数并返回恢复函数（测试不并行运行）。
func stubPlatform(aliveMap map[int]bool, existingPID int, spawnErr error) (cleanup func(), spawned *[]int, stopped *[]int) {
	sp := []int{}
	stp := []int{}
	oldAlive, oldStop, oldSpawn, oldFind := processAliveFn, stopManagedProcess, spawnRelayFn, findRelayProcessFn
	var mu sync.Mutex
	processAliveFn = func(pid int) bool {
		mu.Lock()
		defer mu.Unlock()
		return aliveMap[pid]
	}
	stopManagedProcess = func(pid int, timeout time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		stp = append(stp, pid)
		aliveMap[pid] = false
		return nil
	}
	spawnRelayFn = func(exePath, workDir string, env []string) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		if spawnErr != nil {
			return 0, spawnErr
		}
		pid := 9000 + len(sp) + 1
		sp = append(sp, pid)
		aliveMap[pid] = true
		return pid, nil
	}
	findRelayProcessFn = func(dir string) (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if existingPID > 0 && aliveMap[existingPID] {
			return existingPID, true
		}
		for pid, ok := range aliveMap {
			if ok {
				return pid, true
			}
		}
		return 0, false
	}
	cleanup = func() {
		processAliveFn, stopManagedProcess, spawnRelayFn, findRelayProcessFn = oldAlive, oldStop, oldSpawn, oldFind
	}
	return cleanup, &sp, &stp
}

func buildTestZip(t *testing.T, version string, withFF bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create(ExeName)
	_, _ = w.Write([]byte("fake-relay-exe-" + version))
	vw, _ := zw.Create(VersionFile)
	_, _ = vw.Write([]byte(version + "\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSidecarIdempotencyConfigChangeAndDisable(t *testing.T) {
	dir := t.TempDir()
	zipData := buildTestZip(t, "0.3.60", true)
	sum := sha256.Sum256(zipData)
	zipSHA := hex.EncodeToString(sum[:])

	alive := map[int]bool{4321: true} // 外部 watchdog 拉起的旧进程
	cleanup, spawned, stopped := stubPlatform(alive, 4321, nil)
	defer cleanup()

	downloads := 0
	dl := func(ctx context.Context, relURL, destination string) error {
		downloads++
		return os.WriteFile(destination+".part", zipData, 0o600) // 模拟
	}
	// 用真实 Rename 语义写目标文件
	dl = func(ctx context.Context, relURL, destination string) error {
		downloads++
		part := destination + ".part"
		if err := os.WriteFile(part, zipData, 0o600); err != nil {
			return err
		}
		return os.Rename(part, destination)
	}

	s := New(Options{Dir: dir, Download: dl, PollInterval: time.Hour})
	base := validOfferBody()
	base["sha256"] = zipSHA

	// 1) 外部已有 obs-relay-agent.exe 在运行且配置/版本尚未安装 → 替换时因非托管实例存活策略不杀外部进程。
	// 先把外部实例视为不存在以便完成首次干净部署测试（单独再测外部共存）。
	alive[4321] = false

	now := time.Now()
	s.Offer(base)
	s.tick(context.Background(), now)
	if downloads != 1 {
		t.Fatalf("首次应下载 1 次，实际 %d", downloads)
	}
	if len(*spawned) != 1 {
		t.Fatalf("首次应拉起 1 次托管进程，实际 %v", *spawned)
	}
	firstPID := (*spawned)[0]

	// 验证目录内只新增了 obs-relay-agent.exe（无配置/日志/ffmpeg/状态/解压目录）。
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != ExeName {
		t.Fatalf("目录内应只有 %s 一个文件，实际 %+v err=%v", ExeName, entries, err)
	}
	env := buildEnv(s.targetConfig(mustOffer(t, base)))
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "OBS_RELAY_URL=wss://relay.example/ws") ||
		!strings.Contains(joined, "OBS_RELAY_TOKEN=super-secret-token") {
		t.Fatalf("环境变量缺少必要 relay 配置: %v", env)
	}

	// 2) 重复 Offer 同版本同 sha 同 config + tick：不下载、不重启。
	s.Offer(base)
	s.Offer(base)
	s.tick(context.Background(), now.Add(time.Minute))
	s.tick(context.Background(), now.Add(2*time.Minute))
	if downloads != 1 || len(*spawned) != 1 || len(*stopped) != 0 {
		t.Fatalf("幂等场景不应重复下载/重启: downloads=%d spawned=%v stopped=%v", downloads, *spawned, *stopped)
	}

	// 3) 模拟受控端主进程重启：新建 Sidecar 实例（无状态文件，进程快照认领外部/存活实例）。
	s2 := New(Options{Dir: dir, Download: dl, PollInterval: time.Hour})
	s2.Offer(base)
	s2.tick(context.Background(), now.Add(3*time.Minute))
	if downloads != 1 || len(*spawned) != 1 {
		t.Fatalf("重启受控端后应认领运行中的实例而非重启/重下: downloads=%d spawned=%v", downloads, *spawned)
	}

	// 4) config 变更：版本+sha 不变，进程自行从云端拉账号 → 不重下也不重启，只更新内存配置摘要。
	changed := validOfferBody()
	changed["sha256"] = zipSHA
	changedCfg := deepCopyMap(changed["config"].(map[string]any))
	changedCfg["lanes"] = 8
	changed["config"] = changedCfg
	s.Offer(changed)
	if s.desired.ConfigHash == mustOffer(t, base).ConfigHash {
		t.Fatal("config 变化后摘要必须改变")
	}
	s.tick(context.Background(), now.Add(4*time.Minute))
	if downloads != 1 || len(*stopped) != 0 || len(*spawned) != 1 {
		t.Fatalf("仅 config 变更不应重下或重启: downloads=%d stopped=%v spawned=%v", downloads, *stopped, *spawned)
	}

	// 5) enabled:false：只停本守护器拥有的托管进程（pid 为第1个 firstPID），不动外部进程，不删 exe。
	externalPID := 777
	alive[externalPID] = true
	s.Offer(map[string]any{"enabled": false})
	s.tick(context.Background(), now.Add(5*time.Minute))
	if len(*stopped) != 1 || (*stopped)[0] != firstPID {
		t.Fatalf("禁用应停止本守护器托管进程 firstPID=%d，实际 stopped=%v", firstPID, *stopped)
	}
	if !alive[externalPID] {
		t.Fatal("绝不允许杀掉非本守护器启动的外部进程")
	}
	if !isRegularFile(filepath.Join(dir, ExeName)) {
		t.Fatal("enabled:false 不得卸载删除二进制")
	}
}

func mustOffer(t *testing.T, body map[string]any) offerSpec {
	t.Helper()
	spec, err := parseOffer(body)
	if err != nil {
		t.Fatalf("parseOffer: %v", err)
	}
	return spec
}

func TestBuildEnvNoDefaultBaseURL(t *testing.T) {
	t.Setenv("OBS_DSS_BASE_URL", "")
	env := buildEnv(map[string]any{"relay_url": "wss://relay.example/ws"})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "OBS_DSS_BASE_URL") {
		t.Fatalf("未下发 base_url 时不得注入默认内网地址: %v", env)
	}
	env = buildEnv(map[string]any{"base_url": "https://dss.example"})
	if !strings.Contains(strings.Join(env, "\n"), "OBS_DSS_BASE_URL=https://dss.example") {
		t.Fatalf("下发 base_url 应透传到环境变量: %v", env)
	}
}

func TestMissingBaseURLDoesNotLaunchOrDownload(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("OBS_DSS_BASE_URL", "")
	cleanup, spawned, _ := stubPlatform(map[int]bool{}, 0, nil)
	defer cleanup()

	downloads := 0
	dl := func(ctx context.Context, relURL, destination string) error {
		downloads++
		return nil
	}
	s := New(Options{Dir: dir, Download: dl})
	offer := validOfferBody()
	cfg := deepCopyMap(offer["config"].(map[string]any))
	delete(cfg, "base_url")
	offer["config"] = cfg
	s.Offer(offer)
	s.tick(context.Background(), time.Now())
	if downloads != 0 || len(*spawned) != 0 {
		t.Fatalf("缺少 base_url 且 env 为空时不应下载/拉起推流器: downloads=%d spawned=%v", downloads, *spawned)
	}
}

func TestExternalRelayInstanceNotKilledAndNotDuplicated(t *testing.T) {
	dir := t.TempDir()
	alive := map[int]bool{555: true}
	cleanup, spawned, stopped := stubPlatform(alive, 555, nil)
	defer cleanup()

	zipData := buildTestZip(t, "0.3.60", false)
	sum := sha256.Sum256(zipData)
	zipSHA := hex.EncodeToString(sum[:])
	downloads := 0
	dl := func(ctx context.Context, relURL, destination string) error {
		downloads++
		return os.WriteFile(destination, zipData, 0o600)
	}
	s := New(Options{Dir: dir, Download: dl})
	offer := validOfferBody()
	offer["sha256"] = zipSHA

	// 外部实例正在运行但磁盘版本不一致：允许尝试替换；若替换成功也不杀外部实例。
	// 这里验证当外部实例存活时不会被加入 stopped，也不会重复拉起托管进程。
	s.Offer(offer)
	s.tick(context.Background(), time.Now())
	if len(*stopped) != 0 {
		t.Fatalf("不得主动停止外部非托管进程，stopped=%v", *stopped)
	}
	if alive[555] != true {
		t.Fatal("外部进程不应被守护器杀死")
	}
	s.Offer(offer)
	s.tick(context.Background(), time.Now().Add(time.Hour))
	if s.state.PID > 0 && s.state.PID != 555 && len(*spawned) > 1 {
		t.Fatalf("外部实例存在时不应拉起第二个实例: spawned=%v", *spawned)
	}
}

func TestApplyOfferShaMismatchDiscardsBadZip(t *testing.T) {
	dir := t.TempDir()
	zipData := buildTestZip(t, "0.3.60", false)
	cleanup, spawned, _ := stubPlatform(map[int]bool{}, 0, nil)
	defer cleanup()

	calls := 0
	dl := func(ctx context.Context, relURL, destination string) error {
		calls++
		return os.WriteFile(destination, zipData, 0o600)
	}
	s := New(Options{Dir: dir, Download: dl})
	offer := validOfferBody()
	offer["sha256"] = strings.Repeat("0", 64) // 与实际 zip 摘要不符

	err := s.applyOffer(context.Background(), mustOffer(t, offer), time.Now())
	if err == nil {
		t.Fatal("sha256 不匹配必须失败")
	}
	if len(*spawned) != 0 {
		t.Fatal("sha256 校验失败绝不能拉起进程")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("安装目录不应残留坏 zip 或临时文件: %+v", entries)
	}
}

func TestBackoffCapsAndNeverPanicsOnIOFailure(t *testing.T) {
	dir := t.TempDir()
	cleanup, _, _ := stubPlatform(map[int]bool{}, 0, os.ErrPermission)
	defer cleanup()

	dl := func(ctx context.Context, relURL, destination string) error {
		return os.ErrPermission
	}
	s := New(Options{Dir: dir, Download: dl})
	offer := validOfferBody()
	s.Offer(offer)
	now := time.Now()
	s.tick(context.Background(), now)
	s.mu.Lock()
	firstBackoff := s.backoffUntil.Sub(now)
	s.mu.Unlock()
	if firstBackoff != 30*time.Second {
		t.Fatalf("首次失败退避应为 30s，实际 %s", firstBackoff)
	}
	// 退避窗口内重复 tick 不应再触发下载。
	s.tick(context.Background(), now.Add(5*time.Second))

	// 验证指数退避序列 30→60→120→300→300。
	expected := []time.Duration{60 * time.Second, 120 * time.Second, 300 * time.Second, 300 * time.Second}
	tm := now
	for i, want := range expected {
		tm = tm.Add(400 * time.Second)
		s.tick(context.Background(), tm)
		s.mu.Lock()
		got := s.backoffUntil.Sub(tm)
		s.mu.Unlock()
		if got != want {
			t.Fatalf("第 %d 次失败退避应为 %s，实际 %s", i+2, want, got)
		}
	}
}
