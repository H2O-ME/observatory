package service

import (
	"os"
	"strings"
	"testing"
)

func TestWatchdogTaskXML(t *testing.T) {
	x := WatchdogTaskXML()
	for _, want := range []string{
		"<URI>\\" + WatchdogTaskName + "</URI>",
		"<Interval>PT2M</Interval>",
		"<UserId>S-1-5-18</UserId>",
		MaintenanceFlagName,
		"sc.exe start " + Name,
		"sc.exe qc " + Name,
	} {
		if !strings.Contains(x, want) {
			t.Fatalf("watchdog xml missing %q:\n%s", want, x)
		}
	}
}

func TestMaintenancePauseFlagRoundTrip(t *testing.T) {
	t.Setenv("ProgramData", t.TempDir())
	SetMaintenancePause(true)
	if _, err := os.Stat(MaintenanceFlagPath()); err != nil {
		t.Fatal("pause flag should exist after SetMaintenancePause(true)")
	}
	SetMaintenancePause(false)
	if _, err := os.Stat(MaintenanceFlagPath()); !os.IsNotExist(err) {
		t.Fatal("pause flag should be removed after SetMaintenancePause(false)")
	}
}
