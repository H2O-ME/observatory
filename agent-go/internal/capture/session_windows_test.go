package capture

import "testing"

func TestProcessGrabberRecordMetaSuccessVsAttempt(t *testing.T) {
	g := &ProcessGrabber{}
	success := CaptureMeta{Backend: BackendDXGI, Desktop: "Default", SessionID: 2, SessionState: "ACTIVE"}
	g.recordMeta(success, true, true)
	if got := g.LastMeta(); got.Desktop != "Default" || got.Backend != BackendDXGI || got.SessionID != 2 {
		t.Fatalf("成功元数据未保存: %+v", got)
	}
	if got := g.LastAttemptMeta(); got.Desktop != "Default" || got.SessionState != "ACTIVE" {
		t.Fatalf("尝试元数据未保存: %+v", got)
	}

	fail := CaptureMeta{Backend: BackendGDI, Desktop: "Winlogon", SessionID: 2, SessionState: "LOCKED"}
	g.recordMeta(fail, true, false)
	if got := g.LastMeta(); got.Desktop != "Default" || got.Backend != BackendDXGI {
		t.Fatalf("失败尝试不应覆盖成功元数据: %+v", got)
	}
	if got := g.LastAttemptMeta(); got.Desktop != "Winlogon" || got.SessionState != "LOCKED" {
		t.Fatalf("失败尝试元数据应更新: %+v", got)
	}
	if g.SessionID() != 2 {
		t.Fatalf("失败尝试中的 session_id 也应更新: %d", g.SessionID())
	}

	g.recordMeta(CaptureMeta{Desktop: "Bogus"}, false, true)
	if got := g.LastMeta(); got.Desktop != "Default" {
		t.Fatalf("未解析到元数据时不应覆盖: %+v", got)
	}
}
