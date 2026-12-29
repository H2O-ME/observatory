// Package envelope 是协议 v3 信封的 Go 移植（与 agent/observatory_agent/core/envelope.py
// 同构；任何字段改动必须先改双方并过 golden fixtures）。
//
// 阶段 1 不实现二进制帧（控制画面/管道），binary 帧由链路层记日志丢弃。
package envelope

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// ProtocolVersion 与服务端/Python 端一一对应；不匹配即拒收。
	ProtocolVersion = 3
	// BatchMaxItems HTTP 载体单批上限（服务端 hold ≤20s，批太大撑爆单请求）。
	BatchMaxItems = 64
	// MaxEnvelopeBytes 单信封 JSON 硬上限；超过 = 协议误用（大对象走帧上传，阶段 1 无）。
	MaxEnvelopeBytes = 1 << 20
)

// 上行/下行类型集合（envelope.py:52-58）。
var (
	UplinkTypes = map[string]bool{
		"hello": true, "heartbeat": true, "result": true, "event": true,
		"control_frame": true, "uninstall_ack": true, "pong": true,
	}
	DownlinkTypes = map[string]bool{
		"welcome": true, "config": true, "command": true, "control": true,
		"ping": true, "pong": true, "update_offer": true, "uninstall": true,
		"relay_offer": true,
	}
)

// ErrEnvelope 信封不合法（缺字段、版本不符、类型错误、超限）。
type ErrEnvelope struct{ Msg string }

func (e *ErrEnvelope) Error() string { return e.Msg }

func envErrf(format string, args ...any) error {
	return &ErrEnvelope{Msg: fmt.Sprintf(format, args...)}
}

// Envelope 一个 v3 信封。JSON 键序固定为 v,id,t,ts_ms,body（与 Python to_dict 一致）。
type Envelope struct {
	ID   string         `json:"-"`
	Type string         `json:"-"`
	TsMS int64          `json:"-"`
	Body map[string]any `json:"-"`
}

type wireEnvelope struct {
	V    int            `json:"v"`
	ID   string         `json:"id"`
	Type string         `json:"t"`
	TsMS int64          `json:"ts_ms"`
	Body map[string]any `json:"body"`
}

func wire(e *Envelope) wireEnvelope {
	if e.Body == nil {
		return wireEnvelope{ProtocolVersion, e.ID, e.Type, e.TsMS, map[string]any{}}
	}
	return wireEnvelope{ProtocolVersion, e.ID, e.Type, e.TsMS, e.Body}
}

// NewID 幂等键（uuid4 规范字符串）。重投必须复用原 id。
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand 失败仅见于系统熵源故障
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NewEnvelope 构造信封；body 为 nil 时按空对象处理，msgID 为空时生成 uuid4。
func NewEnvelope(kind string, body map[string]any, tsMS int64, msgID string) *Envelope {
	if body == nil {
		body = map[string]any{}
	}
	if msgID == "" {
		msgID = NewID()
	}
	return &Envelope{ID: msgID, Type: kind, TsMS: tsMS, Body: body}
}

// IsKnownType / IsDownlinkType 方向校验；未知类型合法（忽略且可观测）。
func IsKnownType(kind string) bool    { return UplinkTypes[kind] || DownlinkTypes[kind] }
func IsDownlinkType(kind string) bool { return DownlinkTypes[kind] }

// ValidateDirection 方向不符 = 对端实现错，直接报错；allowUnknown 时未知类型放行。
func ValidateDirection(e *Envelope, downlink, allowUnknown bool) error {
	if allowUnknown && !IsKnownType(e.Type) {
		return nil
	}
	allowed := UplinkTypes
	if downlink {
		allowed = DownlinkTypes
	}
	if !allowed[e.Type] {
		if downlink {
			return envErrf("信封类型 %q 不属于下行类型集合", e.Type)
		}
		return envErrf("信封类型 %q 不属于上行类型集合", e.Type)
	}
	return nil
}

// 数字/字符串严格校验（对齐 Python isinstance 校验，浮点/布尔一律拒绝）。

func asInt64(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil {
		return 0, false // "1.0"/"1e3" 等：Python isinstance(int) 同样拒绝
	}
	return i, true
}

func asString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

// versionEquals3 对齐 Python `v != 3` 的数值相等语义（json.Number 已排除布尔）。
func versionEquals3(v any) bool {
	if i, ok := asInt64(v); ok {
		return i == ProtocolVersion
	}
	if n, ok := v.(json.Number); ok {
		f, err := n.Float64()
		return err == nil && f == float64(ProtocolVersion)
	}
	return false
}

// decodeStrict 解析 JSON 并保留数字精度；对齐 json.loads 的整段解析语义（拒绝尾随内容）。
func decodeStrict(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, envErrf("不是合法 JSON: %v", err)
	}
	// 必须读到 EOF；dec.More() 对尾随的 ']' / '}' 会返回 false，放行非法尾随内容。
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, envErrf("JSON 之后存在尾随内容")
	}
	return m, nil
}

// envelopeFromMap 严格校验并还原信封（envelope.py:148-174 逐条对齐）。
func envelopeFromMap(m map[string]any) (*Envelope, error) {
	v, ok := m["v"]
	if !ok {
		return nil, envErrf("协议版本不符：期望 %d，收到缺失", ProtocolVersion)
	}
	// Python `version != PROTOCOL_VERSION` 是数值相等比较：3.0 合法、True/字符串非法。
	if !versionEquals3(v) {
		return nil, envErrf("协议版本不符：期望 %d，收到 %v", ProtocolVersion, v)
	}
	id, ok := asString(m["id"])
	if !ok || strings.TrimSpace(id) == "" {
		return nil, envErrf("信封缺少 id")
	}
	kind, ok := asString(m["t"])
	if !ok || strings.TrimSpace(kind) == "" {
		return nil, envErrf("信封缺少 t")
	}
	tsRaw, present := m["ts_ms"]
	if !present {
		return nil, envErrf("信封 ts_ms 非法：缺失")
	}
	ts, isInt := asInt64(tsRaw)
	if !isInt || ts < 0 {
		return nil, envErrf("信封 ts_ms 非法：%v", tsRaw)
	}
	body := map[string]any{}
	if bRaw, ok := m["body"]; ok && bRaw != nil {
		bm, isObj := bRaw.(map[string]any)
		if !isObj {
			return nil, envErrf("信封 body 必须是对象")
		}
		body = bm
	}
	return &Envelope{ID: id, Type: kind, TsMS: ts, Body: normalizeNumbers(body).(map[string]any)}, nil
}

// normalizeNumbers 把 decodeStrict 为严格校验保留的 json.Number 还原成原生
// Go 数值（整数 int64 / 小数 float64）。信封顶层字段在校验期仍用 json.Number
// 区分 int 与 3.0/布尔；body 进入业务层后与 json.Unmarshal 的契约一致，
// 否则 config.IntSetting、capture.mapInt、command intField、link.intFromAny
// 等只认 float64/int64 的读取方会静默丢弃服务端数值（control_max_width 等）。
func normalizeNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x
	case map[string]any:
		for key, item := range x {
			x[key] = normalizeNumbers(item)
		}
		return x
	case []any:
		for i, item := range x {
			x[i] = normalizeNumbers(item)
		}
		return x
	default:
		return v
	}
}

// Decode 解码单个信封（JSON 文本/字节）。
func Decode(raw []byte) (*Envelope, error) {
	m, err := decodeStrict(raw)
	if err != nil {
		return nil, err
	}
	return envelopeFromMap(m)
}

// Encode 编码单个信封；超过 1 MiB 视为协议误用。
func Encode(e *Envelope) ([]byte, error) {
	if e == nil {
		return nil, envErrf("信封为空")
	}
	if e.ID == "" || e.Type == "" || e.TsMS < 0 {
		return nil, envErrf("信封缺少 id/t 或 ts_ms 非法")
	}
	blob, err := json.Marshal(wire(e))
	if err != nil {
		return nil, envErrf("信封编码失败: %v", err)
	}
	if len(blob) > MaxEnvelopeBytes {
		return nil, envErrf("信封过大：%d > %d 字节", len(blob), MaxEnvelopeBytes)
	}
	return blob, nil
}

// UnmarshalJSON 供状态文件/批次内嵌反序列化复用（同一套严格校验）。
func (e *Envelope) UnmarshalJSON(data []byte) error {
	m, err := decodeStrict(data)
	if err != nil {
		return err
	}
	env, err := envelopeFromMap(m)
	if err != nil {
		return err
	}
	*e = *env
	return nil
}

// MarshalJSON 输出 v,id,t,ts_ms,body 键序的紧凑 JSON。
func (e *Envelope) MarshalJSON() ([]byte, error) {
	if e.ID == "" || e.Type == "" || e.TsMS < 0 {
		return nil, envErrf("信封缺少 id/t 或 ts_ms 非法")
	}
	return json.Marshal(wire(e))
}

// 批次 -----------------------------------------------------------------------

// DownlinkBatch HTTP 载体的下行批次（响应体）。
type DownlinkBatch struct {
	Items        []*Envelope `json:"-"`
	AckID        string      `json:"-"`
	ServerTimeMS int64       `json:"-"`
}

// ParseDownlinkBatch 解析响应体；v 不符/条目非法 → 整批报错重试（不静默丢下行）。
func ParseDownlinkBatch(raw []byte) (*DownlinkBatch, error) {
	m, err := decodeStrict(raw)
	if err != nil {
		return nil, err
	}
	if v, ok := m["v"]; ok {
		if !versionEquals3(v) {
			return nil, envErrf("下行批次协议版本不符：%v", v)
		}
	}
	itemsRaw, ok := m["items"]
	if !ok || itemsRaw == nil {
		itemsRaw = []any{}
	}
	list, ok := itemsRaw.([]any)
	if !ok {
		return nil, envErrf("下行批次 items 必须是数组")
	}
	batch := &DownlinkBatch{Items: make([]*Envelope, 0, len(list))}
	for i, itemRaw := range list {
		itemMap, ok := itemRaw.(map[string]any)
		if !ok {
			return nil, envErrf("下行批次第 %d 条不是对象", i)
		}
		env, err := envelopeFromMap(itemMap)
		if err != nil {
			return nil, envErrf("下行批次第 %d 条: %v", i, err)
		}
		if err := ValidateDirection(env, true, true); err != nil {
			return nil, envErrf("下行批次第 %d 条: %v", i, err)
		}
		batch.Items = append(batch.Items, env)
	}
	// ack_id / server_time_ms：非法一律容错默认（envelope.py:287-293）。
	if ack, ok := asString(m["ack_id"]); ok {
		batch.AckID = ack
	}
	if st, isInt := asInt64(m["server_time_ms"]); isInt && st >= 0 {
		batch.ServerTimeMS = st
	}
	return batch, nil
}

// UplinkBatch HTTP 载体的上行批次（请求体）。
type UplinkBatch struct {
	LastAckID string      `json:"last_ack_id"`
	Items     []*Envelope `json:"items"`
}

func (b *UplinkBatch) MarshalJSON() ([]byte, error) {
	items := make([]json.RawMessage, 0, len(b.Items))
	for i, e := range b.Items {
		if err := ValidateDirection(e, false, false); err != nil {
			return nil, envErrf("上行批次第 %d 条: %v", i, err)
		}
		blob, err := Encode(e)
		if err != nil {
			return nil, envErrf("上行批次第 %d 条: %v", i, err)
		}
		items = append(items, json.RawMessage(blob))
	}
	return json.Marshal(struct {
		V         int               `json:"v"`
		LastAckID string            `json:"last_ack_id"`
		Items     []json.RawMessage `json:"items"`
	}{ProtocolVersion, b.LastAckID, items})
}

// BuildUplinkBatch 构造上行批次；超过 BatchMaxItems 直接拒绝。
func BuildUplinkBatch(items []*Envelope, lastAckID string) ([]byte, error) {
	if len(items) > BatchMaxItems {
		return nil, envErrf("单批信封过多：%d > %d", len(items), BatchMaxItems)
	}
	return json.Marshal(&UplinkBatch{LastAckID: lastAckID, Items: items})
}
