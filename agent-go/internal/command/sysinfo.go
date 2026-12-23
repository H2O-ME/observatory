// sysinfo 命令 + 心跳载荷：主机快照（agent/observatory_agent/core/sysinfo.py 语义）。
// 任何一项探测失败都降级为"缺字段"，不允许单项故障拖垮心跳。
package command

import (
	"encoding/json"
	"log"
	"net"
	"os"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// SysInfo 主机快照（字段名/单位与 Python core/sysinfo.py 对齐；前端读 mem_total 等）。
type SysInfo struct {
	CollectedAtMS int64          `json:"collected_at_ms"`
	AgentVersion  string         `json:"agent_version"`
	Hostname      string         `json:"hostname"`
	FQDN          string         `json:"fqdn"`
	Platform      string         `json:"platform"`
	OSName        string         `json:"os_name"`
	OSRelease     string         `json:"os_release"`
	OSVersion     string         `json:"os_version"`
	Arch          string         `json:"arch"`
	Username      string         `json:"username"`
	CPUPercent    float64        `json:"cpu_percent,omitempty"`
	CPUCount      int            `json:"cpu_count,omitempty"`
	CPUPhysical   int            `json:"cpu_physical,omitempty"`
	CPUMHz        int64          `json:"cpu_mhz,omitempty"`
	CPUModel      string         `json:"cpu_model,omitempty"`
	MemTotal      int64          `json:"mem_total,omitempty"`
	MemAvailable  int64          `json:"mem_available,omitempty"`
	MemPercent    float64        `json:"mem_percent,omitempty"`
	SwapTotal     int64          `json:"swap_total,omitempty"`
	SwapPercent   float64        `json:"swap_percent,omitempty"`
	Disks         []diskInfo     `json:"disks,omitempty"`
	Sessions      []any          `json:"sessions"`
	IPs           []string       `json:"ips,omitempty"`
	BootTimeMS    int64          `json:"boot_time_ms"`
	UptimeS       int64          `json:"uptime_s"`
	Extra         map[string]any `json:"-"`
}

type diskInfo struct {
	Device  string  `json:"device"`
	Mount   string  `json:"mount"`
	FSType  string  `json:"fstype"`
	Total   int64   `json:"total"`
	Used    int64   `json:"used"`
	Free    int64   `json:"free"`
	Percent float64 `json:"percent"`
}

// RegisterSysinfo 注册 sysinfo 处理器。
func RegisterSysinfo(d *Dispatcher, agentVersion string) {
	d.Register("sysinfo", func(_ *Command) *Result {
		// 与 Python runtime.py 一致：结果包一层 {"sysinfo": {...}}。
		return &Result{OK: true, Result: map[string]any{"sysinfo": CollectSysinfo(agentVersion).ToMap()}}
	})
}

// CollectSysinfo 完整快照（注册/sysinfo 命令用）。
func CollectSysinfo(agentVersion string) *SysInfo {
	host, _ := os.Hostname()
	info := &SysInfo{
		CollectedAtMS: time.Now().UnixMilli(),
		AgentVersion:  agentVersion,
		Hostname:      host,
		FQDN:          host, // Go 无 getfqdn 直译；hostname 已够用
		Platform:      "Windows",
		OSName:        "Windows",
		OSVersion:     windowsVersion(),
		Arch:          runtime.GOARCH,
		Username:      currentUser(),
		Sessions:      []any{},
	}
	info.CPUCount = runtime.NumCPU()
	info.CPUPhysical = runtime.NumCPU()
	info.CPUPercent = cpuSample.sample()
	info.CPUMHz = cpuMHz()
	info.CPUModel = cpuModel()
	info.collectMemory()
	info.collectDisks()
	info.IPs = localIPs()
	info.BootTimeMS = bootTimeMS()
	if info.BootTimeMS > 0 {
		info.UptimeS = (time.Now().UnixMilli() - info.BootTimeMS) / 1000
	}
	return info
}

// QuickPayload 心跳用的廉价子集（sysinfo.py quick：cpu/mem/uptime；字节单位）。
func QuickPayload(agentVersion string) map[string]any {
	payload := map[string]any{
		"collected_at_ms": time.Now().UnixMilli(),
		"agent_version":   agentVersion,
		"uptime_s":        int64(0),
	}
	if boot := bootTimeMS(); boot > 0 {
		payload["uptime_s"] = (time.Now().UnixMilli() - boot) / 1000
	}
	cpuPercent, memPercent, _, memTotal, memAvail, swapTotal, swapPercent, ok := quickCPUMem()
	payload["cpu_percent"] = cpuPercent
	if ok {
		payload["mem_total"] = memTotal
		payload["mem_available"] = memAvail
		payload["mem_percent"] = memPercent
		payload["swap_total"] = swapTotal
		payload["swap_percent"] = swapPercent
	}
	return payload
}

// ToMap 转 map（供 result 信封 body 组装）。
func (s *SysInfo) ToMap() map[string]any {
	blob, err := json.Marshal(s)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	var m map[string]any
	if err := json.Unmarshal(blob, &m); err != nil {
		return map[string]any{"error": err.Error()}
	}
	return m
}

// —— Win32/系统细节 ————————————————————————————————————————————————

var (
	kernel32           = windows.NewLazySystemDLL("kernel32.dll")
	procGetDiskFreeW   = kernel32.NewProc("GetDiskFreeSpaceExW")
	procGlobalMemorySt = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetTickCount64 = kernel32.NewProc("GetTickCount64")
)

func windowsVersion() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return ""
	}
	defer k.Close()
	product, _, _ := k.GetStringValue("ProductName")
	build, _, _ := k.GetStringValue("CurrentBuildNumber")
	if product == "" {
		return build
	}
	return product + " build " + build
}

func currentUser() string {
	// 与 Python getpass.getuser 对齐：USERNAME 环境变量。
	if u := os.Getenv("USERNAME"); u != "" {
		return u
	}
	return ""
}

var (
	cpuSample = newCPUSampler()
	// readMemoryStatus 每次采样都重新调用 GlobalMemoryStatusEx（内存热插拔/
	// 虚拟机调整后不能沿用启动快照）；变量可被单测替换（单位：MiB）。
	readMemoryStatus = globalMemoryStatus
)

func globalMemoryStatus() (totalMB, availMB int64, err error) {
	type memoryStatusEx struct {
		Length               uint32
		DWMemoryLoad         uint32
		TotalPhys            uint64
		AvailPhys            uint64
		TotalPageFile        uint64
		AvailPageFile        uint64
		TotalVirtual         uint64
		AvailVirtual         uint64
		AvailExtendedVirtual uint64
	}
	var ms memoryStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	r1, _, callErr := procGlobalMemorySt.Call(uintptr(unsafe.Pointer(&ms)))
	if r1 == 0 {
		return 0, 0, callErr
	}
	return int64(ms.TotalPhys / 1024 / 1024), int64(ms.AvailPhys / 1024 / 1024), nil
}

func memoryUsage() (totalMB, availMB, usedMB int64, percent float64, ok bool) {
	total, avail, err := readMemoryStatus()
	if err != nil {
		log.Printf("内存采样失败: %v", err)
		return 0, 0, 0, 0, false
	}
	if total <= 0 {
		return 0, 0, 0, 0, false
	}
	if avail < 0 {
		avail = 0
	}
	if avail > total {
		avail = total
	}
	used := total - avail
	return total, avail, used, float64(used) / float64(total) * 100, true
}

func (s *SysInfo) collectMemory() {
	totalMB, availMB, _, percent, ok := memoryUsage()
	if !ok {
		return
	}
	const mib = 1024 * 1024
	s.MemTotal = totalMB * mib
	s.MemAvailable = availMB * mib
	s.MemPercent = percent
}

// quickCPUMem 心跳用：CPU% 用窗口采样，内存实时读取（返回字节/百分比）。
func quickCPUMem() (cpuPercent, memPercent float64, memUsed, memTotal, memAvail, swapTotal int64, swapPercent float64, ok bool) {
	cpuPercent = cpuSample.sample()
	totalMB, availMB, usedMB, percent, memOK := memoryUsage()
	if !memOK {
		return cpuPercent, 0, 0, 0, 0, 0, 0, false
	}
	const mib = 1024 * 1024
	return cpuPercent, percent, usedMB * mib, totalMB * mib, availMB * mib, 0, 0, true
}

// cpuModel 读注册表 ProcessorNameString（与 Python _cpu_model 对齐）。
func cpuModel() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`HARDWARE\DESCRIPTION\System\CentralProcessor\0`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	name, _, err := k.GetStringValue("ProcessorNameString")
	if err != nil {
		return ""
	}
	return name
}

func cpuMHz() int64 {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`HARDWARE\DESCRIPTION\System\CentralProcessor\0`, registry.QUERY_VALUE)
	if err != nil {
		return 0
	}
	defer k.Close()
	mhz, _, err := k.GetIntegerValue("~MHz")
	if err != nil {
		return 0
	}
	return int64(mhz)
}

// cpuSampler 用 GetSystemTimes 的空闲/总计差值估 CPU%。
type cpuSampler struct {
	mu          sync.Mutex
	lastIdle    int64
	lastTotal   int64
	hasLast     bool
	lastPercent float64
	lastAt      time.Time
}

func newCPUSampler() *cpuSampler { return &cpuSampler{} }

func (c *cpuSampler) sample() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	idle, total, ok := systemTimes()
	if !ok {
		return c.lastPercent
	}
	if c.hasLast && total > c.lastTotal && time.Since(c.lastAt) > time.Second {
		dIdle := idle - c.lastIdle
		dTotal := total - c.lastTotal
		if dTotal > 0 {
			c.lastPercent = 100 - float64(dIdle)/float64(dTotal)*100
		}
	}
	c.lastIdle, c.lastTotal, c.hasLast, c.lastAt = idle, total, true, time.Now()
	return c.lastPercent
}

func systemTimes() (idle, total int64, ok bool) {
	type filetime struct{ Lo, Hi uint32 }
	ft := func(t filetime) int64 { return int64(uint64(t.Hi)<<32 | uint64(t.Lo)) }
	var idleT, kernelT, userT filetime
	r1, _, err := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idleT)),
		uintptr(unsafe.Pointer(&kernelT)),
		uintptr(unsafe.Pointer(&userT)),
	)
	if r1 == 0 {
		_ = err
		return 0, 0, false
	}
	idle = ft(idleT)
	total = ft(kernelT) + ft(userT)
	return idle, total, true
}

var procGetSystemTimes = kernel32.NewProc("GetSystemTimes")

func (s *SysInfo) collectDisks() {
	for _, letter := range fixedDriveLetters() {
		path := letter + ":\\"
		var freeCaller, total, free uint64
		p, _ := windows.UTF16PtrFromString(path)
		r1, _, err := procGetDiskFreeW.Call(
			uintptr(unsafe.Pointer(p)),
			uintptr(unsafe.Pointer(&freeCaller)),
			uintptr(unsafe.Pointer(&total)),
			uintptr(unsafe.Pointer(&free)),
		)
		if r1 == 0 {
			log.Printf("磁盘 %s 采样失败: %v", letter, err)
			continue
		}
		used := total - free
		pct := 0.0
		if total > 0 {
			pct = float64(used) / float64(total) * 100
		}
		s.Disks = append(s.Disks, diskInfo{
			Device:  letter + ":",
			Mount:   path,
			FSType:  "NTFS",
			Total:   int64(total),
			Used:    int64(used),
			Free:    int64(free),
			Percent: pct,
		})
	}
}

func fixedDriveLetters() []string {
	drives, _ := windows.GetLogicalDrives()
	var out []string
	for i := 0; i < 26; i++ {
		if drives&(1<<uint(i)) != 0 {
			letter := string(rune('A' + i))
			// 只采样固定盘（GetDriveType DRIVE_FIXED=3）。
			p, _ := windows.UTF16PtrFromString(letter + ":\\")
			t, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(p)))
			if t == 3 {
				out = append(out, letter)
			}
		}
	}
	return out
}

var procGetDriveTypeW = kernel32.NewProc("GetDriveTypeW")

func localIPs() []string {
	var out []string
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok || ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, ipnet.IP.String())
		}
	}
	return out
}

func bootTimeMS() int64 {
	r1, _, _ := procGetTickCount64.Call()
	if r1 == 0 {
		return 0
	}
	return time.Now().UnixMilli() - int64(r1)
}
