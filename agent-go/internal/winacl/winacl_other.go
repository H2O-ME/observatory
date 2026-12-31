//go:build !windows

package winacl

// HardenFile 非 Windows 平台空实现（ACL 收紧仅适用于 Windows）。
func HardenFile(path string) error { return nil }

// HardenDir 非 Windows 平台空实现（ACL 收紧仅适用于 Windows）。
func HardenDir(path string) error { return nil }
