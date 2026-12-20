// 截图命令（screenshot / collect_now）：与 Python runtime.py:2061-2078 同语义
// （命令触发的一次性截图，总是出帧；帧经引擎 OnFrame 入队上传，回执字段一致）。
package command

import (
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
)

// RegisterCapture 注册 screenshot / collect_now 处理器。
func RegisterCapture(d *Dispatcher, engine *capture.Engine) {
	handler := func(_ *Command) *Result {
		if engine == nil {
			return &Result{OK: false, Error: "截图失败: 采集引擎未初始化"}
		}
		frame, err := engine.CaptureNow(time.Now().UnixMilli())
		if err != nil {
			return &Result{OK: false, Error: "截图失败: " + err.Error()}
		}
		return &Result{
			OK: true,
			Result: map[string]any{
				"frame_ts": frame.DeviceTSMS,
				"width":    frame.Width,
				"height":   frame.Height,
				"bytes":    len(frame.JPEG),
			},
		}
	}
	d.Register("screenshot", handler)
	d.Register("collect_now", handler)
}
