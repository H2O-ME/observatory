package control

import (
	"io"
	"os"
	"testing"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
)

func TestDrainStderrMetaAndFailureLines(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	var metas []capture.CaptureMeta
	m := NewManager(Options{
		OnCaptureMeta: func(meta capture.CaptureMeta) {
			metas = append(metas, meta)
		},
	})
	sess := &activeSession{proc: &capture.UserProcess{Stderr: r}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.WriteString(w,
			capture.FormatMetaLine(capture.CtrlMetaPrefix, capture.CaptureMeta{
				Backend: "gdi", Desktop: "Winlogon", SessionID: 4, SessionState: "LOCKED",
			})+"\n"+
				"普通启动日志\n"+
				"capture frame failed: BitBlt 失败\n"+
				capture.FormatMetaLine(capture.CtrlMetaPrefix, capture.CaptureMeta{
					Backend: "dxgi", Desktop: "Default", SessionID: 4, SessionState: "ACTIVE",
				})+"\n"+
				"capture fatal: 桌面采集持续失败超过 20s\n",
		)
		_ = w.Close()
	}()
	m.drainStderr(sess)
	<-done
	_ = r.Close()

	if len(metas) != 2 || metas[0].Desktop != "Winlogon" || metas[0].SessionState != "LOCKED" || metas[1].Backend != "dxgi" {
		t.Fatalf("OnCaptureMeta 回调不符预期: %+v", metas)
	}
	if sess.getLastErr() != "capture fatal: 桌面采集持续失败超过 20s" {
		t.Fatalf("未记录最后一条采集错误行: %q", sess.getLastErr())
	}
	if got := captureFailureSummary(sess.getLastErr(), nil); got != "桌面采集持续失败超过 20s" {
		t.Fatalf("captureFailureSummary 去前缀失败: %q", got)
	}
}
