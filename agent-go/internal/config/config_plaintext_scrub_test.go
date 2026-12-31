package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHasPlaintextBaseURLs(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"plaintext", `{"token":"t","base_urls":["https://a.example"],"settings":{}}`, true},
		{"dpapiOnly", `{"token":"t","base_urls_dpapi":"AQID","settings":{}}`, false},
		{"null", `{"token":"t","base_urls":null}`, false},
		{"empty", `{"token":"t","base_urls":[]}`, false},
		{"corruptNoKey", `{"token":`, false},
		{"corruptWithKey", `{"token":"t","base_urls":["https://a.example"`, true},
	}
	for _, tc := range cases {
		if got := hasPlaintextBaseURLs([]byte(tc.raw)); got != tc.want {
			t.Fatalf("%s: hasPlaintextBaseURLs=%v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSaveDoesNotRotatePlaintextBaseURLsIntoBak(t *testing.T) {
	disableACL(t)
	dir := t.TempDir()
	p := Paths{
		DataDir:      dir,
		ConfigPath:   filepath.Join(dir, "config.json"),
		FallbackPath: filepath.Join(dir, "obs-config.json"),
	}
	legacy := `{"device_uid":"OBS-AAAAAAAAAAAA-G","host_uid":"OBS-AAAAAAAAAAAA","token":"tok-legacy","base_urls":["https://legacy-secret.example"],"settings":{}}`
	if err := os.WriteFile(p.ConfigPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := cfg.Save(p); err != nil {
		t.Fatalf("save: %v", err)
	}
	for _, name := range []string{p.ConfigPath, p.ConfigPath + ".bak"} {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", name, err)
		}
		text := string(raw)
		if strings.Contains(text, "legacy-secret") || strings.Contains(text, "https://") {
			t.Fatalf("%s 泄露明文 URL: %s", name, text)
		}
		obj, ok := parseConfigObject(raw)
		if !ok {
			t.Fatalf("%s 不是合法 JSON 对象: %s", name, text)
		}
		if got := strValue(obj, "token"); got != "tok-legacy" {
			t.Fatalf("%s token 应保留 tok-legacy: %q", name, got)
		}
		urls := extractBaseURLs(obj)
		if len(urls) != 1 || urls[0] != "https://legacy-secret.example" {
			t.Fatalf("%s 应能解密回读 URL: %v", name, urls)
		}
	}
}

func TestScrubLocalPlaintextArtifacts(t *testing.T) {
	disableACL(t)
	dir := t.TempDir()
	corruptPath := filepath.Join(dir, "config.json.corrupt-123")
	corruptBody := `{"device_uid":"OBS-AAAAAAAAAAAA-G","token":"tok-corrupt","base_urls":["https://corrupt-secret.example"],"settings":{}}`
	if err := os.WriteFile(corruptPath, []byte(corruptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	// 损坏到无法解析但字节上含明文 base_urls 的隔离文件应被直接删除。
	brokenPath := filepath.Join(dir, "config.json.corrupt-456")
	if err := os.WriteFile(brokenPath, []byte(`{"token":"tok-broken","base_urls":["https://broken-secret.example"`), 0o600); err != nil {
		t.Fatal(err)
	}
	staleTmp := filepath.Join(dir, "config.json.99999.tmp")
	if err := os.WriteFile(staleTmp, []byte(`{"partial":`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(staleTmp, old, old); err != nil {
		t.Fatal(err)
	}
	freshTmp := filepath.Join(dir, fmt.Sprintf("config.json.%d.tmp", os.Getpid()))
	if err := os.WriteFile(freshTmp, []byte(`{"in-progress":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	scrubLocalPlaintextArtifacts(dir)

	raw, err := os.ReadFile(corruptPath)
	if err != nil {
		t.Fatalf("隔离文件应保留（脱敏而非删除）: %v", err)
	}
	text := string(raw)
	if strings.Contains(text, "corrupt-secret") || strings.Contains(text, "https://") {
		t.Fatalf("隔离文件仍含明文 URL: %s", text)
	}
	obj, ok := parseConfigObject(raw)
	if !ok {
		t.Fatalf("脱敏后的隔离文件应为合法 JSON: %s", text)
	}
	if _, exists := obj["base_urls"]; exists {
		t.Fatalf("隔离文件不应保留 base_urls 键: %s", text)
	}
	if strValue(obj, "token") != "tok-corrupt" {
		t.Fatalf("隔离文件其它字段应保留: %s", text)
	}
	if _, err := os.Stat(brokenPath); !os.IsNotExist(err) {
		t.Fatalf("无法解析的明文隔离文件应被删除: stat err=%v", err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("超过 1 小时的陈旧 tmp 应被删除: stat err=%v", err)
	}
	if _, err := os.Stat(freshTmp); err != nil {
		t.Fatalf("新创建的 tmp 不应被删除: %v", err)
	}
}
