package service

import (
	"fmt"
	"testing"

	"golang.org/x/sys/windows"
)

func TestServiceErrorClassification(t *testing.T) {
	if !isServiceMissing(windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		t.Fatal("1060 应识别为服务不存在")
	}
	if isServiceMissing(windows.ERROR_ACCESS_DENIED) {
		t.Fatal("权限不足不得当成服务不存在")
	}
	if !isServiceAlreadyRunning(fmt.Errorf("start: %w", windows.ERROR_SERVICE_ALREADY_RUNNING)) {
		t.Fatal("1056 包装后仍应识别为服务已在运行")
	}
	if isServiceAlreadyRunning(windows.ERROR_ACCESS_DENIED) {
		t.Fatal("权限不足不得当成已在运行")
	}
}
