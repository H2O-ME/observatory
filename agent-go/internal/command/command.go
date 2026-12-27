// Package command 命令分发与受控端侧幂等（规格 C3/§5.3；commands.py 移植）。
// 同一个 command.id 只真正执行一次，重复投递返回同一份回执；执行中的并发
// 重投返回 IN_FLIGHT 占位回执（不写缓存）；未注册类型产出可观测失败回执。
package command

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
)

// 错误码（与规格 §5.5 对齐；commands.py:32-44）。
const (
	ERROR_UNSUPPORTED = "UNSUPPORTED"
	ERROR_BAD_REQUEST = "BAD_REQUEST"
	ERROR_INTERNAL    = "INTERNAL"
	ERROR_TIMEOUT     = "TIMEOUT"
	ERROR_IN_FLIGHT   = "IN_FLIGHT"
)

// DefaultReceiptCache 回执缓存上限（commands.py:43）。
const DefaultReceiptCache = 1024

// Command 一条下行命令（command 信封 body）。
// deadline_ms 是**相对毫秒预算**非绝对时间戳（commands.py:50-55）；ts_ms 必须
// 与判断时钟同源（Go 统一用 time.Now().UnixMilli()，单一时间源结构上不可能
// 出 0.3.20 的时钟错配）。
type Command struct {
	ID         string
	Type       string
	Payload    map[string]any
	DeadlineMS int64 // 0 = 无预算
	ReceivedAt int64 // 接收时刻（本机时钟）
}

// commandEnvelope 下行 command 信封 body 的原始形态。
// DeadlineMS 用 RawMessage 容错：字段类型不符（字符串/小数/bool/对象）时
// 只视为无预算，绝不能让整个命令解析失败（commands.py:78-81 同语义）。
type commandEnvelope struct {
	CommandID  string          `json:"command_id"`
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	Payload    map[string]any  `json:"payload"`
	DeadlineMS json.RawMessage `json:"deadline_ms"`
}

// parseDeadlineMS 从原始 JSON 值容错解析正整数预算；任何非正整数或类型
// 不符（字符串 "30000"、小数 30000.5、bool、<=0、null）一律返回 0=无预算。
func parseDeadlineMS(raw json.RawMessage) int64 {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return 0
	}
	positiveInt := func(f float64) int64 {
		if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f >= float64(math.MaxInt64) {
			return 0
		}
		return int64(f)
	}
	switch v := value.(type) {
	case json.Number:
		text := v.String()
		if strings.ContainsAny(text, ".eE") {
			f, err := strconv.ParseFloat(text, 64)
			if err != nil {
				return 0
			}
			return positiveInt(f)
		}
		i, err := strconv.ParseInt(text, 10, 64)
		if err != nil || i <= 0 {
			return 0
		}
		return i
	case float64:
		return positiveInt(v)
	case int64:
		if v > 0 {
			return v
		}
		return 0
	case int:
		if v > 0 {
			return int64(v)
		}
		return 0
	default:
		return 0
	}
}

// ParseCommand 从信封 body 构造；结构错误抛错（commands.py:64-88 同语义）。
func ParseCommand(body map[string]any, receivedAt int64) (*Command, error) {
	if body == nil {
		return nil, fmt.Errorf("命令 body 必须是对象")
	}
	blob, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("命令 body 序列化失败: %w", err)
	}
	var raw commandEnvelope
	if err := json.Unmarshal(blob, &raw); err != nil {
		return nil, fmt.Errorf("命令 body 解析失败: %w", err)
	}
	id := raw.CommandID
	if id == "" {
		id = raw.ID
	}
	if id == "" {
		return nil, fmt.Errorf("命令缺少 command_id")
	}
	if raw.Type == "" {
		return nil, fmt.Errorf("命令缺少 type")
	}
	if raw.Payload == nil {
		raw.Payload = map[string]any{}
	}
	return &Command{
		ID:         id,
		Type:       raw.Type,
		Payload:    raw.Payload,
		DeadlineMS: parseDeadlineMS(raw.DeadlineMS),
		ReceivedAt: receivedAt,
	}, nil
}

// RemainingMS 距离预算耗尽的毫秒数；无预算或缺少接收时刻返回 -1。
func (c *Command) RemainingMS(nowMS int64) int64 {
	if c.DeadlineMS <= 0 || c.ReceivedAt <= 0 {
		return -1
	}
	return max(0, c.ReceivedAt+c.DeadlineMS-nowMS)
}

// IsExpired 是否已超出执行预算（A6：预算是硬上限）；无预算或缺少接收时刻
// 一律不视为过期（commands.py:91-97 同语义）。
func (c *Command) IsExpired(nowMS int64) bool {
	if c.DeadlineMS <= 0 || c.ReceivedAt <= 0 {
		return false
	}
	return nowMS > c.ReceivedAt+c.DeadlineMS
}

// ExpiredResult 预算已耗尽的回执（A6）：明确的 TIMEOUT，绝不执行动作。
func ExpiredResult(c *Command) *Result {
	return &Result{
		OK:        false,
		Error:     fmt.Sprintf("命令超出执行预算（deadline_ms=%d），未执行；如仍需执行请重新下发命令", c.DeadlineMS),
		ErrorCode: ERROR_TIMEOUT,
	}
}

// Result 命令执行结果；ToBody 产出上行 result 信封的 body。
type Result struct {
	OK        bool
	Result    map[string]any
	Error     string
	ErrorCode string
}

// ToBody 上行 result 信封 body（commands.py:145-160，逐字段一致）。
func (r *Result) ToBody(commandID string, deviceTimeMS, elapsedMS int64) map[string]any {
	return map[string]any{
		"command_id":     commandID,
		"ok":             r.OK,
		"result":         r.Result,
		"error":          r.Error,
		"error_code":     r.ErrorCode,
		"elapsed_ms":     elapsedMS,
		"device_time_ms": deviceTimeMS,
	}
}

// Handler 命令处理器（同步；耗时执行放自己的 goroutine/线程由实现方决定）。
type Handler func(cmd *Command) *Result

// Dispatcher 命令类型 → 处理器，带 command.id 回执缓存（F38：全程持锁）。
type Dispatcher struct {
	mu       sync.Mutex
	handlers map[string]Handler
	receipts map[string]*Result // FIFO 缓存
	inflight map[string]bool
	order    []string // receipts 的 FIFO 淘汰序
	max      int
}

// NewDispatcher 构建分发器。
func NewDispatcher(maxReceipts int) *Dispatcher {
	if maxReceipts <= 0 {
		maxReceipts = DefaultReceiptCache
	}
	return &Dispatcher{
		handlers: map[string]Handler{},
		receipts: map[string]*Result{},
		inflight: map[string]bool{},
		max:      maxReceipts,
	}
}

// Register 注册处理器（覆盖同名）。
func (d *Dispatcher) Register(commandType string, h Handler) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.handlers[commandType] = h
	log.Printf("命令处理器已注册：%s", commandType)
}

// Dispatch 执行一条命令；同 id 重复投递返回第一次的回执，不重复执行。
func (d *Dispatcher) Dispatch(cmd *Command) *Result {
	d.mu.Lock()
	cached, hit := d.receipts[cmd.ID]
	busy := !hit && d.inflight[cmd.ID]
	if !hit && !busy {
		d.inflight[cmd.ID] = true
	}
	d.mu.Unlock()

	if hit {
		log.Printf("命令 %s 重复投递，返回既有回执（不重复执行）", cmd.ID)
		return cached
	}
	if busy {
		log.Printf("命令 %s 正在执行中（并发重投），返回占位回执", cmd.ID)
		return &Result{
			OK:        false,
			Error:     "命令正在执行中，请等待执行完成后重投获取正式回执",
			ErrorCode: ERROR_IN_FLIGHT,
		}
	}
	defer func() {
		d.mu.Lock()
		delete(d.inflight, cmd.ID)
		d.mu.Unlock()
	}()

	var result *Result
	handler, known := func() (Handler, bool) {
		d.mu.Lock()
		defer d.mu.Unlock()
		h, ok := d.handlers[cmd.Type]
		return h, ok
	}()
	switch {
	case !known:
		log.Printf("命令 %s 类型 %s 无处理器", cmd.ID, cmd.Type)
		result = &Result{OK: false, Error: "不支持的命令类型: " + cmd.Type, ErrorCode: ERROR_UNSUPPORTED}
	default:
		result = d.invoke(handler, cmd)
	}

	d.mu.Lock()
	// 失败回执同样入缓存：服务端重投拿到同一份失败，不重复执行。
	// 若超时看门狗已用 Abandon 记下回执，迟到的处理器结果不覆盖它。
	if _, exists := d.receipts[cmd.ID]; !exists {
		d.rememberLocked(cmd.ID, result)
	}
	d.mu.Unlock()
	return result
}

// Abandon 放弃等待一个挂死的命令处理器（worker 看门狗超时用）：清掉
// inflight 并把 fallback 记为正式回执，之后同一 command_id 重投直接返回该
// 回执（不会再执行一次，也不会得到 IN_FLIGHT 占位而被结算成失败）。
// 若处理器恰好在同一瞬间完成并已写入正式回执，以正式回执为准。
func (d *Dispatcher) Abandon(cmdID string, fallback *Result) *Result {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.inflight, cmdID)
	if cached, ok := d.receipts[cmdID]; ok {
		return cached
	}
	d.rememberLocked(cmdID, fallback)
	return fallback
}

// rememberLocked 调用方持 d.mu：写入回执并按 FIFO 淘汰最旧。
func (d *Dispatcher) rememberLocked(cmdID string, result *Result) {
	d.receipts[cmdID] = result
	d.order = append(d.order, cmdID)
	for len(d.order) > d.max {
		evicted := d.order[0]
		d.order = d.order[1:]
		delete(d.receipts, evicted)
	}
}

// invoke 处理器 panic 变可观测回执（C6：绝不静默）。
func (d *Dispatcher) invoke(h Handler, cmd *Command) (result *Result) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("命令 %s 类型 %s 执行 panic: %v", cmd.ID, cmd.Type, r)
			result = &Result{OK: false, Error: fmt.Sprintf("panic: %v", r), ErrorCode: ERROR_INTERNAL}
		}
	}()
	return h(cmd)
}
