// Package winproc 进程树管理：创建 → Job Object → 超时杀树。
// 不再挂起创建（挂起创建 + 恢复线程是进程镂空启发式特征）；进程创建后立即
// 入 Job，管道收尾带 EOF 兜底——进程退出但孙进程仍握管道时杀树，不复刻
// 0.3.20 的分发循环冻结。
package winproc

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/text/encoding/simplifiedchinese"
)

const (
	handleFlagInherit = 0x1

	jobObjectExtendedLimitInfoClass = 9 // JobObjectExtendedLimitInformation
	jobObjectLimitKillOnJobClose    = 0x00002000
)

// Limits 输出截断上限（exec.py:46-47：stdout 256KiB / stderr 64KiB）。
const (
	StdoutLimit = 256 * 1024
	StderrLimit = 64 * 1024
)

// pipeEOFGrace 进程退出后等管道 EOF 的宽限；到点孙进程还握管道就杀树。
const pipeEOFGrace = 5 * time.Second

// JOBOBJECT_EXTENDED_LIMIT_INFORMATION（Win32 原样布局）。
type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	ReadTransferCount   uint64
	WriteOperationCount uint64
	WriteTransferCount  uint64
	OtherOperationCount uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// Outcome 一次受控执行的完整回执字段（对齐 exec.py run_command 返回值）。
type Outcome struct {
	ExitCode        *int64 // nil = 超时被杀（Python exit_code=None 语义）
	Stdout          string
	Stderr          string
	StdoutTruncated bool
	StderrTruncated bool
	DurationMS      int64
	TimedOut        bool
}

// Run 通过 cmd.exe /c 执行一条命令（shell=True 语义），整棵树受 Job Object
// 管辖：超时 TerminateJobObject 连孙进程一起杀。
func Run(command string, timeout time.Duration) Outcome {
	started := time.Now()

	stdoutP, err := newPipe()
	if err != nil {
		return failOutcome(started, fmt.Sprintf("创建 stdout 管道失败: %v", err))
	}
	stderrP, err := newPipe()
	if err != nil {
		stdoutP.close()
		return failOutcome(started, fmt.Sprintf("创建 stderr 管道失败: %v", err))
	}

	// 对齐 CPython subprocess shell=True：comspec + ` /c "` + command + `"`。
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		systemRoot := os.Getenv("SystemRoot")
		if systemRoot == "" {
			systemRoot = `C:\Windows`
		}
		comspec = filepath.Join(systemRoot, "System32", "cmd.exe")
	}
	appName, err := windows.UTF16PtrFromString(comspec)
	if err != nil {
		stdoutP.close()
		stderrP.close()
		return failOutcome(started, fmt.Sprintf("ComSpec 路径非法: %v", err))
	}
	exeLine, err := windows.UTF16PtrFromString(comspec + " /c \"" + command + "\"")
	if err != nil {
		stdoutP.close()
		stderrP.close()
		return failOutcome(started, fmt.Sprintf("构造命令行失败: %v", err))
	}
	var pi windows.ProcessInformation
	// PROC_THREAD_ATTRIBUTE_HANDLE_LIST：只继承两个 std 写端（os/exec 同款
	// 做法），避免把进程里其他可继承句柄泄漏给子进程。必须与
	// EXTENDED_STARTUPINFO_PRESENT 标志配套——缺了它 CreateProcess 根本不
	// 解析 ProcThreadAttributeList，HANDLE_LIST 静默失效。
	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		stdoutP.close()
		stderrP.close()
		return failOutcome(started, fmt.Sprintf("创建属性列表失败: %v", err))
	}
	defer attrList.Delete()
	stdHandles := []windows.Handle{stdoutP.write, stderrP.write}
	err = attrList.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&stdHandles[0]), uintptr(len(stdHandles))*unsafe.Sizeof(stdHandles[0]))
	if err != nil {
		stdoutP.close()
		stderrP.close()
		return failOutcome(started, fmt.Sprintf("配置句柄继承失败: %v", err))
	}
	var siw windows.StartupInfoEx
	siw.Cb = uint32(unsafe.Sizeof(siw))
	siw.Flags = windows.STARTF_USESTDHANDLES
	siw.StdOutput = stdoutP.write
	siw.StdErr = stderrP.write
	siw.ProcThreadAttributeList = attrList.List()
	// bInheritHandles=true：stdout/stderr 写端必须继承。
	// EXTENDED_STARTUPINFO_PRESENT 必须与 StartupInfoEx 配套：缺了它
	// CreateProcess 不解析 ProcThreadAttributeList，HANDLE_LIST 静默失效。
	// 不挂起创建：挂起创建 + 恢复线程组合是进程镂空启发式特征，
	// 创建后立即入 Job Object（见下）。
	err = windows.CreateProcess(appName, exeLine, nil, nil, true,
		windows.CREATE_NO_WINDOW|windows.EXTENDED_STARTUPINFO_PRESENT,
		nil, nil, &siw.StartupInfo, &pi)
	if err != nil {
		stdoutP.close()
		stderrP.close()
		return failOutcome(started, fmt.Sprintf("创建进程失败: %v", err))
	}
	defer func() {
		_ = windows.CloseHandle(pi.Process)
		_ = windows.CloseHandle(pi.Thread)
	}()

	// Job Object：进程创建后立即入 Job（不做挂起创建，减少进程镂空启发式
	// 特征）；创建/入 Job 失败按兜底 TerminateProcess 并清理句柄。
	job, err := newKillOnCloseJob()
	if err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		stdoutP.close()
		stderrP.close()
		return failOutcome(started, fmt.Sprintf("创建 Job Object 失败: %v", err))
	}
	defer windows.CloseHandle(job)
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		stdoutP.close()
		stderrP.close()
		return failOutcome(started, fmt.Sprintf("入 Job Object 失败: %v", err))
	}

	// 父进程侧关闭写端副本：子进程才有写端，EOF 语义才成立。
	stdoutP.closeWrite()
	stderrP.closeWrite()

	// 并发读管道（超限继续排空防写端死锁，内容丢弃并标记截断）。
	// 读句柄所有权交给 drain：自己读完自己关。绝不能在 drain 仍阻塞在
	// ReadFile 时从别的线程 CloseHandle——Windows 不支持关闭正在被同步
	// 系统调用使用的句柄，会污染句柄表（实测触发 runtime setevent/netpoll
	// errno=6/735 fatal）。EOF 兜底超时后先 CancelIoEx 解除阻塞，再由 drain
	// 自行关句柄（避免逃出 Job 的进程握管道时永久泄漏 goroutine/句柄）。
	var stdoutBuf, stderrBuf truncBuffer
	stdoutH := &cancelableHandle{h: stdoutP.takeRead()}
	stderrH := &cancelableHandle{h: stderrP.takeRead()}
	doneReading := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); stdoutBuf.drain(stdoutH, StdoutLimit) }()
		go func() { defer wg.Done(); stderrBuf.drain(stderrH, StderrLimit) }()
		wg.Wait()
		close(doneReading)
	}()

	// 等待退出或超时。
	waitDone := make(chan struct{})
	go func() {
		_, _ = windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		close(waitDone)
	}()
	timedOut := false
	select {
	case <-waitDone:
	case <-time.After(timeout):
		timedOut = true
		_ = windows.TerminateJobObject(job, 1)
		// 等进程真正退出再走收尾/关闭句柄，避免与后台 WaitForSingleObject
		// 跨线程使用同一句柄。
		select {
		case <-waitDone:
		case <-time.After(5 * time.Second):
		}
	}

	// 收尾：进程退出但孙进程还握管道 → EOF 不来 → 杀树兜底（0.3.20 语义）。
	select {
	case <-doneReading:
	case <-time.After(pipeEOFGrace):
		_ = windows.TerminateJobObject(job, 1)
		select {
		case <-doneReading:
		case <-time.After(2 * time.Second): // 仍不通：CancelIoEx 解除读阻塞，带部分输出走
			stdoutH.cancel()
			stderrH.cancel()
			select {
			case <-doneReading:
			case <-time.After(200 * time.Millisecond):
				stdoutH.cancel()
				stderrH.cancel()
				select {
				case <-doneReading:
				case <-time.After(800 * time.Millisecond):
				}
			}
		}
	}

	out := Outcome{
		Stdout:          stdoutBuf.result(),
		Stderr:          stderrBuf.result(),
		StdoutTruncated: stdoutBuf.Truncated(),
		StderrTruncated: stderrBuf.Truncated(),
		DurationMS:      time.Since(started).Milliseconds(),
		TimedOut:        timedOut,
	}
	if !timedOut {
		var code uint32
		if err := windows.GetExitCodeProcess(pi.Process, &code); err == nil && code != stillActive {
			v := int64(code)
			out.ExitCode = &v
		}
	}
	return out
}

const stillActive = 259

// pipePair 一对匿名管道（创建时两端均可继承，父进程随后关掉写端与读端继承位）。
type pipePair struct {
	read  windows.Handle
	write windows.Handle
}

func newPipe() (pipePair, error) {
	var sa windows.SecurityAttributes
	sa.Length = uint32(unsafe.Sizeof(sa))
	sa.InheritHandle = 1
	var p pipePair
	if err := windows.CreatePipe(&p.read, &p.write, &sa, 0); err != nil {
		return p, err
	}
	// 父进程读端不可继承：否则子进程握住读端，EOF 永不到来。
	if err := windows.SetHandleInformation(p.read, handleFlagInherit, 0); err != nil {
		p.close()
		return p, err
	}
	return p, nil
}

func (p pipePair) closeWrite() {
	_ = windows.CloseHandle(p.write)
	p.write = 0
}

// takeRead 移交读端句柄所有权（交给 drain，由它读完自行关闭）。
// 调用后 pipePair 不再持有读端，后续 close/清理不得重复关。
func (p *pipePair) takeRead() windows.Handle {
	h := p.read
	p.read = 0
	return h
}

func (p pipePair) close() {
	if p.read != 0 {
		_ = windows.CloseHandle(p.read)
	}
	if p.write != 0 {
		_ = windows.CloseHandle(p.write)
	}
}

// newKillOnCloseJob 创建 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE 的 Job。
func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := jobObjectExtendedLimitInformation{}
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	if _, err := windows.SetInformationJobObject(job, jobObjectExtendedLimitInfoClass,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// cancelableHandle 串行化后台 drain 持有的读句柄与 CancelIoEx，避免跨线程
// CloseHandle；取消后由 drain 自己 ReadFile 返回并关闭句柄。
type cancelableHandle struct {
	mu sync.Mutex
	h  windows.Handle
}

func (c *cancelableHandle) raw() windows.Handle {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.h
}

func (c *cancelableHandle) cancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.h != 0 {
		_ = windows.CancelIoEx(c.h, nil)
	}
}

func (c *cancelableHandle) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.h != 0 {
		_ = windows.CloseHandle(c.h)
		c.h = 0
	}
}

type truncBuffer struct {
	mu        sync.Mutex
	buf       []byte
	truncated bool
}

// drain 读到 EOF；超过 limit 后继续排空但丢弃（防管道写端死锁）。
// h 的所有权随调用移交：返回前自行关闭（保证 ReadFile 已解除阻塞，本
// goroutine 关自己的句柄，消除跨线程关句柄竞态）。
// 用 windows.ReadFile 直接读：os.NewFile 会把管道句柄挂进 Go netpoller（IOCP），
// 句柄关闭/复用后会污染轮询器（netpoll fatal），这里绝不能走 os.File。
func (b *truncBuffer) drain(h *cancelableHandle, limit int) {
	defer h.close()
	chunk := make([]byte, 32*1024)
	for {
		var read uint32
		err := windows.ReadFile(h.raw(), chunk, &read, nil)
		if read > 0 {
			b.mu.Lock()
			if len(b.buf) < limit {
				room := limit - len(b.buf)
				take := int(read)
				if take > room {
					take = room
					b.truncated = true
				}
				b.buf = append(b.buf, chunk[:take]...)
			} else {
				b.truncated = true
			}
			b.mu.Unlock()
		}
		if err != nil {
			return // EOF（ERROR_BROKEN_PIPE）/取消/其他错误：带已有数据收尾
		}
	}
}

func (b *truncBuffer) result() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := decodeOutput(b.buf)
	if b.truncated {
		// decodeOutput 已剥离截断尾部不完整 UTF-8 序列；若 GBK 回退/原样兜底
		// 仍残留孤立非法尾字节，按 rune 边界回退。
		for len(s) > 0 {
			r, size := utf8.DecodeLastRuneInString(s)
			if r == utf8.RuneError && size == 1 {
				s = s[:len(s)-1]
				continue
			}
			break
		}
	}
	return s
}

// Truncated 是否发生过截断（持锁读取：drain goroutine 可能在 EOF 宽限超时
// 后仍在写 truncated 标志）。
func (b *truncBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

const (
	// gbkCodePage 中文 Windows 控制台 OEM 代码页。
	gbkCodePage = 936
	// encodingSampleBytes 判别 GBK/UTF-8 歧义时只取前 4KiB 做比例统计，
	// 避免对 256KiB 大输出整段试解码两次。
	encodingSampleBytes = 4096
)

var (
	oemCPOnce sync.Once
	oemCPVal  uint32
)

// currentOEMCP 读取控制台 OEM 代码页（kernel32!GetOEMCP，失败返回 0），仅用于
// GBK/UTF-8 歧义判别：中文 Windows（936）下把拉丁扩展/希腊罕见字母按 GBK 解释。
func currentOEMCP() uint32 {
	oemCPOnce.Do(func() {
		proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetOEMCP")
		if err := proc.Find(); err != nil {
			return
		}
		r, _, _ := proc.Call()
		oemCPVal = uint32(r)
	})
	return oemCPVal
}

// decodeOutput 解码子进程输出（中文 Windows cmd 输出默认 cp936）：
// 优先 UTF-8；对「合法 UTF-8 但实为 GBK 双字节」的歧义串（如 CE BB：
// UTF-8 λ / GBK 位）按 OEM 代码页判别；非 UTF-8 回退 GBK。
func decodeOutput(data []byte) string {
	return decodeOutputWithCP(data, currentOEMCP())
}

// decodeOutputWithCP 按指定 OEM 代码页解码（oemCP 可注入便于单测）。
func decodeOutputWithCP(data []byte, oemCP uint32) string {
	if len(data) == 0 {
		return ""
	}
	utf8Bytes := data
	if !utf8.Valid(utf8Bytes) {
		// 256KiB 字节上限可能切在多字节 UTF-8 字符中间：剥掉末尾 1~3 字节
		// 不完整序列后若前缀是合法 UTF-8，按 UTF-8 解码（否则整段误判 GBK
		// 会满屏乱码）。
		if trimmed, ok := trimIncompleteUTF8Tail(data); ok {
			utf8Bytes = trimmed
		}
	}
	utf8Usable := utf8.Valid(utf8Bytes)
	if utf8Usable && !looksLikeGBK(utf8Bytes, oemCP) {
		return string(utf8Bytes)
	}
	if out, err := simplifiedchinese.GBK.NewDecoder().Bytes(data); err == nil {
		return string(out)
	}
	if utf8Usable {
		return string(utf8Bytes)
	}
	return string(data)
}

// trimIncompleteUTF8Tail 去掉数据末尾因字节上限截断产生的不完整 UTF-8 字符
// 前缀（1~3 字节）。仅当前缀是合法 UTF-8 且被去掉的字节确实是多字节字符的
// 合法前缀时返回 true。
func trimIncompleteUTF8Tail(data []byte) ([]byte, bool) {
	for cut := 1; cut <= 3 && cut <= len(data); cut++ {
		prefix := data[:len(data)-cut]
		if !utf8.Valid(prefix) {
			continue
		}
		if isTruncatedRunePrefix(data[len(data)-cut:]) {
			return prefix, true
		}
		return data, false
	}
	return data, false
}

// isTruncatedRunePrefix 判断 b 是否为一个完整 UTF-8 多字节字符的前缀（长度
// 不足且字节/前导约束合法）。
func isTruncatedRunePrefix(b []byte) bool {
	if len(b) == 0 || len(b) > 3 {
		return false
	}
	lead := b[0]
	var need int
	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 2
	case lead >= 0xE0 && lead <= 0xEF:
		need = 3
	case lead >= 0xF0 && lead <= 0xF4:
		need = 4
	default:
		return false
	}
	if len(b) >= need {
		return false
	}
	for _, c := range b[1:] {
		if c < 0x80 || c > 0xBF {
			return false
		}
	}
	if len(b) >= 2 {
		switch {
		case lead == 0xE0 && b[1] < 0xA0:
			return false
		case lead == 0xED && b[1] > 0x9F:
			return false
		case lead == 0xF0 && b[1] < 0x90:
			return false
		case lead == 0xF4 && b[1] > 0x8F:
			return false
		}
	}
	return true
}

// looksLikeGBK 判断合法 UTF-8 数据是否更可能是中文 Windows 的 GBK 输出：
// OEMCP=936 且样本非 ASCII 字符以拉丁扩展/希腊罕见字母为主（比例 > 50%），
// 按 GBK 解码后 CJK 汉字增多且足以覆盖这些罕见字母时返回 true。
func looksLikeGBK(data []byte, oemCP uint32) bool {
	if oemCP != gbkCodePage || len(data) == 0 {
		return false
	}
	sample := data
	if len(sample) > encodingSampleBytes {
		sample = sample[:encodingSampleBytes]
	}
	// 样本可能切在多字节中间：回退到完整 rune 边界（data 本身合法 UTF-8）。
	for len(sample) > 0 && !utf8.Valid(sample) {
		sample = sample[:len(sample)-1]
	}
	if len(sample) == 0 {
		return false
	}
	var cjkUTF8, rareUTF8, otherNonASCII int
	for rest := sample; len(rest) > 0; {
		r, size := utf8.DecodeRune(rest)
		rest = rest[size:]
		switch {
		case r < 0x80:
		case r >= 0x4E00 && r <= 0x9FFF:
			cjkUTF8++
		case (r >= 0x0080 && r <= 0x024F) || (r >= 0x0370 && r <= 0x03FF):
			rareUTF8++
		default:
			otherNonASCII++
		}
	}
	if rareUTF8 == 0 {
		return false
	}
	nonASCII := cjkUTF8 + rareUTF8 + otherNonASCII
	if rareUTF8*2 <= nonASCII {
		return false
	}
	gbkBytes, err := simplifiedchinese.GBK.NewDecoder().Bytes(sample)
	if err != nil {
		return false
	}
	cjkGBK := 0
	for _, r := range string(gbkBytes) {
		if r >= 0x4E00 && r <= 0x9FFF {
			cjkGBK++
		}
	}
	return cjkGBK > cjkUTF8 && cjkGBK >= rareUTF8
}

func failOutcome(started time.Time, stderr string) Outcome {
	return Outcome{Stderr: stderr, DurationMS: time.Since(started).Milliseconds()}
}
