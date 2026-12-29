//go:build !windows

package relaysidecar

import (
	"errors"
	"time"
)

var (
	processAliveFn     = func(pid int) bool { return false }
	stopManagedProcess = func(pid int, timeout time.Duration) error { return nil }
	spawnRelayFn       = func(exePath, workDir string, env []string) (int, error) {
		return 0, errors.New("relaysidecar 仅支持 Windows")
	}
	findRelayProcessFn = func(dir string) (int, bool) { return 0, false }
)
