//go:build !windows

// 非 Windows 平台（Linux CI 交叉测试）提供确定性封装供单测使用；生产目标仅为 Windows DPAPI。
package dpapi

// Protect 非 Windows 测试环境原样返回（CI 只验证 JSON 序列化/反序列化契约）。
func Protect(plain []byte) ([]byte, error) {
	return append([]byte(nil), plain...), nil
}

// Unprotect 非 Windows 测试环境原样返回。
func Unprotect(blob []byte) ([]byte, error) {
	return append([]byte(nil), blob...), nil
}
