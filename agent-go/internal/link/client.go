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
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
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
	Status int
	Header http.Header
	Body   []byte
	RTT    time.Duration
}

// Client 带线路轮换的 HTTP 管道；只对连接层失败轮换，不对状态码轮换。
type Client struct {
	mu           sync.Mutex
	baseURLs     []string
	baseIndex    int
	token        string
	agentVersion string
	http         *http.Client
}

// NewClient 构建客户端。传输层：连接超时，默认严格校验系统 CA；支持
// OBS_TLS_INSECURE 与 OBS_CA_BUNDLE 现场自签证书逃生口（link.py:332-352）。
func NewClient(baseURLs []string, token, agentVersion string) *Client {
	return &Client{
		baseURLs:     append([]string(nil), baseURLs...),
		token:        token,
		agentVersion: agentVersion,
		http: &http.Client{
			Transport: &http.Transport{
				DialContext:         (&net.Dialer{Timeout: ConnectTimeS, KeepAlive: 30 * time.Second}).DialContext,
				TLSClientConfig:     tlsConfigFromEnv(),
				TLSHandshakeTimeout: ConnectTimeS,
				// 等待响应头独立于连接超时：/link 长轮询服务端 hold 最长 20s，
				// 不能跟着 ConnectTimeS(6s) 提前掐断。总体仍受 Request timeout 约束。
				ResponseHeaderTimeout: HTTPTimeoutS,
				MaxIdleConnsPerHost:   4,
				IdleConnTimeout:       90 * time.Second,
			},
		},
	}
}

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
		return &Response{Status: resp.StatusCode, Header: resp.Header, Body: raw, RTT: time.Since(started)}, nil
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
	resp, err := c.Request(ctx, http.MethodPost, path, data, FrameTimeoutS, headers)
	if err != nil {
		return err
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
