// Package config 是受控端配置：config.json 的读写、设备身份派生、默认设置。
// 契约见 COMPATIBILITY.md §1/§2（出处 agent/observatory_agent/core/config.py）。
package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows/registry"

	"github.com/H2O-ME/observatory/agent-go/internal/dpapi"
	"github.com/H2O-ME/observatory/agent-go/internal/winacl"
)

// 契约常量（COMPATIBILITY.md §1/§2）。
const (
	Protocol       = 3
	UIDPrefix      = "OBS-"
	MachineGUIDKey = `SOFTWARE\Microsoft\Cryptography`
	MachineGUIDVal = "MachineGuid"

	// 并存形态（短期的老 Python 受控端 + Go 受控端同机并存）：
	//   - device_uid = OBS-<MachineGuid12>-G（host_uid = OBS-<MachineGuid12>）
	//   - 数据目录   = %ProgramData%\ObservatoryGo
	//   - 服务名     = ObservatoryAgentGo（service.Name）
	// 与 Python 版完全隔离，避免共用 device 记录/令牌/会话/服务名互相打架。
	CoexistSuffix = "-G"
	AgentImpl     = "go"
	DataDirName   = "ObservatoryGo"
)

// DefaultBaseUrls 不再内置任何业务域名（避免二进制静态提取域名与 TLD 特征）：
// 首次安装由安装器写入 config.json 或 OBS_BASE_URLS 提供，后续由服务端下发覆盖。
var DefaultBaseUrls = []string{}

// secretKeySubstrings 服务端推送设置里的敏感键不持久化（Python SECRET_KEYS 语义）。
var secretKeySubstrings = []string{"archive_token", "secret_key", "password", "github_token", "api_token"}

// DefaultSettings 受控端用到的键（服务端 agent_view 推送会覆盖）。
// capture_enabled 本地默认 false：Go 与 Python 同机并存时，只有服务端按
// go_features 归属明确下发 true 才启动周期采集，避免开机到 welcome 之间抢采。
func DefaultSettings() map[string]any {
	return map[string]any{
		"heartbeat_interval_s":       20,
		"poll_interval_s":            5,
		"transport_reprobe_s":        120,
		"exec_enabled":               false,
		"auto_update":                true,
		"file_write_enabled":         true,
		"file_upload_max_mb":         512,
		"capture_enabled":            false,
		"capture_interval_s":         30,
		"capture_on_change_only":     false,
		"capture_change_threshold":   8,
		"capture_scope":              "session",
		"jpeg_quality":               72,
		"max_width":                  1600,
		"capture_backend":            "auto",
		"lockscreen_capture_enabled": true,
		// 锁屏自动空密码解锁（默认开；服务端可 per-device 关闭）。
		"auto_unlock_enabled": true,
		// 实时控制参数：服务端按主机设备级覆盖下发（Go 伴生继承主机 effective），
		// 必须出现在这里，applyServerConfig 的白名单才会接收；否则 control_max_width
		// 永远落在本地 1024，设备级覆盖对 Go 控制流不生效。
		"control_enabled":   true,
		"control_fps":       8,
		"control_quality":   40,
		"control_max_width": 1024,
		// 非低延迟线路分流（截图/时间线上传优先 CF DoH+ECH，失败回 ESA；
		// 主链路/实时控制 WS 与监控推流始终走主链路域名）。
		// 优选域名、CF 上传地址与 DoH 地址全部由服务端 settings_spec 经 welcome/config 下发；
		// 二进制内不预置任何默认域名，未收到下发前回系统 DNS 且不启用 CF 分流。
		"route_upload_cf_enabled":    true,
		"route_cf_base_url":          "",
		"route_cf_preferred_domains": "",
		"route_doh_urls":             "",
		"route_ech_mode":             "auto",
	}
}

// StrSetting 容错读取字符串设置（非 string 类型回落默认）。
func (c *Config) StrSetting(key, def string) string {
	if v, ok := c.Settings[key].(string); ok {
		return v
	}
	return def
}

// Config config.json 的内存形态（schema 对齐 Python AgentConfig）。
type Config struct {
	DeviceUID string `json:"device_uid"`
	// HostUID 同机主机身份 OBS-<MachineGuid12>（服务端用它把 Go 伴生受控端
	// 挂到原 Python 设备的卡片上；不参与鉴权）。
	HostUID string `json:"host_uid,omitempty"`
	Token   string `json:"token"`
	// BaseUrls 仅驻留内存（json:"-"）：落盘时经 DPAPI 加密写入 BaseUrlsDPAPI，
	// 保证磁盘 config.json / .bak / fallback 中不出现明文 URL 与域名。
	BaseUrls           []string       `json:"-"`
	BaseUrlsDPAPI      string         `json:"base_urls_dpapi,omitempty"`
	ServerVersion      string         `json:"server_version"`
	Settings           map[string]any `json:"settings"`
	LastServerTimeMS   int64          `json:"last_server_time_ms"`
	DeviceTimeOffsetMS int64          `json:"device_time_offset_ms"`
	Protocol           int            `json:"protocol"`
	EnrollKey          string         `json:"enroll_key,omitempty"`
	LastAckID          string         `json:"last_ack_id,omitempty"`
	// SavedAtMS 最近一次 Save 的毫秒时间戳：主配置/回退文件比较新旧，
	// 主文件轮换失败时重启仍能选中较新的回退令牌。
	SavedAtMS int64 `json:"saved_at_ms,omitempty"`
}

// Paths 数据根与各文件路径（env OBS_PROGRAM_DATA 整体替换 ProgramData 根）。
type Paths struct {
	DataDir      string
	InstallDir   string
	ConfigPath   string
	FallbackPath string
	StatePath    string
	LogsDir      string
}

// ResolvePaths 计算路径；installDir 通常 = exe 所在目录。
func ResolvePaths(installDir string) Paths {
	dataDir := os.Getenv("OBS_PROGRAM_DATA")
	if dataDir == "" {
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		dataDir = filepath.Join(pd, DataDirName)
	}
	if installDir == "" {
		exe, err := os.Executable()
		if err == nil {
			installDir = filepath.Dir(exe)
		}
	}
	return Paths{
		DataDir:      dataDir,
		InstallDir:   installDir,
		ConfigPath:   filepath.Join(dataDir, "config.json"),
		FallbackPath: filepath.Join(installDir, "observatory-config.json"),
		StatePath:    filepath.Join(dataDir, "agent-state.json"),
		LogsDir:      filepath.Join(dataDir, "logs"),
	}
}

// NewDeviceUID MachineGuid → OBS-XXXXXXXXXXXX（去横线大写前 12 位）。
func NewDeviceUID() (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, MachineGUIDKey, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", fmt.Errorf("打开 MachineGuid 注册表失败: %w", err)
	}
	defer k.Close()
	guid, _, err := k.GetStringValue(MachineGUIDVal)
	if err != nil || guid == "" {
		return "", fmt.Errorf("MachineGuid 缺失: %w", err)
	}
	digits := strings.ToUpper(strings.ReplaceAll(guid, "-", ""))
	if len(digits) < 12 {
		return "", fmt.Errorf("MachineGuid 过短: %q", guid)
	}
	return UIDPrefix + digits[:12], nil
}

// Load 读取配置：主路径缺失/损坏/暂时不可读时尝试 .bak 与安装目录 fallback，
// 避免一次 DACL/IO 异常就丢设备令牌（Python 0.3.10 失忆事故后的双路径兜底）。
// 主路径损坏 → 隔离为 config.json.corrupt-<unix_ms> 后从 .bak 恢复内容。
func Load(p Paths) (*Config, error) {
	// BaseUrls 留空交给 normalize：env OBS_BASE_URLS 覆盖优先于内置默认。
	cfg := &Config{Settings: DefaultSettings(), Protocol: Protocol}
	primaryRaw := readPrimaryConfig(p.ConfigPath)
	if primaryRaw != nil {
		if blob, err := json.Marshal(primaryRaw); err == nil {
			loaded := &Config{Settings: DefaultSettings(), Protocol: Protocol}
			if json.Unmarshal(blob, loaded) == nil {
				cfg = loaded
			}
		}
	}
	// 主配置缺 token / 准入码（含主路径缺失、损坏、暂时读不了）时从安装目录
	// fallback 回补：否则一次失败的更新重启会让设备永久失忆（Python 0.3.11）。
	// 另外主配置可能比 fallback 旧（主文件 .bak 轮换失败后新令牌只写进了
	// fallback）：按 saved_at_ms 选择较新者，避免重启读回旧令牌。
	if fb := readConfigObject(p.FallbackPath); fb != nil {
		primarySaved := int64Value(primaryRaw, "saved_at_ms")
		fallbackSaved := int64Value(fb, "saved_at_ms")
		fallbackNewer := fallbackSaved > primarySaved
		if cfg.Token == "" || cfg.EnrollKey == "" || fallbackNewer {
			if (cfg.Token == "" || fallbackNewer) && strValue(fb, "token") != "" {
				cfg.Token = strValue(fb, "token")
			}
			if (cfg.EnrollKey == "" || fallbackNewer) && strValue(fb, "enroll_key") != "" {
				cfg.EnrollKey = strValue(fb, "enroll_key")
			}
			if (cfg.DeviceUID == "" || fallbackNewer) && strValue(fb, "device_uid") != "" {
				cfg.DeviceUID = strValue(fb, "device_uid")
			}
			if len(cfg.BaseUrls) == 0 || fallbackNewer {
				cfg.BaseUrls = extractBaseURLs(fb)
			}
			if fallbackNewer {
				if saved := int64Value(fb, "saved_at_ms"); saved > cfg.SavedAtMS {
					cfg.SavedAtMS = saved
				}
			}
		}
	}
	// Python load 语义：uid 缺失时内存补生成（save 才落盘）。
	// 若主路径未带明文 base_urls（常规形态），用已解出的 DPAPI 列表回填（json.Unmarshal 因 json:"-" 不会填内存 BaseUrls）。
	if len(cfg.BaseUrls) == 0 {
		cfg.BaseUrls = extractBaseURLs(primaryRaw)
	}
	// best-effort 清理升级/隔离场景遗留的本地明文 URL 文件（.corrupt-* 与陈旧 .tmp）。
	if p.ConfigPath != "" {
		scrubLocalPlaintextArtifacts(filepath.Dir(p.ConfigPath))
	}
	return finishLoad(cfg)
}

// hasPlaintextBaseURLs 判断原始配置字节是否含明文 base_urls 数组。
// 优先解析 JSON 精确判断键名；解析失败（损坏文件）时退回字节匹配，
// 但排除 base_urls_dpapi 字段，避免误伤已加密配置。
func hasPlaintextBaseURLs(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	if obj, ok := parseConfigObject(raw); ok {
		v, exists := obj["base_urls"]
		if !exists || v == nil {
			return false
		}
		arr, isArray := v.([]any)
		return isArray && len(arr) > 0
	}
	return bytes.Contains(raw, []byte(`"base_urls"`)) && !bytes.Contains(raw, []byte(`"base_urls_dpapi"`))
}

// scrubLocalPlaintextArtifacts best-effort 清理 dir 下历史遗留的明文 URL 文件：
//   - config.json.corrupt-*：含明文 base_urls 时删键并原子写回；解析失败则删除该隔离文件；
//   - config.json.*.tmp：仅删除修改时间超过 1 小时的陈旧临时文件，避免误删并发 Save。
func scrubLocalPlaintextArtifacts(dir string) {
	if dir == "" {
		return
	}
	if matches, err := filepath.Glob(filepath.Join(dir, "config.json.corrupt-*")); err == nil {
		for _, name := range matches {
			raw, err := os.ReadFile(name)
			if err != nil || !hasPlaintextBaseURLs(raw) {
				continue
			}
			obj, ok := parseConfigObject(raw)
			if !ok {
				if err := os.Remove(name); err != nil {
					log.Printf("删除含明文 URL 的损坏隔离配置 %s 失败: %v", name, err)
				}
				continue
			}
			delete(obj, "base_urls")
			blob, err := json.Marshal(obj)
			if err != nil {
				continue
			}
			if err := writeAtomicFile(name, blob); err != nil {
				log.Printf("脱敏隔离配置 %s 失败: %v", name, err)
			}
		}
	}
	if matches, err := filepath.Glob(filepath.Join(dir, "config.json.*.tmp")); err == nil {
		for _, name := range matches {
			info, err := os.Stat(name)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if time.Since(info.ModTime()) > time.Hour {
				if err := os.Remove(name); err != nil {
					log.Printf("清理陈旧配置临时文件 %s 失败: %v", name, err)
				}
			}
		}
	}
}

// extractBaseURLs 优先解密 base_urls_dpapi，失败/缺失时回退旧版明文 base_urls（兼容旧配置迁移）。
func extractBaseURLs(obj map[string]any) []string {
	if obj == nil {
		return nil
	}
	if enc, ok := obj["base_urls_dpapi"].(string); ok && strings.TrimSpace(enc) != "" {
		if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(enc)); err == nil {
			if plain, err := dpapi.Unprotect(raw); err == nil && len(plain) > 0 {
				var urls []string
				if json.Unmarshal(plain, &urls) == nil && len(urls) > 0 {
					return urls
				}
			}
		}
	}
	var urls []string
	if v := obj["base_urls"]; v != nil {
		if err := json.Unmarshal(mustMarshal(v), &urls); err == nil && len(urls) > 0 {
			return urls
		}
	}
	return nil
}

// sealBaseURLs 将 URL 列表编码为 DPAPI 密文的 base64 字符串，保证落盘无明文。
func sealBaseURLs(urls []string) string {
	if len(urls) == 0 {
		return ""
	}
	plain, err := json.Marshal(urls)
	if err != nil {
		return ""
	}
	blob, err := dpapi.Protect(plain)
	if err != nil {
		log.Printf("base_urls DPAPI 加密失败，本周期不落盘 base_urls: %v", err)
		return ""
	}
	return base64.StdEncoding.EncodeToString(blob)
}

func mustMarshal(value any) []byte {
	blob, _ := json.Marshal(value)
	return blob
}

func strValue(obj map[string]any, key string) string {
	if obj == nil {
		return ""
	}
	value, ok := obj[key]
	if !ok || value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprintf("%v", value)
}

func int64Value(obj map[string]any, key string) int64 {
	if obj == nil {
		return 0
	}
	switch value := obj[key].(type) {
	case float64:
		return int64(value)
	case int64:
		return value
	case json.Number:
		if i, err := value.Int64(); err == nil {
			return i
		}
	case string:
		var out int64
		if _, err := fmt.Sscanf(value, "%d", &out); err == nil {
			return out
		}
	}
	return 0
}

func parseConfigObject(raw []byte) (map[string]any, bool) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, false
	}
	obj, ok := value.(map[string]any)
	return obj, ok
}

// readConfigObject 纯读取（不隔离不改写）：用于 fallback 与 .bak。
func readConfigObject(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	obj, ok := parseConfigObject(raw)
	if !ok {
		return nil
	}
	return obj
}

// readPrimaryConfig 读取主配置；损坏时隔离坏文件并只读 .bak 内容作为本次配置；
// 读取失败（权限/IO）时同样只读 .bak，不改写可能暂时不可读的原文件。
func readPrimaryConfig(path string) map[string]any {
	backup := path + ".bak"
	raw, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("读取配置失败 %s: %v（尝试读取 .bak，不覆盖原文件）", path, err)
		}
		return readConfigObject(backup)
	}
	if obj, ok := parseConfigObject(raw); ok {
		return obj
	}
	quarantine := fmt.Sprintf("%s.corrupt-%d", path, time.Now().UnixMilli())
	if err := os.Rename(path, quarantine); err != nil {
		log.Printf("隔离损坏配置 %s 失败: %v", path, err)
	} else {
		log.Printf("配置 JSON 损坏，已隔离为 %s", quarantine)
	}
	if obj := readConfigObject(backup); obj != nil {
		log.Printf("已从备份配置 %s 恢复配置内容", backup)
		return obj
	}
	return nil
}

// CoexistUID 由主机身份（OBS-<12hex>）派生并存形态设备标识（追加 -G）。
func CoexistUID(hostUID string) string {
	return strings.TrimSuffix(strings.TrimSpace(hostUID), CoexistSuffix) + CoexistSuffix
}

// finishLoad 公共收尾：normalize + 强制并存身份（host_uid + device_uid 后缀）。
// 无论主路径读没读到文件都要执行——预置了部分字段的 config 也可能没有 uid。
//
// 旧配置/误拷配置（device_uid 还是主机 uid，甚至带着另一条设备记录的 token）：
// 必须丢弃旧 token 并改用 -G 身份，否则会用别人的设备记录上线（与 Python
// 版抢同一 device 行 = 互相轮换令牌/顶掉会话）。
func finishLoad(cfg *Config) (*Config, error) {
	cfg.normalize()
	host := strings.TrimSpace(cfg.HostUID)
	if host == "" {
		if cfg.DeviceUID != "" {
			host = strings.TrimSuffix(cfg.DeviceUID, CoexistSuffix)
		} else {
			uid, err := NewDeviceUID()
			if err != nil {
				return nil, err
			}
			host = uid
		}
	}
	host = strings.TrimSuffix(host, CoexistSuffix)
	coexist := CoexistUID(host)
	if cfg.DeviceUID != coexist {
		if cfg.DeviceUID != "" && cfg.Token != "" {
			cfg.Token = ""
		}
		cfg.DeviceUID = coexist
	}
	cfg.HostUID = host
	return cfg, nil
}

func (c *Config) normalize() {
	if c.Settings == nil {
		c.Settings = DefaultSettings()
	}
	for key, def := range DefaultSettings() {
		if _, ok := c.Settings[key]; !ok {
			c.Settings[key] = def
		}
	}
	if len(c.BaseUrls) == 0 {
		if env := os.Getenv("OBS_BASE_URLS"); env != "" {
			c.BaseUrls = splitBaseURLs(env)
		}
	}
	cleaned := make([]string, 0, len(c.BaseUrls))
	for _, u := range c.BaseUrls {
		u = strings.TrimRight(strings.TrimSpace(u), "/")
		if u != "" {
			cleaned = append(cleaned, u)
		}
	}
	// 允许为空：未安装配置时不连接任何默认外部域名，由调用方检查并报明确未配置错误。
	c.BaseUrls = cleaned
	if c.Protocol == 0 {
		c.Protocol = Protocol
	}
}

// splitBaseURLs 归一化 OBS_BASE_URLS：逗号/分号/换行/空白均作分隔（对齐 Python _split_urls）。
func splitBaseURLs(raw string) []string {
	normalized := raw
	for _, sep := range []string{"\n", ";", "\t", " "} {
		normalized = strings.ReplaceAll(normalized, sep, ",")
	}
	parts := strings.Split(normalized, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// IntSetting / BoolSetting settings 的容错读取（缺键用默认，类型不符用默认）。
func (c *Config) IntSetting(key string, def int64) int64 {
	switch v := c.Settings[key].(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i
		}
		if f, err := v.Float64(); err == nil {
			return int64(f)
		}
	}
	return def
}

func (c *Config) BoolSetting(key string, def bool) bool {
	if v, ok := c.Settings[key].(bool); ok {
		return v
	}
	return def
}

// TruthySetting 容错读取布尔语义设置（bool 或 "1/true/yes/on" 字符串，Python
// auto_update 判断兼容）；非法/缺失用默认值。
func (c *Config) TruthySetting(key string, def bool) bool {
	switch v := c.Settings[key].(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	case float64:
		return v != 0
	case int64:
		return v != 0
	case int:
		return v != 0
	}
	return def
}

// HeartbeatIntervalS 心跳间隔，钳 5..300（config.py:288-290）。
func (c *Config) HeartbeatIntervalS() int64 {
	v := c.IntSetting("heartbeat_interval_s", 20)
	if v < 5 {
		v = 5
	}
	if v > 300 {
		v = 300
	}
	return v
}

// ExecEnabled 远程执行门控（阶段 1 的 exec 开关）。
func (c *Config) ExecEnabled() bool { return c.TruthySetting("exec_enabled", false) }

// FileWriteEnabled 文件写入门控（字符串/数字布尔同样识别，避免 "false" 被当默认 true）。
func (c *Config) FileWriteEnabled() bool { return c.TruthySetting("file_write_enabled", true) }

// ControlEnabled 实时控制总开关（同上）。
func (c *Config) ControlEnabled() bool { return c.TruthySetting("control_enabled", true) }

// PollIntervalS HTTP 长轮询间隔，钳 1..300（Python MIN_HTTP_ROUND_S 语义）。
func (c *Config) PollIntervalS() int64 {
	v := c.IntSetting("poll_interval_s", 5)
	if v < 1 {
		v = 1
	}
	if v > 300 {
		v = 300
	}
	return v
}

// TransportReprobeS HTTP 载体稳定后向上探测 WS 的起始间隔（秒），钳 30..3600
// （服务端 settings_spec transport_reprobe_s 范围）。
func (c *Config) TransportReprobeS() int64 {
	v := c.IntSetting("transport_reprobe_s", 120)
	if v < 30 {
		v = 30
	}
	if v > 3600 {
		v = 3600
	}
	return v
}

// 服务端每次 welcome.config 都会重新下发的 URL/域名路由键：只驻留内存不落盘，
// 避免本地 config.json 出现 https://... URL 明文（重启未连接前回系统 DNS 最安全）。
var memoryOnlyRouteSettings = map[string]bool{
	"route_cf_base_url":          true,
	"route_doh_urls":             true,
	"route_cf_preferred_domains": true,
}

// Save 原子写：tmp + Flush → 旧文件 rename 成 .bak → tmp rename 回正名；
// 随后用原生 Win32 API 收紧 ACL 限 SYSTEM+Administrators。
// base_urls 与路由 URL 类设置均以密文或内存态存在，绝不写明文 URL 到磁盘。
// 主路径不可写时写回退文件（COMPATIBILITY.md §2）。
func (c *Config) Save(p Paths) error {
	sanitized := *c
	sanitized.SavedAtMS = time.Now().UnixMilli()
	sanitized.BaseUrlsDPAPI = sealBaseURLs(c.BaseUrls)
	sanitized.Settings = make(map[string]any, len(c.Settings))
	for key, value := range c.Settings {
		lower := strings.ToLower(key)
		if memoryOnlyRouteSettings[lower] {
			continue
		}
		blocked := false
		for _, sub := range secretKeySubstrings {
			if strings.Contains(lower, sub) {
				blocked = true
				break
			}
		}
		if !blocked {
			sanitized.Settings[key] = value
		}
	}
	blob, err := json.Marshal(&sanitized)
	if err != nil {
		return fmt.Errorf("config 序列化失败: %w", err)
	}
	if err := atomicWriteWithBackup(p.ConfigPath, blob); err == nil {
		hardenACLFunc(p.ConfigPath)
		if configReadbackFunc(p.ConfigPath, c.Token) {
			return nil
		}
		log.Printf("config 写入后读回校验失败（能写不能读的 DACL 状态），改用回退路径 %s", p.FallbackPath)
	}
	// 主路径不可写/读回失败（ProgramData 权限异常等）：写安装目录回退文件。
	if err := atomicWriteWithBackup(p.FallbackPath, blob); err != nil {
		return fmt.Errorf("config 主路径与回退路径均写失败: %w", err)
	}
	hardenACLFunc(p.FallbackPath)
	return nil
}

// configReadbackOK 保存后立即读回 config，确认本进程下一次启动能读到自己的
// token（Python 0.3.12：能写不能读的 DACL 状态必须按失败处理走 fallback）。
func configReadbackOK(path, token string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	obj, ok := parseConfigObject(raw)
	if !ok {
		return false
	}
	if token != "" && strValue(obj, "token") != token {
		return false
	}
	return true
}

// configReadbackFunc 可注入（单测模拟 DACL 回读失败走 fallback）。
var configReadbackFunc = configReadbackOK

func atomicWriteWithBackup(path string, blob []byte) error {
	if dir := filepath.Dir(path); dir != "" {
		_ = os.MkdirAll(dir, 0o700)
	}
	// 临时名带 pid：服务与 CLI（--install/--doctor 之外的写入方）并发 save 时，
	// 固定 ".tmp" 会互相覆盖出半截文件（Python F38 同款约束）。
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := writeTempFile(tmp, blob); err != nil {
		return err
	}
	// .bak 轮换：现文件存在则先让位（对齐 Python rotate：旧 bak 被直接覆盖）。
	if _, err := os.Stat(path); err == nil {
		// 旧文件含明文 base_urls（或读不出内容无法确认）时绝不 rename 成 .bak：
		// 否则 .bak 会长期残留明文 URL。改为移除旧明文文件、替换新主文件，
		// 再用本次的新加密 blob 原子覆盖 .bak，保证 .bak 有效且 token 一致。
		oldRaw, readErr := os.ReadFile(path)
		if readErr != nil || hasPlaintextBaseURLs(oldRaw) {
			if err := os.Remove(path); err != nil {
				_ = os.Remove(tmp)
				return fmt.Errorf("移除旧明文配置失败: %w", err)
			}
			if err := os.Rename(tmp, path); err != nil {
				_ = os.Remove(tmp)
				return fmt.Errorf("原子替换失败: %w", err)
			}
			_ = os.Remove(path + ".bak")
			if err := writeAtomicFile(path+".bak", blob); err != nil {
				log.Printf("写入新加密配置 .bak 失败: %v", err)
			}
			return nil
		}
		_ = os.Remove(path + ".bak")
		if err := os.Rename(path, path+".bak"); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("备份轮换失败: %w", err)
		}
		if err := os.Rename(tmp, path); err != nil {
			// 替换失败必须把旧主文件还原，否则主配置消失（只剩 .bak）。
			if rbErr := os.Rename(path+".bak", path); rbErr != nil {
				log.Printf("配置替换失败且旧文件还原失败: %v", rbErr)
			}
			_ = os.Remove(tmp)
			return fmt.Errorf("原子替换失败: %w", err)
		}
		return nil
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("原子替换失败: %w", err)
	}
	return nil
}

// writeTempFile 以 0600 写入并 fsync 临时文件（调用方负责 rename/清理）。
func writeTempFile(tmp string, blob []byte) error {
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(blob); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// writeAtomicFile 无备份的单文件原子写：同目录临时文件 + rename。
func writeAtomicFile(path string, blob []byte) error {
	if dir := filepath.Dir(path); dir != "" {
		_ = os.MkdirAll(dir, 0o700)
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := writeTempFile(tmp, blob); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// HardenDataDir 收紧数据目录 DACL 到 SYSTEM+Administrators（Python A2：
// ProgramData 子目录默认允许本地 Users 读取，agent-state/outbox/日志/帧队列
// 都在这里）。只对真实生产目录生效：OBS_PROGRAM_DATA 覆盖的测试/便携目录跳过，
// 否则会把自己锁在目录外（与 Python is_production_path 同语义）。
func HardenDataDir(p Paths) {
	if os.Getenv("OBS_PROGRAM_DATA") != "" {
		return
	}
	programData := os.Getenv("ProgramData")
	if programData == "" {
		programData = `C:\ProgramData`
	}
	expected := filepath.Join(programData, DataDirName)
	if !strings.EqualFold(filepath.Clean(p.DataDir), filepath.Clean(expected)) {
		return
	}
	if err := winacl.HardenDir(p.DataDir); err != nil {
		log.Printf("数据目录 ACL 收紧失败: %v", err)
	}
}

// hardenACL 使用原生 Win32 SecurityInfo API 收紧文件 ACL（仅 SYSTEM 与 Administrators，
// 阻断继承；不派生 icacls.exe 子进程，避免沙箱 ACL 工具告警与命令行参数泄露路径）。
// hardenACLFunc 可注入：单测在非提升进程里运行时关闭加固。
var hardenACLFunc = hardenACL

func hardenACL(path string) {
	if os.Getenv("OBS_SKIP_ACL_HARDEN") == "1" {
		return
	}
	if err := winacl.HardenFile(path); err != nil {
		log.Printf("配置 ACL 收紧失败: %v", err)
	}
}
