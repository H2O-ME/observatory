package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testCID(dev int) string { return fmt.Sprint(dev) + strings.Join([]string{"", "1", "0", "0"}, "$") }

// newTestDSS builds a dssClient backed by an in-memory cookie jar (no TLS needed).
func newTestDSS(base string, acct accountCfg, tr http.RoundTripper) *dssClient {
	c := newDSSClient(base, acct, tr)
	c.hc.Timeout = 3 * time.Second
	return c
}

type dssMock struct {
	mu             sync.Mutex
	challengeCalls int
	loginCalls     int
	updateCalls    int
	svCalls        map[string]int // username -> StartVideo count
	updateFail     bool
	loginFail      bool
	allowSV        map[string]bool
	tokens         map[string]string // token header -> username
	lastUpdateHdr  string
	lastUpdateBody map[string]any
}

func newDSSMock() *dssMock {
	return &dssMock{
		svCalls: map[string]int{}, allowSV: map[string]bool{}, tokens: map[string]string{},
	}
}

func (m *dssMock) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(bodyBytes, &body)
		m.mu.Lock()
		defer m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/admin/API/accounts/authorize" && body["randomKey"] == nil:
			m.challengeCalls++
			if m.loginFail {
				// Fail login at challenge so full login fails deterministically.
				_, _ = w.Write([]byte(`{"code":500,"desc":"challenge disabled"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":1000,"randomKey":"rk123","realm":"DSS"}`))
		case r.URL.Path == "/admin/API/accounts/authorize" && body["randomKey"] != nil:
			m.loginCalls++
			user, _ := body["userName"].(string)
			if m.loginFail {
				_, _ = w.Write([]byte(`{"code":1001,"desc":"bad credentials"}`))
				return
			}
			tok := "tok-login-" + user + "-" + fmt.Sprint(m.loginCalls)
			m.tokens[tok] = user
			_, _ = w.Write([]byte(fmt.Sprintf(`{"code":1000,"token":%q,"duration":30}`, tok)))
		case r.URL.Path == "/admin/API/accounts/updateToken":
			m.updateCalls++
			m.lastUpdateHdr = r.Header.Get("X-Subject-Token")
			m.lastUpdateBody = body
			if m.updateFail {
				_, _ = w.Write([]byte(`{"code":1001,"desc":"token invalid"}`))
				return
			}
			oldTok, _ := body["token"].(string)
			user := m.tokens[oldTok]
			newTok := "tok-refreshed-" + user + "-" + fmt.Sprint(m.updateCalls)
			m.tokens[newTok] = user
			_, _ = w.Write([]byte(fmt.Sprintf(`{"code":1000,"data":{"token":%q,"duration":30}}`, newTok)))
		case strings.HasPrefix(r.URL.Path, "/admin/API/MTS/Video/StartVideo"):
			tok := r.Header.Get("X-Subject-Token")
			user := m.tokens[tok]
			m.svCalls[user]++
			if m.allowSV[user] {
				_, _ = w.Write([]byte(`{"code":1000,"data":{"url":"rtsp://172.16.3.2:554/Streaming/Channels/101","token":"svtok"}}`))
			} else {
				_, _ = w.Write([]byte(`{"code":1010,"desc":"no permission"}`))
			}
		default:
			_, _ = w.Write([]byte(`{"code":1000}`))
		}
	})
}

func TestTokenRefreshPrefersUpdateToken(t *testing.T) {
	m := newDSSMock()
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	c := newTestDSS(srv.URL, accountCfg{Username: "u1", Password: "p1", Label: "L1"}, srv.Client().Transport)
	c.tok = "tok-login-u1-init"
	c.tokUntil = time.Now().Add(-5 * time.Second) // past guaranteed-valid deadline (inside 120s margin)
	m.mu.Lock()
	m.tokens["tok-login-u1-init"] = "u1"
	m.mu.Unlock()

	tok, err := c.token(false)
	if err != nil {
		t.Fatalf("token err: %v", err)
	}
	if tok == "tok-login-u1-init" || !strings.HasPrefix(tok, "tok-refreshed-u1-") {
		t.Fatalf("expected refreshed token, got %q", tok)
	}
	m.mu.Lock()
	updateCalls, chCalls, loginCalls, lastHdr := m.updateCalls, m.challengeCalls, m.loginCalls, m.lastUpdateHdr
	bodyTok := fmt.Sprint(m.lastUpdateBody["token"])
	m.mu.Unlock()
	if updateCalls != 1 || chCalls != 0 || loginCalls != 0 {
		t.Fatalf("expected 1 updateToken and 0 authorize, got update=%d challenge=%d login=%d",
			updateCalls, chCalls, loginCalls)
	}
	if lastHdr != "tok-login-u1-init" {
		t.Fatalf("missing X-Subject-Token header, got %q", lastHdr)
	}
	if bodyTok != "tok-login-u1-init" {
		t.Fatalf("expected token in body, got %s", bodyTok)
	}

	// Still-valid token should hit cache without any network call.
	tok2, err := c.token(false)
	m.mu.Lock()
	updateCalls2 := m.updateCalls
	m.mu.Unlock()
	if err != nil || tok2 != tok {
		t.Fatalf("expected cached token %q, got %q err=%v", tok, tok2, err)
	}
	if updateCalls2 != 1 {
		t.Fatalf("expected cached hit, updateCalls=%d", updateCalls2)
	}
}

func TestTokenUpdateTokenRejectedFallsBackToAuthorizeAndBackoff(t *testing.T) {
	m := newDSSMock()
	m.updateFail = true
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	c := newTestDSS(srv.URL, accountCfg{Username: "u1", Password: "p1"}, srv.Client().Transport)
	c.tok = "old-expiring-tok"
	c.tokUntil = time.Now().Add(-1 * time.Second) // expired guaranteed-valid window

	tok, err := c.token(false)
	if err != nil {
		t.Fatalf("fallback login err: %v", err)
	}
	if !strings.HasPrefix(tok, "tok-login-u1-") {
		t.Fatalf("expected login token, got %q", tok)
	}
	// Simulate 401 force right after login: must reuse fresh token (10s dedup window),
	// not hammer authorize again.
	forced, ferr := c.token(true)
	m.mu.Lock()
	upd, ch, lg := m.updateCalls, m.challengeCalls, m.loginCalls
	m.mu.Unlock()
	if upd != 1 || ch != 1 || lg != 1 {
		t.Fatalf("unexpected counts update=%d ch=%d login=%d", upd, ch, lg)
	}
	if ferr != nil || forced != tok || lg != 1 {
		t.Fatalf("10s login dedup failed: tok=%q forced=%q err=%v loginCalls=%d", tok, forced, ferr, lg)
	}

	// Force again after min interval, make updateToken + full login both fail -> 30s backoff must block retries.
	m.mu.Lock()
	m.updateFail = true
	m.loginFail = true
	c.tokUntil = time.Now().Add(-time.Minute) // expired so updateToken gets tried
	c.lastLoginAt = time.Now().Add(-20 * time.Second)
	m.mu.Unlock()

	if _, err := c.token(true); err == nil {
		t.Fatal("expected login failure")
	}
	m.mu.Lock()
	chAfterFail := m.challengeCalls
	loginAfterFail := m.loginCalls
	m.mu.Unlock()

	// Two more calls inside 30s cooldown -> 0 additional authorize calls, even with force=true.
	for i := 0; i < 2; i++ {
		if _, err := c.token(true); err == nil {
			t.Fatal("expected cooldown error")
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.challengeCalls != chAfterFail || m.loginCalls != loginAfterFail {
		t.Fatalf("login storm during cooldown: ch %d->%d login %d->%d",
			chAfterFail, m.challengeCalls, loginAfterFail, m.loginCalls)
	}
}

func TestStartVideoTokenFailureDoesNotDoubleFullLogin(t *testing.T) {
	m := newDSSMock()
	m.loginFail = true
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	c := newTestDSS(srv.URL, accountCfg{Username: "u1", Password: "p1"}, srv.Client().Transport)
	_, err := c.startVideo(testCID(1000001))
	if err == nil {
		t.Fatal("expected startVideo failure")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loginCalls > 1 {
		t.Fatalf("startVideo retried full login %d times on token failure", m.loginCalls)
	}
	if m.svCalls["u1"] != 0 {
		t.Fatalf("StartVideo called without token: %d", m.svCalls["u1"])
	}
}

func TestStartVideoUnknownOwnerBoundedCandidatesAndCooldown(t *testing.T) {
	m := newDSSMock() // allowSV empty -> all StartVideo fail with permission error
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	cfg := &config{
		RelayURL: "wss://example.com/ingest",
		BaseURL:  srv.URL,
		Lanes:    4,
	}
	for i := 0; i < 15; i++ {
		u := fmt.Sprintf("user%02d", i)
		cfg.Accounts = append(cfg.Accounts, accountCfg{Username: u, Password: "pw", Label: fmt.Sprintf("F%02d", i%3)})
	}
	// Transport without self-signed cert issues for httptest HTTP server.
	app := newRelayApp(cfg)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	for _, acct := range cfg.Accounts {
		app.clients[acct.Username] = newTestDSS(srv.URL, acct, tr)
	}

	// Seed initial tokens so tests don't spend full logins per candidate.
	for _, cl := range app.clients {
		cl.tok = "seed-" + cl.username
		cl.tokUntil = time.Now().Add(30 * time.Minute)
		m.mu.Lock()
		m.tokens[cl.tok] = cl.username
		m.mu.Unlock()
	}

	var sleeps []time.Duration
	app.sleepFn = func(ctx context.Context, d time.Duration) bool {
		sleeps = append(sleeps, d)
		return true
	}

	cid := testCID(1000001)
	_, _, err := app.startVideoForChannel(context.Background(), cid)
	if err == nil {
		t.Fatal("expected all candidate startVideo to fail")
	}

	m.mu.Lock()
	var attempted int
	for _, cnt := range m.svCalls {
		attempted += cnt
	}
	m.mu.Unlock()
	if attempted != unknownOwnerMaxAccts || attempted > 3 {
		t.Fatalf("expected at most 3 account attempts, got %d (%v)", attempted, m.svCalls)
	}
	if len(sleeps) != unknownOwnerMaxAccts-1 {
		t.Fatalf("expected %d backoff sleeps between attempts, got %d", unknownOwnerMaxAccts-1, len(sleeps))
	}
	for _, d := range sleeps {
		if d < 400*time.Millisecond || d > 700*time.Millisecond {
			t.Fatalf("backoff out of range 400~700ms: %v", d)
		}
	}

	// Cooldown check: all already-failed accounts are in 60s cooldown. Next run must
	// try only remaining untried accounts (also bounded by 3), never re-trying cooled ones.
	beforeCounts := map[string]int{}
	m.mu.Lock()
	for u, c := range m.svCalls {
		beforeCounts[u] = c
	}
	m.mu.Unlock()

	_, _, _ = app.startVideoForChannel(context.Background(), cid)
	m.mu.Lock()
	defer m.mu.Unlock()
	for u, prev := range beforeCounts {
		if m.svCalls[u] != prev {
			t.Fatalf("account %s retried during 60s cooldown (%d -> %d)", u, prev, m.svCalls[u])
		}
	}
}

func TestStartVideoKnownOwnerFromDiskOnlyTriesOwner(t *testing.T) {
	m := newDSSMock()
	m.allowSV["ownerUser"] = true
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	tmpDir := t.TempDir()
	ownersJSON := `{testCID(1000001):"ownerUser"}`
	if err := os.WriteFile(filepath.Join(tmpDir, "cid_owners.json"), []byte(ownersJSON), 0600); err != nil {
		t.Fatal(err)
	}

	cfg := &config{
		RelayURL: "wss://example.com/ingest",
		BaseURL:  srv.URL,
		Lanes:    2,
	}
	for i := 0; i < 15; i++ {
		u := fmt.Sprintf("user%02d", i)
		if i == 0 {
			u = "ownerUser"
		}
		cfg.Accounts = append(cfg.Accounts, accountCfg{Username: u, Password: "pw", Label: fmt.Sprintf("F%d", i)})
	}
	app := newRelayApp(cfg)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	for _, acct := range cfg.Accounts {
		cl := newTestDSS(srv.URL, acct, tr)
		cl.tok = "seed-" + acct.Username
		cl.tokUntil = time.Now().Add(30 * time.Minute)
		app.clients[acct.Username] = cl
		m.mu.Lock()
		m.tokens[cl.tok] = acct.Username
		m.mu.Unlock()
	}
	// Note: do NOT call loadOwners beforehand — ownerClient must lazily load cid_owners.json.
	sleeps := 0
	app.sleepFn = func(ctx context.Context, d time.Duration) bool { sleeps++; return true }

	// Also make owner's StartVideo fail once on a separate cid? Here succeed on owner to prove routing.
	u, gotUser, err := app.startVideoForChannel(context.Background(), testCID(1000001))
	if err != nil || gotUser != "ownerUser" || u == "" {
		t.Fatalf("expected owner success, got url=%q user=%q err=%v", u, gotUser, err)
	}

	// Now test owner failing: owner only (max 1 retry = 2 tries), others 0.
	cid2 := testCID(1000002)
	app.mu.Lock()
	app.cidOwner[cid2] = "user03"
	app.mu.Unlock()
	var sleeps2 []time.Duration
	app.sleepFn = func(ctx context.Context, d time.Duration) bool { sleeps2 = append(sleeps2, d); return true }
	_, _, err = app.startVideoForChannel(context.Background(), cid2)
	if err == nil {
		t.Fatal("expected owner failure")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.svCalls["user03"] != 2 {
		t.Fatalf("owner should be tried 2 times (1 retry), got %d", m.svCalls["user03"])
	}
	if len(sleeps2) != 1 {
		t.Fatalf("expected 1 backoff sleep for owner retry, got %d", len(sleeps2))
	}
	totalNonOwner := 0
	for usr, cnt := range m.svCalls {
		if usr != "ownerUser" && usr != "user03" {
			totalNonOwner += cnt
		}
	}
	if totalNonOwner != 0 {
		t.Fatalf("non-owner accounts were contacted: total=%d all=%v", totalNonOwner, m.svCalls)
	}
}

func TestRestartDedupAndSerialization(t *testing.T) {
	cfg := &config{
		RelayURL: "wss://example.com/ingest",
		BaseURL:  "http://127.0.0.1:1",
		Lanes:    4,
		Accounts: []accountCfg{{Username: "u1", Password: "p1", Label: "A"}},
	}
	app := newRelayApp(cfg)
	// Hold runStream in StartVideo retry sleep so stream entry stays alive deterministically.
	app.maxStreamRetries = 100
	app.sleepFn = func(ctx context.Context, d time.Duration) bool {
		<-ctx.Done()
		return false
	}

	k := streamKey{cid: testCID(1000001), mode: "mp4", quality: "mid"}
	fakeNow := time.Now()
	app.nowFn = func() time.Time { return fakeNow }

	// Initial alive stream s0 (never runs runStream — plain context).
	ctx0, cancel0 := context.WithCancel(context.Background())
	defer cancel0()
	s0 := &schoolStream{key: k, cancel: cancel0, lastDemand: fakeNow.UnixMilli() + 18000, done: make(chan struct{})}
	app.streams[k] = s0

	// 4 lanes fire restart simultaneously -> exactly 1 executes kill+start, 3 deduped.
	var trueCount atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if app.handleRestart(k) {
				trueCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if trueCount.Load() != 1 {
		t.Fatalf("expected 1 effective restart among 4 lanes, got %d", trueCount.Load())
	}
	app.mu.Lock()
	s1 := app.streams[k]
	app.mu.Unlock()
	if s1 == nil || s1 == s0 {
		t.Fatalf("expected a fresh stream instance after restart, got same=%v", s1 == s0)
	}
	select {
	case <-ctx0.Done():
		// expected: old stream killed by restart
	default:
		t.Fatal("old stream ctx0 was not cancelled by restart")
	}

	// Sequential repeats within 8s must all dedup and keep s1 alive.
	for i := 0; i < 3; i++ {
		fakeNow = fakeNow.Add(2 * time.Second) // 2s, 4s, 6s
		if app.handleRestart(k) {
			t.Fatalf("restart at +%ds was not deduped", (i+1)*2)
		}
	}
	app.mu.Lock()
	cur := app.streams[k]
	app.mu.Unlock()
	if cur != s1 {
		t.Fatal("deduped restart replaced the current stream instance!")
	}
	select {
	case <-s1.ctx.Done():
		t.Fatal("deduped restart cancelled current stream!")
	default:
	}

	// After 8s window expires, restart executes again.
	fakeNow = fakeNow.Add(3 * time.Second) // +9s from first restart
	if !app.handleRestart(k) {
		t.Fatal("restart after 8s window should execute")
	}
	app.mu.Lock()
	s2 := app.streams[k]
	app.mu.Unlock()
	if s2 == nil || s2 == s1 {
		t.Fatal("expected new stream s2 after 8s window")
	}
	select {
	case <-s1.ctx.Done():
	default:
		t.Fatal("previous stream s1 not cancelled on new restart")
	}
	// Cleanup active stream.
	app.killStream(k)
}

func TestSupersededStreamExitsQuietlyWithoutEndFrame(t *testing.T) {
	cfg := &config{
		RelayURL: "wss://example.com/ingest",
		BaseURL:  "http://127.0.0.1:1", // StartVideo will fail immediately if attempted
		Lanes:    1,
	}
	app := newRelayApp(cfg)
	app.maxStreamRetries = 1
	app.sleepFn = func(ctx context.Context, d time.Duration) bool { return false }

	laneCh := make(chan frameMsg, 64)
	app.peer.lanes[0] = laneCh

	k := streamKey{cid: testCID(1000001), mode: "mp4", quality: "mid"}
	// Old stream s1 replaced by s2 in map.
	ctx1, cancel1 := context.WithCancel(context.Background())
	s1 := &schoolStream{key: k, cancel: cancel1, lastDemand: time.Now().UnixMilli() + 18000, done: make(chan struct{})}
	_, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	s2 := &schoolStream{key: k, cancel: cancel2, lastDemand: time.Now().UnixMilli() + 18000, done: make(chan struct{})}
	app.streams[k] = s2
	cancel1()

	app.runStream(ctx1, s1) // runs synchronously to completion

	app.mu.Lock()
	stillCurrent := app.streams[k] == s2
	app.mu.Unlock()
	if !stillCurrent {
		t.Fatal("old stream defer deleted the newer stream from a.streams!")
	}
	for {
		select {
		case m := <-laneCh:
			if len(m.data) >= 3 && m.data[0] == 0xD5 && m.data[2] == 5 {
				t.Fatal("received kind=5 end frame from superseded/cancelled stream!")
			}
		default:
			return
		}
	}
}

func TestEndFrameOnlyWhenStreamSelfTerminates(t *testing.T) {
	// Stream still current and not cancelled, StartVideo fails after retries ->
	// unexpected self-termination -> exactly one kind=5 end frame, header layout intact.
	cfg := &config{
		RelayURL: "wss://example.com/ingest",
		BaseURL:  "http://127.0.0.1:1",
		Lanes:    1,
	}
	app := newRelayApp(cfg)
	app.maxStreamRetries = 1
	app.sleepFn = func(ctx context.Context, d time.Duration) bool { return false }

	laneCh := make(chan frameMsg, 64)
	app.peer.lanes[0] = laneCh

	k := streamKey{cid: testCID(1000001), mode: "mp4", quality: "hd"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &schoolStream{key: k, ctx: ctx, cancel: cancel, lastDemand: time.Now().UnixMilli() + 18000, done: make(chan struct{})}
	app.streams[k] = s

	app.runStream(ctx, s)

	var endFrames [][]byte
	for {
		select {
		case m := <-laneCh:
			if len(m.data) >= 3 && m.data[0] == 0xD5 && m.data[2] == 5 {
				endFrames = append(endFrames, m.data)
			}
		default:
			goto done
		}
	}
done:
	if len(endFrames) != 1 {
		t.Fatalf("expected exactly 1 end frame on self-termination, got %d", len(endFrames))
	}
	f := endFrames[0]
	cidB, modeB := []byte(k.cid), []byte(k.mode)
	if len(f) != 7+len(modeB)+len(cidB) || f[1] != 1 || f[3] != qCode("hd") ||
		int(f[4])<<8|int(f[5]) != len(cidB) || int(f[6]) != len(modeB) ||
		string(f[7:7+len(modeB)]) != k.mode || string(f[7+len(modeB):]) != k.cid {
		t.Fatalf("end frame header format changed: %x", f)
	}
}

func TestCIDPathAndParamHandling(t *testing.T) {
	valid := []string{testCID(1000001), strings.Join([]string{"abc-123", "1", "0", "1"}, "$")}
	for _, c := range valid {
		if !validCID(c) {
			t.Fatalf("expected valid cid: %s", c)
		}
	}
	sym := string(rune(36)) // '$' without literal $-patterns in source
	invalid := []string{
		"",
		"1000001" + sym + "2" + sym + "0" + sym + "0",
		"1000001" + sym + "1" + sym + "1" + sym + "0",
		"a b" + sym + "1" + sym + "0" + sym + "0",
		"a?b" + sym + "1" + sym + "0" + sym + "0",
		"a\r\nb" + sym + "1" + sym + "0" + sym + "0",
		"123",
	}
	for _, c := range invalid {
		if validCID(c) {
			t.Fatalf("expected invalid cid: %q", c)
		}
	}
	if qCode("low") != 0 || qCode("hd") != 2 || qCode("mid") != 1 || qCode("other") != 1 {
		t.Fatal("qCode mapping wrong")
	}
	m := map[string]any{"cid": testCID(1000001), "mode": "mjpeg"}
	k := parseStreamCmd(m)
	if k.quality != "mid" || k.mode != "mjpeg" {
		t.Fatalf("parseStreamCmd default quality failed: %+v", k)
	}
	// handleControl rejects invalid restart cid without creating streams.
	app := newRelayApp(&config{RelayURL: "wss://example.com/x", Lanes: 1})
	app.handleControl([]byte(`{"cmd":"restart","cid":"bad cid","mode":"mp4"}`))
	time.Sleep(50 * time.Millisecond)
	app.mu.Lock()
	n := len(app.streams)
	app.mu.Unlock()
	if n != 0 {
		t.Fatalf("invalid cid created %d streams", n)
	}

	// Config validation & defaults
	if c := (&config{RelayURL: "http://not-wss"}); normalizeConfig(c) == nil {
		t.Fatal("expected http relay_url rejected")
	}
	c := &config{RelayURL: "wss://example.com/ingest"}
	if err := normalizeConfig(c); err != nil {
		t.Fatal(err)
	}
	if c.BaseURL != "https://172.16.3.2" || c.Lanes != 4 {
		t.Fatalf("defaults not applied: %+v", c)
	}
}

func TestWSSPingPongAndTextPing(t *testing.T) {
	// Verify JSON {"cmd":"ping"} and raw "ping" both answer without secrets in logs.
	cfg := &config{RelayURL: "wss://example.com/x", Lanes: 1}
	app := newRelayApp(cfg)
	ch := make(chan frameMsg, 8)
	app.peer.lanes[0] = ch
	app.handleControl([]byte(`{"cmd":"ping"}`))
	app.handleControl([]byte("ping"))
	var got []string
	for i := 0; i < 2; i++ {
		select {
		case m := <-ch:
			got = append(got, string(m.data))
		case <-time.After(time.Second):
			t.Fatal("timeout waiting for pong")
		}
	}
	if len(got) != 2 || !bytes.Contains([]byte(got[0]), []byte("pong")) {
		t.Fatalf("expected 2 pong responses, got %v", got)
	}
}
