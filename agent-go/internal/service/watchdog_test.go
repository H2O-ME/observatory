package service

import "testing"

func TestLegacyWatchdogNameMatchesRemovedTask(t *testing.T) {
	if LegacyWatchdogTaskName != "ObservatoryAgentGoWatchdog" {
		t.Fatalf("unexpected legacy watchdog task name: %s", LegacyWatchdogTaskName)
	}
}
