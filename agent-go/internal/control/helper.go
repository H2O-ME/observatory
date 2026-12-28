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
	"errors"
	"fmt"
	"image"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/H2O-ME/observatory/agent-go/internal/capture"
	"github.com/H2O-ME/observatory/agent-go/internal/controlframe"
)

// 0.3.43：分块增量参数（与 Python capture.py 对齐）。
const (
	controlTileDiffThreshold = 12
	// 0.3.48：对齐 Python——脏格超 65% 才回退整帧，周期整帧 90s。
	controlFullTileRatio = 0.65
	controlFullTileFloor = 6
	controlFullRefresh   = 90 * time.Second
	// controlMinQuality 0.3.50：控制流 JPEG 质量硬下限，与 Python
	// CONTROL_MIN_QUALITY / ABR floor 一致（防止 0.3.46 的 16 残留压糊画面）。
	controlMinQuality = 30
)

// HelperOptions 控制 helper 的启动参数（全部经命令行从服务进程传入）。
type HelperOptions struct {
	FPS      int
	Quality  int
	MaxWidth int
	Video    bool
	LeaseMS  int64
	// Delta=true 时输出 OBSF 分块增量容器；false 保持旧版裸 JPEG。
	Delta bool
	// Backend 采集后端偏好（auto/dxgi/gdi）；DisableLockscreen=true 时锁屏不采画面。
	Backend           string
	DisableLockscreen bool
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
	// 0.3.50：与 Python CONTROL_MIN_QUALITY 对齐——控制流画质下限固定 30，
	// 即使 ABR/调用方传入更低值也不退回 0.3.46 的模糊画质区间。
	if opts.Quality < controlMinQuality {
		opts.Quality = controlMinQuality
	}
	if opts.Quality > 95 {
		opts.Quality = 95
	}
	state := NewInputState()
	var forceFull atomic.Bool
	// 0.3.44：画质改为原子值——服务进程的 ABR 会经 stdin 动态调整，
	// 采集循环每帧重读，帧间生效。
	var quality atomic.Int32
	quality.Store(int32(opts.Quality))
	stopCh := make(chan struct{})
	// 0.3.45：输入事件唤醒采集循环立即采屏（容量 1 非阻塞投递，自然限频）。
	inputWake := make(chan struct{}, 1)
	// 租约续期通知：管理器收到同 token 重复 start 时经 stdin 下发。
	leaseRenew := make(chan time.Duration, 4)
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
			switch toString(ev["control"]) {
			case "stop":
				return
			case "keyframe":
				// 0.3.43：浏览器要求整帧刷新（增量链断裂/解码失败）。
				// 只置 forceFull，不重置 deltaEncoder 的 seq/prev 差分链。
				forceFull.Store(true)
				continue
			case "lease":
				// 重复 start 的本地租约续期：只重置租约计时器，不动画面序列。
				if ms := int64(toFloat(ev["lease_ms"])); ms > 0 {
					select {
					case leaseRenew <- time.Duration(ms) * time.Millisecond:
					default:
					}
				}
				continue
			case "quality":
				// 0.3.44：服务进程 ABR 调档（快降慢升，见 manager.go）。
				// 0.3.50：下限对齐 30（与 manager controlABRFloorQ 一致）。
				if q := toInt(ev["q"]); q >= controlMinQuality && q <= 95 {
					quality.Store(int32(q))
				}
				continue
			}
			if !state.HandleEvent(ev) {
				fmt.Fprintf(stderr, "input event not handled: kind=%v action=%v\n", ev["kind"], ev["action"])
			}
			// 非阻塞唤醒采集循环（缓冲 1，满时说明已有待处理唤醒，直接跳过）。
			select {
			case inputWake <- struct{}{}:
			default:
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
	// 收到 {"control":"lease"} 只重置租约计时器，不影响画面差分序列。
	go func() {
		var timer *time.Timer
		var timerC <-chan time.Time
		if opts.LeaseMS > 0 {
			timer = time.NewTimer(time.Duration(opts.LeaseMS) * time.Millisecond)
			timerC = timer.C
			defer timer.Stop()
		}
		for {
			select {
			case <-timerC:
				fmt.Fprintln(stderr, "control lease expired")
				stop()
				return
			case d := <-leaseRenew:
				if d <= 0 {
					continue
				}
				if timer == nil {
					timer = time.NewTimer(d)
					defer timer.Stop()
				} else {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(d)
				}
				timerC = timer.C
			case <-stopCh:
				return
			}
		}
	}()

	var err error
	if opts.Video {
		err = captureLoop(opts, stopCh, inputWake, stdout, stderr, &forceFull, &quality)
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

// deltaEncoder 维护上一帧与序号，把连续帧编码成 OBSF 整帧/补丁容器。
type deltaEncoder struct {
	prev     *image.RGBA
	seq      int
	lastFull time.Time
}

// encodeFrame 返回 nil payload 表示画面无变化（调用方跳过发送、不推进序号）。
func (d *deltaEncoder) encodeFrame(current *image.RGBA, quality int, force bool, now time.Time) ([]byte, error) {
	if quality < controlMinQuality {
		quality = controlMinQuality
	}
	bounds := current.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	needFull := force ||
		d.prev == nil ||
		d.seq <= 0 ||
		d.prev.Bounds().Dx() != width ||
		d.prev.Bounds().Dy() != height ||
		(!d.lastFull.IsZero() && now.Sub(d.lastFull) >= controlFullRefresh)
	var boxes []image.Rectangle
	if !needFull {
		boxes = dirtyTileRects(d.prev, current)
		if len(boxes) == 0 {
			return nil, nil
		}
		totalTiles := ((width + controlframe.TileSize - 1) / controlframe.TileSize) *
			((height + controlframe.TileSize - 1) / controlframe.TileSize)
		threshold := int(float64(totalTiles) * controlFullTileRatio)
		if threshold < controlFullTileFloor {
			threshold = controlFullTileFloor
		}
		if len(boxes) > threshold {
			needFull = true
		}
	}
	newSeq := d.seq + 1
	tsMS := now.UnixMilli()
	var payload []byte
	if needFull {
		// 0.3.46：整帧只作打底基底，低质量编码减小体积（200kbps 窄上行下大整帧
		// 会堵死后续反馈），差分基准 d.prev 仍存原始像素。
		// 0.3.48：恢复全清晰度整帧（与 Python 同步去掉模糊底图），周期整帧 90s。
		full, err := capture.EncodeJPEG(current, quality)
		if err != nil {
			return nil, err
		}
		payload, err = controlframe.Encode(newSeq, 0, width, height, tsMS, full, nil)
		if err != nil {
			return nil, err
		}
		d.lastFull = now
	} else {
		tiles := make([]controlframe.Tile, 0, len(boxes))
		// 0.3.44：横向连续脏格合并成条带——逐格 JPEG 每格都带一份表头
		// （64×64 q40 下约占 1/3），整行滚动场景实测省 ~32% 字节。
		for _, rect := range mergeDirtyRuns(boxes) {
			data, err := capture.EncodeJPEG(current.SubImage(rect), quality)
			if err != nil {
				return nil, err
			}
			tiles = append(tiles, controlframe.Tile{
				X:    rect.Min.X - bounds.Min.X,
				Y:    rect.Min.Y - bounds.Min.Y,
				W:    rect.Dx(),
				H:    rect.Dy(),
				Data: data,
			})
		}
		var err error
		payload, err = controlframe.Encode(newSeq, d.seq, width, height, tsMS, nil, tiles)
		if err != nil {
			return nil, err
		}
	}
	d.prev = current
	d.seq = newSeq
	return payload, nil
}

func dirtyTileRects(previous, current *image.RGBA) []image.Rectangle {
	bounds := current.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	var dirty []image.Rectangle
	for top := 0; top < height; top += controlframe.TileSize {
		bottom := top + controlframe.TileSize
		if bottom > height {
			bottom = height
		}
		for left := 0; left < width; left += controlframe.TileSize {
			right := left + controlframe.TileSize
			if right > width {
				right = width
			}
			if tileDiffers(previous, current, left, top, right, bottom) {
				dirty = append(dirty, image.Rect(left, top, right, bottom))
			}
		}
	}
	return dirty
}

// mergeDirtyRuns 把同一行里水平相邻的脏格合并成条带（0.3.44）。
// dirtyTileRects 按行扫描顺序产出，同行相邻格在切片里必然紧挨着。只做
// 水平合并：合并后 tile 的 W 可以远大于 64，高度仍是 64（或末行残高）。
func mergeDirtyRuns(rects []image.Rectangle) []image.Rectangle {
	merged := make([]image.Rectangle, 0, len(rects))
	for _, rect := range rects {
		if n := len(merged); n > 0 {
			last := merged[n-1]
			if last.Min.Y == rect.Min.Y && last.Max.Y == rect.Max.Y && last.Max.X == rect.Min.X {
				merged[n-1] = image.Rect(last.Min.X, last.Min.Y, rect.Max.X, rect.Max.Y)
				continue
			}
		}
		merged = append(merged, rect)
	}
	return merged
}

func tileDiffers(previous, current *image.RGBA, left, top, right, bottom int) bool {
	pOff := (top-current.Rect.Min.Y)*current.Stride + (left-current.Rect.Min.X)*4
	cOff := pOff
	rowBytes := (right - left) * 4
	for y := top; y < bottom; y++ {
		for i := 0; i < rowBytes; i += 4 {
			for ch := 0; ch < 3; ch++ {
				diff := int(previous.Pix[pOff+i+ch]) - int(current.Pix[cOff+i+ch])
				if diff < 0 {
					diff = -diff
				}
				if diff >= controlTileDiffThreshold {
					return true
				}
			}
		}
		pOff += previous.Stride
		cOff += current.Stride
	}
	return false
}

// captureLoop 按固定帧率采屏并写出到 stdout；stopCh 关闭即返回。
// quality 是 ABR 的动态画质（每帧重读，0.3.44）。
// maxHelperCaptureDownMs 控制流持续硬失败（非静止无新帧）超过该时长则退出 helper，
// 由服务管理器向控制台报告明确失败原因，避免观看端无限黑屏干等。
const maxHelperCaptureDownMs = 20 * time.Second

func captureLoop(opts HelperOptions, stopCh <-chan struct{}, inputWake <-chan struct{}, stdout io.Writer, stderr io.Writer, forceFull *atomic.Bool, quality *atomic.Int32) error {
	interval := time.Second / time.Duration(opts.FPS)
	unified := capture.NewUnifiedCapturer(opts.Backend, !opts.DisableLockscreen)
	defer unified.Close()
	var delta deltaEncoder
	var header [4]byte

	var lastSentMeta capture.CaptureMeta
	metaSent := false
	var firstFailAt time.Time
	failCount := 0

	for {
		select {
		case <-stopCh:
			return nil
		default:
		}
		started := time.Now()
		// dxgiTimeout=50ms：输入唤醒延迟上限低；静止画面返回 ErrNoNewFrame 直接跳帧。
		img, meta, changed, err := unified.CaptureRGBA(opts.MaxWidth, 50, true)
		if err != nil {
			if errors.Is(err, capture.ErrNoNewFrame) {
				// 桌面静止无新帧：更新一次元数据即可，不算失败。
				if !metaSent || meta.Desktop != lastSentMeta.Desktop || meta.Backend != lastSentMeta.Backend || meta.SessionState != lastSentMeta.SessionState {
					fmt.Fprintln(stderr, capture.FormatMetaLine(capture.CtrlMetaPrefix, meta))
					lastSentMeta, metaSent = meta, true
				}
				if !sleepOrStopOrWake(stopCh, inputWake, frameWait(interval, started)) {
					return nil
				}
				continue
			}
			if firstFailAt.IsZero() {
				firstFailAt = time.Now()
			}
			failCount++
			if errors.Is(err, capture.ErrSecureDesktopDisabled) {
				// 策略关闭锁屏画面：如实上报状态并保持连接，不当作崩溃。
				if !metaSent || meta.Desktop != lastSentMeta.Desktop || meta.SessionState != lastSentMeta.SessionState {
					fmt.Fprintln(stderr, capture.FormatMetaLine(capture.CtrlMetaPrefix, meta))
					lastSentMeta, metaSent = meta, true
				}
				if failCount <= 3 || failCount%20 == 0 {
					fmt.Fprintf(stderr, "capture paused by policy: %v\n", err)
				}
				firstFailAt = time.Time{} // 策略关闭不计入崩溃退出计时
				if !sleepOrStop(stopCh, time.Second) {
					return nil
				}
				continue
			}
			if failCount <= 3 || failCount%10 == 0 {
				fmt.Fprintf(stderr, "capture frame failed: %v\n", err)
			}
			if time.Since(firstFailAt) >= maxHelperCaptureDownMs {
				msg := fmt.Sprintf("桌面采集持续失败超过 20s（桌面 %s：%v）", meta.Desktop, err)
				fmt.Fprintf(stderr, "capture fatal: %s\n", msg)
				return errors.New(msg)
			}
			if !sleepOrStop(stopCh, 500*time.Millisecond) {
				return nil
			}
			continue
		}
		firstFailAt = time.Time{}
		failCount = 0
		if changed || !metaSent || meta.Desktop != lastSentMeta.Desktop ||
			meta.Backend != lastSentMeta.Backend || meta.SessionState != lastSentMeta.SessionState {
			// 桌面（如 Default↔Winlogon）或后端切换：强制下一帧整帧，防止把旧桌面
			// 当差分基准拼出花屏。
			if forceFull != nil {
				forceFull.Store(true)
			}
			fmt.Fprintln(stderr, capture.FormatMetaLine(capture.CtrlMetaPrefix, meta))
			lastSentMeta, metaSent = meta, true
		}

		var frameData []byte
		frameQuality := opts.Quality
		if quality != nil {
			frameQuality = int(quality.Load())
		}
		if frameQuality < controlMinQuality {
			frameQuality = controlMinQuality
		}
		if opts.Delta {
			frameData, err = delta.encodeFrame(img, frameQuality, forceFull != nil && forceFull.Swap(false), time.Now())
			if err != nil {
				fmt.Fprintf(stderr, "encode delta frame failed: %v\n", err)
				if !sleepOrStop(stopCh, 500*time.Millisecond) {
					return nil
				}
				continue
			}
			if frameData == nil {
				// 静止画面不占上行带宽；不推进序号。
				if !sleepOrStopOrWake(stopCh, inputWake, frameWait(interval, started)) {
					return nil
				}
				continue
			}
		} else {
			jpegData, jerr := capture.EncodeJPEG(img, frameQuality)
			if jerr != nil {
				fmt.Fprintf(stderr, "encode JPEG failed: %v\n", jerr)
				if !sleepOrStop(stopCh, 500*time.Millisecond) {
					return nil
				}
				continue
			}
			frameData = jpegData
		}
		binary.BigEndian.PutUint32(header[:], uint32(len(frameData)))
		if err := writeFull(stdout, header[:]); err != nil {
			fmt.Fprintf(stderr, "stdout header write failed: %v\n", err)
			return err
		}
		if err := writeFull(stdout, frameData); err != nil {
			fmt.Fprintf(stderr, "stdout frame write failed: %v\n", err)
			return err
		}
		// 写出可能很慢（服务端不读时管道阻塞）：期间收到停止要立刻退出，
		// 不能再睡满一个帧间隔。
		if !sleepOrStopOrWake(stopCh, inputWake, frameWait(interval, started)) {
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

// sleepOrStopOrWake 睡剩余帧间隔，但收到输入唤醒立即返回（0.3.45：点击即时反馈）。
func sleepOrStopOrWake(stopCh <-chan struct{}, wake <-chan struct{}, d time.Duration) bool {
	if wake == nil {
		return sleepOrStop(stopCh, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-stopCh:
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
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
