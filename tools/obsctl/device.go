package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

type Device struct {
	UID         string         `json:"uid"`
	Name        string         `json:"name"`
	Note        string         `json:"note"`
	Hostname    string         `json:"hostname"`
	AgentVer    string         `json:"agent_version"`
	AgentImpl   string         `json:"agent_impl"`
	HostUID     string         `json:"host_uid"`
	Presence    map[string]any `json:"presence"`
	Cap         map[string]any `json:"capabilities"`
	Capture     map[string]any `json:"capture"`
	raw         map[string]any
}

func (d Device) label() string {
	if d.Note != "" {
		return d.Note
	}
	if d.Name != "" {
		return d.Name
	}
	if d.Hostname != "" {
		return d.Hostname
	}
	return d.UID
}

func (d Device) isGo() bool {
	return strings.EqualFold(d.AgentImpl, "go") || strings.HasSuffix(d.UID, "-G")
}

// withGoTarget 在 --go 时把匹配到的主机行替换为该主机的 Go 伴生 UID（<uid>-G）。
func (c *Client) withGoTarget(d Device) Device {
	if !d.isGo() {
		d.UID = d.UID + "-G"
		d.AgentImpl = "go"
	}
	return d
}

func (d Device) state() string {
	if d.Presence == nil {
		return "?"
	}
	s := fmt.Sprint(d.Presence["state"])
	if s == "" || s == "<nil>" {
		return "?"
	}
	return s
}

func (d Device) transport() string {
	if d.Presence == nil {
		return "?"
	}
	s := fmt.Sprint(d.Presence["transport"])
	if s == "" || s == "<nil>" {
		return "?"
	}
	return s
}

func (c *Client) listDevices() ([]Device, error) {
	data, _, err := c.call("GET", "/api/v1/devices", nil, 30*1e9)
	if err != nil {
		return nil, err
	}
	var items []map[string]any
	if err := json.Unmarshal(data, &items); err != nil {
		var wrap struct {
			Devices []map[string]any `json:"devices"`
			Items   []map[string]any `json:"items"`
		}
		if err2 := json.Unmarshal(data, &wrap); err2 != nil {
			return nil, err
		}
		items = wrap.Devices
		if len(items) == 0 {
			items = wrap.Items
		}
	}
	out := make([]Device, 0, len(items))
	for _, m := range items {
		b, _ := json.Marshal(m)
		var d Device
		_ = json.Unmarshal(b, &d)
		d.raw = m
		out = append(out, d)
	}
	return out, nil
}

// resolveDevice 支持传完整 UID（OBS- 开头）或备注名/主机名子串（如 mr、八班）。
// goOnly/hostOnly 用于消歧同机的 Go 伴生端和 Python 主机。
func (c *Client) resolveDevice(query string, goOnly, hostOnly bool) (Device, error) {
	devs, err := c.listDevices()
	if err != nil {
		return Device{}, err
	}
	filter := func(d Device) bool {
		if goOnly && !d.isGo() {
			return false
		}
		if hostOnly && d.isGo() {
			return false
		}
		return true
	}
	for _, d := range devs {
		if strings.EqualFold(d.UID, query) {
			return d, nil
		}
	}
	// Go 伴生端不在 /devices 主列表里，藏在主机详情的 device.go 字段（uid 形如 <host>-G）。
	if goOnly {
		for _, d := range devs {
			if strings.EqualFold(d.UID+"-G", query) {
				gd := d
				gd.UID = d.UID + "-G"
				gd.AgentImpl = "go"
				return gd, nil
			}
		}
	}

	q := strings.ToLower(query)
	var exact, partial []Device
	for _, d := range devs {
		if !filter(d) {
			continue
		}
		fields := []string{strings.ToLower(d.Note), strings.ToLower(d.Name), strings.ToLower(d.Hostname)}
		matchedExact, matchedPart := false, false
		for _, f := range fields {
			if f == "" {
				continue
			}
			if f == q {
				matchedExact = true
			}
			if strings.Contains(f, q) {
				matchedPart = true
			}
		}
		if matchedExact {
			exact = append(exact, d)
		} else if matchedPart {
			partial = append(partial, d)
		}
	}

	pickFrom := func(cands []Device) (Device, bool) {
		if len(cands) == 0 {
			return Device{}, false
		}
		// 同机主机与 Go 伴生端同时命中时，默认优先 Python 主机行（服务端会按 go_features 归属转发）
		if !goOnly {
			var hosts []Device
			for _, d := range cands {
				if !d.isGo() {
					hosts = append(hosts, d)
				}
			}
			if len(hosts) > 0 {
				cands = hosts
			}
		}
		if len(cands) == 1 {
			return cands[0], true
		}
		// 同名多条且其中恰好一台在线：选在线那台
		var online []Device
		for _, d := range cands {
			if d.state() == "online" {
				online = append(online, d)
			}
		}
		if len(online) == 1 {
			return online[0], true
		}
		return Device{}, false
	}

	if d, ok := pickFrom(exact); ok {
		return d, nil
	}
	if len(exact) > 1 {
		return Device{}, ambiguousError(exact, query)
	}
	if d, ok := pickFrom(partial); ok {
		return d, nil
	}
	if len(partial) > 1 {
		return Device{}, ambiguousError(partial, query)
	}
	if goOnly && len(exact) == 0 {
		// 匹配主机名/note 但主机行里也有对应主机的场景已由 partial 覆盖；兜底拼接 -G
		return Device{}, fmt.Errorf("找不到匹配 %q 的 Go 伴生端设备", query)
	}
	return Device{}, fmt.Errorf("找不到匹配 %q 的设备（可用 obs devices 查看备注名）", query)
}

func ambiguousError(cands []Device, q string) error {
	var lines []string
	for _, d := range cands {
		impl := "python"
		if d.isGo() {
			impl = "go"
		}
		lines = append(lines, fmt.Sprintf("  %s  (%s, %s, %s)", d.label(), d.UID, impl, d.state()))
	}
	return fmt.Errorf("查询词 %q 匹配到多台设备，请用更具体的备注名或加 --go/--host 消歧：\n%s", q, strings.Join(lines, "\n"))
}
