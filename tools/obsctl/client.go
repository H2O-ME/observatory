package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const chunkSize = 1024 * 1024

var terminalStatuses = map[string]bool{
	"ok": true, "error": true, "timeout": true, "cancelled": true, "failed": true, "unconfirmed": true,
}

type Config struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
}

func configPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".obsctl.json")
}

func loadConfig() Config {
	cfg := Config{}
	if b, err := os.ReadFile(configPath()); err == nil {
		_ = json.Unmarshal(b, &cfg)
	}
	if v := strings.TrimSpace(os.Getenv("OBS_API_BASE")); v != "" {
		cfg.BaseURL = v
	}
	if v := strings.TrimSpace(os.Getenv("OBS_API_KEY")); v != "" {
		cfg.APIKey = v
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return cfg
}

func saveConfig(cfg Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(configPath(), b, 0600)
}

type Client struct {
	baseURL string
	apiKey  string
	hc      *http.Client
}

func newClient(cfg Config) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("缺少控制台地址：用 --base <url> 指定，或设环境变量 OBS_API_BASE")
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("缺少 API Key：设环境变量 OBS_API_KEY，或运行 obs auth --key <API_KEY> --base <控制台地址> 保存到本地配置")
	}
	// 直连，不读 HTTP_PROXY 环境变量（避开本机代理 fake-ip / TUN 干扰）
	tr := &http.Transport{Proxy: nil}
	return &Client{
		baseURL: cfg.BaseURL,
		apiKey:  cfg.APIKey,
		hc:      &http.Client{Transport: tr, Timeout: 60 * time.Second},
	}, nil
}

type envelope struct {
	Code         string          `json:"code"`
	Message      string          `json:"message"`
	Data         json.RawMessage `json:"data"`
	ServerTimeMS int64           `json:"server_time_ms"`
}

func (c *Client) raw(method, path string, body []byte, contentType string, timeout time.Duration) (int, http.Header, []byte, error) {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
		if err != nil {
			cancel()
			return 0, nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
		req.Header.Set("Accept", "*/*")
		if body != nil {
			ct := contentType
			if ct == "" {
				ct = "application/json"
			}
			req.Header.Set("Content-Type", ct)
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			time.Sleep(time.Duration(1+attempt*2) * time.Second)
			continue
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if err != nil {
			lastErr = err
			time.Sleep(time.Second)
			continue
		}
		if resp.StatusCode == 401 || resp.StatusCode == 410 || resp.StatusCode == 422 || resp.StatusCode == 400 {
			var env envelope
			msg := strings.TrimSpace(string(b))
			if json.Unmarshal(b, &env) == nil && env.Message != "" {
				msg = env.Message
			}
			return resp.StatusCode, resp.Header, b, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
		}
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
			time.Sleep(time.Duration(1+attempt) * time.Second)
			continue
		}
		return resp.StatusCode, resp.Header, b, nil
	}
	return -1, nil, nil, lastErr
}

func (c *Client) call(method, path string, reqBody any, timeout time.Duration) (json.RawMessage, int64, error) {
	var payload []byte
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return nil, 0, err
		}
		payload = b
	}
	_, _, raw, err := c.raw(method, path, payload, "application/json", timeout)
	if err != nil {
		return nil, 0, err
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, 0, fmt.Errorf("响应非 JSON: %s", truncateStr(string(raw), 200))
	}
	if env.Code != "" && env.Code != "OK" {
		return nil, env.ServerTimeMS, fmt.Errorf("%s: %s", env.Code, env.Message)
	}
	return env.Data, env.ServerTimeMS, nil
}

func (c *Client) uploadFile(deviceUID, remotePath string, local []byte, appendMode bool) (int64, error) {
	total := len(local)
	remoteOffset := 0
	if appendMode && total > 0 {
		sz, err := c.remoteFileSize(deviceUID, remotePath)
		if err == nil {
			remoteOffset = sz
		}
	}
	if total == 0 {
		u := fmt.Sprintf("/api/v1/devices/%s/files/raw?path=%s&offset=%d&truncate=true", url.PathEscape(deviceUID), url.QueryEscape(remotePath), remoteOffset)
		_, _, _, err := c.raw("PUT", u, []byte{}, "application/octet-stream", 90*time.Second)
		if err != nil {
			return 0, err
		}
		return 0, nil
	}
	first := true
	for pos := 0; pos < total; pos += chunkSize {
		end := pos + chunkSize
		if end > total {
			end = total
		}
		trunc := "false"
		if first && !appendMode {
			trunc = "true"
		}
		u := fmt.Sprintf("/api/v1/devices/%s/files/raw?path=%s&offset=%d&truncate=%s",
			url.PathEscape(deviceUID), url.QueryEscape(remotePath), remoteOffset, trunc)
		_, _, _, err := c.raw("PUT", u, local[pos:end], "application/octet-stream", 90*time.Second)
		if err != nil {
			return 0, fmt.Errorf("上传分片 offset=%d 失败: %w", remoteOffset, err)
		}
		remoteOffset += end - pos
		first = false
	}
	return int64(remoteOffset), nil
}

func (c *Client) remoteFileSize(deviceUID, remotePath string) (int, error) {
	u := fmt.Sprintf("/api/v1/devices/%s/files/raw?path=%s&offset=0&length=1", url.PathEscape(deviceUID), url.QueryEscape(remotePath))
	_, hdr, _, err := c.raw("GET", u, nil, "", 30*time.Second)
	if err != nil {
		return 0, err
	}
	var sz int
	fmt.Sscanf(hdr.Get("X-File-Size"), "%d", &sz)
	return sz, nil
}

func (c *Client) downloadFileTo(deviceUID, remotePath, localPath string) (int64, error) {
	f, err := os.Create(localPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	offset := int64(0)
	for {
		u := fmt.Sprintf("/api/v1/devices/%s/files/raw?path=%s&offset=%d&length=%d",
			url.PathEscape(deviceUID), url.QueryEscape(remotePath), offset, chunkSize)
		_, hdr, data, err := c.raw("GET", u, nil, "", 60*time.Second)
		if err != nil {
			return offset, err
		}
		if len(data) > 0 {
			if _, err := f.Write(data); err != nil {
				return offset, err
			}
			offset += int64(len(data))
		}
		if hdr.Get("X-Eof") == "1" || len(data) == 0 {
			break
		}
	}
	return offset, nil
}

func (c *Client) fileOp(deviceUID, op, path string) (map[string]any, error) {
	data, _, err := c.call("POST", fmt.Sprintf("/api/v1/devices/%s/files/op", url.PathEscape(deviceUID)),
		map[string]any{"op": op, "path": path}, 45*time.Second)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	if inner, ok := out["data"].(map[string]any); ok {
		return inner, nil
	}
	return out, nil
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
