// 实时控制 helper（在交互式用户会话里运行的长驻子进程）。
//
// 服务进程（SYSTEM/Session 0）不能直接采屏或 SendInput，因此由它把本 exe 以
// --control-helper 拉进用户桌面会话：
//
//	stdin  : 每行一条 JSON 输入事件（由服务下行 control.input 转写）
//	stdout : [4 字节大端长度][JPEG] 连续控制帧
//	stderr : 诊断日志（服务侧持续 drain，避免管道写满阻塞）
//
// 租约到期 / stdin EOF / 显式 stop 都走同一收尾（stopCh 关闭）：先把按住的
// 键/鼠标全部抬起，再退出进程（服务进程即使崩溃，helper 自己的租约计时也会
// 释放按键）。
package control

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
)

// HelperOptions 控制 helper 的启动参数（全部经命令行从服务进程传入）。
type HelperOptions struct {
	FPS      int
	Quality  int
	MaxWidth int
	Video    bool
	LeaseMS  int64
}

// readerExitWait 收尾时等输入读取协程退出的上限：它正常情况下瞬间退出，
// 卡在 stdin 系统调用上时也不能让 helper 永远不退。
const readerExitWait = 500 * time.Millisecond

// RunHelper 运行控制 helper，直到停止/租约到期/stdin EOF。
func RunHelper(opts HelperOptions, stdin io.Reader, stdout io.Writer, stderr io.Writer) error {
	capture.EnableDPIAwareness()
	if opts.FPS < 1 {
		opts.FPS = 1
	}
	if opts.FPS > 15 {
		opts.FPS = 15
	}
	if opts.Quality < 20 {
		opts.Quality = 20
	}
	if opts.Quality > 95 {
		opts.Quality = 95
	}
	state := NewInputState()
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() { close(stopCh) })
	}

	// 输入读取协程是唯一会"按下"键/鼠标的一方：它退出前做最后一次释放，
	// 覆盖"停止信号与一条在途事件并发、释放之后才按下"的竞态；它的退出
	// 同时触发收尾（stdin EOF / 显式 stop 指令）。
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer releaseAllWithRetry(state, 3)
		defer stop()
		scanner := bufio.NewScanner(stdin)
		scanner.Buffer(make([]byte, 64*1024), 1<<20)
		for scanner.Scan() {
			select {
			case <-stopCh:
				return
			default:
			}
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var ev map[string]any
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				fmt.Fprintf(stderr, "input json error: %v\n", err)
				continue
			}
			if toString(ev["control"]) == "stop" {
				return
			}
			if !state.HandleEvent(ev) {
				fmt.Fprintf(stderr, "input event not handled: kind=%v action=%v\n", ev["kind"], ev["action"])
			}
		}
		if err := scanner.Err(); err != nil {
			fmt.Fprintf(stderr, "stdin read error: %v\n", err)
		}
	}()

	// 停止信号一到立即释放按住的键/鼠标（不等采集循环退出，避免尾部卡键；
	// 读取协程那时通常正阻塞在等 stdin 上，不会自己醒来）。
	go func() {
		<-stopCh
		releaseAllWithRetry(state, 3)
	}()

	// 本地租约兜底：服务进程消失/计时器失灵时也能按时释放按键。
	if opts.LeaseMS > 0 {
		go func() {
			timer := time.NewTimer(time.Duration(opts.LeaseMS) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				fmt.Fprintln(stderr, "control lease expired")
				stop()
			case <-stopCh:
			}
		}()
	}

	var err error
	if opts.Video {
		err = captureLoop(opts, stopCh, stdout, stderr)
	} else {
		<-stopCh
	}
	// 写出失败等路径也要让读取协程停下。
	stop()
	// 等读取协程收尾（含最后一次释放）再退出进程——main 返回时其他 goroutine
	// 会被直接杀掉，不等就可能留下一个按住的键。
	select {
	case <-readerDone:
	case <-time.After(readerExitWait):
		releaseAllWithRetry(state, 5)
	}
	return err
}

// releaseAllWithRetry 抬起所有按住的键/按钮；SendInput 偶发失败（UIPI/桌面
// 切换竞态）时有限次退避重试，尽量不留下卡键。
func releaseAllWithRetry(state *InputState, attempts int) {
	if attempts < 1 {
		attempts = 1
	}
	for i := 0; i < attempts; i++ {
		state.ReleaseAll()
		if state.PendingCount() == 0 {
			return
		}
		if i+1 < attempts {
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// captureLoop 按固定帧率采屏并写出到 stdout；stopCh 关闭即返回。
func captureLoop(opts HelperOptions, stopCh <-chan struct{}, stdout io.Writer, stderr io.Writer) error {
	interval := time.Second / time.Duration(opts.FPS)
	var capturer *capture.ScreenCapturer
	defer func() {
		if capturer != nil {
			capturer.Close()
		}
	}()
	var header [4]byte
	for {
		select {
		case <-stopCh:
			return nil
		default:
		}
		started := time.Now()
		if capturer == nil {
			c, err := capture.NewScreenCapturer(opts.MaxWidth)
			if err != nil {
				fmt.Fprintf(stderr, "capture init failed: %v\n", err)
				if !sleepOrStop(stopCh, 500*time.Millisecond) {
					return nil
				}
				continue
			}
			capturer = c
		}
		jpegData, _, _, err := capturer.CaptureJPEG(opts.Quality)
		if err != nil {
			fmt.Fprintf(stderr, "capture frame failed: %v\n", err)
			capturer.Close()
			capturer = nil
			if !sleepOrStop(stopCh, 500*time.Millisecond) {
				return nil
			}
			continue
		}
		binary.BigEndian.PutUint32(header[:], uint32(len(jpegData)))
		if err := writeFull(stdout, header[:]); err != nil {
			fmt.Fprintf(stderr, "stdout header write failed: %v\n", err)
			return err
		}
		if err := writeFull(stdout, jpegData); err != nil {
			fmt.Fprintf(stderr, "stdout frame write failed: %v\n", err)
			return err
		}
		// 写出可能很慢（服务端不读时管道阻塞）：期间收到停止要立刻退出，
		// 不能再睡满一个帧间隔。
		if !sleepOrStop(stopCh, frameWait(interval, started)) {
			return nil
		}
	}
}

// frameWait 本帧剩余的等待时间（下限 10ms，避免忙等）。
func frameWait(interval time.Duration, started time.Time) time.Duration {
	wait := interval - time.Since(started)
	if wait < 10*time.Millisecond {
		return 10 * time.Millisecond
	}
	return wait
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func sleepOrStop(stopCh <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-stopCh:
		return false
	case <-timer.C:
		return true
	}
}
