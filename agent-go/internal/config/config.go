// Package config 是受控端配置：config.json 的读写、设备身份派生、默认设置。
// 契约见 COMPATIBILITY.md §1/§2（出处 agent/observatory_agent/core/config.py）。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows/registry"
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

// DefaultBaseUrls 与 Python config.py:49-75 一致；env OBS_BASE_URLS 可覆盖。
var DefaultBaseUrls = []string{"https://control.tianhw.top", "https://observatory.123423.xyz"}

// secretKeySubstrings 服务端推送设置里的敏感键不持久化（Python SECRET_KEYS 语义）。
var secretKeySubstrings = []string{"archive_token", "secret_key", "password", "github_token", "api_token"}

// DefaultSettings 受控端用到的键（服务端 agent_view 推送会覆盖）。
// capture_enabled 本地默认 false：Go 与 Python 同机并存时，只有服务端按
// go_features 归属明确下发 true 才启动周期采集，避免开机到 welcome 之间抢采。
func DefaultSettings() map[string]any {
	return map[string]any{
		"heartbeat_interval_s":     20,
		"poll_interval_s":          5,
		"transport_reprobe_s":      120,
		"exec_enabled":             false,
		"auto_update":              true,
		"file_write_enabled":       true,
		"file_upload_max_mb":       512,
		"capture_enabled":          false,
		"capture_interval_s":       30,
		"capture_on_change_only":   false,
		"capture_change_threshold": 8,
		"jpeg_quality":             80,
		"max_width":                1600,
		// 实时控制参数：服务端按主机设备级覆盖下发（Go 伴生继承主机 effective），
		// 必须出现在这里，applyServerConfig 的白名单才会接收；否则 control_max_width
		// 永远落在本地 1024，设备级覆盖对 Go 控制流不生效。
		"control_enabled":   true,
		"control_fps":       8,
		"control_quality":   40,
		"control_max_width": 1024,
	}
}

// Config config.json 的内存形态（schema 对齐 Python AgentConfig）。
type Config struct {
	DeviceUID string `json:"device_uid"`
	// HostUID 同机主机身份 OBS-<MachineGuid12>（服务端用它把 Go 伴生受控端
	// 挂到原 Python 设备的卡片上；不参与鉴权）。
	HostUID            string         `json:"host_uid,omitempty"`
	Token              string         `json:"token"`
	BaseUrls           []string       `json:"base_urls"`
	ServerVersion      string         `json:"server_version"`
	Settings           map[string]any `json:"settings"`
	LastServerTimeMS   int64          `json:"last_server_time_ms"`
	DeviceTimeOffsetMS int64          `json:"device_time_offset_ms"`
	Protocol           int            `json:"protocol"`
	EnrollKey          string         `json:"enroll_key,omitempty"`
	LastAckID          string         `json:"last_ack_id,omitempty"`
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

// Load 读取配置：主路径缺失/损坏时从回退文件合并 token 等关键键；
// 主路径损坏 → 隔离为 config.json.corrupt-<unix_ms> 后重建。
func Load(p Paths) (*Config, error) {
	// BaseUrls 留空交给 normalize：env OBS_BASE_URLS 覆盖优先于内置默认。
	cfg := &Config{Settings: DefaultSettings(), Protocol: Protocol}
	raw, err := os.ReadFile(p.ConfigPath)
	if err == nil {
		if err := json.Unmarshal(raw, cfg); err != nil {
			_ = os.Rename(p.ConfigPath, fmt.Sprintf("%s.corrupt-%d", p.ConfigPath, time.Now().UnixMilli()))
		} else {
			return finishLoad(cfg)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("读 config 失败: %w", err)
	}
	// 回退文件合并（Python _write_fallback/load 合并语义）。
	if fb, err := os.ReadFile(p.FallbackPath); err == nil {
		var fbCfg Config
		if json.Unmarshal(fb, &fbCfg) == nil {
			if cfg.Token == "" {
				cfg.Token = fbCfg.Token
			}
			if cfg.EnrollKey == "" {
				cfg.EnrollKey = fbCfg.EnrollKey
			}
			if cfg.DeviceUID == "" {
				cfg.DeviceUID = fbCfg.DeviceUID
			}
			if len(fbCfg.BaseUrls) > 0 {
				cfg.BaseUrls = fbCfg.BaseUrls
			}
		}
	}
	// Python load 语义：uid 缺失时内存补生成（save 才落盘）。
	return finishLoad(cfg)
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
			c.BaseUrls = strings.Split(env, ",")
		} else {
			c.BaseUrls = append([]string(nil), DefaultBaseUrls...)
		}
	}
	for i, u := range c.BaseUrls {
		c.BaseUrls[i] = strings.TrimRight(strings.TrimSpace(u), "/")
	}
	if c.Protocol == 0 {
		c.Protocol = Protocol
	}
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
func (c *Config) ExecEnabled() bool { return c.BoolSetting("exec_enabled", false) }

// Save 原子写：tmp + Flush → 旧文件 rename 成 .bak → tmp rename 回正名；
// 随后 icacls 限 SYSTEM+Administrators（Python config.py:186-249 同语义）。
// 主路径不可写时写回退文件（COMPATIBILITY.md §2）。
func (c *Config) Save(p Paths) error {
	// 敏感键不落盘（Python SECRET_KEYS 语义）；内存态保留，仅持久化视图过滤。
	sanitized := *c
	sanitized.Settings = make(map[string]any, len(c.Settings))
	for key, value := range c.Settings {
		lower := strings.ToLower(key)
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
		return nil
	}
	// 主路径不可写（ProgramData 权限异常等）：写安装目录回退文件。
	if err := atomicWriteWithBackup(p.FallbackPath, blob); err != nil {
		return fmt.Errorf("config 主路径与回退路径均写失败: %w", err)
	}
	hardenACLFunc(p.FallbackPath)
	return nil
}

func atomicWriteWithBackup(path string, blob []byte) error {
	if dir := filepath.Dir(path); dir != "" {
		_ = os.MkdirAll(dir, 0o700)
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := f.Write(blob); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// .bak 轮换：现文件存在则先让位（对齐 Python rotate：旧 bak 被直接覆盖）。
	if _, err := os.Stat(path); err == nil {
		_ = os.Remove(path + ".bak")
		if err := os.Rename(path, path+".bak"); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("备份轮换失败: %w", err)
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("原子替换失败: %w", err)
	}
	return nil
}

// hardenACL icacls：仅 SYSTEM 与 Administrators（继承断开）。失败只记注释级
// 影响（Python 同样容错），由调用方日志记录。
// hardenACLFunc 可注入：单测在非提升进程里运行，icacls 收紧后测试进程自己
// 读不回文件（UAC 下 Administrators 是 deny-only SID），故测试里关闭加固。
var hardenACLFunc = hardenACL

func hardenACL(path string) {
	// 测试/诊断专用开关：icacls 收紧到 SYSTEM+Administrators 后，发起写入的
	// 非提升进程自己都读不回文件（UAC deny-only Administrators SID），集成
	// 测试无法取证。生产服务进程（SYSTEM）不受影响，此开关绝不进安装链路。
	if os.Getenv("OBS_SKIP_ACL_HARDEN") == "1" {
		return
	}
	_ = exec.Command("icacls", path, "/inheritance:r",
		"/grant:r", "SYSTEM:(F)", "/grant:r", "Administrators:(F)").Run()
}
