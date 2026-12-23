package link

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func statusServer(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

// 状态码映射（规格 §5.5，link.py:1733-1760）。
func TestRaiseForStatusMapping(t *testing.T) {
	cases := []struct {
		status int
		kind   Kind
	}{
		{200, KindUnavailable}, // 2xx 不会产生错误，占位
		{401, KindAuth},
		{403, KindAuth},
		{410, KindGone},
		{422, KindBadRequest},
		{429, KindRateLimited},
		{500, KindUnavailable},
		{503, KindUnavailable},
		{400, KindBadRequest},
		{404, KindBadRequest},
	}
	for _, c := range cases {
		srv := statusServer(c.status, `{"detail":"x"}`)
		client := NewClient([]string{srv.URL}, "tok", "test")
		resp, err := client.Request(context.Background(), http.MethodPost, LinkPath, []byte("{}"), time.Second, nil)
		if err != nil {
			t.Fatalf("status %d: request err %v", c.status, err)
		}
		err = RaiseForStatus(resp, []string{"m1"}, "link")
		if c.status == 200 {
			if err != nil {
				t.Fatalf("200 不应报错: %v", err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("status %d 应报错", c.status)
		}
		if got := KindOf(err); got != c.kind {
			t.Fatalf("status %d: want kind %v got %v (%v)", c.status, c.kind, got, err)
		}
		srv.Close()
	}
}

func TestRaiseForStatus422CarriesMsgIDs(t *testing.T) {
	srv := statusServer(422, "bad batch")
	defer srv.Close()
	client := NewClient([]string{srv.URL}, "tok", "test")
	resp, _ := client.Request(context.Background(), http.MethodPost, LinkPath, []byte("{}"), time.Second, nil)
	err := RaiseForStatus(resp, []string{"a", "b"}, "link")
	le, ok := err.(*Error)
	if !ok || le.Kind != KindBadRequest || len(le.MsgIDs) != 2 {
		t.Fatalf("422 应携带 msg_ids: %v", err)
	}
}

func TestRetryAfterClamp(t *testing.T) {
	h := http.Header{}
	h.Set("Retry-After", "999")
	if got := retryAfterS(h); got != 60 {
		t.Fatalf("应钳到 60: %v", got)
	}
	h.Set("Retry-After", "junk")
	if got := retryAfterS(h); got != 5 {
		t.Fatalf("非法值应回 5: %v", got)
	}
	h.Del("Retry-After")
	if got := retryAfterS(h); got != 5 {
		t.Fatalf("缺省应回 5: %v", got)
	}
}

// 连接层失败轮换线路：第一个地址不可达时换第二个成功。
func TestClientRotatesOnTransportError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	// 端口 1 几乎必然拒绝连接 → 轮换到真实服务。
	client := NewClient([]string{"http://127.0.0.1:1", srv.URL}, "tok", "test")
	resp, err := client.Request(context.Background(), http.MethodGet, EnrollPath, nil, time.Second, nil)
	if err != nil {
		t.Fatalf("应轮换到第二线路: %v", err)
	}
	if resp.Status != 200 {
		t.Fatalf("status: %d", resp.Status)
	}
}

// rotateBase 必须在锁内访问线路列表：并发 SetBaseURLs（welcome/重认证）与
// 多处连接失败轮换同时发生时不能越界或竞争。
func TestClientRotateBaseConcurrentWithSetBaseURLs(t *testing.T) {
	client := NewClient([]string{"https://a.example", "https://b.example", "https://c.example"}, "tok", "test")
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
					client.rotateBase()
					_ = client.currentBase()
				}
			}
		}()
	}
	for i := 0; i < 500; i++ {
		client.SetBaseURLs([]string{"https://only.example"})
		client.SetBaseURLs([]string{"https://a.example", "https://b.example"})
	}
	close(done)
	wg.Wait()
}

// 注册成功流：token/base_urls 落入客户端，code 空则绝不发送。
func TestEnrollSuccessAndCodeOmission(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != EnrollPath {
			t.Fatalf("path: %s", r.URL.Path)
		}
		if r.Header.Get(DeviceTokenHeader) != "" {
			t.Fatalf("注册不应携带旧令牌之外的问题；有 token 也合法，但必须带 UA")
		}
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		_ = jsonUnmarshalForTest(buf[:n], &gotBody)
		w.Write([]byte(`{"token":"new-tok","base_urls":["` + srvSelfURL(r) + `"],"server_version":"0.3.26"}`))
	}))
	defer srv.Close()
	client := NewClient([]string{srv.URL}, "", "test")
	res, err := client.Enroll(context.Background(), EnrollParams{
		DeviceUID: "OBS-AAAAAAAAAAAA", Hostname: "h", OSName: "Windows",
		OSVersion: "10", Arch: "AMD64", AgentVersion: "test",
	})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if res.Token != "new-tok" || client.Token() != "new-tok" {
		t.Fatalf("token 未落进客户端: %q", res.Token)
	}
	if res.ServerVersion != "0.3.26" {
		t.Fatalf("server_version 不符: %q", res.ServerVersion)
	}
	if _, ok := gotBody["code"]; ok {
		t.Fatalf("空 code 绝不发送该字段")
	}
	if gotBody["uid"] != "OBS-AAAAAAAAAAAA" {
		t.Fatalf("uid 不符: %v", gotBody["uid"])
	}
	if _, ok := gotBody["agent_impl"]; ok {
		t.Fatalf("空 agent_impl 不应发送: %v", gotBody["agent_impl"])
	}
	if _, ok := gotBody["host_uid"]; ok {
		t.Fatalf("空 host_uid 不应发送: %v", gotBody["host_uid"])
	}
}

// 并存形态 enroll：带 agent_impl="go" 与 host_uid，服务端据此把 Go 伴生挂到主机。
func TestEnrollCarriesCoexistIdentity(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		_ = jsonUnmarshalForTest(buf[:n], &gotBody)
		w.Write([]byte(`{"token":"new-tok","base_urls":["` + srvSelfURL(r) + `"],"server_version":"0.3.26"}`))
	}))
	defer srv.Close()
	client := NewClient([]string{srv.URL}, "", "test")
	_, err := client.Enroll(context.Background(), EnrollParams{
		DeviceUID: "OBS-AAAAAAAAAAAA-G", HostUID: "OBS-AAAAAAAAAAAA", AgentImpl: "go",
		Hostname: "h", OSName: "Windows", OSVersion: "10", Arch: "AMD64", AgentVersion: "test",
	})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if gotBody["uid"] != "OBS-AAAAAAAAAAAA-G" {
		t.Fatalf("uid 不符: %v", gotBody["uid"])
	}
	if gotBody["agent_impl"] != "go" {
		t.Fatalf("agent_impl 不符: %v", gotBody["agent_impl"])
	}
	if gotBody["host_uid"] != "OBS-AAAAAAAAAAAA" {
		t.Fatalf("host_uid 不符: %v", gotBody["host_uid"])
	}
}

// 断点续传：已有半截包时带 Range，206 追加成完整文件。
func TestDownloadResumesPartialFile(t *testing.T) {
	body := []byte("hello-agent-package")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHeader := r.Header.Get("Range")
		if rangeHeader == "bytes=5-" {
			w.Header().Set("Content-Range", "bytes 5-18/19")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body[5:])
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	dir := t.TempDir()
	dst := filepath.Join(dir, "pkg.zip")
	if err := os.WriteFile(dst+".part", body[:5], 0o600); err != nil {
		t.Fatal(err)
	}
	client := NewClient([]string{srv.URL}, "tok", "test")
	if err := client.DownloadGoPackage(context.Background(), "0.3.38", dst); err != nil {
		t.Fatalf("续传应成功: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(body) {
		t.Fatalf("续传结果不符: err=%v got=%q", err, got)
	}
}

// 脏 .part 导致 416：应丢弃半截包并立即整包重下，而不是永久失败。
func TestDownloadResetsOnRange416(t *testing.T) {
	body := []byte("fresh-package")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes */13")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	dir := t.TempDir()
	dst := filepath.Join(dir, "pkg.zip")
	// 半截包比服务端包还大 → 服务端回 416。
	if err := os.WriteFile(dst+".part", []byte("stale-part-much-longer-than-server-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := NewClient([]string{srv.URL}, "tok", "test")
	start := time.Now()
	if err := client.DownloadGoPackage(context.Background(), "0.3.38", dst); err != nil {
		t.Fatalf("416 后应整包重下成功: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("416 自愈不应等待重试退避: %s", time.Since(start))
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(body) {
		t.Fatalf("重下结果不符: err=%v got=%q", err, got)
	}
}

func srvSelfURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func jsonUnmarshalForTest(blob []byte, v any) error {
	return json.Unmarshal(blob, v)
}
