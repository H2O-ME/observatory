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
