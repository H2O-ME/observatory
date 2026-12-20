package envelope

import (
	"encoding/binary"
	"testing"
)

func TestEncodeControlFrameMatchesWireFormat(t *testing.T) {
	payload := []byte{0xFF, 0xD8, 0xFF, 0xD9}
	blob, err := EncodeControlFrame("tok-123", 1730000000123, payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(blob) < 4 {
		t.Fatal("帧过短")
	}
	headerLen := int(binary.BigEndian.Uint32(blob[:4]))
	if headerLen <= 0 || 4+headerLen+len(payload) != len(blob) {
		t.Fatalf("帧布局不符: headerLen=%d total=%d", headerLen, len(blob))
	}
	header, body, err := DecodeBinary(blob)
	if err != nil {
		t.Fatal(err)
	}
	if header["t"] != "ctrl" || header["session"] != "tok-123" {
		t.Fatalf("帧头内容不符: %+v", header)
	}
	if ts, ok := header["ts_ms"].(float64); !ok || int64(ts) != 1730000000123 {
		t.Fatalf("ts_ms 不符: %+v", header["ts_ms"])
	}
	if string(body) != string(payload) {
		t.Fatalf("载荷不一致: %v", body)
	}
}

func TestEncodeControlFrameRequiresSession(t *testing.T) {
	if _, err := EncodeControlFrame("", 1, []byte("x")); err == nil {
		t.Fatal("空 session 应报错")
	}
	if _, _, err := DecodeBinary([]byte{1, 2}); err == nil {
		t.Fatal("截断帧应报错")
	}
}
