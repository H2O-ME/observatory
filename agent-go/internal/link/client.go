// 协议端点、超时与响应类型（link.py:69-95）。
package link

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/netroute"
)

// 协议端点与超时。
const (
	DeviceTokenHeader = "X-Device-Token"
	LinkPath          = "/api/v1/agent/link"
	FramePath         = "/api/v1/agent/frames"
	EnrollPath        = "/api/v1/agent/enroll"
	WSPath            = "/api/v1/agent/link"

	HTTPHoldS     = 20 * time.Second // 服务端 hold 上限
	HTTPTimeoutS  = 30 * time.Second // 客户端超时 ≥ hold+10s（规格 §5.3）
	FrameTimeoutS = 30 * time.Second // 单帧上传超时
	EnrollTimeS   = 30 * time.Second
	ConnectTimeS  = 6 * time.Second
	WSOpenTimeS   = 6 * time.Second
	WSMaxMessageB = 16 * 1024 * 1024
)

// EnrollCodeField 部署准入密钥字段名；未配置密钥时绝不发送（link.py:855）。
const EnrollCodeField = "code"

// Response 一次 HTTP 往返的结果（状态码 + 响应头 + 已读体）。
type Response struct {
	Status     int
	Header     http.Header
	Body       []byte
	RTT        time.Duration
	remoteIP   string
	remoteHost string
	TLSState   *tls.ConnectionState
}

// Client 带线路轮换的 HTTP 管道；只对连接层失败轮换，不对状态码轮换。
type Client struct {
	mu           sync.Mutex
	baseURLs     []string
	baseIndex    int
	token        string
	agentVersion string
	http         *http.Client
	uploader     *netroute.Manager // 截图/时间线等非低延迟帧上传分流（nil=仅主链路 ESA）
	dohResolver  *netroute.Manager // 主链路域名的 DoH 解析器（复用远程下发 DoH 地址）
	dohMu        sync.Mutex
	dohCache     map[string]dohCacheEntry
	dohFailAt    map[string]time.Time
	// connMu 记录真实建立的每条 TCP 连接对端 IP 与是否来自 DoH 结果集（按 localAddr 索引）。
	connMu   sync.Mutex
	connInfo map[string]mainConnFact
	wsHost   string
	// edgeMap 服务端下发的 host → 服务商徽标映射（未配置 host 一律返回空徽标）。
	edgeMu  sync.Mutex
	edgeMap map[string]string

	lastUploadEdgeMu sync.Mutex
	lastUploadEdge   string
	lastUploadDoh    bool
	lastUploadECH    bool
	lastUploadValid  bool
}

type mainConnFact struct {
	remoteIP string
	host     string
	doh      bool
	ech      bool
	isHTTP   bool
}

// SetEdgeMap 下发边缘映射：键为小写 host（不含端口），值如 ESA / Cloudflare。
func (c *Client) SetEdgeMap(mapping map[string]string) {
	copied := make(map[string]string, len(mapping))
	for k, v := range mapping {
		v = strings.TrimSpace(v)
		if v == "ESA" || v == "Cloudflare" {
			copied[strings.ToLower(strings.TrimSpace(k))] = v
		}
	}
	c.edgeMu.Lock()
	c.edgeMap = copied
	c.edgeMu.Unlock()
}

func (c *Client) edgeForHost(host string) string {
	c.edgeMu.Lock()
	defer c.edgeMu.Unlock()
	return c.edgeMap[strings.ToLower(strings.TrimSpace(host))]
}

func (c *Client) recordConn(conn net.Conn, doh bool) {
	if conn == nil || conn.LocalAddr() == nil || conn.RemoteAddr() == nil {
		return
	}
	host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
	if err != nil {
		return
	}
	c.connMu.Lock()
	if c.connInfo == nil {
		c.connInfo = map[string]mainConnFact{}
	}
	c.connInfo[conn.LocalAddr().String()] = mainConnFact{remoteIP: host, doh: doh}
	c.connMu.Unlock()
}

type dohCacheEntry struct {
	ips []string
	at  time.Time
}

// SetDohResolver 设置主链路 DoH 解析器（与截图分流共用服务端下发的 DoH 地址）。
func (c *Client) SetDohResolver(r *netroute.Manager) {
	c.dohMu.Lock()
	c.dohResolver = r
	c.dohCache = nil
	c.dohMu.Unlock()
}

// ResolveDohA 用服务端下发的 DoH 地址解析指定域名 A 记录（60s 缓存，失败回系统 DNS）。
func (c *Client) ResolveDohA(ctx context.Context, host string) ([]string, bool) {
	// IP 字面量无需 DNS 解析，直接返回 false 走原地址，避免 DoH 查询 127.0.0.1 卡死拨号。
	if net.ParseIP(host) != nil {
		return nil, false
	}
	c.dohMu.Lock()
	r := c.dohResolver
	if r != nil {
		if ent, ok := c.dohCache[host]; ok && time.Since(ent.at) < 60*time.Second {
			ips := append([]string(nil), ent.ips...)
			c.dohMu.Unlock()
			return ips, true
		}
		if c.dohFailAt != nil && time.Since(c.dohFailAt[host]) < 30*time.Second {
			c.dohMu.Unlock()
			return nil, false // 负缓存：DoH 刚失败过，30s 内直接回系统 DNS，不反复拖慢拨号
		}
	}
	c.dohMu.Unlock()
	if r == nil {
		return nil, false
	}
	qctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	ips, err := r.DohResolveA(qctx, host)
	cancel()
	if err != nil || len(ips) == 0 {
		c.dohMu.Lock()
		if c.dohFailAt == nil {
			c.dohFailAt = map[string]time.Time{}
		}
		c.dohFailAt[host] = time.Now()
		c.dohMu.Unlock()
		return nil, false
	}
	c.dohMu.Lock()
	if c.dohCache == nil {
		c.dohCache = map[string]dohCacheEntry{}
	}
	c.dohCache[host] = dohCacheEntry{ips: ips, at: time.Now()}
	c.dohMu.Unlock()
	return ips, true
}

// dialMainTCP 主链路 TCP 拨号：优先 DoH 解析出的 A 记录直连，失败回系统 DNS 解析（TLS SNI 仍由 URL host 决定）。
func (c *Client) dialMainTCP(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, ok := c.ResolveDohA(ctx, host)
	if ok {
		d := &net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}
		for _, ip := range ips[:min(3, len(ips))] {
			conn, derr := d.DialContext(ctx, network, net.JoinHostPort(ip, port))
			if derr == nil {
				c.recordConn(conn, true) // 对端 IP 来自本机 DoH 结果集
				return conn, nil
			}
		}
	}
	d := &net.Dialer{Timeout: ConnectTimeS, KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, network, addr)
	if err == nil {
		c.recordConn(conn, false) // 回退系统 DNS 建立
	}
	return conn, err
}

// SetFrameUploader 挂载/替换帧上传分流器（配置热更新时由 app 层调用）。
func (c *Client) SetFrameUploader(u *netroute.Manager) {
	c.mu.Lock()
	c.uploader = u
	c.mu.Unlock()
}

// uploaderForCurrentBases 仅当 CF 上传域名在当前生效的 base_urls 列表里时才返回分流器。
func (c *Client) uploaderForCurrentBases() *netroute.Manager {
	c.mu.Lock()
	up := c.uploader
	urls := append([]string(nil), c.baseURLs...)
	c.mu.Unlock()
	if up == nil {
		return nil
	}
	cfHost := up.CFHost()
	if cfHost == "" {
		return nil
	}
	for _, b := range urls {
		if strings.EqualFold(mainHostOfBase(b), cfHost) {
			return up
		}
	}
	return nil
}

// MainRouteFacts 主链路当前真实连接的路由徽标证据：
//   - edge 来自服务端下发 edge_map（未知域名返回空，不猜后缀）；
//   - doh 只有当前活动 socket 的对端 IP 确实来自本机 DoH 结果集时才为 true；
//   - ech 只有当前活动 TLS 握手 ECHAccepted 为 true 时才为 true。
type MainRouteFacts struct {
	Edge string
	Doh  bool
	ECH  bool
}

// MainRouteFactsOf 返回当前活动载体对应的真实连接事实（carrier 来自 Link.Carrier()）。
func (c *Client) MainRouteFactsOf(carrier string) MainRouteFacts {
	facts := MainRouteFacts{}
	c.connMu.Lock()
	f, ok := c.connInfo["__active_main"]
	c.connMu.Unlock()
	if carrier == "ws" {
		// WS 只记录当前活动那条 WS socket；旧 WS 断开即清除，绝不拿别的连接冒充。
		if ok {
			facts.Doh = f.doh
			facts.ECH = f.ech
		}
		facts.Edge = c.wsActiveEdge()
		return facts
	}
	if ok && carrier != "ws" {
		// HTTP 轮询：只取最近一次主链路 HTTP 响应所用连接的真实事实。
		if f.isHTTP {
			facts.Doh = f.doh
			facts.ECH = f.ech
			facts.Edge = f.hostEdge(c)
			return facts
		}
	}
	return facts
}

func (f mainConnFact) hostEdge(c *Client) string {
	return c.edgeForHost(f.host)
}

func (c *Client) setWSHost(host string) {
	c.connMu.Lock()
	c.wsHost = host
	c.connMu.Unlock()
}

func (c *Client) wsActiveEdge() string {
	c.connMu.Lock()
	h := c.wsHost
	c.connMu.Unlock()
	return c.edgeForHost(h)
}

// SetWSActiveConn 在 WS 连上时登记当前这条 socket 的真实事实；断开传 nil 清除。
func (c *Client) SetWSActiveConn(conn net.Conn, host string) {
	c.connMu.Lock()
	if c.connInfo == nil {
		c.connInfo = map[string]mainConnFact{}
	}
	if conn == nil {
		delete(c.connInfo, "__active_main")
		c.wsHost = ""
		c.connMu.Unlock()
		return
	}
	c.wsHost = host
	c.connMu.Unlock()

	fact := mainConnFact{host: host, isHTTP: false}
	if tcp, ok := conn.(*net.TCPConn); ok {
		// 裸 TCP 直连（WS 握手前的 socket 由 gorilla 内部创建时，用底层 net.Conn 类型断言）
		_ = tcp
	}
	// 提取底层 TCP（gorilla websocket 的 UnderlyingConn() 返回 *net.TCPConn 或 *tls.Conn）
	raw := underlyingTCPConn(conn)
	if raw != nil && raw.RemoteAddr() != nil {
		rip, _, err := net.SplitHostPort(raw.RemoteAddr().String())
		if err == nil {
			fact.doh = c.ipInDohForHost(host, rip)
		}
		if tc, ok := raw.(*tls.Conn); ok {
			st := tc.ConnectionState()
			fact.ech = st.ECHAccepted
		}
	}
	c.connMu.Lock()
	c.connInfo["__active_main"] = fact
	c.connMu.Unlock()
}

func (c *Client) recordHTTPConnFact(conn net.Conn, host string, tlsState *tls.ConnectionState) {
	fact := mainConnFact{host: host, isHTTP: true}
	if tlsState != nil {
		fact.ech = tlsState.ECHAccepted
	}
	raw := underlyingTCPConn(conn)
	if raw != nil && raw.RemoteAddr() != nil {
		if rip, _, err := net.SplitHostPort(raw.RemoteAddr().String()); err == nil {
			c.dohMu.Lock()
			for h, ent := range c.dohCache {
				if !strings.EqualFold(h, host) {
					continue
				}
				for _, ip := range ent.ips {
					if ip == rip {
						fact.doh = true
					}
				}
			}
			c.dohMu.Unlock()
		}
	}
	c.connMu.Lock()
	if c.connInfo == nil {
		c.connInfo = map[string]mainConnFact{}
	}
	c.connInfo["__active_main"] = fact
	c.connMu.Unlock()
}

func underlyingTCPConn(conn net.Conn) net.Conn {
	for i := 0; i < 4 && conn != nil; i++ {
		switch c := conn.(type) {
		case *tls.Conn:
			return c
		case interface{ UnderlyingConn() net.Conn }:
			next := c.UnderlyingConn()
			if next == conn {
				return conn
			}
			conn = next
		default:
			return conn
		}
	}
	return conn
}

func (c *Client) recordUploadEvidence(host string, echAccepted, dohUsed bool) {
	edge := c.edgeForHost(host)
	c.lastUploadEdgeMu.Lock()
	c.lastUploadEdge = edge
	c.lastUploadDoh = edge != "" && dohUsed
	c.lastUploadECH = edge != "" && echAccepted
	c.lastUploadValid = edge != ""
	c.lastUploadEdgeMu.Unlock()
}

func (c *Client) ipInDohForHost(host, ip string) bool {
	c.dohMu.Lock()
	defer c.dohMu.Unlock()
	for h, ent := range c.dohCache {
		if !strings.EqualFold(h, host) {
			continue
		}
		for _, known := range ent.ips {
			if known == ip {
				return true
			}
		}
	}
	return false
}

func (c *Client) LastUploadFacts() (edge string, doh, ech, valid bool) {
	c.lastUploadEdgeMu.Lock()
	defer c.lastUploadEdgeMu.Unlock()
	return c.lastUploadEdge, c.lastUploadDoh, c.lastUploadECH, c.lastUploadValid
}

func mainHostOfBase(base string) string {
	u, err := url.Parse(base)
	if err != nil || u == nil {
		return ""
	}
	return u.Hostname()
}

// NewClient 构建客户端。传输层：连接超时，默认严格校验系统 CA；支持
// OBS_TLS_INSECURE 与 OBS_CA_BUNDLE 现场自签证书逃生口（link.py:332-352）。
func NewClient(baseURLs []string, token, agentVersion string) *Client {
	c := &Client{
		baseURLs:     append([]string(nil), baseURLs...),
		token:        token,
		agentVersion: agentVersion,
	}
	c.http = &http.Client{
		Transport: &http.Transport{
			DialContext:         c.dialMainTCP,
			TLSClientConfig:     tlsConfigFromEnv(),
			TLSHandshakeTimeout: ConnectTimeS,
			// 等待响应头独立于连接超时：/link 长轮询服务端 hold 最长 20s，
			// 不能跟着 ConnectTimeS(6s) 提前掐断。总体仍受 Request timeout 约束。
			ResponseHeaderTimeout: HTTPTimeoutS,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       90 * time.Second,
		},
	}
	return c
}

// TLSConfigFromEnv 导出给分流通道复用同一套证书校验配置。
func TLSConfigFromEnv() *tls.Config { return tlsConfigFromEnv() }

// tlsConfigFromEnv 返回 HTTP Transport 与 WS Dialer 共用的 TLS 配置；无环境
// 变量时返回 nil 使用 Go 默认严格校验。自定义 CA 读失败时回退系统 CA 池。
func tlsConfigFromEnv() *tls.Config {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OBS_TLS_INSECURE"))) {
	case "1", "true", "yes":
		return &tls.Config{InsecureSkipVerify: true} //nosec G402 -- 用户显式配置的现场逃生口
	}
	bundle := strings.TrimSpace(os.Getenv("OBS_CA_BUNDLE"))
	if bundle == "" {
		return nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pemData, err := os.ReadFile(bundle)
	if err != nil {
		log.Printf("OBS_CA_BUNDLE 读取失败（%s: %v），回退到系统 CA", bundle, err)
		return &tls.Config{RootCAs: pool}
	}
	if !pool.AppendCertsFromPEM(pemData) {
		log.Printf("OBS_CA_BUNDLE 不含有效 PEM 证书（%s），回退到系统 CA", bundle)
	}
	return &tls.Config{RootCAs: pool}
}

// SetToken / SetBaseURLs 重认证与 welcome 更新（AuthCoordinator/welcome 回调）。
func (c *Client) SetToken(token string) {
	c.mu.Lock()
	c.token = token
	c.mu.Unlock()
}

func (c *Client) SetBaseURLs(urls []string) {
	c.mu.Lock()
	c.baseURLs = append([]string(nil), urls...)
	if c.baseIndex >= len(urls) {
		c.baseIndex = 0
	}
	c.mu.Unlock()
}

func (c *Client) BaseURLs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.baseURLs...)
}

func (c *Client) Token() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

// rotateBase 连接层失败后换下一条线路（401/410 不轮换）。
// 与 SetBaseURLs/currentBase 共用 c.mu：线路轮换会在链路循环、HTTP 请求、
// 帧上传、Go 包下载与 reauth 等 goroutine 上并发发生。
func (c *Client) rotateBase() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.baseURLs) > 1 {
		c.baseIndex = (c.baseIndex + 1) % len(c.baseURLs)
	}
}

func (c *Client) currentBase() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.baseURLs) == 0 {
		return ""
	}
	if c.baseIndex < 0 || c.baseIndex >= len(c.baseURLs) {
		c.baseIndex = 0
	}
	return c.baseURLs[c.baseIndex]
}

// preferBase 并发连线路胜出后把首选线路切到成功的那条（0.3.43）。
func (c *Client) preferBase(base string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for index, item := range c.baseURLs {
		if item == base {
			c.baseIndex = index
			return
		}
	}
}

// Headers 协议请求头（link.py:1718-1727）。
func (c *Client) Headers(extra map[string]string) map[string]string {
	h := map[string]string{
		"Accept":     "application/json",
		"User-Agent": fmt.Sprintf("ObservatoryAgent/%s", orZero(c.agentVersion)),
	}
	if t := c.Token(); t != "" {
		h[DeviceTokenHeader] = t
	}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func orZero(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

// Request 带线路轮换的请求；连接层错误换线路重试，全部不可达 → Unavailable。
func (c *Client) Request(ctx context.Context, method, path string, body []byte, timeout time.Duration, extraHeaders map[string]string) (*Response, error) {
	if len(c.BaseURLs()) == 0 {
		return nil, Unavailable("没有配置服务器线路")
	}
	headers := c.Headers(extraHeaders)
	var lastErr error
	for range max(1, len(c.BaseURLs())) {
		base := c.currentBase()
		req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
		if err != nil {
			return nil, Unavailable("构造请求失败: %v", err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if len(body) > 0 && req.Header.Get("Content-Type") == "" {
			// FastAPI 的 Body(...) 依赖 Content-Type 解析 JSON；Python 端由
			// requests 自动补，Go 这里必须显式设置。
			req.Header.Set("Content-Type", "application/json")
		}
		client := *c.http
		if timeout > 0 {
			client.Timeout = timeout
		}
		var gotConn net.Conn
		traceCtx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { gotConn = info.Conn },
		})
		req = req.WithContext(traceCtx)
		started := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, Unavailable("请求被取消: %v", ctx.Err())
			}
			lastErr = err
			c.rotateBase()
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, WSMaxMessageB+1))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			c.rotateBase()
			continue
		}
		if len(raw) > WSMaxMessageB {
			// 绝不静默截断：截断的 JSON 会让同一批下行永久解析失败、卡死游标。
			lastErr = fmt.Errorf("服务端响应超过 %d 字节上限", WSMaxMessageB)
			c.rotateBase()
			continue
		}
		// 记录主链路本次真实响应所用连接的 DoH/ECH 证据（对端 IP 精确匹配该 host 的 DoH 结果）。
		remoteIP := ""
		if gotConn != nil && gotConn.RemoteAddr() != nil {
			remoteIP, _, _ = net.SplitHostPort(gotConn.RemoteAddr().String())
		}
		c.recordHTTPConnFact(gotConn, mainHostOfBase(base), resp.TLS)
		return &Response{
			Status: resp.StatusCode, Header: resp.Header, Body: raw, RTT: time.Since(started),
			remoteIP: remoteIP, remoteHost: mainHostOfBase(base), TLSState: resp.TLS,
		}, nil
	}
	return nil, Unavailable("%s %s 全部线路不可达: %v", method, path, lastErr)
}

// UploadFrame 上传一帧 JPEG 到 POST /api/v1/agent/frames（link.py:1481-1500 语义）。
// device_ts_ms 是设备采集时刻；frameID 作为 X-Frame-Id 幂等键；sessionID 可选
// （缺省 0 保持旧调用兼容），对应服务端 Frame.session 归属。
func (c *Client) UploadFrame(ctx context.Context, data []byte, deviceTSMS int64, kind, frameID string, sessionID ...int) error {
	if len(data) == 0 {
		return &Error{Kind: KindBadRequest, Msg: "帧载荷为空", MsgIDs: []string{frameID}}
	}
	if kind == "" {
		kind = "screen"
	}
	sid := 0
	if len(sessionID) > 0 && sessionID[0] > 0 {
		sid = sessionID[0]
	}
	query := url.Values{}
	query.Set("device_ts_ms", strconv.FormatInt(deviceTSMS, 10))
	query.Set("session_id", strconv.Itoa(sid))
	query.Set("kind", kind)
	path := FramePath + "?" + query.Encode()
	headers := map[string]string{
		"Content-Type": "image/jpeg",
		"X-Frame-Id":   frameID,
	}
	// 非低延迟截图/时间线帧：优先走 CF（DoH + ECH 优选线路），连不上再回退 ESA 主链路。
	// 实时控制帧不走这里（SendControlFrame 只走主 WS），主链路请求也不走这里。
	// 只有 CF 域名本身也在服务端下发的 base_urls 里，才启用 CF 分流：
	// 自建/测试服务器 base_urls 是 127.0.0.1 或自有域名时绝不把帧发给公网 CF，
	// 避免边缘返回 401 误触发主链路 Reauth 风暴。
	up := c.uploaderForCurrentBases()
	if up != nil {
		if res, handled := up.UploadFrameCF(ctx, path, data, c.Headers(headers)); handled && res != nil {
			// CF 返回 401/403 不触发主链路重认证，统一回主链路 ESA 用权威通道验证 token。
			if res.Status != http.StatusUnauthorized && res.Status != http.StatusForbidden {
				echOK := res.TLS != nil && res.TLS.ECHAccepted
				if res.Status >= 200 && res.Status < 300 {
					c.recordUploadEvidence(res.RemoteHost, echOK, res.DohVerified && res.ConnIP != "")
				}
				return RaiseForStatus(&Response{Status: res.Status, Header: res.Header, Body: res.Body}, []string{frameID}, "frames")
			}
		}
	}
	// ESA 主链路兜底：复用 c.Request，在请求内部用 httptrace 记录真实 socket 的对端 IP 与 TLS 状态。
	resp, err := c.Request(ctx, http.MethodPost, path, data, FrameTimeoutS, headers)
	if err != nil {
		return err
	}
	if resp.Status >= 200 && resp.Status < 300 && resp.remoteIP != "" {
		dohOK := c.ipInDohForHost(resp.remoteHost, resp.remoteIP)
		echOK := resp.TLSState != nil && resp.TLSState.ECHAccepted
		c.recordUploadEvidence(resp.remoteHost, echOK, dohOK)
	}
	return RaiseForStatus(resp, []string{frameID}, "frames")
}

// RaiseForStatus HTTP 状态码 → 链路错误（规格 §5.5 映射，link.py:1733-1760）。
func RaiseForStatus(resp *Response, msgIDs []string, what string) error {
	status := resp.Status
	if status >= 200 && status < 300 {
		return nil
	}
	detail := string(resp.Body)
	if len(detail) > 200 {
		detail = detail[:200]
	}
	switch {
	case status == 401 || status == 403:
		return AuthError("%s 鉴权失败 HTTP %d: %s", what, status, detail)
	case status == 410:
		return GoneError("%s 设备已卸载 HTTP 410: %s", what, detail)
	case status == 422:
		return BadRequest(msgIDs, "%s 请求非法 HTTP 422: %s", what, detail)
	case status == 429:
		return RateLimited(retryAfterS(resp.Header), "%s 被限流 HTTP 429: %s", what, detail)
	case status >= 500:
		return Unavailable("%s 服务端错误 HTTP %d: %s", what, status, detail)
	default:
		return BadRequest(msgIDs, "%s 请求失败 HTTP %d: %s", what, status, detail)
	}
}

// retryAfterS 解析 Retry-After；缺省/非法 5s，钳 0..60（link.py:1773-1781）。
func retryAfterS(h http.Header) float64 {
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 5
	}
	secs, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(secs) || math.IsInf(secs, 0) {
		return 5
	}
	if secs < 0 {
		return 0
	}
	if secs > 60 {
		return 60
	}
	return secs
}
