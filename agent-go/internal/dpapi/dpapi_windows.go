//go:build windows

// Package dpapi 使用 Windows Data Protection API（CryptProtectData/CryptUnprotectData）
// 保护本地敏感配置（如服务器线路 base_urls），使磁盘 config.json 不出现明文 URL。
// 使用 CRYPTPROTECT_LOCAL_MACHINE（密文绑定本机，拷到其他机器无法解密）+ 应用熵，
// 不做自定义 XOR/Base64 混淆，依赖系统标准 DPAPI 原语。
package dpapi

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modCrypt32         = windows.NewLazySystemDLL("crypt32.dll")
	procCryptProtect   = modCrypt32.NewProc("CryptProtectData")
	procCryptUnprotect = modCrypt32.NewProc("CryptUnprotectData")
)

type dataBlob struct {
	Size uint32
	Data *byte
}

var entropy = []byte("observatory.base_urls.v1")

const cryptProtectLocalMachine = 0x00000004

// Protect 使用本机 DPAPI 加密明文。
func Protect(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, nil
	}
	in := dataBlob{Size: uint32(len(plain)), Data: &plain[0]}
	ent := dataBlob{Size: uint32(len(entropy)), Data: &entropy[0]}
	var out dataBlob
	r, _, err := procCryptProtect.Call(
		uintptr(unsafe.Pointer(&in)),
		0,
		uintptr(unsafe.Pointer(&ent)),
		0, 0,
		uintptr(cryptProtectLocalMachine),
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		return nil, fmt.Errorf("CryptProtectData failed: %w", err)
	}
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(out.Data))))
	res := make([]byte, out.Size)
	if out.Size > 0 {
		copy(res, unsafe.Slice(out.Data, int(out.Size)))
	}
	return res, nil
}

// Unprotect 使用本机 DPAPI 解密。
func Unprotect(blob []byte) ([]byte, error) {
	if len(blob) == 0 {
		return nil, nil
	}
	in := dataBlob{Size: uint32(len(blob)), Data: &blob[0]}
	ent := dataBlob{Size: uint32(len(entropy)), Data: &entropy[0]}
	var out dataBlob
	r, _, err := procCryptUnprotect.Call(
		uintptr(unsafe.Pointer(&in)),
		0,
		uintptr(unsafe.Pointer(&ent)),
		0, 0,
		uintptr(cryptProtectLocalMachine),
		uintptr(unsafe.Pointer(&out)),
	)
	if r == 0 {
		if err != nil && !errors.Is(err, syscall.Errno(0)) {
			return nil, fmt.Errorf("CryptUnprotectData failed: %w", err)
		}
		return nil, errors.New("CryptUnprotectData failed")
	}
	defer windows.LocalFree(windows.Handle(uintptr(unsafe.Pointer(out.Data))))
	res := make([]byte, out.Size)
	if out.Size > 0 {
		copy(res, unsafe.Slice(out.Data, int(out.Size)))
	}
	return res, nil
}
