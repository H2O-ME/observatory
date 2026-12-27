package frameq

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
)

func testFrame(id string, ts int64) capture.Frame {
	return capture.Frame{
		ID:         id,
		JPEG:       []byte("jpeg-" + id),
		Width:      32,
		Height:     24,
		DeviceTSMS: ts,
		Kind:       "screen",
	}
}

func TestQueueOrderPersistenceAndAck(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "frames-pending")
	queue, err := New(dir, 8)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Enqueue(testFrame("id-b", 2000)); err != nil {
		t.Fatal(err)
	}
	if err := queue.Enqueue(testFrame("id-a", 1000)); err != nil {
		t.Fatal(err)
	}
	if queue.Len() != 2 {
		t.Fatalf("队列长度不符: %d", queue.Len())
	}
	first := queue.Next()
	if first == nil || first.ID != "id-a" || first.DeviceTSMS != 1000 || string(first.Data) != "jpeg-id-a" {
		t.Fatalf("最旧帧不符: %+v", first)
	}
	// 队列当前没有消费语义：Next 幂等返回同一条，Ack 后才删除。
	again := queue.Next()
	if again == nil || again.ID != "id-a" {
		t.Fatalf("Next 不应自行删除条目: %+v", again)
	}
	queue.Ack(first)
	if queue.Len() != 1 {
		t.Fatalf("Ack 后长度不符: %d", queue.Len())
	}

	// 重启恢复：重新 Open 同一目录仍能读到剩余帧。
	reopened, err := New(dir, 8)
	if err != nil {
		t.Fatal(err)
	}
	next := reopened.Next()
	if next == nil || next.ID != "id-b" || next.Width != 32 || next.Height != 24 || next.Kind != "screen" {
		t.Fatalf("重启后帧元数据不符: %+v", next)
	}
}

func TestQueueTrimsOldestBeyondMax(t *testing.T) {
	queue, err := New(filepath.Join(t.TempDir(), "frames"), 2)
	if err != nil {
		t.Fatal(err)
	}
	for i, ts := range []int64{300, 100, 200} {
		if err := queue.Enqueue(testFrame("id-"+string(rune('a'+i)), ts)); err != nil {
			t.Fatal(err)
		}
	}
	if queue.Len() != 2 {
		t.Fatalf("队列上限未生效: %d", queue.Len())
	}
	first := queue.Next()
	if first == nil || first.DeviceTSMS != 200 {
		t.Fatalf("应丢弃最旧（100），保留 200/300: %+v", first)
	}
}

func TestQueueCleansCorruptEntries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "frames")
	queue, err := New(dir, 4)
	if err != nil {
		t.Fatal(err)
	}
	// 只有 .json 没有 .jpg → 损坏条目自动清理。
	if err := os.WriteFile(filepath.Join(dir, "00000000000000000001-broken.json"), []byte(`{"id":"broken","device_ts_ms":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := queue.Enqueue(testFrame("good", 500)); err != nil {
		t.Fatal(err)
	}
	entry := queue.Next()
	if entry == nil || entry.ID != "good" {
		t.Fatalf("应跳过损坏条目: %+v", entry)
	}
	if _, err := os.Stat(filepath.Join(dir, "00000000000000000001-broken.json")); !os.IsNotExist(err) {
		t.Fatalf("损坏条目未被清理: %v", err)
	}
}

func TestQueueRejectsEmptyPayload(t *testing.T) {
	queue, err := New(filepath.Join(t.TempDir(), "frames"), 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Enqueue(capture.Frame{ID: "empty"}); err == nil {
		t.Fatal("空载荷应被拒绝")
	}
}

func TestDefaultLimitsMatchPythonOutbox(t *testing.T) {
	if DefaultMaxEntries != 2048 || DefaultMaxBytes != 32*1024*1024 {
		t.Fatalf("默认上限未对齐 Python outbox: %d / %d", DefaultMaxEntries, DefaultMaxBytes)
	}
	queue, err := New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if queue.max != 2048 || queue.maxBytes != 32*1024*1024 {
		t.Fatalf("New(0) 未回落默认上限: max=%d maxBytes=%d", queue.max, queue.maxBytes)
	}
}

func TestQueueTrimsOldestByBytes(t *testing.T) {
	queue, err := NewWithLimits(filepath.Join(t.TempDir(), "bytes"), 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 每帧 "jpeg-"+id 长度 7 字节；上限 20 字节最多放 2 帧。
	queue.maxBytes = 20
	for i, ts := range []int64{100, 200, 300} {
		f := testFrame("f"+string(rune('a'+i)), ts)
		if err := queue.Enqueue(f); err != nil {
			t.Fatal(err)
		}
	}
	if queue.Len() != 2 {
		t.Fatalf("按字节淘汰后应剩 2 帧，实际 %d", queue.Len())
	}
	first := queue.Next()
	if first == nil || first.DeviceTSMS != 200 {
		t.Fatalf("按字节淘汰应丢最旧的 100，实际 %+v", first)
	}

	// 单帧超过 maxBytes 时保留最新一条而不是清空。
	big := testFrame("big", 400)
	big.JPEG = make([]byte, 64)
	if err := queue.Enqueue(big); err != nil {
		t.Fatal(err)
	}
	if queue.Len() != 1 || queue.Next().ID != "big" {
		t.Fatalf("超大新帧应只保留自身: len=%d next=%+v", queue.Len(), queue.Next())
	}
}

func TestQueueEnvOverridesAndSessionID(t *testing.T) {
	t.Setenv("OBS_OUTBOX_MAX_ITEMS", "3")
	t.Setenv("OBS_OUTBOX_MAX_BYTES", "4096")
	queue, err := NewWithLimits(t.TempDir(), 100, 999999)
	if err != nil {
		t.Fatal(err)
	}
	if queue.max != 3 || queue.maxBytes != 4096 {
		t.Fatalf("环境变量未覆盖上限: max=%d maxBytes=%d", queue.max, queue.maxBytes)
	}

	t.Setenv("OBS_OUTBOX_MAX_ITEMS", "-5")
	t.Setenv("OBS_OUTBOX_MAX_BYTES", "abc")
	queue2, err := NewWithLimits(t.TempDir(), 7, 8192)
	if err != nil {
		t.Fatal(err)
	}
	if queue2.max != 7 || queue2.maxBytes != 8192 {
		t.Fatalf("非法环境变量应回落传入参数: max=%d maxBytes=%d", queue2.max, queue2.maxBytes)
	}

	f := testFrame("sess", 1234)
	f.SessionID = 42
	if err := queue2.Enqueue(f); err != nil {
		t.Fatal(err)
	}
	got := queue2.Next()
	if got == nil || got.SessionID != 42 {
		t.Fatalf("SessionID 未持久化恢复: %+v", got)
	}
}
