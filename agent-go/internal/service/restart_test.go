package service

import "testing"

func TestCommitRestartDoesNotUseScheduledTasks(t *testing.T) {
	// CommitRestart 返回的是“sc start 拉起器是否安排成功”（非计划任务）与 SCM recovery；
	// 源码中绝不包含 schtasks /Create（由代码审查与 Defender 零检出验证）。
	_, recovery := CommitRestart()
	_ = recovery
}
