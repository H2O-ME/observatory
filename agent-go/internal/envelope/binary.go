// 二进制控制帧编码（与 server/observatory/link/envelope.py encode_binary 对齐）：
//
//	uint32 BE header length | JSON header | payload
package envelope

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
)

// MaxBinaryHeaderBytes 控制帧头硬上限（与服务端 MAX_HEADER_BYTES 一致）。
const MaxBinaryHeaderBytes = 64 * 1024

// EncodeBinary 组装二进制帧。
func EncodeBinary(header map[string]any, payload []byte) ([]byte, error) {
	raw, err := json.Marshal(header)
	if err != nil {
		return nil, fmt.Errorf("控制帧头序列化失败: %w", err)
	}
	if len(raw) == 0 || len(raw) > MaxBinaryHeaderBytes {
		return nil, fmt.Errorf("控制帧头长度非法: %d", len(raw))
	}
	out := make([]byte, 4+len(raw)+len(payload))
	binary.BigEndian.PutUint32(out[:4], uint32(len(raw)))
	copy(out[4:], raw)
	copy(out[4+len(raw):], payload)
	return out, nil
}

// EncodeControlFrame 上行实时控制帧（t=ctrl + session + ts_ms）。
func EncodeControlFrame(session string, tsMS int64, payload []byte) ([]byte, error) {
	if session == "" {
		return nil, fmt.Errorf("控制帧缺少 session")
	}
	return EncodeBinary(map[string]any{
		"t":       "ctrl",
		"session": session,
		"ts_ms":   tsMS,
	}, payload)
}

// DecodeBinary 解析二进制帧（测试/诊断用）。
func DecodeBinary(blob []byte) (map[string]any, []byte, error) {
	if len(blob) < 4 {
		return nil, nil, fmt.Errorf("控制帧头被截断")
	}
	length := int(binary.BigEndian.Uint32(blob[:4]))
	if length <= 0 || length > MaxBinaryHeaderBytes {
		return nil, nil, fmt.Errorf("控制帧头长度非法: %d", length)
	}
	if len(blob) < 4+length {
		return nil, nil, fmt.Errorf("控制帧头被截断")
	}
	var header map[string]any
	if err := json.Unmarshal(blob[4:4+length], &header); err != nil {
		return nil, nil, fmt.Errorf("控制帧头不是合法 JSON: %w", err)
	}
	return header, blob[4+length:], nil
}
