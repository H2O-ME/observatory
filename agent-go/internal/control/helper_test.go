package control

import (
	"bytes"
	"image"
	"image/color"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
	"github.com/H2O-ME/observatory/agent-go/internal/controlframe"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

type slowReader struct {
	ch     chan string
	buffer []byte
	closed chan struct{}
}

func newSlowReader() *slowReader {
	return &slowReader{ch: make(chan string, 8), closed: make(chan struct{})}
}

func (s *slowReader) Read(p []byte) (int, error) {
	for len(s.buffer) == 0 {
		select {
		case line, ok := <-s.ch:
			if !ok {
				return 0, io.EOF
			}
			s.buffer = []byte(line + "\n")
		case <-s.closed:
			return 0, io.EOF
		}
	}
	n := copy(p, s.buffer)
	s.buffer = s.buffer[n:]
	return n, nil
}

func TestRunHelperPadModeStopsOnEOF(t *testing.T) {
	reader := newSlowReader()
	stderr := &bytes.Buffer{}
	done := make(chan error, 1)
	go func() {
		done <- RunHelper(HelperOptions{FPS: 8, Quality: 40, MaxWidth: 1024, Video: false, LeaseMS: 60000}, reader, io.Discard, stderr)
	}()
	reader.ch <- `{"kind":"nope"}`
	select {
	case err := <-done:
		t.Fatalf("helper 不应在 stdin 关闭前退出: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(reader.ch)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stdin EOF 后 helper 应正常退出: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stdin EOF 后 helper 未退出")
	}
}

func TestRunHelperStopsOnLeaseExpiry(t *testing.T) {
	reader := newSlowReader()
	stderr := &bytes.Buffer{}
	done := make(chan error, 1)
	go func() {
		done <- RunHelper(HelperOptions{FPS: 8, Quality: 40, MaxWidth: 1024, Video: false, LeaseMS: 120}, reader, io.Discard, stderr)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("租约到期退出应为 nil: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("租约到期后 helper 未退出")
	}
	close(reader.ch)
}

func TestRunHelperLeaseRenewExtendsLease(t *testing.T) {
	reader := newSlowReader()
	var stderr lockedBuffer
	done := make(chan error, 1)
	go func() {
		done <- RunHelper(HelperOptions{FPS: 8, Quality: 40, MaxWidth: 1024, Video: false, LeaseMS: 250}, reader, io.Discard, &stderr)
	}()
	// 初始租约 250ms；每 100ms 续期一次，跨过原租约点也不应退出。
	for i := 0; i < 4; i++ {
		time.Sleep(100 * time.Millisecond)
		reader.ch <- `{"control":"lease","lease_ms":400}`
	}
	select {
	case err := <-done:
		t.Fatalf("续租后 helper 不应提前退出: err=%v stderr=%s", err, stderr.String())
	default:
	}
	close(reader.ch)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("关闭 stdin 后 helper 未退出")
	}
}

func newSolidRGBA(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 30, 60, 90, 255
	}
	return img
}

func cloneRGBA(src *image.RGBA) *image.RGBA {
	dst := image.NewRGBA(src.Rect)
	copy(dst.Pix, src.Pix)
	return dst
}

func TestDeltaEncoderSendsOnlyChangedTiles(t *testing.T) {
	enc := &deltaEncoder{}
	now := time.Unix(1_700_000_000, 0)
	img := newSolidRGBA(128, 64)

	fullPayload, err := enc.encodeFrame(img, 40, false, now)
	if err != nil || fullPayload == nil {
		t.Fatalf("首帧应输出整帧: payload=%v err=%v", fullPayload != nil, err)
	}
	full, err := controlframe.Decode(fullPayload)
	if err != nil {
		t.Fatalf("整帧容器解析失败: %v", err)
	}
	if !full.IsFull() || full.Seq != 1 || full.Width != 128 || full.Height != 64 {
		t.Fatalf("整帧容器字段不符: %+v", full)
	}

	samePayload, err := enc.encodeFrame(cloneRGBA(img), 40, false, now.Add(time.Second))
	if err != nil || samePayload != nil {
		t.Fatalf("静止画面应返回 nil: payload=%v err=%v", samePayload != nil, err)
	}

	changed := cloneRGBA(img)
	off := (10*changed.Stride + 10*4)
	changed.Pix[off], changed.Pix[off+1], changed.Pix[off+2] = 250, 250, 250
	deltaPayload, err := enc.encodeFrame(changed, 40, false, now.Add(2*time.Second))
	if err != nil || deltaPayload == nil {
		t.Fatalf("局部变化应输出补丁: payload=%v err=%v", deltaPayload != nil, err)
	}
	delta, err := controlframe.Decode(deltaPayload)
	if err != nil {
		t.Fatalf("补丁容器解析失败: %v", err)
	}
	if delta.IsFull() || delta.Seq != 2 || delta.Base != 1 || len(delta.Tiles) != 1 {
		t.Fatalf("补丁容器字段不符: %+v", delta)
	}
	tile := delta.Tiles[0]
	if tile.X != 0 || tile.Y != 0 || tile.W != 64 || tile.H != 64 || len(tile.Data) == 0 {
		t.Fatalf("脏格几何不符: %+v", tile)
	}

	forcedPayload, err := enc.encodeFrame(changed, 40, true, now.Add(3*time.Second))
	if err != nil || forcedPayload == nil {
		t.Fatalf("强制关键帧应输出整帧: err=%v", err)
	}
	forced, err := controlframe.Decode(forcedPayload)
	if err != nil || !forced.IsFull() || forced.Seq != 3 {
		t.Fatalf("强制关键帧字段不符: %+v err=%v", forced, err)
	}
}

func TestDeltaEncoderMergesHorizontalDirtyRun(t *testing.T) {
	// 0.3.44：同一行水平相邻的脏格合成一条带——少 N-1 份 JPEG 表头。
	enc := &deltaEncoder{}
	now := time.Unix(1_700_000_000, 0)
	img := newSolidRGBA(320, 64)
	if _, err := enc.encodeFrame(img, 40, false, now); err != nil {
		t.Fatalf("首帧编码失败: %v", err)
	}
	changed := cloneRGBA(img)
	for y := 10; y < 60; y++ {
		for x := 10; x < 200; x++ {
			off := y*changed.Stride + x*4
			changed.Pix[off], changed.Pix[off+1], changed.Pix[off+2] = 250, 250, 250
		}
	}
	payload, err := enc.encodeFrame(changed, 40, false, now.Add(time.Second))
	if err != nil || payload == nil {
		t.Fatalf("补丁编码失败: err=%v", err)
	}
	container, err := controlframe.Decode(payload)
	if err != nil {
		t.Fatalf("补丁容器解析失败: %v", err)
	}
	if container.IsFull() || len(container.Tiles) != 1 {
		t.Fatalf("相邻脏格应合并为 1 个条带，实际: %+v", container)
	}
	tile := container.Tiles[0]
	if tile.X != 0 || tile.Y != 0 || tile.W != 256 || tile.H != 64 {
		t.Fatalf("条带几何不符: %+v", tile)
	}
	perTileBytes := 0
	for x := 0; x < 256; x += controlframe.TileSize {
		part, err := capture.EncodeJPEG(changed.SubImage(image.Rect(x, 0, x+controlframe.TileSize, 64)), 40)
		if err != nil {
			t.Fatalf("逐格编码失败: %v", err)
		}
		perTileBytes += len(part)
	}
	if len(tile.Data) >= perTileBytes {
		t.Fatalf("条带应小于逐格总和: strip=%d tiles=%d", len(tile.Data), perTileBytes)
	}
}

func TestControlQualityFloorMatchesPythonAndABR(t *testing.T) {
	if controlMinQuality != 30 || controlABRFloorQ != controlMinQuality {
		t.Fatalf("画质下限应与 Python/ABR 一致为 30: min=%d floor=%d", controlMinQuality, controlABRFloorQ)
	}
	img := image.NewRGBA(image.Rect(0, 0, 320, 180))
	for y := 0; y < 180; y++ {
		for x := 0; x < 320; x++ {
			v := uint8((x*7 + y*13) % 251)
			img.SetRGBA(x, y, color.RGBA{R: v, G: (v * 3) % 255, B: (v * 7) % 255, A: 255})
		}
	}
	low, err := (&deltaEncoder{}).encodeFrame(img, 5, true, time.UnixMilli(1_700_000_000_000))
	if err != nil {
		t.Fatalf("low encode: %v", err)
	}
	floor, err := (&deltaEncoder{}).encodeFrame(img, 30, true, time.UnixMilli(1_700_000_000_000))
	if err != nil {
		t.Fatalf("floor encode: %v", err)
	}
	lowC, err := controlframe.Decode(low)
	if err != nil {
		t.Fatalf("decode low: %v", err)
	}
	floorC, err := controlframe.Decode(floor)
	if err != nil {
		t.Fatalf("decode floor: %v", err)
	}
	if !bytes.Equal(lowC.Full, floorC.Full) {
		t.Fatalf("低于 30 的入参必须钳制到 30，整帧 JPEG 应完全一致: low=%d floor=%d", len(lowC.Full), len(floorC.Full))
	}
}
