package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// disableACL 单测进程通常非提升，icacls 加固后测试自己读不回文件，统一关闭。
func disableACL(t *testing.T) {
	t.Helper()
	orig := hardenACLFunc
	hardenACLFunc = func(string) {}
	t.Cleanup(func() { hardenACLFunc = orig })
}

func TestNewDeviceUIDShape(t *testing.T) {
	uid, err := NewDeviceUID()
	if err != nil {
		// CI/非真实机器可能没有 MachineGuid；形状测试只在拿到真实值时进行。
		t.Skipf("MachineGuid 不可用: %v", err)
	}
	if len(uid) != 16 || !strings.HasPrefix(uid, "OBS-") {
		t.Fatalf("uid 形状不符: %q", uid)
	}
	for _, r := range uid[4:] {
		if !strings.ContainsRune("0123456789ABCDEF", r) {
			t.Fatalf("uid 含非大写 hex 字符: %q", uid)
		}
	}
}

func TestIntSettingAcceptsServerNumberTypes(t *testing.T) {
	for name, value := range map[string]any{
		"int64":   int64(800),
		"float64": float64(800),
		"int":     800,
		"number":  json.Number("800"),
	} {
		cfg := &Config{Settings: map[string]any{"control_max_width": value}}
		if got := cfg.IntSetting("control_max_width", 1024); got != 800 {
			t.Fatalf("%s: control_max_width 应读回 800，实际 %d", name, got)
		}
	}
}

func TestDefaultSettingsIncludeControlKnobs(t *testing.T) {
	settings := DefaultSettings()
	want := map[string]any{
		"control_enabled":   true,
		"control_fps":       8,
		"control_quality":   40,
		"control_max_width": 1024,
	}
	for key, expected := range want {
		got, ok := settings[key]
		if !ok {
			t.Fatalf("DefaultSettings 缺少 %s（服务端下发的设备级覆盖会被 applyServerConfig 丢弃）", key)
		}
		if got != expected {
			t.Fatalf("%s 默认值应为 %v，实际 %v", key, expected, got)
		}
	}
}

func TestCoexistUIDAndPaths(t *testing.T) {
	if got := CoexistUID("OBS-AAAAAAAAAAAA"); got != "OBS-AAAAAAAAAAAA-G" {
		t.Fatalf("CoexistUID 不符: %q", got)
	}
	if got := CoexistUID("OBS-AAAAAAAAAAAA-G"); got != "OBS-AAAAAAAAAAAA-G" {
		t.Fatalf("CoexistUID 应幂等: %q", got)
	}
	t.Setenv("OBS_PROGRAM_DATA", "")
	t.Setenv("ProgramData", `C:\ProgramData-Test`)
	paths := ResolvePaths(`D:\Apps\ObservatoryGo`)
	if paths.DataDir != `C:\ProgramData-Test\ObservatoryGo` {
		t.Fatalf("共存数据目录应隔离为 ObservatoryGo: %q", paths.DataDir)
	}
	if filepath.Base(paths.StatePath) != "agent-state.json" || filepath.Dir(paths.StatePath) != paths.DataDir {
		t.Fatalf("状态文件路径不符: %q", paths.StatePath)
	}
}

// 旧配置（主机 uid / 别的设备的 token）加载后必须切到 -G 身份并丢弃旧 token：
// 带着主机 uid 的 token 上线会抢占 Python 受控端的设备记录。
func TestLoadEnforcesCoexistIdentity(t *testing.T) {
	disableACL(t)
	dir := t.TempDir()
	p := Paths{DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), FallbackPath: filepath.Join(dir, "obs-config.json")}
	raw := `{"device_uid":"OBS-AAAAAAAAAAAA","token":"foreign-token","settings":{}}`
	if err := os.WriteFile(p.ConfigPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DeviceUID != "OBS-AAAAAAAAAAAA-G" {
		t.Fatalf("应改用并存 uid: %q", cfg.DeviceUID)
	}
	if cfg.HostUID != "OBS-AAAAAAAAAAAA" {
		t.Fatalf("host_uid 应派生自主机 uid: %q", cfg.HostUID)
	}
	if cfg.Token != "" {
		t.Fatalf("跨身份旧 token 必须丢弃: %q", cfg.Token)
	}
	// 已是并存配置的，token 必须保留。
	cfg.Token = "own-token"
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}
	again, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if again.DeviceUID != "OBS-AAAAAAAAAAAA-G" || again.HostUID != "OBS-AAAAAAAAAAAA" || again.Token != "own-token" {
		t.Fatalf("并存配置读回不符: %+v", again)
	}
}

func TestLoadSaveRoundtripAndBackup(t *testing.T) {
	disableACL(t)
	dir := t.TempDir()
	p := Paths{DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), FallbackPath: filepath.Join(dir, "obs-config.json")}
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token == "" {
		cfg.Token = "tok-1"
	}
	cfg.HostUID = "OBS-AAAAAAAAAAAA"
	cfg.DeviceUID = "OBS-AAAAAAAAAAAA-G"
	if err := cfg.Save(p); err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, err := os.Stat(p.ConfigPath + ".bak"); err == nil {
		t.Fatalf("首次保存不应产生 .bak")
	}
	cfg.Token = "tok-2"
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}
	bakRaw, err := os.ReadFile(p.ConfigPath + ".bak")
	if err != nil || !strings.Contains(string(bakRaw), "tok-1") {
		t.Fatalf(".bak 应保存旧值: err=%v", err)
	}
	cfg2, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Token != "tok-2" || cfg2.DeviceUID != "OBS-AAAAAAAAAAAA-G" || cfg2.HostUID != "OBS-AAAAAAAAAAAA" {
		t.Fatalf("roundtrip 不符: %+v", cfg2)
	}
	if cfg2.Protocol != Protocol {
		t.Fatalf("normalize protocol 不符: %+v", cfg2)
	}
}

func TestBaseURLsSealedOnDiskNoPlaintextURL(t *testing.T) {
	disableACL(t)
	dir := t.TempDir()
	p := Paths{DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), FallbackPath: filepath.Join(dir, "obs-config.json")}
	cfg := &Config{
		DeviceUID: "OBS-AAAAAAAAAAAA-G",
		HostUID:   "OBS-AAAAAAAAAAAA",
		Token:     "tok-seal",
		BaseUrls:  []string{"https://line-one.example.test", "https://line-two.example.test"},
		Settings: map[string]any{
			"route_cf_base_url": "https://cf-upload.example.test",
			"route_doh_urls":    "https://doh.example.test/resolve",
			"capture_enabled":   true,
		},
	}
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, leak := range []string{"https://", "line-one.example.test", "cf-upload.example.test", "doh.example.test"} {
		if strings.Contains(text, leak) {
			t.Fatalf("磁盘 config.json 泄露明文 URL 片段 %q: %s", leak, text)
		}
	}
	cfg2, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg2.BaseUrls) != 2 || cfg2.BaseUrls[0] != "https://line-one.example.test" {
		t.Fatalf("DPAPI base_urls 解密回读失败: %+v", cfg2.BaseUrls)
	}
	if cfg2.Token != "tok-seal" {
		t.Fatalf("token 应保持可读（兼容回滚）: %q", cfg2.Token)
	}
}

func TestCorruptConfigQuarantined(t *testing.T) {
	dir := t.TempDir()
	p := Paths{DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), FallbackPath: filepath.Join(dir, "obs-config.json")}
	_ = os.WriteFile(p.ConfigPath, []byte("{broken"), 0o600)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("损坏应隔离重建: %v", err)
	}
	if cfg.Token != "" {
		t.Fatal("重建后应为空配置")
	}
	matches, _ := filepath.Glob(p.ConfigPath + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("隔离文件缺失")
	}
}

func TestSecretKeysNotPersisted(t *testing.T) {
	disableACL(t)
	dir := t.TempDir()
	p := Paths{DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), FallbackPath: filepath.Join(dir, "obs-config.json")}
	cfg, _ := Load(p)
	cfg.Settings["my_password"] = "leak"
	cfg.Settings["exec_enabled"] = true
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p.ConfigPath)
	if strings.Contains(string(raw), "leak") {
		t.Fatalf("敏感键被持久化: %s", raw)
	}
	var saved map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	settings := saved["settings"].(map[string]any)
	if settings["exec_enabled"] != true {
		t.Fatalf("普通键应保留: %v", settings)
	}
}

func TestHeartbeatClamp(t *testing.T) {
	cfg := &Config{Settings: map[string]any{"heartbeat_interval_s": float64(1)}}
	if got := cfg.HeartbeatIntervalS(); got != 5 {
		t.Fatalf("下钳不符: %d", got)
	}
	cfg.Settings["heartbeat_interval_s"] = float64(999)
	if got := cfg.HeartbeatIntervalS(); got != 300 {
		t.Fatalf("上钳不符: %d", got)
	}
}

func TestGatesAcceptStringAndNumericBooleans(t *testing.T) {
	cfg := &Config{Settings: map[string]any{
		"exec_enabled":       "true",
		"file_write_enabled": "false",
		"control_enabled":    float64(0),
	}}
	if !cfg.ExecEnabled() {
		t.Fatal(`exec_enabled="true" 应放行`)
	}
	if cfg.FileWriteEnabled() {
		t.Fatal(`file_write_enabled="false" 必须关闭写入，不能被当成缺省 true`)
	}
	if cfg.ControlEnabled() {
		t.Fatal("control_enabled=0 必须关闭实时控制")
	}
	cfg.Settings["file_write_enabled"] = "1"
	if !cfg.FileWriteEnabled() {
		t.Fatal(`file_write_enabled="1" 应放行`)
	}
}

func TestPollIntervalClamp(t *testing.T) {
	cfg := &Config{Settings: map[string]any{"poll_interval_s": float64(0)}}
	if got := cfg.PollIntervalS(); got != 1 {
		t.Fatalf("下钳不符: %d", got)
	}
	cfg.Settings["poll_interval_s"] = float64(-5)
	if got := cfg.PollIntervalS(); got != 1 {
		t.Fatalf("负数应钳到 1: %d", got)
	}
	cfg.Settings["poll_interval_s"] = float64(99999)
	if got := cfg.PollIntervalS(); got != 300 {
		t.Fatalf("上钳不符: %d", got)
	}
	cfg.Settings["transport_reprobe_s"] = float64(1)
	if got := cfg.TransportReprobeS(); got != 30 {
		t.Fatalf("reprobe 下钳不符: %d", got)
	}
	cfg.Settings["transport_reprobe_s"] = float64(99999)
	if got := cfg.TransportReprobeS(); got != 3600 {
		t.Fatalf("reprobe 上钳不符: %d", got)
	}
}

func TestBaseUrlsEnvOverride(t *testing.T) {
	t.Setenv("OBS_BASE_URLS", "https://a.example/, https://b.example")
	cfg, err := Load(Paths{ConfigPath: filepath.Join(t.TempDir(), "cfg.json")})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.BaseUrls) != 2 || cfg.BaseUrls[0] != "https://a.example" {
		t.Fatalf("env 覆盖/尾斜杠清理不符: %v", cfg.BaseUrls)
	}
}

func TestBaseUrlsEnvSplitsSemicolonAndNewline(t *testing.T) {
	t.Setenv("OBS_BASE_URLS", "https://a.example/;\n https://b.example\t; https://c.example")
	cfg, err := Load(Paths{ConfigPath: filepath.Join(t.TempDir(), "cfg.json")})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.BaseUrls) != 3 || cfg.BaseUrls[0] != "https://a.example" ||
		cfg.BaseUrls[1] != "https://b.example" || cfg.BaseUrls[2] != "https://c.example" {
		t.Fatalf("分号/换行/空白分隔应全部解析: %v", cfg.BaseUrls)
	}
}

func TestLoadRecoversFromBackupWhenPrimaryCorrupt(t *testing.T) {
	disableACL(t)
	dir := t.TempDir()
	p := Paths{DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), FallbackPath: filepath.Join(dir, "obs-config.json")}
	cfg, _ := Load(p)
	cfg.Token = "tok-v1"
	cfg.HostUID = "OBS-AAAAAAAAAAAA"
	cfg.DeviceUID = "OBS-AAAAAAAAAAAA-G"
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}
	cfg.Token = "tok-v2"
	if err := cfg.Save(p); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.ConfigPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	recovered, err := Load(p)
	if err != nil {
		t.Fatalf("损坏主配置应从 .bak 恢复: %v", err)
	}
	if recovered.Token != "tok-v1" || recovered.DeviceUID != "OBS-AAAAAAAAAAAA-G" {
		t.Fatalf(".bak 恢复内容不符: %+v", recovered)
	}
	matches, _ := filepath.Glob(p.ConfigPath + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("损坏文件应被隔离")
	}
}

func TestLoadUsesBackupWhenPrimaryMissing(t *testing.T) {
	disableACL(t)
	dir := t.TempDir()
	p := Paths{DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), FallbackPath: filepath.Join(dir, "obs-config.json")}
	bak := `{"device_uid":"OBS-BBBBBBBBBBBB-G","host_uid":"OBS-BBBBBBBBBBBB","token":"tok-bak","settings":{}}`
	if err := os.WriteFile(p.ConfigPath+".bak", []byte(bak), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token != "tok-bak" || cfg.DeviceUID != "OBS-BBBBBBBBBBBB-G" {
		t.Fatalf("主配置缺失时应读取 .bak: %+v", cfg)
	}
}

func TestLoadMergesFallbackWhenPrimaryTokenMissing(t *testing.T) {
	dir := t.TempDir()
	p := Paths{DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), FallbackPath: filepath.Join(dir, "obs-config.json")}
	primary := `{"device_uid":"OBS-CCCCCCCCCCCC-G","host_uid":"OBS-CCCCCCCCCCCC","token":"","settings":{}}`
	if err := os.WriteFile(p.ConfigPath, []byte(primary), 0o600); err != nil {
		t.Fatal(err)
	}
	fallback := `{"device_uid":"OBS-CCCCCCCCCCCC-G","token":"tok-fallback","enroll_key":"key-fallback","base_urls":["https://fb.example"],"settings":{}}`
	if err := os.WriteFile(p.FallbackPath, []byte(fallback), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token != "tok-fallback" || cfg.EnrollKey != "key-fallback" {
		t.Fatalf("主配置缺 token/准入码时应从 fallback 回补: %+v", cfg)
	}
	if len(cfg.BaseUrls) != 1 || cfg.BaseUrls[0] != "https://fb.example" {
		t.Fatalf("fallback base_urls 应回补: %v", cfg.BaseUrls)
	}
}

func TestSaveFallsBackWhenReadbackFails(t *testing.T) {
	disableACL(t)
	dir := t.TempDir()
	p := Paths{DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), FallbackPath: filepath.Join(dir, "obs-config.json")}
	cfg, _ := Load(p)
	cfg.Token = "tok-readback"
	cfg.HostUID = "OBS-DDDDDDDDDDDD"
	cfg.DeviceUID = "OBS-DDDDDDDDDDDD-G"
	original := configReadbackFunc
	configReadbackFunc = func(string, string) bool { return false }
	t.Cleanup(func() { configReadbackFunc = original })
	if err := cfg.Save(p); err != nil {
		t.Fatalf("回读失败应写 fallback 而不是报错: %v", err)
	}
	raw, err := os.ReadFile(p.FallbackPath)
	if err != nil || !strings.Contains(string(raw), "tok-readback") {
		t.Fatalf("fallback 应包含 token: err=%v raw=%s", err, raw)
	}
	// 再用 Load（恢复原回读函数后）验证能从 fallback 读回。
	configReadbackFunc = original
	if err := os.Remove(p.ConfigPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	again, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Token != "tok-readback" {
		t.Fatalf("应从 fallback 恢复 token: %+v", again)
	}
}
