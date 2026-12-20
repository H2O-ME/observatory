// 入网注册（link.py:857-918 的移植）：链路上线之前的一次性动作。
package link

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

// EnrollParams 入网注册参数。
type EnrollParams struct {
	DeviceUID    string
	HostUID      string // 同机主机身份（Go 伴生挂到主机卡片用）
	AgentImpl    string // "go"（服务端标记受控端实现类型）
	Hostname     string
	OSName       string
	OSVersion    string
	Arch         string
	AgentVersion string
	Sysinfo      map[string]any
	Sessions     []map[string]any
	Code         string // 部署准入密钥原文；空则绝不发送该字段
	BootID       string
}

// EnrollResult 注册响应中的关键字段。
type EnrollResult struct {
	Token         string
	BaseURLs      []string
	ServerVersion string
	Raw           map[string]any
}

// Enroll 注册**不需要**设备凭据（0.3.7/P4）：服务端按 uid 自动建立或复用设备
// 记录并下发新的设备令牌；uid 只是标识符，不是秘密。
func (c *Client) Enroll(ctx context.Context, p EnrollParams) (*EnrollResult, error) {
	body := map[string]any{
		"uid":           p.DeviceUID,
		"hostname":      p.Hostname,
		"os_name":       p.OSName,
		"os_version":    p.OSVersion,
		"arch":          p.Arch,
		"agent_version": p.AgentVersion,
		"sysinfo":       orEmptyMap(p.Sysinfo),
		"sessions":      orEmptySlice(p.Sessions),
	}
	if impl := strings.TrimSpace(p.AgentImpl); impl != "" {
		body["agent_impl"] = impl
	}
	if host := strings.TrimSpace(p.HostUID); host != "" {
		body["host_uid"] = host
	}
	if admission := strings.TrimSpace(p.Code); admission != "" {
		body[EnrollCodeField] = admission
	}
	if p.BootID != "" {
		body["boot_id"] = p.BootID
	}
	blob, err := json.Marshal(body)
	if err != nil {
		return nil, Unavailable("注册请求序列化失败: %v", err)
	}
	resp, err := c.Request(ctx, http.MethodPost, EnrollPath, blob, EnrollTimeS, nil)
	if err != nil {
		return nil, err
	}
	if err := RaiseForStatus(resp, nil, "enroll"); err != nil {
		return nil, err
	}
	var data map[string]any
	if err := json.Unmarshal(resp.Body, &data); err != nil || data == nil {
		return nil, Unavailable("注册响应不是 JSON 对象: %v", err)
	}
	result := &EnrollResult{Raw: data}
	if token, ok := data["token"].(string); ok && token != "" {
		result.Token = token
		c.SetToken(token)
	}
	if urls, ok := data["base_urls"].([]any); ok && len(urls) > 0 {
		parsed := make([]string, 0, len(urls))
		for _, u := range urls {
			if s, ok := u.(string); ok && s != "" {
				parsed = append(parsed, s)
			}
		}
		if len(parsed) > 0 {
			result.BaseURLs = parsed
			c.SetBaseURLs(parsed)
		}
	}
	if sv, ok := data["server_version"].(string); ok {
		result.ServerVersion = sv
	}
	return result, nil
}

func orEmptyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func orEmptySlice(s []map[string]any) []map[string]any {
	if s == nil {
		return []map[string]any{}
	}
	return s
}
