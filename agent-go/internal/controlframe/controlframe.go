// Package controlframe 实现实时控制帧的分块增量容器（0.3.43）。
//
// 线格式与 Python 端 observatory_agent/core/control_frame.py 完全一致：
//
//	"OBSF" | version(1) | flags(1) | header_len(4 BE) | header JSON | body
//
// flags bit0 = FULL：body 前 fl 字节是整帧 JPEG，可作为新基底；否则是只含
// 变化格子的 delta，base 必须等于浏览器当前序号。旧版裸 JPEG 不含 OBSF 头。
package controlframe

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
)

const (
	FormatVersion  = 1
	FlagFull       = 0x01
	TileSize       = 64
	headerPrefixSz = 10 // 4 magic + 1 version + 1 flags + 4 header length
	maxHeaderBytes = 64 * 1024
	maxTiles       = 4096
)

var magic = []byte("OBSF")

// Tile 一个变化格子（x/y 为左上角，data 为该格 JPEG）。
type Tile struct {
	X, Y, W, H int
	Data       []byte
}

// Container 解析后的增量容器。
type Container struct {
	Seq    int
	Base   int
	Width  int
	Height int
	TSMS   int64
	Full   []byte
	Tiles  []Tile
}

// IsFull 本帧是否自带整帧基底。
func (c *Container) IsFull() bool { return len(c.Full) > 0 }

type headerJSON struct {
	V     int      `json:"v"`
	Seq   int      `json:"seq"`
	Base  int      `json:"base"`
	W     int      `json:"w"`
	H     int      `json:"h"`
	TSMS  int64    `json:"ts_ms"`
	FL    int      `json:"fl"`
	Tiles [][6]int `json:"tiles"`
}

// IsContainer 载荷是否以 OBSF magic 开头。
func IsContainer(payload []byte) bool {
	return len(payload) >= headerPrefixSz && bytes.Equal(payload[:4], magic)
}

// Encode 组装 FULL（full != nil）或 delta 容器。
func Encode(seq, base, width, height int, tsMS int64, full []byte, tiles []Tile) ([]byte, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("画面尺寸非法: %dx%d", width, height)
	}
	if full == nil && len(tiles) == 0 {
		return nil, fmt.Errorf("delta 容器没有任何变化格子")
	}
	if len(tiles) > maxTiles {
		return nil, fmt.Errorf("格子数量过多: %d", len(tiles))
	}
	entries := make([][6]int, 0, len(tiles))
	bodyParts := make([][]byte, 0, len(tiles)+1)
	offset := 0
	if full != nil {
		bodyParts = append(bodyParts, full)
		offset = len(full)
	}
	validTiles := make([]Tile, 0, len(tiles))
	for _, tile := range tiles {
		if tile.W <= 0 || tile.H <= 0 || tile.X < 0 || tile.Y < 0 {
			return nil, fmt.Errorf("格子几何非法: %d,%d %dx%d", tile.X, tile.Y, tile.W, tile.H)
		}
		if len(tile.Data) == 0 {
			continue
		}
		entries = append(entries, [6]int{tile.X, tile.Y, tile.W, tile.H, offset, len(tile.Data)})
		bodyParts = append(bodyParts, tile.Data)
		validTiles = append(validTiles, tile)
		offset += len(tile.Data)
	}
	if full == nil && len(entries) == 0 {
		return nil, fmt.Errorf("delta 容器没有任何有效格子数据")
	}
	if full != nil {
		base = 0
	}
	header := headerJSON{
		V:     FormatVersion,
		Seq:   seq,
		Base:  base,
		W:     width,
		H:     height,
		TSMS:  tsMS,
		FL:    len(full),
		Tiles: entries,
	}
	rawHeader, err := json.Marshal(header)
	if err != nil {
		return nil, fmt.Errorf("容器头序列化失败: %w", err)
	}
	if len(rawHeader) > maxHeaderBytes {
		return nil, fmt.Errorf("容器头过大: %d", len(rawHeader))
	}
	total := headerPrefixSz + len(rawHeader)
	for _, part := range bodyParts {
		total += len(part)
	}
	out := make([]byte, 0, total)
	prefix := make([]byte, headerPrefixSz)
	copy(prefix[:4], magic)
	prefix[4] = FormatVersion
	if full != nil {
		prefix[5] = FlagFull
	}
	binary.BigEndian.PutUint32(prefix[6:10], uint32(len(rawHeader)))
	out = append(out, prefix...)
	out = append(out, rawHeader...)
	for _, part := range bodyParts {
		out = append(out, part...)
	}
	return out, nil
}

// Decode 解析容器；格式不合法返回错误。
func Decode(payload []byte) (*Container, error) {
	if !IsContainer(payload) {
		return nil, fmt.Errorf("不是 OBSF 增量容器")
	}
	if payload[4] != FormatVersion {
		return nil, fmt.Errorf("容器版本不支持: %d", payload[4])
	}
	headerLen := int(binary.BigEndian.Uint32(payload[6:10]))
	if headerLen <= 0 || headerLen > maxHeaderBytes || len(payload) < headerPrefixSz+headerLen {
		return nil, fmt.Errorf("容器头长度非法: %d", headerLen)
	}
	bodyStart := headerPrefixSz + headerLen
	var header headerJSON
	if err := json.Unmarshal(payload[headerPrefixSz:bodyStart], &header); err != nil {
		return nil, fmt.Errorf("容器头不是合法 JSON: %w", err)
	}
	if header.V != FormatVersion || header.W <= 0 || header.H <= 0 || header.FL < 0 || bodyStart+header.FL > len(payload) {
		return nil, fmt.Errorf("容器头字段非法")
	}
	if len(header.Tiles) > maxTiles {
		return nil, fmt.Errorf("容器格子列表非法")
	}
	body := payload[bodyStart:]
	container := &Container{
		Seq:    header.Seq,
		Base:   header.Base,
		Width:  header.W,
		Height: header.H,
		TSMS:   header.TSMS,
	}
	if payload[5]&FlagFull != 0 {
		if header.FL <= 0 {
			return nil, fmt.Errorf("FULL 容器缺少整帧数据")
		}
		container.Full = body[:header.FL]
	}
	tiles := make([]Tile, 0, len(header.Tiles))
	for _, entry := range header.Tiles {
		x, y, w, h, offset, length := entry[0], entry[1], entry[2], entry[3], entry[4], entry[5]
		if x < 0 || y < 0 || w <= 0 || h <= 0 || x+w > header.W || y+h > header.H {
			return nil, fmt.Errorf("容器格子越界: %d,%d %dx%d", x, y, w, h)
		}
		if offset < header.FL || length <= 0 || offset+length > len(body) {
			return nil, fmt.Errorf("容器格子数据偏移越界")
		}
		data := make([]byte, length)
		copy(data, body[offset:offset+length])
		tiles = append(tiles, Tile{X: x, Y: y, W: w, H: h, Data: data})
	}
	if container.Full == nil && len(tiles) == 0 {
		return nil, fmt.Errorf("容器既无整帧也无格子")
	}
	container.Tiles = tiles
	return container, nil
}

type rectKey struct{ x, y, w, h int }

// overlayTiles 把旧补丁与新补丁合成一组，保持时间序（旧在前、新在后）。
// 浏览器按列表顺序逐格绘制（后画的覆盖先画的），正确语义是"新补丁永远
// 排在旧补丁之后"——0.3.43 的按 (x,y) 键覆盖在纯 64px 网格下恰好等价，
// 0.3.44 引入横向条带后不再成立：旧格 (128,0) 与新条带 (64,0,128x64) 键
// 不同但区域被后者完整覆盖，若旧格仍排后面就会把新条带用过期像素盖掉。
// 因此：同矩形旧补丁丢弃；新补丁一律追加到末尾；被更晚补丁完整覆盖的
// 旧补丁剪掉（只省字节，不影响画面）。与 Python 端 overlay_tiles 一致。
func overlayTiles(base, patch []Tile) []Tile {
	patchRects := make(map[rectKey]bool, len(patch))
	for _, tile := range patch {
		patchRects[rectKey{tile.X, tile.Y, tile.W, tile.H}] = true
	}
	out := make([]Tile, 0, len(base)+len(patch))
	for _, tile := range base {
		if patchRects[rectKey{tile.X, tile.Y, tile.W, tile.H}] {
			continue
		}
		out = append(out, tile)
	}
	out = append(out, patch...)
	kept := make([]Tile, 0, len(out))
	for i, tile := range out {
		covered := false
		for _, later := range out[i+1:] {
			if later.X <= tile.X && later.Y <= tile.Y &&
				later.X+later.W >= tile.X+tile.W && later.Y+later.H >= tile.Y+tile.H {
				covered = true
				break
			}
		}
		if !covered {
			kept = append(kept, tile)
		}
	}
	return kept
}

// Merge 合并尚未写出的旧容器与刚到的新容器；ok=false 表示不能合并，由调用方
// 按“新帧替换旧帧”处理（浏览器会因 base 不匹配请求关键帧）。
func Merge(oldPayload, newPayload []byte) ([]byte, bool) {
	if !IsContainer(oldPayload) || !IsContainer(newPayload) {
		return nil, false
	}
	old, err := Decode(oldPayload)
	if err != nil {
		return nil, false
	}
	next, err := Decode(newPayload)
	if err != nil {
		return nil, false
	}
	if next.IsFull() {
		return newPayload, true
	}
	if old.Width != next.Width || old.Height != next.Height || next.Base != old.Seq {
		return nil, false
	}
	merged := overlayTiles(old.Tiles, next.Tiles)
	var full []byte
	if old.IsFull() {
		full = old.Full
	}
	out, err := Encode(next.Seq, old.Base, next.Width, next.Height, next.TSMS, full, merged)
	if err != nil {
		return nil, false
	}
	return out, true
}
