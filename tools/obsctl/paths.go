package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func localReadPath(p string) (string, error) {
	clean := filepath.Clean(p)
	if strings.Contains(clean, "..") {
		return "", fmt.Errorf("本地读取路径不允许包含 .. : %s", p)
	}
	return filepath.Abs(clean)
}

func readLocalFile(p string) ([]byte, error) {
	full, err := localReadPath(p)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(full)
}

func localOutPath(name string) (string, error) {
	base := sanitizeFilename(filepath.Base(name))
	if base == "" || base == "." || strings.Contains(base, "..") {
		return "", fmt.Errorf("非法输出文件名: %q", name)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return filepath.Join(cwd, base), nil
}
