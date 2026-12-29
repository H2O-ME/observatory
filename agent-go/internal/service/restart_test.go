package service

import "testing"

func TestCommitRestartNeverRegistersScheduledTask(t *testing.T) {
	// CommitRestart 现在只走 SCM recovery，第一返回值（一次性计划任务）必须恒为 false。
	registered, _ := CommitRestart()
	if registered {
		t.Fatal("CommitRestart 不得返回计划任务已注册")
	}
}
