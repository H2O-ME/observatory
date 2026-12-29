package link

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
)

func TestDownloadURLPackageWhitelistAndAuth(t *testing.T) {
	body := []byte("relay-package-bytes")
	sawToken := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(DeviceTokenHeader) == "relay-dev-token" {
			sawToken = true
		}
		if r.URL.Path != "/api/v1/public/relay-agent/0.3.60/package" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	client := NewClient([]string{srv.URL}, "relay-dev-token", "test")
	dir := t.TempDir()
	dst := filepath.Join(dir, "relay.zip")

	// 非法 URL 必须在发起网络请求前直接拒绝。
	for _, bad := range []string{
		"https://evil.example/pkg.zip",
		"//evil.example/pkg",
		"/api/v1/public/relay-agent/../../admin",
		"/api/v1/admin/relay-agent/0.3.60/package",
		"/api/v1/public/relay-agent/0.3.60/package?token=x",
		"",
	} {
		if err := client.DownloadURLPackage(context.Background(), bad, dst); err == nil {
			t.Fatalf("非法下载路径 %q 应被拒绝", bad)
		}
	}
	if err := client.DownloadURLPackage(context.Background(), "/api/v1/public/relay-agent/0.3.60/package", dst); err != nil {
		t.Fatalf("合法下载失败: %v", err)
	}
	if !sawToken {
		t.Fatal("DownloadURLPackage 必须携带设备 token 请求头")
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != string(body) {
		t.Fatalf("下载内容不符: err=%v got=%q", err, got)
	}
}

func TestRelayOfferEnvelopeAdvancesCursorWithoutPendingCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	link, store := newTestLink(t, &fakeServer{srv: srv})

	called := 0
	var gotBody map[string]any
	link.opts.OnRelayOffer = func(body map[string]any) {
		called++
		gotBody = body
	}
	raw, err := json.Marshal(downEnv("srv-relay-1", "relay_offer", map[string]any{
		"enabled": false,
	}))
	if err != nil {
		t.Fatal(err)
	}
	env, err := envelope.Decode(raw)
	if err != nil {
		t.Fatalf("relay_offer 应属于合法下行信封类型: %v", err)
	}
	if err := link.onDownlink(env); err != nil {
		t.Fatalf("relay_offer 处理失败: %v", err)
	}
	if called != 1 || gotBody["enabled"] != false {
		t.Fatalf("OnRelayOffer 未正确回调: called=%d body=%v", called, gotBody)
	}
	snap := store.Snapshot()
	if len(snap.PendingCommands) != 0 {
		t.Fatalf("relay_offer 绝不能进入 pending 命令队列: %+v", snap.PendingCommands)
	}
	if snap.DownCursor != "srv-relay-1" {
		t.Fatalf("游标未推进: %s", snap.DownCursor)
	}

	// 未注册回调时也应正常 advance 不报错、不入 pending。
	link.opts.OnRelayOffer = nil
	raw2, _ := json.Marshal(downEnv("srv-relay-2", "relay_offer", map[string]any{"enabled": true}))
	env2, err := envelope.Decode(raw2)
	if err != nil {
		t.Fatal(err)
	}
	if err := link.onDownlink(env2); err != nil {
		t.Fatalf("nil 回调的 relay_offer 也应正常消化: %v", err)
	}
	if snap = store.Snapshot(); len(snap.PendingCommands) != 0 || snap.DownCursor != "srv-relay-2" {
		t.Fatalf("nil 回调时游标/pending 状态异常: %+v", snap)
	}
}
