// Package state 是受控端的统一持久化状态：下行游标、待执行命令、待发结果
// 三者放在同一个 agent-state.json 里原子提交（COMPATIBILITY.md §7）。
//
// 铁律：
//   - 命令"接收"与"游标推进"必须同一次提交；"结果入 outbox"与"移除 pending"
//     必须同一次提交——不允许跨两个文件的伪事务。
//   - 结果先落盘再发送；ack 之前 outbox 条目不删（服务端 at-least-once，
//     靠 ack_id FIFO 确认删除）。
package state

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
)

// MaxOutbox outbox 条目上限（与 Python outbox 256 对齐）；溢出丢最旧。
const MaxOutbox = 256

// maxOutboxBytes outbox 总字节上限（Python OBS_OUTBOX_MAX_BYTES 默认 32MiB）：
// 只限条数不限字节时，离线设备堆积大结果会把 agent-state.json 撑到几百 MB，
// 每次原子写盘都全量重写，拖垮磁盘与恢复。
var maxOutboxBytes = 32 * 1024 * 1024

func outboxEntryBytes(e *envelope.Envelope) int {
	if e == nil {
		return 0
	}
	blob, err := json.Marshal(e)
	if err != nil {
		return 0
	}
	return len(blob)
}

// PendingCommand 已接收、尚未产出结果的下行命令。
type PendingCommand struct {
	EnvelopeID string          `json:"envelope_id"` // 下行信封 id（去重/回滚锚点）
	CommandID  string          `json:"command_id"`
	Type       string          `json:"type"`
	Payload    json.RawMessage `json:"payload"`
	DeadlineMS int64           `json:"deadline_ms"` // 0 = 无预算
	// CreatedAtMS 是首次收到命令的墙钟毫秒时间戳（持久化）。重启重放时必须用它
	// 起算过期预算，绝不能每次重启重新起算——否则过期自杀命令会在每次拉起后重跑。
	CreatedAtMS int64 `json:"created_at_ms,omitempty"`
}

// State 状态文件结构。
type State struct {
	DownCursor      string               `json:"down_cursor"`
	PendingCommands []PendingCommand     `json:"pending_commands"`
	Outbox          []*envelope.Envelope `json:"outbox"`
	LastAckID       string               `json:"last_ack_id"` // 诊断用：最近被服务端确认的下行 id
}

// Store 状态文件存储；所有变更经 Update 在一次提交内完成。
type Store struct {
	mu   sync.Mutex
	path string
	st   *State
}

// Open 加载状态文件；不存在 → 空状态；损坏 → 隔离后按空状态重建（与
// config.json 的损坏隔离语义一致）。
func Open(path string) (*Store, error) {
	s := &Store{path: path, st: &State{}}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("读状态文件失败: %w", err)
	}
	if err := json.Unmarshal(raw, s.st); err != nil {
		quarantine := fmt.Sprintf("%s.corrupt-%d", path, time.Now().UnixMilli())
		_ = os.Rename(path, quarantine)
		s.st = &State{}
	}
	return s, nil
}

// Update 在锁内变更状态并原子落盘；fn 返回错误或落盘失败都不提交。
// 在深拷贝上执行 fn：saveLocked 失败时内存状态保持原样，避免内存游标/
// pending/outbox 与磁盘不一致。
func (s *Store) Update(fn func(st *State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.st
	next := cloneState(previous)
	if err := fn(next); err != nil {
		return err
	}
	s.st = next
	if err := s.saveLocked(); err != nil {
		s.st = previous
		return err
	}
	return nil
}

func cloneState(st *State) *State {
	out := &State{
		DownCursor: st.DownCursor,
		LastAckID:  st.LastAckID,
	}
	if st.Outbox != nil {
		out.Outbox = append([]*envelope.Envelope(nil), st.Outbox...)
	}
	if st.PendingCommands != nil {
		out.PendingCommands = make([]PendingCommand, len(st.PendingCommands))
		for i, pc := range st.PendingCommands {
			out.PendingCommands[i] = pc
			if pc.Payload != nil {
				out.PendingCommands[i].Payload = append([]byte(nil), pc.Payload...)
			}
		}
	}
	return out
}

// saveLocked tmp + Flush + rename 原子写（调用方持锁）。
func (s *Store) saveLocked() error {
	blob, err := json.Marshal(s.st)
	if err != nil {
		return fmt.Errorf("状态序列化失败: %w", err)
	}
	tmp := s.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("状态临时文件创建失败: %w", err)
	}
	if _, err := f.Write(blob); err != nil {
		f.Close()
		return fmt.Errorf("状态写入失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("状态落盘失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("状态原子替换失败: %w", err)
	}
	return nil
}

// Snapshot 返回当前状态的浅拷贝（切片元素共享，但只读使用是安全的；
// 需要隔离时调用方自行深拷贝）。
func (s *Store) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return State{
		DownCursor:      s.st.DownCursor,
		LastAckID:       s.st.LastAckID,
		Outbox:          append([]*envelope.Envelope(nil), s.st.Outbox...),
		PendingCommands: append([]PendingCommand(nil), s.st.PendingCommands...),
	}
}

// —— 便捷事务（都是 Update 的糖） ————————————————————————————————

// ReceiveCommand 接收一条命令：pending 入列 + 游标推进，同一提交。
func (s *Store) ReceiveCommand(pc PendingCommand, newCursor string) error {
	return s.Update(func(st *State) error {
		// 0.3.50：按 EnvelopeID 去重——服务端对未 ack 的下行会每 20s 重传同一信封，
		// 若长命令执行期间重传再次 append，会导致 exec/文件写/restart_agent 双执行。
		duplicate := false
		for _, existing := range st.PendingCommands {
			if existing.EnvelopeID == pc.EnvelopeID {
				duplicate = true
				break
			}
		}
		if !duplicate {
			if pc.CreatedAtMS <= 0 {
				pc.CreatedAtMS = time.Now().UnixMilli()
			}
			st.PendingCommands = append(st.PendingCommands, pc)
		}
		st.DownCursor = newCursor
		return nil
	})
}

// CompleteCommand 命令完成：结果入 outbox + 移除 pending，同一提交。
func (s *Store) CompleteCommand(envelopeID string, result *envelope.Envelope) error {
	return s.Update(func(st *State) error {
		kept := st.PendingCommands[:0]
		for _, pc := range st.PendingCommands {
			if pc.EnvelopeID != envelopeID {
				kept = append(kept, pc)
			}
		}
		st.PendingCommands = kept
		return appendOutbox(st, result)
	})
}

// ConsumeDownlink 非命令下行消化：处理完毕后推进游标（调用方先处理，再调用本方法）。
func (s *Store) ConsumeDownlink(newCursor string) error {
	return s.Update(func(st *State) error { st.DownCursor = newCursor; return nil })
}

// EnqueueOutbox 把一条上行信封追加进 outbox（同一提交）；溢出丢最旧。
func (s *Store) EnqueueOutbox(e *envelope.Envelope) error {
	return s.Update(func(st *State) error { return appendOutbox(st, e) })
}

func appendOutbox(st *State, e *envelope.Envelope) error {
	total := outboxEntryBytes(e)
	for _, item := range st.Outbox {
		total += outboxEntryBytes(item)
	}
	// 条数或字节数任一超限：丢最旧（Python OVERFLOW_DROP_OLDEST 语义）。
	for len(st.Outbox) > 0 && (len(st.Outbox)+1 > MaxOutbox || total > maxOutboxBytes) {
		victim := st.Outbox[0]
		if victim != nil && victim.ID == st.LastAckID {
			// 被淘汰的恰是续传锚点：清空它，避免声称"已确认到 X"却拿不出 X 之后的消息。
			st.LastAckID = ""
		}
		total -= outboxEntryBytes(victim)
		st.Outbox = st.Outbox[1:]
	}
	st.Outbox = append(st.Outbox, e)
	return nil
}

// AckThrough 服务端确认上行至 ack_id：删除 outbox 中该 id 及其之前全部条目
// （FIFO，outbox.py:684 语义）；命中任何条目时更新诊断锚点。
func (s *Store) AckThrough(ackID string) (int, error) {
	if ackID == "" {
		return 0, nil
	}
	removed := 0
	err := s.Update(func(st *State) error {
		for i, e := range st.Outbox {
			if e.ID == ackID {
				removed = i + 1
				st.Outbox = st.Outbox[removed:]
				st.LastAckID = ackID
				return nil
			}
		}
		// 未命中：可能是旧确认或空 outbox——仍记录锚点，避免确认点倒退。
		st.LastAckID = ackID
		return nil
	})
	return removed, err
}

// Discard 把指定 id 的 outbox 条目逐出（422 毒批/超限条目：不删会无限重试）。
func (s *Store) Discard(msgIDs ...string) error {
	if len(msgIDs) == 0 {
		return nil
	}
	drop := make(map[string]bool, len(msgIDs))
	for _, id := range msgIDs {
		drop[id] = true
	}
	return s.Update(func(st *State) error {
		kept := st.Outbox[:0]
		for _, e := range st.Outbox {
			if !drop[e.ID] {
				kept = append(kept, e)
				continue
			}
			if e.ID == st.LastAckID {
				// 与淘汰路径同语义：锚点条目被丢弃时必须清空锚点。
				st.LastAckID = ""
			}
		}
		st.Outbox = kept
		return nil
	})
}

// RollbackCursor 交付失败回滚游标（F32：等服务端重投）。
func (s *Store) RollbackCursor(previous string) error {
	return s.Update(func(st *State) error { st.DownCursor = previous; return nil })
}
