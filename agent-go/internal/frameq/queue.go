// Package frameq 待上传帧的磁盘队列：一帧一个 .jpg + .json 元数据，原子落盘；
// 服务重启后从磁盘恢复续传；上传成功/服务端明确拒绝后才删除。
//
// 与 Python 持久化 outbox 的帧条目对齐：帧上传幂等键 X-Frame-Id 随帧持久化，
// 至少一次投递；队列上限内丢弃最旧帧，避免断网时把磁盘写满。
package frameq

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
)

// 队列上限与 Python outbox 对齐（core/outbox.py OutboxLimits 默认值）。
const (
	DefaultMaxEntries = 2048
	DefaultMaxBytes   = 32 * 1024 * 1024
)

// Entry 一帧待上传图像与元数据（落盘 .json 内容）。
type Entry struct {
	ID         string `json:"id"`
	DeviceTSMS int64  `json:"device_ts_ms"`
	Kind       string `json:"kind"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	SessionID  int    `json:"session_id,omitempty"`
	Base       string `json:"-"` // 文件名前缀（不落盘，读盘时重建）
	Data       []byte `json:"-"`
}

// Queue 磁盘队列。
type Queue struct {
	mu       sync.Mutex
	dir      string
	max      int
	maxBytes int64
	wake     chan struct{}
}

// New 打开/创建队列目录（maxEntries<=0 取默认条数，字节上限取默认值并支持
// 环境变量覆盖）。
func New(dir string, maxEntries int) (*Queue, error) {
	return NewWithLimits(dir, maxEntries, 0)
}

// NewWithLimits 指定条数与字节双上限；非正值回落默认，环境变量
// OBS_OUTBOX_MAX_ITEMS / OBS_OUTBOX_MAX_BYTES（正整数）覆盖对应上限。
func NewWithLimits(dir string, maxEntries int, maxBytes int64) (*Queue, error) {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	maxEntries = envPositiveInt("OBS_OUTBOX_MAX_ITEMS", maxEntries)
	maxBytes = int64(envPositiveInt("OBS_OUTBOX_MAX_BYTES", int(maxBytes)))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("创建帧队列目录失败: %w", err)
	}
	return &Queue{dir: dir, max: maxEntries, maxBytes: maxBytes, wake: make(chan struct{}, 1)}, nil
}

func envPositiveInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		log.Printf("环境变量 %s=%q 不是正整数，使用默认 %d", name, raw, fallback)
		return fallback
	}
	return value
}

// Wake 通知等待方有新帧（非阻塞）。
func (q *Queue) Wake() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// WaitWake 等新帧或超时；返回通道用于 select。
func (q *Queue) WaitWake() <-chan struct{} { return q.wake }

// Enqueue 原子落盘一帧；队列满时先删最旧。
func (q *Queue) Enqueue(frame capture.Frame) error {
	if len(frame.JPEG) == 0 {
		return fmt.Errorf("帧载荷为空")
	}
	id := frame.ID
	if id == "" {
		return fmt.Errorf("帧缺少 id")
	}
	kind := frame.Kind
	if kind == "" {
		kind = "screen"
	}
	base := fmt.Sprintf("%020d-%s", frame.DeviceTSMS, sanitizeID(id))
	entry := Entry{
		ID:         id,
		DeviceTSMS: frame.DeviceTSMS,
		Kind:       kind,
		Width:      frame.Width,
		Height:     frame.Height,
		SessionID:  frame.SessionID,
		Base:       base,
	}
	metaBlob, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("帧元数据序列化失败: %w", err)
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	// 先写 .jpg 再写 .json：只有 .json 存在才视为完整条目。
	if err := atomicWrite(filepath.Join(q.dir, base+".jpg"), frame.JPEG); err != nil {
		return fmt.Errorf("帧图像落盘失败: %w", err)
	}
	if err := atomicWrite(filepath.Join(q.dir, base+".json"), metaBlob); err != nil {
		_ = os.Remove(filepath.Join(q.dir, base+".jpg"))
		return fmt.Errorf("帧元数据落盘失败: %w", err)
	}
	q.trimLocked()
	return nil
}

// trimLocked 按条数与总字节双上限从最旧开始淘汰（至少保留最新一条，避免
// 单条异常大的帧把队列清空后连自身也删掉）。字节数直接统计落盘 .jpg 大小，
// 重启恢复后无需额外索引也准确。
func (q *Queue) trimLocked() {
	bases := q.basesLocked()
	sizes := make([]int64, len(bases))
	var total int64
	for i, base := range bases {
		if st, err := os.Stat(filepath.Join(q.dir, base+".jpg")); err == nil {
			sizes[i] = st.Size()
		}
		total += sizes[i]
	}
	removed := 0
	for removed < len(bases) {
		remain := len(bases) - removed
		if remain <= q.max && (q.maxBytes <= 0 || total <= q.maxBytes || remain <= 1) {
			break
		}
		q.removeLocked(bases[removed])
		total -= sizes[removed]
		removed++
	}
}

func (q *Queue) basesLocked() []string {
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		return nil
	}
	bases := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		bases = append(bases, strings.TrimSuffix(name, ".json"))
	}
	sort.Strings(bases)
	return bases
}

func (q *Queue) removeLocked(base string) {
	_ = os.Remove(filepath.Join(q.dir, base+".jpg"))
	_ = os.Remove(filepath.Join(q.dir, base+".json"))
}

// Next 返回最旧一条完整帧；没有则 nil。损坏条目自动清理。
func (q *Queue) Next() *Entry {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, base := range q.basesLocked() {
		metaRaw, err := os.ReadFile(filepath.Join(q.dir, base+".json"))
		if err != nil {
			q.removeLocked(base)
			continue
		}
		var entry Entry
		if err := json.Unmarshal(metaRaw, &entry); err != nil || entry.ID == "" {
			q.removeLocked(base)
			continue
		}
		data, err := os.ReadFile(filepath.Join(q.dir, base+".jpg"))
		if err != nil || len(data) == 0 {
			q.removeLocked(base)
			continue
		}
		entry.Base = base
		entry.Data = data
		if entry.Kind == "" {
			entry.Kind = "screen"
		}
		return &entry
	}
	return nil
}

// Ack 删除一条已上传/被服务端明确拒绝的帧。
func (q *Queue) Ack(entry *Entry) {
	if entry == nil || entry.Base == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.removeLocked(entry.Base)
}

// Len 当前完整条目数（诊断/测试用）。
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	count := 0
	for _, base := range q.basesLocked() {
		if _, err := os.Stat(filepath.Join(q.dir, base+".jpg")); err == nil {
			count++
		}
	}
	return count
}

func sanitizeID(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "frame"
	}
	return b.String()
}

func atomicWrite(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
