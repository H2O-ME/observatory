// Observatory DSS in-school push agent (relay-agent).
//
// Runs on an in-school Windows host. Speaks to DSS LAN REST (172.16.3.2) and pulls
// LAN RTSP over TCP with a pure-Go client, pushing raw H.264 Annex-B and raw audio
// over persistent outbound WSS lanes to the Observatory server. All muxing and
// encoding happens server-side; accounts come from cloud config (never on disk).
package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxStreamChunk       = 256 * 1024
	defaultRTSPHost      = "172.16.3.2:9100"
	tokenMinTTLMargin    = 120 * time.Second
	loginMinInterval     = 10 * time.Second
	loginFailBackoff     = 30 * time.Second
	restartDedupWindow   = 8 * time.Second
	ownerMaxRetries      = 1 // owner 已知时最多 1 次重试（共最多 2 次）
	unknownOwnerMaxAccts = 3 // owner 未知时最多顺序尝试 3 个账号
	accountFailCooldown  = 60 * time.Second
	startVideoBackoffMin = 400 * time.Millisecond
	startVideoBackoffJit = 300 * time.Millisecond
)

// ldflags -X main.version=... overrides this at build time.
var version = "dev"

type accountCfg struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Label    string `json:"label"`
}

type config struct {
	RelayURL       string       `json:"relay_url"`        // wss://control.tianhw.top/api/v1/dss-relay/ingest
	RelayToken     string       `json:"relay_token"`      // shared secret for ingest WS and cloud config (never logged)
	CloudConfigURL string       `json:"cloud_config_url"` // https://control.tianhw.top/api/v1/dss-relay/config
	BaseURL        string       `json:"base_url"`         // https://172.16.3.2 (LAN IP)
	Accounts       []accountCfg `json:"accounts"`
	Lanes          int          `json:"lanes"` // number of persistent WSS lanes (default 4, max 8)
}

type cloudConfig struct {
	RelayURL   string       `json:"relay_url"`
	BaseURL    string       `json:"base_url"`
	Accounts   []accountCfg `json:"accounts"`
	Lanes      int          `json:"lanes"`
	TTLSeconds int          `json:"ttl_seconds"`
}

func loadConfigFrom(path string) (*config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	if err := normalizeConfig(&c); err != nil {
		return nil, err
	}
	return &c, nil
}

func deriveCloudConfigURL(relayURL string) string {
	u, err := url.Parse(relayURL)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := "https"
	if u.Scheme == "ws" {
		scheme = "http"
	}
	return scheme + "://" + u.Host + "/api/v1/dss-relay/config"
}

func normalizeConfig(c *config) error {
	if c.RelayURL != "" {
		u, err := url.Parse(c.RelayURL)
		if err != nil || u.Scheme != "wss" || u.Hostname() == "" {
			return fmt.Errorf("relay_url must be valid wss:// URL")
		}
	}
	if c.BaseURL == "" {
		c.BaseURL = "https://172.16.3.2"
	}
	if c.Lanes <= 0 {
		c.Lanes = 4
	}
	if c.Lanes > 8 {
		c.Lanes = 8
	}
	if c.CloudConfigURL == "" {
		c.CloudConfigURL = deriveCloudConfigURL(c.RelayURL)
	}
	return nil
}

func resolveConfigPath() (string, string) {
	dir, _ := os.Executable()
	baseDir := filepath.Dir(dir)
	if envPath := os.Getenv("RELAY_CONFIG"); envPath != "" {
		return envPath, filepath.Dir(envPath)
	}
	return filepath.Join(baseDir, "relay-config.json"), baseDir
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// loadConfigFromEnv builds config purely from environment variables (managed mode).
func loadConfigFromEnv() *config {
	c := &config{
		RelayURL:       strings.TrimSpace(os.Getenv("OBS_RELAY_URL")),
		RelayToken:     os.Getenv("OBS_RELAY_TOKEN"),
		CloudConfigURL: strings.TrimSpace(os.Getenv("OBS_RELAY_CLOUD_CONFIG_URL")),
		BaseURL:        envOr("OBS_DSS_BASE_URL", "https://172.16.3.2"),
	}
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("OBS_RELAY_LANES"))); err == nil {
		c.Lanes = v
	}
	if u := strings.TrimSpace(os.Getenv("OBS_DSS_USERNAME")); u != "" {
		c.Accounts = append(c.Accounts, accountCfg{
			Username: u, Password: os.Getenv("OBS_DSS_PASSWORD"), Label: strings.TrimSpace(os.Getenv("OBS_DSS_LABEL")),
		})
	}
	_ = normalizeConfig(c)
	return c
}

// loadConfig prefers environment variables; falls back to legacy relay-config.json
// only when OBS_RELAY_URL is absent (manual debugging), then applies env overrides.
func loadConfig() (*config, string, error) {
	path, _ := resolveConfigPath()
	if os.Getenv("OBS_RELAY_URL") != "" {
		c := loadConfigFromEnv()
		return c, "env", nil
	}
	c, err := loadConfigFrom(path)
	if err != nil {
		return nil, path, err
	}
	if v := strings.TrimSpace(os.Getenv("OBS_RELAY_CLOUD_CONFIG_URL")); v != "" {
		c.CloudConfigURL = v
	}
	if v := strings.TrimSpace(os.Getenv("OBS_DSS_BASE_URL")); v != "" {
		c.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("OBS_RELAY_TOKEN")); v != "" {
		c.RelayToken = v
	}
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("OBS_RELAY_LANES"))); err == nil && v > 0 {
		c.Lanes = v
	}
	if err := normalizeConfig(c); err != nil {
		return nil, path, err
	}
	return c, path, nil
}

// ---- DSS REST client (LAN, keep-alive HTTP transport) ----

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func dssSignature(user, pass, rk, realm string) string {
	m1 := md5hex(pass)
	m2 := md5hex(user + m1)
	m3 := md5hex(m2)
	m4 := md5hex(user + ":" + realm + ":" + m3)
	return md5hex(m4 + ":" + rk)
}

type dssClient struct {
	username string
	password string
	label    string
	base     string
	hc       *http.Client
	jar      http.CookieJar

	mu             sync.Mutex
	tok            string
	tokUntil       time.Time // guaranteed-valid deadline (expiry minus margin)
	lastLoginAt    time.Time
	loginFailUntil time.Time
	rtspHost       string // override for tests / custom LAN gateway; default 172.16.3.2:9100
}

func newDSSClient(base string, acct accountCfg, tr http.RoundTripper) *dssClient {
	jar, _ := cookiejar.New(nil)
	return &dssClient{
		username: acct.Username, password: acct.Password, label: acct.Label, base: strings.TrimRight(base, "/"),
		hc: &http.Client{Transport: tr, Jar: jar, Timeout: 8 * time.Second}, jar: jar,
		rtspHost: defaultRTSPHost,
	}
}

func (c *dssClient) doJSON(method, path string, body any, token string) (map[string]any, int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) ObservatoryRelay/1.0")
	if token != "" {
		req.Header.Set("X-Subject-Token", token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, resp.StatusCode, nil
}

func jsonCode(d map[string]any) float64 {
	switch v := d["code"].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case string:
		var f float64
		_, _ = fmt.Sscanf(v, "%f", &f)
		return f
	}
	return 0
}

func extractTokenPayload(d map[string]any) (tok string, durMin float64) {
	tok, _ = d["token"].(string)
	durMin = 30.0
	if data, ok := d["data"].(map[string]any); ok {
		if t, ok := data["token"].(string); ok && t != "" {
			tok = t
		}
		if v, ok := data["duration"].(float64); ok && v > 0 {
			durMin = v
		}
	}
	if v, ok := d["duration"].(float64); ok && v > 0 {
		durMin = v
	}
	return tok, durMin
}

func (c *dssClient) tokenTTL(durMin float64) time.Duration {
	d := time.Duration(durMin)*time.Minute - tokenMinTTLMargin
	if d < 60*time.Second {
		d = 60 * time.Second
	}
	return d
}

// refreshToken tries DSS POST /admin/API/accounts/updateToken (lightweight renewal
// without a full 5-step MD5 login). Caller holds c.mu and c.tok != "".
func (c *dssClient) refreshToken(tok string) (string, bool) {
	d, status, err := c.doJSON("POST", "/admin/API/accounts/updateToken", map[string]any{"token": tok}, tok)
	if err != nil || status != http.StatusOK {
		return "", false
	}
	data, _ := d["data"].(map[string]any)
	if jsonCode(d) != 1000 || data == nil {
		return "", false
	}
	newTok, _ := data["token"].(string)
	if newTok == "" {
		return "", false
	}
	durMin := 30.0
	if v, ok := data["duration"].(float64); ok && v > 0 {
		durMin = v
	}
	c.tok = newTok
	c.tokUntil = time.Now().Add(c.tokenTTL(durMin))
	return newTok, true
}

// fullLogin runs DSS challenge-response MD5 authorize. Caller holds c.mu.
// Enforces per-account min login interval (10s) and failure backoff (30s).
func (c *dssClient) fullLogin(force bool) (string, error) {
	now := time.Now()
	if now.Before(c.loginFailUntil) {
		return "", fmt.Errorf("dss login backoff active (%s remaining) for %s", time.Until(c.loginFailUntil).Round(time.Millisecond), c.username)
	}
	if !c.lastLoginAt.IsZero() && now.Sub(c.lastLoginAt) < loginMinInterval {
		// Concurrent 401s within 10s share the just-minted login token instead of
		// triggering another full authorize cycle.
		if c.tok != "" {
			return c.tok, nil
		}
		return "", fmt.Errorf("dss login min-interval active for %s", c.username)
	}

	c.lastLoginAt = now
	fail := func(err error) (string, error) {
		c.loginFailUntil = time.Now().Add(loginFailBackoff)
		return "", err
	}

	d, _, err := c.doJSON("POST", "/admin/API/accounts/authorize", map[string]any{
		"userName": c.username, "ipAddress": "", "clientType": "WINPC",
	}, "")
	if err != nil {
		return fail(fmt.Errorf("authorize challenge error: %w", err))
	}
	rk, _ := d["randomKey"].(string)
	if rk == "" {
		return fail(fmt.Errorf("no randomKey from DSS (code=%v)", d["code"]))
	}
	realm := "DSS"
	if r, ok := d["realm"].(string); ok && r != "" {
		realm = r
	}
	encType := "MD5"
	if et, ok := d["encryptType"].(string); ok && et != "" {
		encType = et
	}
	sig := dssSignature(c.username, c.password, rk, realm)
	d2, status, err := c.doJSON("POST", "/admin/API/accounts/authorize", map[string]any{
		"userName": c.username, "randomKey": rk, "mac": "28:11:A8:14:21:B6",
		"ipAddress": "", "signature": sig, "clientType": "WINPC", "encryptType": encType, "userType": "0",
	}, "")
	if err != nil {
		return fail(fmt.Errorf("authorize login error: %w", err))
	}
	tok, durMin := extractTokenPayload(d2)
	if tok == "" {
		return fail(fmt.Errorf("dss login failed status=%d code=%v desc=%v", status, d2["code"], d2["desc"]))
	}
	c.tok = tok
	c.tokUntil = time.Now().Add(c.tokenTTL(durMin))
	c.loginFailUntil = time.Time{}
	return tok, nil
}

func (c *dssClient) token(force bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if !force && c.tok != "" && now.Before(c.tokUntil) {
		return c.tok, nil
	}
	if force && c.tok != "" && !c.lastLoginAt.IsZero() && now.Sub(c.lastLoginAt) < loginMinInterval {
		// 401 storm dedup: share a token minted by a full login <10s ago.
		return c.tok, nil
	}
	// Prefer lightweight updateToken whenever we still hold an existing token.
	if c.tok != "" {
		if newTok, ok := c.refreshToken(c.tok); ok {
			return newTok, nil
		}
		c.tok = ""
	}
	return c.fullLogin(force)
}

func (c *dssClient) startVideo(cid string, streamTypeOpt ...int) (string, error) {
	if !validCID(cid) {
		return "", fmt.Errorf("invalid channelId")
	}
	st := 1
	if len(streamTypeOpt) > 0 && streamTypeOpt[0] > 0 {
		st = streamTypeOpt[0]
	}
	body := map[string]any{
		"clientType": "WINPC", "clientMac": "28:11:A8:14:21:B6", "clientPushId": "",
		"project": "PSDK", "method": "MTS.Video.StartVideo",
		"data": map[string]any{"channelId": cid, "streamType": st, "trackId": "", "dataType": 1},
	}
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := c.token(attempt > 0)
		if err != nil {
			// Never loop straight into another full login when token() failed.
			return "", fmt.Errorf("dss token unavailable: %w", err)
		}
		d, status, err := c.doJSON("POST", "/admin/API/MTS/Video/StartVideo?token="+url.QueryEscape(tok), body, tok)
		if err != nil {
			if attempt == 0 {
				continue
			}
			return "", fmt.Errorf("StartVideo network error: %w", err)
		}
		if status == http.StatusUnauthorized {
			continue // next attempt token(force=true), rate-limited inside token()
		}
		data, _ := d["data"].(map[string]any)
		uStr, _ := data["url"].(string)
		rtok, ok := data["token"]
		if code := jsonCode(d); code == 1000 && strings.HasPrefix(uStr, "rtsp://") && ok {
			u, err := url.Parse(uStr)
			if err == nil {
				// Pull LAN RTSP directly from LAN gateway (no cloudflared bridge).
				host := c.rtspHost
				if host == "" {
					host = defaultRTSPHost
				}
				u.Host = host
				q := u.Query()
				q.Set("token", fmt.Sprint(rtok))
				u.RawQuery = q.Encode()
				return u.String(), nil
			}
		}
		return "", fmt.Errorf("StartVideo failed: code=%v desc=%v", d["code"], d["desc"])
	}
	return "", fmt.Errorf("StartVideo unauthorized after 1 token retry")
}

func (c *dssClient) listChannels() []map[string]any {
	tok, err := c.token(false)
	if err != nil {
		log.Printf("listChannels token err for %s: %v", c.username, err)
		return nil
	}
	d, status, err := c.doJSON("GET", "/admin/API/tree/deviceOrg?channelTypes=1,2,3,4,5,6,7,8,10,11,12,14,15,33&sort=&orgCode=", nil, tok)
	if err != nil {
		log.Printf("listChannels tree err for %s: %v", c.username, err)
		return nil
	}
	data, _ := d["data"].(map[string]any)
	depts, _ := data["departments"].([]any)
	seen := map[string]bool{}
	var out []map[string]any
	devNames := map[string]string{}
	collect := func(chs []any, deptName string) {
		for _, chIt := range chs {
			ch, _ := chIt.(map[string]any)
			if ch == nil {
				continue
			}
			cid, _ := ch["id"].(string)
			parts := strings.Split(cid, "$")
			if len(parts) >= 3 && parts[1] == "1" && parts[2] == "0" && !seen[cid] {
				seen[cid] = true
				out = append(out, map[string]any{"id": cid, "name": ch["name"], "channelName": ch["channelName"], "dept": deptName})
				if len(parts[0]) >= 4 {
					devNames[parts[0]] = deptName
				}
			}
		}
	}
	var walk func(arr []any)
	walk = func(arr []any) {
		for _, it := range arr {
			m, _ := it.(map[string]any)
			if m == nil {
				continue
			}
			deptName, _ := m["name"].(string)
			if chs, ok := m["channel"].([]any); ok {
				collect(chs, deptName)
			}
			if children, ok := m["children"].([]any); ok {
				walk(children)
			}
		}
	}
	for _, it := range depts {
		m, _ := it.(map[string]any)
		if m == nil {
			continue
		}
		deptName, _ := m["name"].(string)
		if chs, ok := m["channel"].([]any); ok {
			collect(chs, deptName)
		}
	}
	walk(depts)
	if len(out) == 0 {
		log.Printf("listChannels %s empty tree (status=%d depts=%d code=%v)", c.username, status, len(depts), d["code"])
	}
	needNames := false
	for _, item := range out {
		nm := strings.TrimSpace(fmt.Sprint(item["channelName"]))
		if nm == "" || nm == "<nil>" {
			needNames = true
			break
		}
	}
	if needNames {
		for dc := range devNames {
			dj, st, err := c.doJSON("GET", "/admin/API/devicesManager/devices/"+dc, nil, tok)
			if err != nil || st != 200 {
				continue
			}
			data, _ := dj["data"].(map[string]any)
			if data == nil {
				continue
			}
			devName, _ := data["deviceName"].(string)
			enc, _ := data["encoderUnit"].(map[string]any)
			chs, _ := enc["channels"].([]any)
			for _, it := range chs {
				chm, _ := it.(map[string]any)
				if chm == nil {
					continue
				}
				chID := fmt.Sprint(chm["channelId"])
				chName := strings.TrimSpace(fmt.Sprint(chm["channelName"]))
				if chName == "" || chName == "<nil>" {
					chName = devName
				}
				for _, item := range out {
					if fmt.Sprint(item["id"]) == chID && chName != "" {
						item["name"] = chName
						item["channelName"] = chName
					}
				}
			}
		}
	}
	return out
}

// keepaliveLoop periodically refreshes near-expiry tokens via token(false),
// which prefers updateToken and only falls back to full login when needed.
func (c *dssClient) keepaliveLoop(ctx context.Context, stagger time.Duration) {
	timer := time.NewTimer(3*time.Second + stagger)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			c.mu.Lock()
			need := c.tok == "" || time.Now().After(c.tokUntil.Add(-3*time.Minute))
			c.mu.Unlock()
			if need {
				if _, err := c.token(false); err != nil {
					log.Printf("token keepalive failed for %s: %v", c.username, err)
				}
			}
			timer.Reset(5 * time.Minute)
		}
	}
}

// ---- Lane multiplexer over persistent WSS connections ----

type frameMsg struct {
	laneIdx int
	data    []byte // text (JSON) or binary frame
	binary  bool
}

type remotePeer struct {
	lanesMu  sync.RWMutex
	lanes    []chan frameMsg
	nextLane uint32
	laneRR   sync.Mutex
}

func (p *remotePeer) send(laneHint int, data []byte, binary bool) {
	// Ordering is critical for fMP4 (moof+mdat sequence) and MJPEG. Never spill a
	// stream across different TCP/WSS lanes (reordering corrupts MSE decode).
	p.lanesMu.RLock()
	n := len(p.lanes)
	if n == 0 {
		p.lanesMu.RUnlock()
		return
	}
	if laneHint < 0 {
		laneHint = -laneHint
	}
	lane := laneHint % n
	var ch chan frameMsg
	if !binary {
		for i := 0; i < n; i++ {
			if p.lanes[i] != nil {
				ch = p.lanes[i]
				break
			}
		}
	} else {
		ch = p.lanes[lane]
		if ch == nil {
			for i := 0; i < n; i++ {
				if p.lanes[i] != nil {
					ch = p.lanes[i]
					break
				}
			}
		}
	}
	p.lanesMu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case ch <- frameMsg{laneIdx: lane, data: data, binary: binary}:
	default:
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case ch <- frameMsg{laneIdx: lane, data: data, binary: binary}:
		case <-timer.C:
		}
	}
}

// ---- Encoder processes on school LAN ----

type streamKey struct {
	cid     string
	mode    string // mp4 | mjpeg | audio
	quality string
}

type schoolStream struct {
	key        streamKey
	ctx        context.Context
	cancel     context.CancelFunc
	lastDemand int64 // unix milli when lease expires
	done       chan struct{}
}

type relayApp struct {
	cfg           *config
	clients       map[string]*dssClient // username -> client (guard with clientsMu)
	clientsMu     sync.RWMutex
	clientCancels map[string]context.CancelFunc // keepalive cancel per username
	clientBase    map[string]string             // account key -> base_url when created
	peer          *remotePeer

	mu           sync.Mutex
	cidOwner     map[string]string
	streams      map[streamKey]*schoolStream
	ownersLoaded bool
	// lastRestart deduplicates multi-lane broadcast restarts for 8s.
	lastRestart map[streamKey]time.Time
	// svCooldown records per-(cid, account) StartVideo failure cooldown (60s).
	svCooldown map[string]time.Time

	// restartMu serializes restart kill+start so concurrent lane restarts never
	// kill each other's freshly started stream.
	restartMu sync.Mutex

	catMu      sync.Mutex
	catCache   []map[string]any
	catByLabel map[string][]map[string]any

	// Tunables overridable in tests.
	firstFrameTimeout time.Duration
	stallTimeout      time.Duration
	maxStreamRetries  int
	sleepFn           func(ctx context.Context, d time.Duration) bool
	nowFn             func() time.Time
	cloudHTTPClient   *http.Client
	kaRootCtx         context.Context // root context for spawned keepalive loops
}

func newRelayApp(cfg *config) *relayApp {
	clients := map[string]*dssClient{}
	for _, a := range cfg.Accounts {
		if a.Username != "" {
			clients[a.Username] = newDSSClient(cfg.BaseURL, a, lanHTTPTransport())
		}
	}
	return &relayApp{
		cfg: cfg, clients: clients,
		clientCancels: map[string]context.CancelFunc{}, clientBase: map[string]string{},
		cidOwner:          map[string]string{},
		streams:           map[streamKey]*schoolStream{},
		lastRestart:       map[streamKey]time.Time{},
		svCooldown:        map[string]time.Time{},
		peer:              &remotePeer{lanes: make([]chan frameMsg, cfg.Lanes)},
		firstFrameTimeout: 15 * time.Second,
		stallTimeout:      25 * time.Second,
		maxStreamRetries:  60,
		sleepFn:           sleepContext,
		nowFn:             time.Now,
		cloudHTTPClient:   &http.Client{Timeout: 10 * time.Second}, // default TLS root CAs, never InsecureSkipVerify
		kaRootCtx:         context.Background(),
	}
}

// lanHTTPTransport allows the self-signed certificate on the in-school appliance IP
// (172.16.x.x) only. Cloud config fetches use cloudHTTPClient with full verification.
func lanHTTPTransport() *http.Transport {
	tr := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
		DisableCompression:  true,
	}
	tr.TLSClientConfig = insecureTLSConfig()
	return tr
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (a *relayApp) sendControl(msg map[string]any) {
	b, _ := json.Marshal(msg)
	a.peer.send(0, b, false)
}

func (a *relayApp) run(conn *wsConn, laneIdx int) error {
	outCh := make(chan frameMsg, 512)
	a.peer.lanesMu.Lock()
	a.peer.lanes[laneIdx] = outCh
	a.peer.lanesMu.Unlock()

	defer func() {
		a.peer.lanesMu.Lock()
		a.peer.lanes[laneIdx] = nil
		a.peer.lanesMu.Unlock()
		conn.Close()
	}()

	errCh := make(chan error, 2)
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case msg, ok := <-outCh:
				if !ok {
					errCh <- nil
					return
				}
				var err error
				if msg.binary {
					err = conn.WriteBinary(msg.data)
				} else {
					err = conn.WriteText(string(msg.data))
				}
				if err != nil {
					errCh <- err
					return
				}
			case <-ticker.C:
				if err := conn.WritePing(); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	go func() {
		for {
			op, payload, err := conn.ReadMessage()
			if err != nil {
				errCh <- err
				return
			}
			// Accept text ping commands on either text (0x1) or binary (0x2) frames.
			if op != 0x1 && op != 0x2 {
				continue
			}
			if strings.TrimSpace(string(payload)) == "ping" {
				a.peer.send(0, []byte("pong"), false)
				continue
			}
			a.handleControl(payload)
		}
	}()

	return <-errCh
}

func parseStreamCmd(m map[string]any) streamKey {
	cid, _ := m["cid"].(string)
	mode, _ := m["mode"].(string)
	quality, _ := m["q"].(string)
	if quality == "" {
		quality = "mid"
	}
	return streamKey{cid: cid, mode: mode, quality: quality}
}

func (a *relayApp) handleControl(payload []byte) {
	trimmed := strings.TrimSpace(string(payload))
	if trimmed == "ping" {
		a.peer.send(0, []byte("pong"), false)
		return
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		return
	}
	cmd, _ := m["cmd"].(string)
	if cmd != "" && cmd != "ping" && cmd != "hello" && cmd != "list_channels" && cmd != "start" {
		log.Printf("handleControl cmd=%s cid=%v mode=%v", cmd, m["cid"], m["mode"])
	}
	switch cmd {
	case "ping":
		a.sendControl(map[string]any{"type": "pong", "ts": a.nowFn().UnixMilli()})
	case "hello":
		accts := []string{}
		a.clientsMu.RLock()
		for k := range a.clients {
			accts = append(accts, k)
		}
		a.clientsMu.RUnlock()
		sort.Strings(accts)
		a.sendControl(map[string]any{"type": "hello_ack", "accounts": accts})
	case "list_channels":
		go a.handleListChannels()
	case "start":
		k := parseStreamCmd(m)
		go a.startStream(k)
	case "restart":
		k := parseStreamCmd(m)
		go a.handleRestart(k)
	case "stop":
		k := parseStreamCmd(m)
		go a.stopStream(k)
	}
}

// handleRestart deduplicates same (cid, mode, quality) restart within 8s and
// serializes kill+start under restartMu so concurrent lanes never kill each
// other's freshly started ffmpeg.
func (a *relayApp) handleRestart(k streamKey) bool {
	if !validCID(k.cid) {
		return false
	}
	a.restartMu.Lock()
	defer a.restartMu.Unlock()

	now := a.nowFn()
	a.mu.Lock()
	if last, ok := a.lastRestart[k]; ok && now.Sub(last) < restartDedupWindow {
		a.mu.Unlock()
		log.Printf("restart deduped %s mode=%s q=%s (within %s)", k.cid, k.mode, k.quality, restartDedupWindow)
		return false
	}
	a.lastRestart[k] = now
	a.mu.Unlock()

	a.killStream(k)
	a.startStream(k)
	return true
}

func (a *relayApp) reapLoop() {
	a.reapExpiredStreams()
}

func (a *relayApp) ownersPath() string {
	return strings.TrimSpace(os.Getenv("OBS_RELAY_OWNERS_FILE"))
}

func (a *relayApp) loadOwners() {
	path := a.ownersPath()
	if path == "" {
		return // in-memory only by default: zero disk writes
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) == nil {
		a.mu.Lock()
		for k, v := range m {
			if a.getClient(v) != nil {
				a.cidOwner[k] = v
			}
		}
		a.mu.Unlock()
	}
}

func (a *relayApp) loadOwnersOnce() {
	a.mu.Lock()
	already := a.ownersLoaded
	a.ownersLoaded = true
	a.mu.Unlock()
	if !already {
		a.loadOwners()
	}
}

func (a *relayApp) saveOwners() {
	path := a.ownersPath()
	if path == "" {
		return // disabled unless OBS_RELAY_OWNERS_FILE explicitly configured
	}
	a.mu.Lock()
	m := make(map[string]string, len(a.cidOwner))
	for k, v := range a.cidOwner {
		m[k] = v
	}
	a.mu.Unlock()
	b, err := json.Marshal(m)
	if err != nil {
		return
	}
	_ = os.WriteFile(path, b, 0600)
}

func (a *relayApp) handleListChannels() {
	a.catMu.Lock()
	defer a.catMu.Unlock()

	type res struct {
		label string
		list  []map[string]any
	}
	snapshot := a.clientsSnapshot()
	ch := make(chan res, len(snapshot))
	sem := make(chan struct{}, 4)
	for _, c := range snapshot {
		sem <- struct{}{}
		go func(cl *dssClient) {
			defer func() { <-sem }()
			list := cl.listChannels()
			ch <- res{label: cl.label, list: list}
		}(c)
	}

	a.mu.Lock()
	if a.catByLabel == nil {
		a.catByLabel = map[string][]map[string]any{}
	}
	for range snapshot {
		r := <-ch
		if len(r.list) > 0 {
			a.catByLabel[r.label] = r.list
		} else if prev, ok := a.catByLabel[r.label]; ok {
			log.Printf("listChannels %s timed out/empty; reusing %d cached channels", r.label, len(prev))
		}
	}

	labels := make([]string, 0, len(a.catByLabel))
	for lbl := range a.catByLabel {
		labels = append(labels, lbl)
	}
	sort.Strings(labels)
	merged := []map[string]any{}
	seen := map[string]bool{}
	for _, lbl := range labels {
		cl := a.clientsByLabel(lbl)
		owner := ""
		if cl != nil {
			owner = cl.username
		}
		for _, item := range a.catByLabel[lbl] {
			cid := fmt.Sprint(item["id"])
			if seen[cid] {
				continue
			}
			seen[cid] = true
			name := strings.TrimSpace(fmt.Sprint(item["name"]))
			if name == "" || name == "<nil>" || strings.Contains(name, "$") {
				name = strings.TrimSpace(fmt.Sprint(item["channelName"]))
			}
			if name == "" || name == "<nil>" || strings.Contains(name, "$") {
				name = lbl + "机位"
			}
			if owner != "" {
				a.cidOwner[cid] = owner
			}
			merged = append(merged, map[string]any{
				"id": cid, "name": name, "org": lbl, "group": lbl, "org_path": lbl,
			})
		}
	}
	a.catCache = merged
	a.mu.Unlock()
	go a.saveOwners()
	log.Printf("handleListChannels merged count=%d (label groups=%d)", len(merged), len(labels))
	a.sendControl(map[string]any{"type": "channels", "cameras": merged})
}

func (a *relayApp) getClient(username string) *dssClient {
	a.clientsMu.RLock()
	defer a.clientsMu.RUnlock()
	return a.clients[username]
}

func (a *relayApp) clientsSnapshot() []*dssClient {
	a.clientsMu.RLock()
	defer a.clientsMu.RUnlock()
	out := make([]*dssClient, 0, len(a.clients))
	for _, c := range a.clients {
		out = append(out, c)
	}
	return out
}

func (a *relayApp) clientsByLabel(label string) *dssClient {
	for _, c := range a.clientsSnapshot() {
		if c.label == label {
			return c
		}
	}
	return nil
}

func validCID(cid string) bool {
	if cid == "" || strings.ContainsAny(cid, " \r\n?#") {
		return false
	}
	parts := strings.Split(cid, "$")
	return len(parts) >= 4 && parts[1] == "1" && parts[2] == "0"
}

func svCoolKey(cid, username string) string { return cid + "\x00" + username }

// ownerClient returns the known owner client from memory or cid_owners.json.
func (a *relayApp) ownerClient(cid string) *dssClient {
	a.mu.Lock()
	owner := a.cidOwner[cid]
	a.mu.Unlock()
	if owner != "" {
		if cl := a.getClient(owner); cl != nil {
			return cl
		}
	}
	// cidOwner empty on first launch — try loading once if OBS_RELAY_OWNERS_FILE set.
	a.loadOwnersOnce()
	a.mu.Lock()
	owner = a.cidOwner[cid]
	a.mu.Unlock()
	if owner == "" {
		return nil
	}
	return a.getClient(owner)
}

// candidateClients returns a bounded, deterministically ordered candidate list
// (never all 15 concurrently): label-matched accounts from cached catalogue first,
// then remaining accounts sorted by label/username. Accounts in cooldown for this
// channel are skipped.
func (a *relayApp) candidateClients(cid string, exclude map[string]bool) []*dssClient {
	now := a.nowFn()
	a.mu.Lock()
	defer a.mu.Unlock()

	prefLabels := []string{}
	for _, item := range a.catCache {
		if fmt.Sprint(item["id"]) == cid {
			if g := fmt.Sprint(item["group"]); g != "" {
				prefLabels = append(prefLabels, g)
			}
		}
	}

	all := a.clientsSnapshot()
	sort.Slice(all, func(i, j int) bool {
		if all[i].label != all[j].label {
			return all[i].label < all[j].label
		}
		return all[i].username < all[j].username
	})

	coolActive := func(c *dssClient) bool {
		if until, ok := a.svCooldown[svCoolKey(cid, c.username)]; ok && now.Before(until) {
			return true
		}
		return false
	}
	var out []*dssClient
	seen := map[string]bool{}
	for _, lbl := range prefLabels {
		for _, c := range all {
			if c.label == lbl && !seen[c.username] && !coolActive(c) && !exclude[c.username] {
				seen[c.username] = true
				out = append(out, c)
			}
		}
	}
	for _, c := range all {
		if !seen[c.username] && !coolActive(c) && !exclude[c.username] {
			seen[c.username] = true
			out = append(out, c)
		}
	}
	return out
}

func (a *relayApp) markStartVideoFailure(cid, username string) {
	a.mu.Lock()
	if a.svCooldown == nil {
		a.svCooldown = map[string]time.Time{}
	}
	a.svCooldown[svCoolKey(cid, username)] = a.nowFn().Add(accountFailCooldown)
	a.mu.Unlock()
}

func (a *relayApp) recordOwner(cid, username string) {
	a.mu.Lock()
	a.cidOwner[cid] = username
	a.mu.Unlock()
	go a.saveOwners()
}

func (a *relayApp) startVideoBackoff(ctx context.Context) bool {
	d := startVideoBackoffMin + time.Duration(rand.Int63n(int64(startVideoBackoffJit)+1))
	return a.sleepFn(ctx, d)
}

// startVideoForChannel resolves RTSP URL without storming DSS:
//   - owner known (memory or cid_owners.json): only owner account, max 1 retry;
//   - owner unknown: sequentially try at most 3 candidate accounts with
//     400ms+0~300ms jitter between attempts; failed accounts cool down for 60s.
func (a *relayApp) startVideoForChannel(ctx context.Context, cid string, streamTypeOpt ...int) (string, string, error) {
	if !validCID(cid) {
		return "", "", fmt.Errorf("invalid cid")
	}
	wantST := 1
	if len(streamTypeOpt) > 0 && streamTypeOpt[0] > 0 {
		wantST = streamTypeOpt[0]
	}
	if ownerCl := a.ownerClient(cid); ownerCl != nil {
		log.Printf("startVideo cid=%s using owner=%s", cid, ownerCl.username)
		var lastErr error
		for attempt := 0; attempt <= ownerMaxRetries; attempt++ {
			if attempt > 0 {
				if !a.startVideoBackoff(ctx) {
					return "", "", ctx.Err()
				}
			}
			u, err := ownerCl.startVideo(cid, streamTypeOpt...)
			if err == nil {
				return u, ownerCl.username, nil
			}
			lastErr = err
			if wantST == 1 {
				a.markStartVideoFailure(cid, ownerCl.username)
			}
			log.Printf("startVideo failed cid=%s owner=%s attempt=%d: %v", cid, ownerCl.username, attempt+1, err)
		}
		return "", ownerCl.username, lastErr
	}

	exclude := map[string]bool{}
	tried := 0
	var lastErr error
	for tried < unknownOwnerMaxAccts {
		cands := a.candidateClients(cid, exclude)
		if len(cands) == 0 {
			break
		}
		if tried > 0 && !a.startVideoBackoff(ctx) {
			return "", "", ctx.Err()
		}
		cl := cands[0]
		exclude[cl.username] = true
		tried++
		log.Printf("startVideo cid=%s owner unknown, trying candidate #%d user=%s", cid, tried, cl.username)
		u, err := cl.startVideo(cid, streamTypeOpt...)
		if err == nil {
			a.recordOwner(cid, cl.username)
			return u, cl.username, nil
		}
		lastErr = err
		if wantST == 1 {
			a.markStartVideoFailure(cid, cl.username)
		}
		log.Printf("startVideo failed cid=%s candidate=%s: %v (cooldown %s)", cid, cl.username, err, accountFailCooldown)
	}
	if lastErr == nil {
		lastErr = errors.New("no candidate accounts available")
	}
	return "", "", fmt.Errorf("startVideo failed after %d candidate(s): %w", tried, lastErr)
}

func (a *relayApp) pickClient(cid string) *dssClient {
	if cl := a.ownerClient(cid); cl != nil {
		return cl
	}
	cands := a.candidateClients(cid, nil)
	if len(cands) > 0 {
		return cands[0]
	}
	return nil
}

func (a *relayApp) startStream(k streamKey) {
	if !validCID(k.cid) {
		return
	}
	now := a.nowFn().UnixMilli()
	expire := now + 18000 // 18s demand lease; renewed by hub heartbeat
	a.mu.Lock()
	s, exists := a.streams[k]
	alive := false
	if exists {
		select {
		case <-s.done:
			alive = false
		default:
			alive = true
		}
	}
	if !alive {
		ctx, cancel := context.WithCancel(context.Background())
		s = &schoolStream{key: k, ctx: ctx, cancel: cancel, lastDemand: expire, done: make(chan struct{})}
		a.streams[k] = s
		go a.runStream(ctx, s)
	} else {
		s.lastDemand = expire
	}
	a.mu.Unlock()
	if !alive {
		log.Printf("startStream %s mode=%s q=%s started", k.cid, k.mode, k.quality)
	}
}

func (a *relayApp) killStream(k streamKey) {
	a.mu.Lock()
	s := a.streams[k]
	delete(a.streams, k)
	a.mu.Unlock()
	if s != nil {
		s.cancel()
	}
}

func (a *relayApp) stopStream(k streamKey) {
	a.mu.Lock()
	if s := a.streams[k]; s != nil {
		now := a.nowFn().UnixMilli()
		if s.lastDemand > now+6000 {
			s.lastDemand = now + 6000
		}
	}
	a.mu.Unlock()
}

func (a *relayApp) reapExpiredStreams() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		now := a.nowFn().UnixMilli()
		a.mu.Lock()
		var toStop []*schoolStream
		for k, s := range a.streams {
			if s.lastDemand < now {
				delete(a.streams, k)
				toStop = append(toStop, s)
			}
		}
		a.mu.Unlock()
		for _, s := range toStop {
			s.cancel()
			log.Printf("lease expired, stopped stream %s mode=%s", s.key.cid, s.key.mode)
		}
	}
}

// isSuperseded reports whether this stream instance should exit quietly (no end frame).
func (a *relayApp) isSuperseded(ctx context.Context, s *schoolStream) bool {
	if ctx.Err() != nil {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cur, ok := a.streams[s.key]
	return !ok || cur != s
}

// streamTypeForQuality maps quality -> DSS streamType (1=main, 2=sub).
func streamTypeForQuality(q string) int {
	switch q {
	case "low", "mid":
		return 2
	default:
		return 1
	}
}

func (a *relayApp) runStream(ctx context.Context, s *schoolStream) {
	defer func() {
		// Remove our map entry ONLY if no newer stream replaced us.
		a.mu.Lock()
		if cur, ok := a.streams[s.key]; ok && cur == s {
			delete(a.streams, s.key)
		}
		a.mu.Unlock()
		close(s.done)
	}()
	k := s.key

	// Build frame sender (header layout fixed: dss_relay.py hardcodes these offsets).
	laneBase := 0
	for i := 0; i < len(k.cid); i++ {
		laneBase = (laneBase*31 + int(k.cid[i])) % max(1, a.cfg.Lanes)
	}
	sendChunk := func(kind byte, payload []byte) {
		cidB := []byte(k.cid)
		hdr := []byte{0xD5, 1, kind, qCode(k.quality), byte(len(cidB) >> 8), byte(len(cidB)), byte(len(k.mode))}
		full := make([]byte, 0, len(hdr)+len(k.mode)+len(cidB)+len(payload))
		full = append(full, hdr...)
		full = append(full, k.mode...)
		full = append(full, cidB...)
		full = append(full, payload...)
		a.peer.send(laneBase, full, true)
	}

	maxRetries := a.maxStreamRetries
	if maxRetries <= 0 {
		maxRetries = 1
	}
	st := streamTypeForQuality(k.quality)

	var lastErr error
	for attempt := 0; attempt < maxRetries; attempt++ {
		if a.isSuperseded(ctx, s) {
			return // no end frame on restart/stop/replace
		}
		urlStr, user, usedST, err := a.startVideoForQuality(ctx, k.cid, st)
		if err != nil {
			lastErr = err
			log.Printf("runStream startVideo failed cid=%s mode=%s attempt=%d: %v", k.cid, k.mode, attempt+1, err)
			if a.isSuperseded(ctx, s) {
				return
			}
			if attempt+1 < maxRetries && a.sleepFn(ctx, 2*time.Second) {
				continue
			}
			break
		}

		ranBytes, ferr := a.runRTSPOnce(ctx, s, urlStr, usedST, sendChunk)
		if a.isSuperseded(ctx, s) {
			return // cancelled/restarted/replaced -> do NOT emit kind=5 end
		}
		if ferr != nil {
			lastErr = ferr
			log.Printf("rtsp stream ended cid=%s mode=%s attempt=%d via=%s bytes=%d err=%v", k.cid, k.mode, attempt+1, user, ranBytes, ferr)
		} else {
			lastErr = fmt.Errorf("rtsp ended after %d bytes", ranBytes)
		}
		if attempt+1 < maxRetries && a.sleepFn(ctx, 2*time.Second) {
			continue
		}
		break
	}

	// Only an unexpected self-exit that was neither cancelled nor replaced emits end.
	if !a.isSuperseded(ctx, s) {
		log.Printf("runStream self-terminated unexpectedly cid=%s mode=%s lastErr=%v; sending end", k.cid, k.mode, lastErr)
		sendChunk(5, nil)
	}
}

// startVideoForQuality requests the preferred sub/main streamType; if a sub stream
// (streamType=2) is rejected, retries once with main stream (streamType=1).
func (a *relayApp) startVideoForQuality(ctx context.Context, cid string, st int) (string, string, int, error) {
	u, user, err := a.startVideoForChannel(ctx, cid, st)
	if err == nil {
		return u, user, st, nil
	}
	if st == 2 {
		u2, user2, err2 := a.startVideoForChannel(ctx, cid, 1)
		if err2 == nil {
			return u2, user2, 1, nil
		}
	}
	return "", user, st, err
}

// runRTSPOnce pulls one raw stream over RTSP/TCP and emits:
//   - mp4 & mjpeg modes: kind=10, Annex-B H.264 chunks <= maxStreamChunk (server remuxes/decodes)
//   - audio mode: kind=11, 1-byte codecTag + raw codec bytes
func (a *relayApp) runRTSPOnce(ctx context.Context, s *schoolStream, urlStr string, streamType int, sendChunk func(byte, []byte)) (int64, error) {
	_ = streamType
	rtspCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sess, err := dialRTSPSession(rtspCtx, urlStr, 5*time.Second)
	if err != nil {
		return 0, err
	}
	defer sess.close()
	if err := sess.setupAndPlay(rtspCtx, s.key.mode); err != nil {
		return 0, err
	}
	if s.key.mode == "audio" {
		return sess.run(rtspCtx, s.key.mode, nil, func(tag byte, pcm []byte) {
			buf := make([]byte, 1+len(pcm))
			buf[0] = tag
			copy(buf[1:], pcm)
			sendChunk(11, buf)
		})
	}
	return sess.run(rtspCtx, s.key.mode, func(h264 []byte) {
		for _, chunk := range splitAnnexBChunks(h264, maxStreamChunk) {
			if len(chunk) > 0 {
				sendChunk(10, chunk)
			}
		}
	}, nil)
}

func qCode(q string) byte {
	switch q {
	case "low":
		return 0
	case "hd":
		return 2
	default:
		return 1
	}
}

// fetchCloudConfig retrieves accounts/base_url/relay_url from the cloud using the
// relay token. Uses the system root CA pool (never InsecureSkipVerify). Never logs
// response bodies (they contain account passwords).
func (a *relayApp) fetchCloudConfig(ctx context.Context) (*cloudConfig, error) {
	cloudURL := a.cfg.CloudConfigURL
	if cloudURL == "" {
		return nil, errors.New("cloud config URL not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cloudURL, nil)
	if err != nil {
		return nil, errors.New("invalid cloud config URL")
	}
	req.Header.Set("X-Relay-Token", a.cfg.RelayToken)
	if a.cfg.RelayToken != "" {
		req.Header.Set("Authorization", "Bearer "+a.cfg.RelayToken)
	}
	req.Header.Set("Accept", "application/json")
	hc := a.cloudHTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cloud config request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("cloud config returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("cloud config read failed: %w", err)
	}
	var cc cloudConfig
	if err := json.Unmarshal(raw, &cc); err != nil {
		return nil, errors.New("cloud config JSON decode failed")
	}
	// Never accept an insecure ws:// relay_url override from cloud.
	if cc.RelayURL != "" {
		if u, err := url.Parse(cc.RelayURL); err != nil || u.Scheme != "wss" {
			cc.RelayURL = ""
		}
	}
	return &cc, nil
}

func accountIdentity(ac accountCfg, base string) string {
	return ac.Username + "\x00" + ac.Password + "\x00" + ac.Label + "\x00" + strings.TrimRight(base, "/")
}

// applyAccounts hot-swaps app.clients: unchanged accounts keep their existing
// dssClient (preserving cached tokens); new accounts get a client + staggered
// keepaliveLoop; removed accounts get their keepalive stopped.
func (a *relayApp) applyAccounts(accts []accountCfg, baseURL string) int {
	base := a.cfg.BaseURL
	if baseURL != "" {
		base = strings.TrimRight(baseURL, "/")
	}
	if base == "" {
		base = "https://172.16.3.2"
	}
	want := map[string]accountCfg{}
	for _, ac := range accts {
		if ac.Username != "" && ac.Password != "" {
			want[ac.Username] = ac
		}
	}
	if len(want) == 0 {
		return 0 // never wipe working accounts on an empty upstream response
	}

	a.clientsMu.Lock()
	defer a.clientsMu.Unlock()
	if a.clients == nil {
		a.clients = map[string]*dssClient{}
	}
	if a.clientCancels == nil {
		a.clientCancels = map[string]context.CancelFunc{}
	}
	if a.clientBase == nil {
		a.clientBase = map[string]string{}
	}

	for username, cl := range a.clients {
		w, ok := want[username]
		if !ok {
			if cancel := a.clientCancels[username]; cancel != nil {
				cancel()
			}
			delete(a.clientCancels, username)
			delete(a.clientBase, username)
			delete(a.clients, username)
			continue
		}
		curID := accountIdentity(accountCfg{Username: cl.username, Password: cl.password, Label: cl.label}, a.clientBase[username])
		newID := accountIdentity(w, base)
		if curID != newID {
			if cancel := a.clientCancels[username]; cancel != nil {
				cancel()
			}
			delete(a.clients, username)
			delete(a.clientCancels, username)
			delete(a.clientBase, username)
		}
	}

	kaRoot := a.kaRootCtx
	if kaRoot == nil {
		kaRoot = context.Background()
	}
	changed := 0
	staggerIdx := 0
	for username, ac := range want {
		if a.clients[username] != nil {
			staggerIdx++
			continue
		}
		cl := newDSSClient(base, ac, lanHTTPTransport())
		kaCtx, cancel := context.WithCancel(kaRoot)
		a.clients[username] = cl
		a.clientCancels[username] = cancel
		a.clientBase[username] = strings.TrimRight(base, "/")
		stagger := time.Duration(staggerIdx%8) * 5 * time.Second
		go cl.keepaliveLoop(kaCtx, stagger)
		staggerIdx++
		changed++
	}
	return changed
}

func clampTTL(sec int) time.Duration {
	if sec < 60 {
		sec = 300
	}
	if sec > 900 {
		sec = 900
	}
	return time.Duration(sec) * time.Second
}

// cloudConfigLoop fetches accounts at boot (3 retries, 2s apart) and then every
// ttl_seconds. Empty accounts keep retrying every 10s; network/server failures
// use exponential backoff capped at 5min, keeping in-memory accounts working.
func (a *relayApp) cloudConfigLoop(ctx context.Context) {
	backoff := 10 * time.Second
	const maxBackoff = 5 * time.Minute

	for {
		var cc *cloudConfig
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			cc, err = a.fetchCloudConfig(ctx)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return
			}
			if !a.sleepFn(ctx, 2*time.Second) {
				return
			}
		}
		if err != nil {
			a.ensureFallbackAccounts()
			backoff = minDuration(backoff*2, maxBackoff)
			log.Printf("cloud config fetch failed; keeping %d cached account(s), retry in %s", a.clientCount(), backoff)
			if !a.sleepFn(ctx, backoff) {
				return
			}
			continue
		}

		ttl := clampTTL(cc.TTLSeconds)
		if len(cc.Accounts) == 0 {
			a.ensureFallbackAccounts()
			if a.clientCount() == 0 {
				log.Printf("cloud config returned no accounts yet; retrying in 10s")
				if !a.sleepFn(ctx, 10*time.Second) {
					return
				}
				continue
			}
		} else {
			base := cc.BaseURL
			if base == "" {
				base = a.cfg.BaseURL
			}
			a.applyAccounts(cc.Accounts, base)
			log.Printf("cloud config accounts applied count=%d ttl=%s", a.clientCount(), ttl)
		}
		backoff = 10 * time.Second

		t := time.NewTimer(ttl)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (a *relayApp) ensureFallbackAccounts() bool {
	a.clientsMu.RLock()
	n := len(a.clients)
	a.clientsMu.RUnlock()
	if n > 0 {
		return true
	}
	if len(a.cfg.Accounts) > 0 {
		a.applyAccounts(a.cfg.Accounts, a.cfg.BaseURL)
	}
	return a.clientCount() > 0
}

func (a *relayApp) clientCount() int {
	a.clientsMu.RLock()
	defer a.clientsMu.RUnlock()
	return len(a.clients)
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func main() {
	log.SetOutput(os.Stdout)
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)

	showVer := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVer {
		fmt.Println(version)
		return
	}

	log.Printf("relay-agent version=%s starting", version)
	cfg, src, err := loadConfig()
	if err != nil {
		// Managed env mode: missing relay-config.json on disk is expected when only
		// partial env is given. Build from env and let cloud fill accounts/base_url.
		cfg = loadConfigFromEnv()
		src = "env"
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	app := newRelayApp(cfg)
	if len(cfg.Accounts) > 0 {
		app.applyAccounts(cfg.Accounts, cfg.BaseURL)
	}
	app.loadOwners()

	// Startup: try cloud config 3 times (2s apart) before opening lanes, without
	// ever exiting fatally if the cloud is temporarily unreachable.
	for attempt := 0; attempt < 3; attempt++ {
		cc, ferr := app.fetchCloudConfig(ctx)
		if ferr == nil && cc != nil && len(cc.Accounts) > 0 {
			base := cc.BaseURL
			if base == "" {
				base = cfg.BaseURL
			}
			app.applyAccounts(cc.Accounts, base)
			if cc.RelayURL != "" && os.Getenv("OBS_RELAY_URL") == "" && cfg.RelayURL == "" {
				cfg.RelayURL = cc.RelayURL
			}
			log.Printf("cloud config initial sync ok accounts=%d", aCount(app))
			break
		}
		if attempt < 2 {
			time.Sleep(2 * time.Second)
		}
	}
	if app.clientCount() == 0 {
		log.Printf("no local accounts cached; cloud config background loop will keep retrying")
	}
	go app.cloudConfigLoop(ctx)
	go app.reapExpiredStreams()

	host, _ := os.Hostname()
	agentURL := cfg.RelayURL
	if agentURL == "" {
		// Keep retrying config in background; lanes cannot dial without URL so wait
		// briefly and re-check (cloudConfigLoop already updates accounts).
		for agentURL == "" {
			time.Sleep(5 * time.Second)
			if cc, ferr := app.fetchCloudConfig(ctx); ferr == nil && cc.RelayURL != "" {
				agentURL = cc.RelayURL
			}
		}
	}
	sep := "?"
	if strings.Contains(agentURL, "?") {
		sep = "&"
	}
	agentURL = agentURL + sep + "agent=" + url.QueryEscape(host)
	for i := 0; i < cfg.Lanes; i++ {
		go func(idx int) {
			for {
				dialCtx, dcancel := context.WithTimeout(context.Background(), 20*time.Second)
				conn, err := dialWS(dialCtx, agentURL, map[string]string{"X-Relay-Token": cfg.RelayToken})
				dcancel()
				if err != nil {
					log.Printf("lane %d dial failed (retry in 5s)", idx)
					time.Sleep(5 * time.Second)
					continue
				}
				log.Printf("lane %d connected (cfg source=%s)", idx, src)
				if idx == 0 {
					app.handleControl([]byte(`{"cmd":"hello"}`))
					go func() {
						time.Sleep(2 * time.Second)
						app.handleControl([]byte(`{"cmd":"list_channels"}`))
					}()
				}
				_ = app.run(conn, idx)
				log.Printf("lane %d disconnected; reconnecting in 3s", idx)
				time.Sleep(3 * time.Second)
			}
		}(i)
	}
	select {}
}

func aCount(a *relayApp) int { return a.clientCount() }
