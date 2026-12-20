package command

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
)

func smallJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 10, G: 20, B: 30, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCaptureCommandResultShape(t *testing.T) {
	data := smallJPEG(t, 40, 30)
	emitted := 0
	engine := capture.NewEngine(
		func(quality, maxWidth int) ([]byte, int, int, error) { return data, 40, 30, nil },
		capture.DefaultSettings(),
		func() int64 { return 1234 },
	)
	engine.SetOnFrame(func(frame capture.Frame) { emitted++ })
	d := NewDispatcher(8)
	RegisterCapture(d, engine)

	for _, kind := range []string{"screenshot", "collect_now"} {
		res := d.Dispatch(&Command{ID: "cap-" + kind, Type: kind, Payload: map[string]any{}})
		if !res.OK || res.Result == nil {
			t.Fatalf("%s 应成功: %+v", kind, res)
		}
		if res.Result["width"] != 40 || res.Result["height"] != 30 || res.Result["bytes"] != len(data) {
			t.Fatalf("%s 回执字段不符: %+v", kind, res.Result)
		}
		if _, ok := res.Result["frame_ts"].(int64); !ok {
			t.Fatalf("%s frame_ts 类型不符: %#v", kind, res.Result["frame_ts"])
		}
	}
	if emitted != 2 {
		t.Fatalf("每次截图都应产出帧: %d", emitted)
	}
}

func TestCaptureCommandFailureResult(t *testing.T) {
	engine := capture.NewEngine(
		func(quality, maxWidth int) ([]byte, int, int, error) {
			return nil, 0, 0, errors.New("BitBlt 失败")
		},
		capture.DefaultSettings(),
		func() int64 { return time.Now().UnixMilli() },
	)
	d := NewDispatcher(8)
	RegisterCapture(d, engine)
	res := d.Dispatch(&Command{ID: "cap-fail", Type: "screenshot", Payload: map[string]any{}})
	if res.OK || !strings.Contains(res.Error, "截图失败") {
		t.Fatalf("失败回执不符: %+v", res)
	}
}
