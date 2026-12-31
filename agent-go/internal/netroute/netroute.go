// Package netroute 非低延迟业务（截图/时间线帧上传）线路分流：
// 优先经 DoH 获取 CF 优选 IP 与 ECH 配置，走 Cloudflare（ECH 默认开启）；
// 失败按序回退：ECH RetryConfig 重试 -> 普通 TLS 优选 IP -> ESA 主链路兜底。
//
// 实时控制与主链路 WS/HTTP 轮询不走本包，固定由主链路优先连 ESA 主链路域名；
// 监控推流也不走本包。优选 IP 来源域名、CF 上传地址与 DoH 地址全部由服务端
// settings_spec 远程下发，本地不内置任何默认域名（未下发时回退 ESA/系统 DNS）。
package netroute

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultCFBaseURL / DefaultDoHURL / DefaultPreferredDomain 保留导出符号兼容调用方；
	// 值均为空：二进制不内置任何默认业务域名或 DoH 地址，全部由服务端下发。
	DefaultCFBaseURL       = ""
	DefaultDoHURL          = ""
	DefaultPreferredDomain = ""

	// ECHModeAuto 默认开 ECH，被拒/失败回普通 TLS 优选 IP，再失败回 ESA。
	ECHModeAuto = "auto"
	// ECHModeOff 不用 ECH，直接普通 TLS 优选 IP，再失败回 ESA。
	ECHModeOff = "off"
	// ECHModeRequire 强制 ECH（被拒可用 RetryConfig 重试一次），仍失败直接回 ESA。
	ECHModeRequire = "require"

	statusCacheTTL     = 90 * time.Second
	refreshMinInterval = 15 * time.Second
	dohTimeout         = 4 * time.Second
	probeDialTimeout   = 2 * time.Second
	probeTotalTimeout  = 4 * time.Second
	maxCandidates      = 24
	// maxProbeIPs 每轮实际并发 TLS+HTTP 探活的候选上限；其余候选保留在尾部作为
	// 实际请求失败时的后备，避免每轮刷新对全部候选打满握手。
	maxProbeIPs = 8
	// 每个 IP 连接/TLS 握手独立短超时：被校园内墙 RST/丢包的优选 IP 快速跳过，
	// 不在第一个黑洞 IP 上耗尽整帧预算。
	perIPDialTimeout  = 2500 * time.Millisecond
	perIPTLSHandshake = 3500 * time.Millisecond
	// 候选池全失败后的最短重查间隔（避免每次帧重试都触发 DoH + TLS 握手风暴）。
	failRefreshCooldown = 30 * time.Second
	// probeNegTTL 探活失败 IP 的负缓存时长；跨多轮刷新轮换候选，避免反复打同一批坏 IP。
	probeNegTTL = 2 * failRefreshCooldown
)

// ErrDoHNotConfigured 未收到服务端下发的 DoH 地址时的明确错误（调用方回退系统 DNS）。
var ErrDoHNotConfigured = errors.New("未配置 DoH 地址")

var (
	echQuotedRE = regexp.MustCompile(`ech\s*=\s*"([^"]+)"`)
	echBareRE   = regexp.MustCompile(`ech=([^\s]+)`)
)

// Config 可热更新的分流参数（来自服务端下发 settings）。
type Config struct {
	Enabled          bool
	CFBaseURL        string // 服务端下发的 CF 上传地址，如 https://cf.example
	PreferredDomains []string
	DoHURLs          []string
	ECHMode          string // auto / off / require
}

// ParseList 解析逗号/分号/空白分隔的列表，去空去重保序。
func ParseList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == '\t' || r == ' '
	})
	seen := map[string]bool{}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

// NormalizeECHMode 非法值回落 auto（默认开 ECH）。
func NormalizeECHMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case ECHModeOff:
		return ECHModeOff
	case ECHModeRequire:
		return ECHModeRequire
	default:
		return ECHModeAuto
	}
}

// RouteStatus 当前截图/上传通道线路快照（心跳上报服务端，控制台展示）。
type RouteStatus struct {
	UploadMode   string `json:"upload_mode"` // cf-ech / cf-tls / esa / disabled
	UploadLabel  string `json:"upload_label"`
	UploadIP     string `json:"upload_ip,omitempty"`
	UploadDetail string `json:"upload_detail,omitempty"`
	UpdatedAtMS  int64  `json:"updated_ms"`
}

type ipProbeResult struct {
	ip  string
	rtt time.Duration
}

// Manager 维护优选 IP / ECH 配置缓存与线路状态（并发安全）。
type Manager struct {
	mu      sync.Mutex
	cfg     Config
	tlsBase *tls.Config
	dohHTTP *http.Client

	cfStatus RouteStatus

	cachedIPs []string
	// dohIPs 只登记本机 DoH A 查询真实返回的候选 IP；系统 DNS 兜底补的 IP 不算 DoH，
	// 否则 DoH 已挂但系统 DNS 能解时会把明文 DNS 结果误标成 DoH 徽标（mr R4 铁案）。
	dohIPs      map[string]bool
	cachedECH   []byte
	resolvedAt  time.Time
	lastTryAt   time.Time
	lastFailAll time.Time
	failStreak  int
	probeNeg    map[string]time.Time

	clientsMu sync.Mutex
	clients   map[string]*http.Client

	// 测试注入点（nil 用默认实现）。
	lookupHostIP func(ctx context.Context, host string) ([]string, error)
}

// NewManager tlsBase 沿用主链路的根证书/自签 CA 配置（保持严格证书校验）。
func NewManager(cfg Config, tlsBase *tls.Config) *Manager {
	dohTLS := tls.Config{}
	if tlsBase != nil {
		dohTLS = *tlsBase.Clone()
	}
	dohTransport := &http.Transport{
		// 不走系统/环境代理：DoH 的意义就是绕开本地 DNS 污染与代理解析。
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: probeDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &dohTLS,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: dohTimeout,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       30 * time.Second,
	}
	m := &Manager{
		cfg:     normalizeConfig(cfg),
		tlsBase: tlsBase,
		dohHTTP: &http.Client{Transport: dohTransport, Timeout: dohTimeout},
		clients: map[string]*http.Client{},
	}
	m.cfStatus = RouteStatus{
		UploadMode:  "esa",
		UploadLabel: "ESA",
		UpdatedAtMS: time.Now().UnixMilli(),
	}
	return m
}

func normalizeConfig(cfg Config) Config {
	cfg.ECHMode = NormalizeECHMode(cfg.ECHMode)
	cfg.CFBaseURL = strings.TrimRight(strings.TrimSpace(cfg.CFBaseURL), "/")
	cfg.PreferredDomains = cleanList(cfg.PreferredDomains)
	cfg.DoHURLs = cleanList(cfg.DoHURLs)
	return cfg
}

// cleanList 去空白/空项并保序去重；空输入保持为空（绝不再回填默认域名）。
func cleanList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, item := range in {
		item = strings.TrimSpace(item)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// cfRouteReadyLocked 判断 CF 上传分流是否已具备最小配置（下发 CF 域名 + 优选域名）。
func (m *Manager) cfRouteReadyLocked() bool {
	if m.cfg.CFBaseURL == "" || len(m.cfg.PreferredDomains) == 0 {
		return false
	}
	u, err := url.Parse(m.cfg.CFBaseURL)
	return err == nil && u != nil && u.Hostname() != ""
}

func (m *Manager) hasDoHURLsLocked() bool {
	return len(m.cfg.DoHURLs) > 0
}

// UpdateConfig 热更新远程下发配置；关键参数变化时作废旧解析与旧连接池。
func (m *Manager) UpdateConfig(cfg Config) {
	next := normalizeConfig(cfg)
	m.mu.Lock()
	old := m.cfg
	m.cfg = next
	changed := old.ECHMode != next.ECHMode ||
		strings.Join(old.PreferredDomains, ",") != strings.Join(next.PreferredDomains, ",") ||
		strings.Join(old.DoHURLs, ",") != strings.Join(next.DoHURLs, ",") ||
		old.CFBaseURL != next.CFBaseURL
	if changed {
		m.cachedIPs = nil
		m.dohIPs = nil
		m.cachedECH = nil
		m.resolvedAt = time.Time{}
		m.lastTryAt = time.Time{}
		m.lastFailAll = time.Time{}
		m.failStreak = 0
		m.probeNeg = nil
	}
	m.mu.Unlock()

	if changed {
		m.clientsMu.Lock()
		for key, cl := range m.clients {
			if tr, ok := cl.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
			delete(m.clients, key)
		}
		m.clientsMu.Unlock()
	}

	if !next.Enabled {
		m.mu.Lock()
		m.setStatusLocked(RouteStatus{
			UploadMode:  "disabled",
			UploadLabel: "ESA",
		})
		m.mu.Unlock()
	}
}

// CFHost 返回 CF 上传目标域名（不含端口），供调用方校验是否属于服务端下发的线路。
func (m *Manager) CFHost() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err := url.Parse(m.cfg.CFBaseURL)
	if err != nil || u == nil {
		return ""
	}
	return u.Hostname()
}

// Status 返回当前线路快照副本。
func (m *Manager) Status() RouteStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfStatus
}

func (m *Manager) setStatusLocked(st RouteStatus) {
	if m.cfStatus.UploadMode == st.UploadMode &&
		m.cfStatus.UploadIP == st.UploadIP &&
		m.cfStatus.UploadLabel == st.UploadLabel &&
		m.cfStatus.UploadDetail == st.UploadDetail {
		return
	}
	st.UpdatedAtMS = time.Now().UnixMilli()
	m.cfStatus = st
}

type dohResponse struct {
	Status int `json:"Status"`
	Answer []struct {
		Name string `json:"name"`
		Type int    `json:"type"`
		TTL  int    `json:"TTL"`
		Data string `json:"data"`
	} `json:"Answer"`
}

// unwrapURLError 把 *url.Error 解开到 underlying error，避免错误文本回显完整 URL/query。
func unwrapURLError(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		if ue.Err != nil {
			return ue.Err
		}
		return errors.New("网络请求失败")
	}
	return err
}

// sanitizeClientErr 用于把 client.Do/构造请求产生的 *url.Error 映射为不含 URL 的错误。
func sanitizeClientErr(err error) error {
	return unwrapURLError(err)
}

// describeNetError 输出不含 URL 的错误类别（timeout / tls error / status 等由调用方拼接）。
func describeNetError(err error) string {
	err = unwrapURLError(err)
	if err == nil {
		return "unknown"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return "timeout"
	case strings.Contains(msg, "tls") || strings.Contains(msg, "certificate") || strings.Contains(msg, "x509"):
		return "tls error"
	case strings.Contains(msg, "connection refused"):
		return "connection refused"
	case strings.Contains(msg, "no such host"):
		return "dns error"
	case strings.Contains(msg, "eof"):
		return "eof"
	default:
		return "network error"
	}
}

// dohQuery 向服务端下发的 DoH 地址按序查询，任一成功即返回；错误只报告序号与类别，不回显 URL。
func (m *Manager) dohQuery(ctx context.Context, name string, qtype int) (*dohResponse, error) {
	m.mu.Lock()
	urls := append([]string(nil), m.cfg.DoHURLs...)
	m.mu.Unlock()
	if len(urls) == 0 {
		return nil, ErrDoHNotConfigured
	}

	var lastErr error
	for i, base := range urls {
		idx := i + 1
		u, err := url.Parse(base)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" {
			lastErr = fmt.Errorf("DoH #%d 地址非法", idx)
			continue
		}
		q := u.Query()
		q.Set("name", name)
		q.Set("type", fmt.Sprint(qtype))
		u.RawQuery = q.Encode()
		reqCtx, cancel := context.WithTimeout(ctx, dohTimeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
		if err != nil {
			cancel()
			lastErr = fmt.Errorf("DoH #%d 请求构造失败: %s", idx, describeNetError(err))
			continue
		}
		req.Header.Set("Accept", "application/dns-json")
		resp, err := m.dohHTTP.Do(req)
		if err != nil {
			cancel()
			lastErr = fmt.Errorf("DoH #%d %s", idx, describeNetError(err))
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		_ = resp.Body.Close()
		cancel()
		if resp.StatusCode != http.StatusOK {
			if readErr != nil {
				lastErr = fmt.Errorf("DoH #%d status=%d read=%s", idx, resp.StatusCode, describeNetError(readErr))
			} else {
				lastErr = fmt.Errorf("DoH #%d status=%d", idx, resp.StatusCode)
			}
			continue
		}
		if readErr != nil {
			lastErr = fmt.Errorf("DoH #%d 读取响应失败: %s", idx, describeNetError(readErr))
			continue
		}
		var parsed dohResponse
		if err := json.Unmarshal(raw, &parsed); err != nil {
			lastErr = fmt.Errorf("DoH #%d 响应解析失败", idx)
			continue
		}
		if parsed.Status != 0 {
			lastErr = fmt.Errorf("DoH #%d DNS rcode=%d", idx, parsed.Status)
			continue
		}
		return &parsed, nil
	}
	if lastErr == nil {
		lastErr = ErrDoHNotConfigured
	}
	return nil, fmt.Errorf("全部 DoH 查询失败(%s): %v", name, lastErr)
}

// ExtractECHFromSVCB 从 HTTPS/SVCB RR 文本值（如 `1 . alpn="h3" ech="..."`）提取 ECHConfigList。
func ExtractECHFromSVCB(text string) []byte {
	var rawB64 string
	if m := echQuotedRE.FindStringSubmatch(text); len(m) > 1 {
		rawB64 = m[1]
	} else if m := echBareRE.FindStringSubmatch(text); len(m) > 1 {
		rawB64 = m[1]
	}
	if rawB64 == "" {
		return nil
	}
	rawB64 = strings.TrimSpace(rawB64)
	if decoded, err := base64.StdEncoding.DecodeString(rawB64); err == nil && len(decoded) > 0 {
		return decoded
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(rawB64, "=")); err == nil && len(decoded) > 0 {
		return decoded
	}
	return nil
}

func isIPv4(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	return ip != nil && ip.To4() != nil
}

func filterIPv4(raw []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		item = strings.TrimSpace(item)
		if !isIPv4(item) || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}

func (m *Manager) fetchECH(ctx context.Context, cfHost string) []byte {
	if strings.TrimSpace(cfHost) == "" {
		return nil
	}
	m.mu.Lock()
	hasDoh := m.hasDoHURLsLocked()
	m.mu.Unlock()
	if !hasDoh {
		return nil
	}
	resp, err := m.dohQuery(ctx, cfHost, 65)
	if err != nil || resp == nil {
		return nil
	}
	for _, ans := range resp.Answer {
		if ans.Type != 65 {
			continue
		}
		if blob := ExtractECHFromSVCB(ans.Data); len(blob) > 0 {
			return blob
		}
	}
	return nil
}

func (m *Manager) lookupFallbackIPs(ctx context.Context, host string) []string {
	if m.lookupHostIP != nil {
		ips, err := m.lookupHostIP(ctx, host)
		if err == nil {
			return filterIPv4(ips)
		}
		return nil
	}
	addrs, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(addrs))
	for _, ip := range addrs {
		out = append(out, ip.String())
	}
	return out
}

// resolveCandidateIPs 汇总远程下发的优选域名 DoH A 记录 + 系统 DNS 兜底。
func (m *Manager) resolveCandidateIPs(ctx context.Context) []string {
	m.mu.Lock()
	domains := append([]string(nil), m.cfg.PreferredDomains...)
	useDoh := m.hasDoHURLsLocked()
	m.mu.Unlock()

	all := make([]string, 0)
	dohSet := map[string]bool{}
	for _, domain := range domains {
		before := len(all)
		if useDoh {
			resp, err := m.dohQuery(ctx, domain, 1)
			if err == nil && resp != nil {
				for _, ans := range resp.Answer {
					if ans.Type == 1 {
						ip := strings.TrimSpace(ans.Data)
						if isIPv4(ip) {
							all = append(all, ip)
							dohSet[ip] = true
						}
					}
				}
			}
		}
		if len(all)-before < 3 {
			// 该优选域名 DoH 失败/未配置或结果不足时，系统 DNS 解析该优选域名补候选（不标记为 DoH）。
			all = append(all, m.lookupFallbackIPs(ctx, domain)...)
		}
	}
	m.mu.Lock()
	m.dohIPs = dohSet
	m.mu.Unlock()
	return dedup(all)
}

func dedup(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (m *Manager) failCooldownLocked() time.Duration {
	// 0..4s 确定性抖动：失败连续次数决定，避免多实例同一时刻重探。
	jitter := time.Duration(m.failStreak%5) * time.Second
	return failRefreshCooldown + jitter
}

func (m *Manager) ensureState(ctx context.Context, force bool) ([]string, []byte) {
	m.mu.Lock()
	if !m.cfRouteReadyLocked() {
		m.mu.Unlock()
		return nil, nil
	}
	now := time.Now()
	if !force && !m.resolvedAt.IsZero() && now.Sub(m.resolvedAt) < statusCacheTTL {
		ips, ech := append([]string(nil), m.cachedIPs...), append([]byte(nil), m.cachedECH...)
		m.mu.Unlock()
		return ips, ech
	}
	cooldown := refreshMinInterval
	if len(m.cachedIPs) == 0 || !m.lastFailAll.IsZero() {
		cooldown = m.failCooldownLocked()
	}
	gate := m.lastTryAt
	if m.lastFailAll.After(gate) {
		gate = m.lastFailAll
	}
	if !gate.IsZero() && now.Sub(gate) < cooldown {
		ips, ech := append([]string(nil), m.cachedIPs...), append([]byte(nil), m.cachedECH...)
		m.mu.Unlock()
		return ips, ech
	}
	m.lastTryAt = now
	cfBase := m.cfg.CFBaseURL
	echMode := m.cfg.ECHMode
	hasDoH := m.hasDoHURLsLocked()
	m.mu.Unlock()

	u, err := url.Parse(cfBase)
	cfHost := ""
	if err == nil && u != nil {
		cfHost = u.Hostname()
	}
	ips := m.resolveCandidateIPs(ctx)
	if cfHost != "" {
		if sysIPs := m.lookupFallbackIPs(ctx, cfHost); len(sysIPs) > 0 {
			ips = dedup(append(ips, sysIPs...))
		}
	}
	if len(ips) > maxCandidates {
		ips = ips[:maxCandidates]
	}
	var echCfg []byte
	if echMode != ECHModeOff && cfHost != "" && hasDoH {
		echCfg = m.fetchECH(ctx, cfHost)
	}

	// 探活只用于按延迟把可用 IP 排在前面；未探活的候选 IP 依然保留在尾部作后备，
	// 绝不只留两三个 IP（校园内墙对优选 IP 是按时段/比例 RST 的，多 IP 轮试才能扛住）。
	probed := m.probeBestIPs(ctx, ips, echCfg, echMode)
	ordered := orderCandidates(ips, probed)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cachedIPs = ordered
	if len(ips) == 0 {
		// 没有任何候选 IP：不写 TTL 缓存，按失败冷却（>=30s + 抖动）后再重查。
		m.cachedECH = nil
		m.dohIPs = nil
		m.resolvedAt = time.Time{}
		m.lastFailAll = time.Now()
		m.failStreak++
		return nil, nil
	}
	m.cachedECH = echCfg
	m.resolvedAt = time.Now()
	if len(probed) == 0 {
		m.lastFailAll = time.Now()
		m.failStreak++
	} else {
		m.lastFailAll = time.Time{}
		m.failStreak = 0
	}
	return append([]string(nil), ordered...), append([]byte(nil), echCfg...)
}

// orderCandidates 把探活成功的排前面，其余候选 IP 按原顺序保留在后。
func orderCandidates(all, probed []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(all))
	for _, ip := range probed {
		if !seen[ip] {
			seen[ip] = true
			out = append(out, ip)
		}
	}
	for _, ip := range all {
		if !seen[ip] {
			seen[ip] = true
			out = append(out, ip)
		}
	}
	return out
}

// clientFor 返回绑定到优选 IP + 指定 TLS 参数的 http.Client（带连接复用与 ECH 原生握手）。
func (m *Manager) clientFor(ip string, echCfg []byte, timeout time.Duration) *http.Client {
	return m.buildClient(ip, echCfg, timeout, true)
}

func (m *Manager) buildClient(ip string, echCfg []byte, timeout time.Duration, pooled bool) *http.Client {
	m.mu.Lock()
	cfBase := m.cfg.CFBaseURL
	m.mu.Unlock()
	u, _ := url.Parse(cfBase)
	port := "443"
	cfHost := ""
	if u != nil {
		cfHost = u.Hostname()
		if u.Port() != "" {
			port = u.Port()
		}
	}

	tlsCfg := &tls.Config{}
	if m.tlsBase != nil {
		tlsCfg = m.tlsBase.Clone()
	}
	tlsCfg.ServerName = cfHost
	if len(echCfg) > 0 {
		tlsCfg.MinVersion = tls.VersionTLS13
		tlsCfg.EncryptedClientHelloConfigList = echCfg
	}

	key := ip + "|" + port + "|" + fmt.Sprintf("%x", sha256.Sum256(echCfg))
	dialAddr := net.JoinHostPort(ip, port)

	if pooled {
		m.clientsMu.Lock()
		defer m.clientsMu.Unlock()
		if cl, ok := m.clients[key]; ok {
			return cl
		}
	}
	tr := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   2,
		MaxConnsPerHost:       4,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   perIPTLSHandshake,
		ResponseHeaderTimeout: timeout,
		TLSClientConfig:       tlsCfg,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: perIPDialTimeout, KeepAlive: 30 * time.Second}
			dctx, cancel := context.WithTimeout(ctx, perIPDialTimeout)
			defer cancel()
			return d.DialContext(dctx, network, dialAddr)
		},
	}
	cl := &http.Client{Transport: tr}
	if pooled {
		m.clients[key] = cl
	}
	return cl
}

// selectProbeIPs 从候选列表按顺序挑出最多 limit 个待探活 IP，优先跳过负缓存中的近期失败项；
// 若全部候选都在负缓存中，仍取队首 limit 个做有限探活，避免永久不探测。
func (m *Manager) selectProbeIPs(ips []string, limit int) []string {
	if limit <= 0 || len(ips) == 0 {
		return nil
	}
	now := time.Now()
	m.mu.Lock()
	neg := m.probeNeg
	out := make([]string, 0, limit)
	for _, ip := range ips {
		if len(out) >= limit {
			break
		}
		if at, ok := neg[ip]; ok && now.Sub(at) < probeNegTTL {
			continue
		}
		out = append(out, ip)
	}
	m.mu.Unlock()
	if len(out) == 0 {
		n := limit
		if len(ips) < n {
			n = len(ips)
		}
		out = append(out, ips[:n]...)
	}
	return out
}

func (m *Manager) recordProbeFailure(ip string) {
	m.mu.Lock()
	if m.probeNeg == nil {
		m.probeNeg = map[string]time.Time{}
	}
	m.probeNeg[ip] = time.Now()
	m.mu.Unlock()
}

func (m *Manager) recordProbeSuccess(ip string) {
	m.mu.Lock()
	delete(m.probeNeg, ip)
	m.mu.Unlock()
}

// probeBestIPs 并发对前 maxProbeIPs 个候选 IP 做 TLS + HTTP /health 探活（SNI 保留 CF 原域名），
// 其余候选不并发握手、保留在 orderCandidates 尾部作为后备。
func (m *Manager) probeBestIPs(ctx context.Context, ips []string, echCfg []byte, echMode string) []string {
	toProbe := m.selectProbeIPs(ips, maxProbeIPs)
	if len(toProbe) == 0 {
		return nil
	}
	results := make(chan ipProbeResult, len(toProbe))
	for _, ip := range toProbe {
		ip := ip
		go func() {
			rtt, err := m.probeOne(ctx, ip, echCfg, echMode)
			if err == nil {
				results <- ipProbeResult{ip: ip, rtt: rtt}
			}
		}()
	}
	timer := time.NewTimer(probeTotalTimeout + 500*time.Millisecond)
	defer timer.Stop()
	got := make([]ipProbeResult, 0, len(toProbe))
	remaining := len(toProbe)
	for remaining > 0 {
		select {
		case r := <-results:
			got = append(got, r)
			remaining--
		case <-timer.C:
			remaining = 0
		}
	}
	sort.Slice(got, func(i, j int) bool { return got[i].rtt < got[j].rtt })
	out := make([]string, 0, len(got))
	for _, item := range got {
		out = append(out, item.ip)
	}
	return out
}

func (m *Manager) probeOne(ctx context.Context, ip string, echCfg []byte, echMode string) (time.Duration, error) {
	probeCtx, cancel := context.WithTimeout(ctx, probeTotalTimeout)
	defer cancel()
	start := time.Now()
	m.mu.Lock()
	cfBase := m.cfg.CFBaseURL
	m.mu.Unlock()
	if strings.TrimSpace(cfBase) == "" {
		return 0, errors.New("未配置 CF 上传线路")
	}
	doGet := func(cfg []byte) error {
		cl := m.buildClient(ip, cfg, probeTotalTimeout, false)
		defer func() {
			if tr, ok := cl.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
		}()
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(cfBase, "/")+"/api/v1/health", nil)
		if err != nil {
			return fmt.Errorf("构造探活请求失败: %s", describeNetError(err))
		}
		resp, err := cl.Do(req)
		if err != nil {
			return sanitizeClientErr(err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("health status=%d", resp.StatusCode)
		}
		return nil
	}
	var err error
	if echMode != ECHModeOff && len(echCfg) > 0 {
		err = doGet(echCfg)
		if err != nil {
			// ECH 握手失败后回普通 TLS 重试；若同样失败则记录负缓存并计入失败冷却。
			err = doGet(nil)
		}
	} else {
		err = doGet(nil)
	}
	if err != nil {
		m.recordProbeFailure(ip)
		return 0, err
	}
	m.recordProbeSuccess(ip)
	return time.Since(start), nil
}

// UploadResult 一次 CF 上传结果。
type UploadResult struct {
	Status     int
	Header     http.Header
	Body       []byte
	RouteLabel string
	// 以下字段全部来自本次真实 HTTP 连接（httptrace.GotConn + tls.ConnectionState），非推测。
	TLS         *tls.ConnectionState
	RemoteHost  string
	ConnIP      string
	DohVerified bool // 本次 socket 的对端 IP 确实来自本机 DoH 查询结果集
}

// UploadFrameCF 尝试经 CF 上传一帧（POST path，调用方拼好 query 与请求头）。
// 返回 (result, handled)：
//   - handled=true：CF 已给出确定业务响应（2xx 或 4xx 鉴权/参数错），调用方直接处理；
//   - handled=false：CF 线路不可用或 5xx，调用方应回退 ESA 主链路兜底。
func (m *Manager) UploadFrameCF(ctx context.Context, path string, body []byte, headers map[string]string) (*UploadResult, bool) {
	m.mu.Lock()
	enabled := m.cfg.Enabled
	cfBase := m.cfg.CFBaseURL
	echMode := m.cfg.ECHMode
	ready := m.cfRouteReadyLocked()
	m.mu.Unlock()
	if !enabled {
		return nil, false
	}
	// 未下发 CF 上传域名或优选域名：视为 CF 分流不可用，直接回 ESA，
	// 不做 DoH 解析、不做 TLS 探活、不查 ECH。
	if !ready {
		m.mu.Lock()
		m.setStatusLocked(RouteStatus{
			UploadMode:   "esa",
			UploadLabel:  "ESA",
			UploadDetail: "未配置 CF 上传线路",
		})
		m.mu.Unlock()
		return nil, false
	}

	ips, echCfg := m.ensureState(ctx, false)
	if len(ips) == 0 {
		m.mu.Lock()
		m.setStatusLocked(RouteStatus{
			UploadMode:   "esa",
			UploadLabel:  "ESA",
			UploadDetail: "CF 优选 IP 暂不可用",
		})
		m.mu.Unlock()
		return nil, false
	}

	timeout := 25 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if remain := time.Until(deadline); remain < timeout {
			timeout = remain
		}
	}
	if timeout < time.Second {
		timeout = time.Second
	}
	// 整轮 CF 尝试（所有候选 IP 合计）总预算上限 8s：避免优选 IP 黑洞把非低延迟帧
	// 拖到 30s 才回退 ESA。超预算立即放弃本轮 CF，交由上层 ESA 主链路兜底。
	cfBudget := minDur(timeout, 8*time.Second)
	cfCtx, cfCancel := context.WithTimeout(ctx, cfBudget)
	defer cfCancel()

	lastDetail := ""
	// 1) ECH 默认开启：对所有候选 IP 逐个尝试；被服务端拒绝时用 RetryConfigList 对同 IP 重试一次。
	if echMode != ECHModeOff && len(echCfg) > 0 {
		for _, ip := range ips {
			if cfCtx.Err() != nil {
				break
			}
			curECH := echCfg
			for retry := 0; retry < 2; retry++ {
				cl := m.clientFor(ip, curECH, timeout)
				attCtx, cancel := context.WithTimeout(cfCtx, 5*time.Second)
				resp, raw, resConnIP, resDohOK, err := m.doPost(attCtx, cl, cfBase, path, body, headers, ip)
				cancel()
				if err != nil {
					lastDetail = err.Error()
					var rej *tls.ECHRejectionError
					if retry == 0 && errors.As(err, &rej) && len(rej.RetryConfigList) > 0 {
						curECH = rej.RetryConfigList
						m.mu.Lock()
						m.cachedECH = curECH
						m.mu.Unlock()
						continue
					}
					break
				}
				if resp.StatusCode >= 500 {
					lastDetail = fmt.Sprintf("CF HTTP %d", resp.StatusCode)
					break
				}
				echOK := resp.TLS != nil && resp.TLS.ECHAccepted
				label := "Cloudflare"
				mode := "cf-tls"
				if echOK {
					mode = "cf-ech"
				}
				m.mu.Lock()
				m.setStatusLocked(RouteStatus{
					UploadMode:  mode,
					UploadLabel: label,
					UploadIP:    ip,
				})
				m.mu.Unlock()
				return &UploadResult{
					Status: resp.StatusCode, Header: resp.Header, Body: raw, RouteLabel: label,
					TLS: resp.TLS, RemoteHost: reqHostOf(resp), ConnIP: resConnIP, DohVerified: resDohOK,
				}, true
			}
		}
	}
	if echMode == ECHModeRequire {
		// require 模式绝不上发明文 SNI 的 ClientHello，直接回 ESA。
		// 注意必须放在 ECH 循环块外面：DoH 挂掉拿不到 echCfg 时同样严禁回落普通 TLS。
		m.mu.Lock()
		m.setStatusLocked(RouteStatus{
			UploadMode:   "esa",
			UploadLabel:  "ESA",
			UploadDetail: truncateStr(lastDetail, 160),
		})
		m.mu.Unlock()
		m.invalidatePoolSoon()
		return nil, false
	}

	// 2) ECH 关闭或 auto 模式 ECH 不可用：对所有候选 IP 逐个尝试普通 TLS + 原 SNI。
	for _, ip := range ips {
		if cfCtx.Err() != nil {
			break
		}
		cl := m.clientFor(ip, nil, timeout)
		attCtx, cancel := context.WithTimeout(cfCtx, 5*time.Second)
		resp, raw, resConnIP, resDohOK, err := m.doPost(attCtx, cl, cfBase, path, body, headers, ip)
		cancel()
		if err != nil {
			lastDetail = err.Error()
			continue
		}
		if resp.StatusCode >= 500 {
			lastDetail = fmt.Sprintf("CF HTTP %d", resp.StatusCode)
			continue
		}
		label := "Cloudflare"
		m.mu.Lock()
		m.setStatusLocked(RouteStatus{
			UploadMode:  "cf-tls",
			UploadLabel: label,
			UploadIP:    ip,
		})
		m.mu.Unlock()
		return &UploadResult{
			Status: resp.StatusCode, Header: resp.Header, Body: raw, RouteLabel: label,
			TLS: resp.TLS, RemoteHost: reqHostOf(resp), ConnIP: resConnIP, DohVerified: resDohOK,
		}, true
	}

	m.mu.Lock()
	m.setStatusLocked(RouteStatus{
		UploadMode:   "esa",
		UploadLabel:  "ESA",
		UploadDetail: truncateStr(lastDetail, 160),
	})
	m.mu.Unlock()
	m.invalidatePoolSoon()
	return nil, false
}

// invalidatePoolSoon 作废已失效的候选池（不再绕过失败冷却）：
// 清空候选/ECH 缓存并记录全失败时刻，下次 ensureState 必须等 failRefreshCooldown（>=30s + 抖动）
// 才能重新 DoH 查询与 TLS 探活，避免每帧重试都触发一轮握手风暴。
func (m *Manager) invalidatePoolSoon() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cachedIPs = nil
	m.dohIPs = nil
	m.cachedECH = nil
	m.resolvedAt = time.Time{}
	m.lastFailAll = time.Now()
	m.failStreak++
}

func (m *Manager) doPost(
	ctx context.Context, cl *http.Client, cfBase, path string,
	body []byte, headers map[string]string, expectIP string,
) (*http.Response, []byte, string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cfBase, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, "", false, errors.New("构造上传请求失败")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	connIP := ""
	traceCtx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				connIP, _, _ = net.SplitHostPort(info.Conn.RemoteAddr().String())
			}
		},
	})
	req = req.WithContext(traceCtx)
	resp, err := cl.Do(req)
	if err != nil {
		// 剥离 *url.Error，避免把完整 CF URL 写进 RouteStatus.UploadDetail/心跳。
		return nil, nil, connIP, false, sanitizeClientErr(err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024+1))
	if readErr != nil {
		return nil, nil, connIP, false, readErr
	}
	// 真实 socket 对端 IP 同时命中“本次拨号目标”与“本机 DoH A 结果集”才算 DoH 验证通过。
	m.mu.Lock()
	inDoh := m.dohIPs[connIP]
	m.mu.Unlock()
	dohOK := connIP != "" && connIP == expectIP && inDoh
	return resp, raw, connIP, dohOK, nil
}

// MarkESA 记录本次上传最终落在 ESA（不改变 ESA/CF 的下次优先选择）。
func (m *Manager) MarkESA() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.cfg.Enabled || m.cfStatus.UploadMode == "disabled" {
		return
	}
	if m.cfStatus.UploadMode == "esa" && m.cfStatus.UploadDetail != "" {
		return // 保留回退原因
	}
	m.setStatusLocked(RouteStatus{
		UploadMode:  "esa",
		UploadLabel: "ESA",
	})
}

// DohResolveA 通过配置的 DoH 地址解析指定域名的 IPv4 列表（供主链路域名解析复用）。
func (m *Manager) DohResolveA(ctx context.Context, host string) ([]string, error) {
	resp, err := m.dohQuery(ctx, host, 1)
	if err != nil {
		return nil, err
	}
	ips := make([]string, 0, len(resp.Answer))
	for _, ans := range resp.Answer {
		if ans.Type == 1 {
			ips = append(ips, strings.TrimSpace(ans.Data))
		}
	}
	ips = filterIPv4(ips)
	if len(ips) == 0 {
		return nil, fmt.Errorf("DoH 未返回 %s 的 A 记录", host)
	}
	return ips, nil
}

func reqHostOf(resp *http.Response) string {
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		return resp.Request.URL.Hostname()
	}
	return ""
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
