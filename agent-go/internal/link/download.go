// 受控端安装包下载（link.py download_package 的 Go 对齐）：
// 全线路轮换 + 多轮重试 + .part 断点续传（Range/206）+ 单连接读空闲超时。
package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DownloadAttempts    = 6
	DownloadBackoff     = 4 * time.Second
	DownloadReadTimeout = 30 * time.Second
	downloadBufBytes    = 64 * 1024
	downloadBodyPreview = 512
)

var (
	packageVersionRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	contentRangeRE   = regexp.MustCompile(`(?i)bytes\s+(\d+)-\d+/(\d+|\*)`)
)

// packageDLMu 串行化包下载与线路切换，避免多条后台下载互相抢 currentBase/rotateBase。
var packageDLMu sync.Mutex

// DownloadGoPackage 下载指定版本的 Go 受控端包到 destination。只负责传输，
// sha256 校验由 update 包在下载完成后执行；失败保留 .part 供下一轮续传。
func (c *Client) DownloadGoPackage(ctx context.Context, version, destination string) error {
	if version == "" {
		return BadRequest(nil, "下载安装包缺少版本号")
	}
	if !packageVersionRE.MatchString(version) {
		return BadRequest(nil, "非法安装包版本号: %q", version)
	}
	return c.downloadPackage(ctx, "/api/v1/public/go-agent/"+version+"/package", "version="+version, destination)
}

// DownloadURLPackage 下载服务端给定的相对路径组件包（如 relay_offer 的 url）。
// 严格限制必须是 /api/v1/public/ 下的相对路径（拒绝绝对 URL 与 .. 穿越），
// 带设备 token 鉴权，支持 .part 断点续传与 416 重下；失败保留 .part 供下次续传。
func (c *Client) DownloadURLPackage(ctx context.Context, relURL, destination string) error {
	relURL = strings.TrimSpace(relURL)
	if !strings.HasPrefix(relURL, "/api/v1/public/") ||
		!strings.HasPrefix(relURL, "/") || strings.HasPrefix(relURL, "//") ||
		strings.Contains(relURL, "..") || strings.ContainsAny(relURL, "?#\\") {
		return BadRequest(nil, "非法组件下载路径")
	}
	return c.downloadPackage(ctx, relURL, "path="+relURL, destination)
}

func (c *Client) downloadPackage(ctx context.Context, path, label, destination string) error {
	packageDLMu.Lock()
	defer packageDLMu.Unlock()
	abs, err := filepath.Abs(destination)
	if err != nil {
		return BadRequest(nil, "安装包目标路径非法: %v", err)
	}
	baseDir := filepath.Dir(abs)
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return Unavailable("创建安装包目录失败: %v", err)
	}
	part := abs + ".part"
	offset := int64(0)
	if info, err := os.Stat(part); err == nil && !info.IsDir() {
		offset = info.Size()
		if offset > 0 {
			log.Printf("发现半截安装包 %s（%d 字节），尝试断点续传", filepath.Base(part), offset)
		}
	}
	var lastErr error
	for attempt := 1; attempt <= DownloadAttempts; attempt++ {
		if attempt > 1 {
			delay := DownloadBackoff * time.Duration(attempt-1)
			log.Printf("安装包下载第 %d/%d 轮失败（%v），%.0fs 后带 %d 字节续传重试",
				attempt-1, DownloadAttempts, lastErr, delay.Seconds(), offset)
			if !sleepDownload(ctx, delay) {
				return Unavailable("请求被取消: %v", ctx.Err())
			}
		}
		bases := c.BaseURLs()
		if len(bases) == 0 {
			return Unavailable("没有配置服务器线路")
		}
		attemptErr := error(nil)
		for i := 0; i < max(1, len(bases)); i++ {
			if ctx.Err() != nil {
				return Unavailable("请求被取消: %v", ctx.Err())
			}
			base := c.currentBase()
			newOffset, ok, err := c.downloadOnce(ctx, base, path, part, offset)
			if err == nil && ok {
				offset = newOffset
				if offset <= 0 {
					_ = os.Remove(part)
					return Unavailable("安装包为空（%s）", label)
				}
				if err := os.Rename(part, abs); err != nil {
					return Unavailable("落盘安装包失败: %v", err)
				}
				log.Printf("下载安装包完成 %s bytes=%d", label, offset)
				return nil
			}
			if info, statErr := os.Stat(part); statErr == nil && !info.IsDir() {
				offset = info.Size()
			} else {
				offset = 0
			}
			if err != nil {
				// 致命语义错误（4xx 等）不重试：响应体没读完也要立刻收尾。
				if KindOf(err) != KindUnavailable {
					return err
				}
				attemptErr = err
				lastErr = err
			}
			if err == nil {
				// 不应走到；防御性按连接失败处理。
				attemptErr = Unavailable("下载未取得进展")
				lastErr = attemptErr
			}
			c.rotateBase()
		}
		if attemptErr != nil {
			lastErr = attemptErr
		}
	}
	if lastErr == nil {
		lastErr = errors.New("无进展")
	}
	return Unavailable("安装包下载连续 %d 轮失败（%s）: %v", DownloadAttempts, label, lastErr)
}

func sleepDownload(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// downloadOnce 对一条线路发起一次带 Range 的请求。返回更新后的 offset、是否
// 完成（落盘到 .part 结束）；连接/读中断返回 Unavailable 让外层换线路/轮次。
func (c *Client) downloadOnce(
	ctx context.Context,
	base, path, part string,
	offset int64,
) (int64, bool, error) {
	headers := c.Headers(nil)
	if offset > 0 {
		headers["Range"] = fmt.Sprintf("bytes=%d-", offset)
	}
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+path, nil)
	if err != nil {
		return offset, false, Unavailable("构造请求失败: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := *c.http
	client.Timeout = 0
	timer := time.AfterFunc(DownloadReadTimeout, cancel)
	resp, err := client.Do(req)
	if err != nil {
		timer.Stop()
		if ctx.Err() != nil {
			return offset, false, Unavailable("请求被取消: %v", ctx.Err())
		}
		return offset, false, Unavailable("下载请求失败: %v", err)
	}
	defer func() {
		timer.Stop()
		_ = resp.Body.Close()
	}()
	status := resp.StatusCode
	if status == http.StatusRequestedRangeNotSatisfiable && offset > 0 {
		// 半截文件比服务端包还大/偏移失效：丢弃 .part 立即整包重下，
		// 不能把可自愈的脏 .part 变成永久更新失败。
		log.Printf("续传被服务端拒绝（HTTP 416），丢弃半截安装包重新下载")
		_ = os.Remove(part)
		return c.downloadOnce(ctx, base, path, part, 0)
	}
	if status < 200 || status >= 300 {
		preview := make([]byte, downloadBodyPreview)
		n, _ := io.ReadFull(io.LimitReader(resp.Body, int64(len(preview))), preview)
		r := &Response{Status: status, Header: resp.Header, Body: preview[:n]}
		return offset, false, RaiseForStatus(r, nil, "package")
	}
	modeAppend := false
	currentOffset := offset
	if offset > 0 {
		if status == http.StatusPartialContent {
			start, total, parsed := parseContentRange(resp.Header.Get("Content-Range"))
			if parsed && start == offset {
				modeAppend = true
				if total >= 0 && offset >= total {
					// 半截文件其实已经拉完。
					return offset, true, nil
				}
			} else if parsed {
				log.Printf("续传偏移不符（已有 %d 字节，服务端从 %d 开始），按整包覆盖", offset, start)
				currentOffset = 0
			} else {
				currentOffset = 0
			}
		} else {
			log.Printf("服务端不支持断点续传（HTTP %d），按整包覆盖", status)
			currentOffset = 0
		}
	}
	flags := os.O_CREATE | os.O_WRONLY
	if modeAppend {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
		currentOffset = 0
	}
	file, err := os.OpenFile(part, flags, 0o600)
	if err != nil {
		return currentOffset, false, Unavailable("写入安装包失败: %v", err)
	}
	received := int64(0)
	buf := make([]byte, downloadBufBytes)
	for {
		timer.Reset(DownloadReadTimeout)
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := file.Write(buf[:n]); writeErr != nil {
				_ = file.Close()
				_ = os.Remove(part)
				return currentOffset, false, Unavailable("写入安装包失败: %v", writeErr)
			}
			received += int64(n)
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			_ = file.Close()
			if ctx.Err() != nil {
				return currentOffset, false, Unavailable("请求被取消: %v", ctx.Err())
			}
			log.Printf("安装包传输中断（已写 %d 字节）: %v", received, readErr)
			return currentOffset + received, false, Unavailable("传输中断: %v", readErr)
		}
	}
	if err := file.Close(); err != nil {
		return currentOffset, false, Unavailable("写入安装包失败: %v", err)
	}
	return currentOffset + received, true, nil
}

// parseContentRange 解析 `bytes <start>-<end>/<total>`；total 为 * 时返回 -1。
func parseContentRange(header string) (int64, int64, bool) {
	match := contentRangeRE.FindStringSubmatch(strings.TrimSpace(header))
	if match == nil {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	total := int64(-1)
	if match[2] != "*" {
		parsed, err := strconv.ParseInt(match[2], 10, 64)
		if err != nil {
			return 0, 0, false
		}
		total = parsed
	}
	return start, total, true
}
