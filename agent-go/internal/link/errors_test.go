package link

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestLinkErrorStripsURLErrorURL(t *testing.T) {
	raw := &url.Error{Op: "Post", URL: "https://secret-domain.invalid/api/v1/agent/link", Err: errors.New("dial tcp 127.0.0.1: connectex refused")}
	err := Unavailable("失败: %v", raw)
	if strings.Contains(err.Error(), "secret-domain") || strings.Contains(err.Error(), "https://") {
		t.Fatalf("链路错误不应包含 URL: %s", err)
	}
	if !strings.Contains(err.Error(), "connectex refused") {
		t.Fatalf("内层网络原因应保留: %s", err)
	}
}
