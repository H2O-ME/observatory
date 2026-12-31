// Package winacl 提供原生 Windows DACL 收紧实现：仅授予 SYSTEM 与
// Builtin Administrators 完全控制并阻断继承，全程不派生任何外部命令进程。
package winacl

import "os"

const skipACLHardeningEnv = "OBS_SKIP_ACL_HARDEN"

// skipACLHardening 测试/诊断专用开关（与旧 icacls 逻辑保持一致）：
// 收紧到 SYSTEM+Administrators 后，未提升的测试进程（UAC 下 Administrators
// 为 deny-only SID）可能读不回文件，集成测试用该开关关闭加固。
func skipACLHardening() bool {
	return os.Getenv(skipACLHardeningEnv) == "1"
}
