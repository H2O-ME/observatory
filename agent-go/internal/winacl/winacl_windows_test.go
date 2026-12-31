//go:build windows

package winacl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

type savedDACL struct {
	// sd 持有自相对安全描述符内存，dacl 指向其中；两者必须一起存活。
	sd   *windows.SECURITY_DESCRIPTOR
	dacl *windows.ACL
}

func saveDACL(t *testing.T, path string) savedDACL {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("读取 %s 初始 DACL 失败: %v", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("解析 %s 初始 DACL 失败: %v", path, err)
	}
	return savedDACL{sd: sd, dacl: dacl}
}

func restoreDACL(t *testing.T, path string, saved savedDACL) {
	t.Helper()
	if saved.dacl == nil {
		return
	}
	err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		saved.dacl,
		nil,
	)
	if err != nil {
		t.Logf("恢复 %s 原始 DACL 失败（临时目录清理可能受影响）: %v", path, err)
	}
	_ = saved.sd
}

type daclInfo struct {
	control windows.SECURITY_DESCRIPTOR_CONTROL
	sids    []string
	types   []uint8
	flags   []uint8
	masks   []windows.ACCESS_MASK
}

func readDACL(t *testing.T, path string) daclInfo {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("读取 %s DACL 失败: %v", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatalf("读取 %s 安全描述符控制位失败: %v", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("解析 %s DACL 失败: %v", path, err)
	}
	if dacl == nil {
		t.Fatalf("%s 的 DACL 为 NULL", path)
	}
	info := daclInfo{control: control}
	for i := uint16(0); i < dacl.AceCount; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
			t.Fatalf("读取 %s 第 %d 条 ACE 失败: %v", path, i, err)
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		info.sids = append(info.sids, sid.String())
		info.types = append(info.types, ace.Header.AceType)
		info.flags = append(info.flags, ace.Header.AceFlags)
		info.masks = append(info.masks, ace.Mask)
	}
	return info
}

const fileAllAccess = 0x1f01ff

func assertHardenedDACL(t *testing.T, path string, wantInherit, wantProtected bool) {
	t.Helper()
	info := readDACL(t, path)
	if wantProtected && info.control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("%s DACL 应受保护（SE_DACL_PROTECTED 未置位），control=0x%x", path, info.control)
	}
	if len(info.sids) == 0 {
		t.Fatalf("%s 没有任何 ACE", path)
	}
	if wantProtected && !wantInherit && len(info.sids) != 2 {
		t.Fatalf("%s 应仅有 2 条 ACE，实际 %d：sids=%v flags=%v masks=%#x", path, len(info.sids), info.sids, info.flags, info.masks)
	}
	seen := map[string]bool{}
	effective := map[string]bool{}
	hasInheritable := false
	for i, sid := range info.sids {
		seen[sid] = true
		if sid != "S-1-5-18" && sid != "S-1-5-32-544" {
			t.Fatalf("%s 出现非预期受托人 %s", path, sid)
		}
		if info.types[i] != windows.ACCESS_ALLOWED_ACE_TYPE {
			t.Fatalf("%s 第 %d 条 ACE 类型应为 ACCESS_ALLOWED: %d", path, i, info.types[i])
		}
		mask := info.masks[i]
		if mask&windows.GENERIC_ALL == 0 && mask&fileAllAccess != fileAllAccess {
			t.Fatalf("%s 第 %d 条 ACE 不是完全控制: mask=0x%x", path, i, mask)
		}
		hasOI := info.flags[i]&windows.OBJECT_INHERIT_ACE != 0
		hasCI := info.flags[i]&windows.CONTAINER_INHERIT_ACE != 0
		if hasOI || hasCI {
			hasInheritable = true
		}
		if info.flags[i]&windows.INHERIT_ONLY_ACE == 0 {
			effective[sid] = true
		}
		if !wantInherit && (hasOI || hasCI) {
			t.Fatalf("%s 文件 ACE 不得带 OI/CI: flags=0x%x", path, info.flags[i])
		}
	}
	if wantInherit && !hasInheritable {
		t.Fatalf("%s 目录 ACE 应带 (OI)(CI) 供子项继承: flags=%v", path, info.flags)
	}
	for _, required := range []string{"S-1-5-18", "S-1-5-32-544"} {
		if !seen[required] {
			t.Fatalf("%s 缺少受托人 %s: %v", path, required, info.sids)
		}
		if !effective[required] {
			t.Fatalf("%s 缺少 %s 的有效（非 inherit-only）ACE: sids=%v flags=%v", path, required, info.sids, info.flags)
		}
	}
}

func processIsElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

func TestHardenFile(t *testing.T) {
	t.Setenv("OBS_SKIP_ACL_HARDEN", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.json")
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := saveDACL(t, path)
	t.Cleanup(func() { restoreDACL(t, path, saved) })

	if err := HardenFile(path); err != nil {
		t.Fatalf("HardenFile 失败: %v", err)
	}
	assertHardenedDACL(t, path, false, true)

	// ③ 当前 SYSTEM/管理员进程仍可读写文件。未提升进程在 UAC 下持有
	// deny-only Administrators SID，无法验证该断言，显式跳过并记录。
	if processIsElevated() {
		if err := os.WriteFile(path, []byte("updated"), 0o600); err != nil {
			t.Fatalf("收紧 ACL 后管理员/SYSTEM 仍应可写: %v", err)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "updated" {
			t.Fatalf("收紧 ACL 后管理员/SYSTEM 仍应可读: raw=%q err=%v", raw, err)
		}
	} else {
		t.Log("当前进程未提升（UAC Administrators deny-only），跳过读写断言")
	}
}

func TestHardenDir(t *testing.T) {
	t.Setenv("OBS_SKIP_ACL_HARDEN", "")
	parent := t.TempDir()
	dir := filepath.Join(parent, "staging")
	child := filepath.Join(dir, "child.txt")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(child, []byte("child"), 0o600); err != nil {
		t.Fatal(err)
	}
	savedDir := saveDACL(t, dir)
	savedChild := saveDACL(t, child)
	t.Cleanup(func() {
		restoreDACL(t, child, savedChild)
		restoreDACL(t, dir, savedDir)
	})

	if err := HardenDir(dir); err != nil {
		t.Fatalf("HardenDir 失败: %v", err)
	}
	assertHardenedDACL(t, dir, true, true)
	// 目录收紧后会向已存在子文件传播继承 ACE；子文件 ACE 不得带 OI/CI。
	assertHardenedDACL(t, child, false, false)

	if processIsElevated() {
		probe := filepath.Join(dir, "probe.txt")
		if err := os.WriteFile(probe, []byte("probe"), 0o600); err != nil {
			t.Fatalf("收紧 ACL 后管理员/SYSTEM 仍应可在目录内创建文件: %v", err)
		}
	}
}

func TestHardenRespectsSkipEnv(t *testing.T) {
	t.Setenv("OBS_SKIP_ACL_HARDEN", "1")
	dir := t.TempDir()
	file := filepath.Join(dir, "skip.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeFile := readDACL(t, file)
	beforeDir := readDACL(t, dir)

	if err := HardenFile(file); err != nil {
		t.Fatalf("跳过开关下 HardenFile 应返回 nil: %v", err)
	}
	if err := HardenDir(dir); err != nil {
		t.Fatalf("跳过开关下 HardenDir 应返回 nil: %v", err)
	}
	if after := readDACL(t, file); after.control != beforeFile.control || strings.Join(after.sids, ",") != strings.Join(beforeFile.sids, ",") {
		t.Fatalf("OBS_SKIP_ACL_HARDEN=1 时文件 DACL 不应被修改: before=%+v after=%+v", beforeFile, after)
	}
	if after := readDACL(t, dir); after.control != beforeDir.control || strings.Join(after.sids, ",") != strings.Join(beforeDir.sids, ",") {
		t.Fatalf("OBS_SKIP_ACL_HARDEN=1 时目录 DACL 不应被修改: before=%+v after=%+v", beforeDir, after)
	}
}

// TestNoExternalProcessUsage 静态确认 winacl 实现不导入 os/exec、不拼接外部
// exe 路径（icacls 等），保证 ACL 收紧完全走 Windows API。
func TestNoExternalProcessUsage(t *testing.T) {
	for _, name := range []string{"winacl.go", "winacl_windows.go", "winacl_other.go"} {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", name, err)
		}
		src := string(raw)
		for _, forbidden := range []string{`"os/exec"`, ".exe", "RunExe", "exec.Command"} {
			if strings.Contains(src, forbidden) {
				t.Fatalf("%s 不应包含外部进程调用痕迹 %q", name, forbidden)
			}
		}
	}
}
