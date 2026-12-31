//go:build windows

package winacl

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// HardenFile 将普通文件的 DACL 收紧为仅 SYSTEM 与 Builtin Administrators 完全控制；
// 绝不使用 OI/CI 继承标志（0.3.41 文件 ACL 事故铁律），不派生 icacls 子进程。
func HardenFile(path string) error {
	if skipACLHardening() {
		return nil
	}
	return harden(path, 0)
}

// HardenDir 将目录的 DACL 收紧为仅 SYSTEM 与 Builtin Administrators 完全控制（目录可带 OI/CI）。
func HardenDir(path string) error {
	if skipACLHardening() {
		return nil
	}
	return harden(path, uint32(windows.CONTAINER_INHERIT_ACE|windows.OBJECT_INHERIT_ACE))
}

// harden 通过 SetEntriesInAclW（windows.ACLFromEntries 内部调用并复制到
// Go 堆，避免 LocalFree 生命周期问题）构造两条显式 ACE，再用
// SetNamedSecurityInfoW 写入 DACL 并置 PROTECTED_DACL 阻断继承（等价于
// icacls /inheritance:r，无外部进程）。
func harden(path string, inheritance uint32) error {
	systemSID, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return fmt.Errorf("创建 SYSTEM SID 失败: %w", err)
	}
	adminsSID, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return fmt.Errorf("创建 Administrators SID 失败: %w", err)
	}
	entries := []windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_WELL_KNOWN_GROUP,
				TrusteeValue: windows.TrusteeValueFromSID(systemSID),
			},
		},
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_ALIAS,
				TrusteeValue: windows.TrusteeValueFromSID(adminsSID),
			},
		},
	}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return fmt.Errorf("构造 %s 的 DACL 失败: %w", path, err)
	}
	if err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		acl,
		nil,
	); err != nil {
		return fmt.Errorf("收紧 %s 的 DACL 失败: %w", path, err)
	}
	return nil
}
