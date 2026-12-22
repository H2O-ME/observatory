package service

import (
	"strings"
	"testing"
	"time"
)

func TestPlanRestartBoundaries(t *testing.T) {
	now := time.Date(2026, 1, 2, 15, 4, 5, 999_000_000, time.Local)
	plan, err := PlanRestart(now, RestartDelayS)
	if err != nil {
		t.Fatal(err)
	}
	if plan.TaskName != "ObservatoryAgentGo-Restart" {
		t.Fatalf("任务名不符: %q", plan.TaskName)
	}
	if plan.StartBoundary != "2026-01-02T15:04:15" {
		t.Fatalf("StartBoundary 不符: %q", plan.StartBoundary)
	}
	if plan.EndBoundary != "2026-01-02T15:06:15" {
		t.Fatalf("EndBoundary 不符: %q", plan.EndBoundary)
	}
	if len(plan.Action) != 3 || plan.Action[0] != "sc.exe" || plan.Action[1] != "start" || plan.Action[2] != Name {
		t.Fatalf("Action 不符: %#v", plan.Action)
	}
	for _, bad := range []time.Duration{0, 500 * time.Millisecond, 4000 * time.Second} {
		if _, err := PlanRestart(now, bad); err == nil {
			t.Fatalf("非法 delay %s 应报错", bad)
		}
	}
}

func TestRestartTaskXMLContainsRequiredFields(t *testing.T) {
	plan, err := PlanRestart(time.Now(), RestartDelayS)
	if err != nil {
		t.Fatal(err)
	}
	text := RestartTaskXML(plan)
	for _, want := range []string{
		"<StartBoundary>" + plan.StartBoundary + "</StartBoundary>",
		"<EndBoundary>" + plan.EndBoundary + "</EndBoundary>",
		"<DeleteExpiredTaskAfter>PT2M</DeleteExpiredTaskAfter>",
		"<UserId>S-1-5-18</UserId>",
		"<RunLevel>HighestAvailable</RunLevel>",
		"<Command>sc.exe</Command>",
		"<Arguments>start " + Name + "</Arguments>",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("任务 XML 缺少 %q:\n%s", want, text)
		}
	}
}

func TestEncodeUTF16LEHasBOM(t *testing.T) {
	data := encodeUTF16LE("<Task/>")
	if len(data) < 2 || data[0] != 0xFF || data[1] != 0xFE {
		t.Fatalf("应带 UTF-16 LE BOM: % x", data[:2])
	}
	if len(data) != 2+len("<Task/>")*2 {
		t.Fatalf("UTF-16 长度不符: %d", len(data))
	}
}
