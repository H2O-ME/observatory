// Package link 是唯一链路：WS 与 HTTP 长轮询只是同一份协议的两个载体。
// 契约见 COMPATIBILITY.md §4/§5/§6/§8/§9/§10（出处 agent/observatory_agent/core/link.py）。
package link

import (
	"errors"
	"fmt"
	"net/url"
)

// Kind 链路错误分类，对齐 Python LinkError 家族（link.py:131-178）。
type Kind int

const (
	// KindUnavailable 网络层不可达/服务端 5xx：退避重试或降级载体。
	KindUnavailable Kind = iota
	// KindAuth 鉴权失败（HTTP 401/403、WS 4401）：单飞重注册。
	KindAuth
	// KindGone 终态（HTTP 410、WS 4410/4002）：设备被卸载，停止重连。
	KindGone
	// KindBadRequest 请求非法（422 及其他 4xx）：丢弃该批上行防毒消息拖死链路。
	KindBadRequest
	// KindRateLimited 被限流（429/WS 4429）：按 Retry-After 退避。
	KindRateLimited
	// KindClosed 链路已关闭后的调用。
	KindClosed
)

// Error 链路错误；类型断言 *Error 后按 Kind 分派。
type Error struct {
	Kind        Kind
	Msg         string
	MsgIDs      []string // 422：被拒批次的上行 id（整批丢弃）
	RetryAfterS float64  // 429/4429：退避秒数
}

func (e *Error) Error() string { return e.Msg }

func errf(kind Kind, format string, a ...any) *Error {
	// *url.Error 的默认字符串包含完整 URL（https://domain/...）：统一剥成内层网络错误，
	// 避免域名/地址写进本地日志与 last_error 上报。
	scrubbed := make([]any, len(a))
	for i, arg := range a {
		if err, ok := arg.(error); ok {
			scrubbed[i] = stripURLError(err)
		} else {
			scrubbed[i] = arg
		}
	}
	return &Error{Kind: kind, Msg: fmt.Sprintf(format, scrubbed...)}
}

func stripURLError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

func Unavailable(format string, a ...any) *Error { return errf(KindUnavailable, format, a...) }
func AuthError(format string, a ...any) *Error   { return errf(KindAuth, format, a...) }
func GoneError(format string, a ...any) *Error   { return errf(KindGone, format, a...) }
func RateLimited(retryAfterS float64, format string, a ...any) *Error {
	return &Error{Kind: KindRateLimited, Msg: fmt.Sprintf(format, a...), RetryAfterS: retryAfterS}
}

// BadRequest 带 msg_ids（调用方据此整批丢弃 outbox 条目）。
func BadRequest(msgIDs []string, format string, a ...any) *Error {
	return &Error{Kind: KindBadRequest, Msg: fmt.Sprintf(format, a...), MsgIDs: msgIDs}
}

// Closed 链路已关闭。
func Closed() *Error { return &Error{Kind: KindClosed, Msg: "链路已关闭"} }

// KindOf 提取错误的 Kind；非链路错误一律视为 Unavailable（兜底降级）。
func KindOf(err error) Kind {
	if le, ok := err.(*Error); ok {
		return le.Kind
	}
	return KindUnavailable
}
