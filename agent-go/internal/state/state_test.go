package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/H2O-ME/observatory/agent-go/internal/envelope"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s, path
}

func mkEnv(id, kind string) *envelope.Envelope {
	return envelope.NewEnvelope(kind, map[string]any{"k": id}, 1000, id)
}

func TestReceiveSurvivesRestart(t *testing.T) {
	s, path := openTemp(t)
	pc := PendingCommand{EnvelopeID: "e1", CommandID: "c1", Type: "exec", Payload: json.RawMessage(`{"command":"whoami"}`), DeadlineMS: 20000}
	if err := s.ReceiveCommand(pc, "e1"); err != nil {
		t.Fatalf("receive: %v", err)
	}
	// 模拟重启：重新 Open 同一文件。
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	snap := s2.Snapshot()
	if snap.DownCursor != "e1" || len(snap.PendingCommands) != 1 || snap.PendingCommands[0].CommandID != "c1" {
		t.Fatalf("重启后 pending/游标丢失: %+v", snap)
	}
}

func TestCompleteCommitsResultAndRemovesPendingAtomically(t *testing.T) {
	s, path := openTemp(t)
	if err := s.ReceiveCommand(PendingCommand{EnvelopeID: "e1", CommandID: "c1", Type: "exec"}, "e1"); err != nil {
		t.Fatal(err)
	}
	result := mkEnv("r1", "result")
	if err := s.CompleteCommand("e1", result); err != nil {
		t.Fatalf("complete: %v", err)
	}
	s2, _ := Open(path)
	snap := s2.Snapshot()
	if len(snap.PendingCommands) != 0 {
		t.Fatalf("pending 未移除: %+v", snap)
	}
	if len(snap.Outbox) != 1 || snap.Outbox[0].ID != "r1" {
		t.Fatalf("outbox 未落盘: %+v", snap)
	}
}

func TestAckThroughRemovesFIFO(t *testing.T) {
	s, _ := openTemp(t)
	for _, id := range []string{"r1", "r2", "r3"} {
		if err := s.EnqueueOutbox(mkEnv(id, "result")); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.AckThrough("r2")
	if err != nil || n != 2 {
		t.Fatalf("ack r2: removed=%d err=%v", n, err)
	}
	snap := s.Snapshot()
	if len(snap.Outbox) != 1 || snap.Outbox[0].ID != "r3" || snap.LastAckID != "r2" {
		t.Fatalf("FIFO 删除不符: %+v", snap)
	}
	// 未命中的旧确认：锚点前进，不删除。
	if _, err := s.AckThrough("zzz"); err != nil {
		t.Fatal(err)
	}
	if s.Snapshot().LastAckID != "zzz" || len(s.Snapshot().Outbox) != 1 {
		t.Fatalf("未命中 ack 行为不符")
	}
}

func TestOutboxOverflowDropsOldest(t *testing.T) {
	s, _ := openTemp(t)
	for i := 0; i < MaxOutbox+1; i++ {
		id := "r" + string(rune('a'+i%26)) + string(rune('0'+i/26))
		if err := s.EnqueueOutbox(mkEnv(id, "event")); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(s.Snapshot().Outbox); got != MaxOutbox {
		t.Fatalf("溢出后应为 %d 条，实际 %d", MaxOutbox, got)
	}
}

func TestOutboxOverflowDropsOldestByBytes(t *testing.T) {
	original := maxOutboxBytes
	maxOutboxBytes = 400
	t.Cleanup(func() { maxOutboxBytes = original })
	s, _ := openTemp(t)
	for i := 0; i < 6; i++ {
		entry := envelope.NewEnvelope(
			"event",
			map[string]any{"pad": strings.Repeat("x", 100)},
			1000,
			fmt.Sprintf("big-%d", i),
		)
		if err := s.EnqueueOutbox(entry); err != nil {
			t.Fatal(err)
		}
	}
	snap := s.Snapshot()
	if len(snap.Outbox) >= 6 {
		t.Fatalf("字节超限应淘汰旧条目: len=%d", len(snap.Outbox))
	}
	total := 0
	for _, entry := range snap.Outbox {
		total += outboxEntryBytes(entry)
	}
	if total > maxOutboxBytes {
		t.Fatalf("淘汰后仍超字节上限: %d > %d", total, maxOutboxBytes)
	}
	if len(snap.Outbox) == 0 || snap.Outbox[len(snap.Outbox)-1].ID != "big-5" {
		t.Fatalf("最新条目应保留: %+v", snap.Outbox)
	}
}

func TestOutboxEvictionClearsAnchor(t *testing.T) {
	s, _ := openTemp(t)
	// 手工构造"锚点指向仍留在队列里的条目"（服务端确认点未命中队列时可能出现）。
	s.mu.Lock()
	s.st.Outbox = []*envelope.Envelope{mkEnv("anchor", "event")}
	s.st.LastAckID = "anchor"
	s.mu.Unlock()
	original := maxOutboxBytes
	maxOutboxBytes = 300
	t.Cleanup(func() { maxOutboxBytes = original })
	for i := 0; i < 5; i++ {
		entry := envelope.NewEnvelope("event", map[string]any{"pad": strings.Repeat("x", 120)}, 1000, fmt.Sprintf("big-%d", i))
		if err := s.EnqueueOutbox(entry); err != nil {
			t.Fatal(err)
		}
	}
	snap := s.Snapshot()
	if snap.LastAckID != "" {
		t.Fatalf("锚点条目被溢出淘汰后锚点应清空，实际 %q", snap.LastAckID)
	}
	found := false
	for _, e := range snap.Outbox {
		if e.ID == "anchor" {
			found = true
		}
	}
	if found {
		t.Fatal("锚点条目应已被淘汰")
	}
}

func TestDiscardClearsAnchor(t *testing.T) {
	s, _ := openTemp(t)
	if err := s.EnqueueOutbox(mkEnv("anchor", "result")); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.st.LastAckID = "anchor"
	s.mu.Unlock()
	if err := s.Discard("anchor"); err != nil {
		t.Fatal(err)
	}
	snap := s.Snapshot()
	if snap.LastAckID != "" || len(snap.Outbox) != 0 {
		t.Fatalf("Discard 锚点条目后应清空锚点: %+v", snap)
	}
}

func TestCorruptStateQuarantined(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent-state.json")
	_ = os.WriteFile(path, []byte("{not json"), 0o600)
	s, err := Open(path)
	if err != nil {
		t.Fatalf("损坏文件应隔离重建: %v", err)
	}
	if len(s.Snapshot().Outbox) != 0 {
		t.Fatal("损坏后应为空状态")
	}
	matches, _ := filepath.Glob(path + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("隔离文件缺失: %v", matches)
	}
}

func TestRollbackCursor(t *testing.T) {
	s, path := openTemp(t)
	if err := s.ConsumeDownlink("e5"); err != nil {
		t.Fatal(err)
	}
	if err := s.RollbackCursor("e4"); err != nil {
		t.Fatal(err)
	}
	s2, _ := Open(path)
	if s2.Snapshot().DownCursor != "e4" {
		t.Fatalf("回滚未落盘: %s", s2.Snapshot().DownCursor)
	}
}


func TestReceiveCommandDeduplicatesSameEnvelopeID(t *testing.T) {
	s, path := openTemp(t)
	pc := PendingCommand{EnvelopeID: "cmd-1", CommandID: "cmd-1", Type: "exec"}
	for i := 0; i < 3; i++ {
		if err := s.ReceiveCommand(pc, "cmd-1"); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(s.Snapshot().PendingCommands); got != 1 {
		t.Fatalf("同一信封重传不得重复入 pending: got=%d", got)
	}
	// 重启后同样去重
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s2.ReceiveCommand(pc, "cmd-1")
	if got := len(s2.Snapshot().PendingCommands); got != 1 {
		t.Fatalf("重启后重传仍不得重复入 pending: got=%d", got)
	}
}
