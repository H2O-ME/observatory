// App 的实时控制适配：实现 control.Sender，把 Link 能力暴露给控制管理器。
package app

import (
	"log"
)

// SendControlFrame 上行一帧实时控制画面（仅 WS 载体）。
func (a *App) SendControlFrame(session string, payload []byte, tsMS int64) bool {
	if a.Link == nil {
		return false
	}
	return a.Link.SendControlFrame(session, payload, tsMS)
}

// DropControlFrames 丢弃尚未发出的控制帧。
func (a *App) DropControlFrames(session string) {
	if a.Link != nil {
		a.Link.DropControlFrames(session)
	}
}

// SendEvent 上报控制事件（control_ended / control_failed 等）。
func (a *App) SendEvent(event string, data map[string]any) {
	if a.Link == nil {
		return
	}
	body := map[string]any{"event": event, "data": data}
	if err := a.Link.Send("event", body); err != nil {
		log.Printf("控制事件 %s 入队失败: %v", event, err)
	}
}

// controlMaxWidth 读取服务端下发的控制帧最长边（受 a.mu 保护）。
func (a *App) controlMaxWidth() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return int(a.Config.IntSetting("control_max_width", 1024))
}

// controlEnabled 读取服务端下发的实时控制总开关（受 a.mu 保护）。
func (a *App) controlEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Config.BoolSetting("control_enabled", true)
}
