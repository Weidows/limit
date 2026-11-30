package main

// devsampler —— 独立采「设备侧写入速率」，用来验收 limit 到底限没限住。
//
// 为什么不直接用 PowerShell 的 Get-Counter -MaxSamples 1:
//   速率型计数器(PDH_COUNTER_TYPE_COUNTER)要两次采集才有值。Get-Counter 每次都新建
//   query, 没有前一次基线时 CookedValue 直接返回 0 —— 实测会出现"limit 自报设备侧
//   47MB/s, 采样器却连着 20 秒读 0"的假数据, 于是验收结论完全不可信。
//
// 这里改成: 自己维护 PDH query, 每 1s 读一次 Raw.FirstValue(累积字节), 相邻两次求差。
// 数据没刷新时 CStatus 会是 PDH_CSTATUS_INVALID_DATA, 但 FirstValue 仍有效 —— 所以
// 不能按 CStatus 过滤(和 io_app_windows.go 里同一个坑)。
//
// 用法: devsampler.exe <盘符> <秒数> [输出文件]
//   devsampler.exe E 20 series.txt
// 每行一个采样点: "<秒序号> <MB/s>"，同时打印到 stdout。

import (
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	modPdh               = syscall.NewLazyDLL("pdh.dll")
	procPdhOpenQuery     = modPdh.NewProc("PdhOpenQueryW")
	procPdhAddCounter    = modPdh.NewProc("PdhAddCounterW")
	procPdhCollect       = modPdh.NewProc("PdhCollectQueryData")
	procPdhGetRawArray   = modPdh.NewProc("PdhGetRawCounterArrayW")
	procPdhCloseQuery    = modPdh.NewProc("PdhCloseQuery")
	modKernel32          = syscall.NewLazyDLL("kernel32.dll")
	procGetLogicalDrives = modKernel32.NewProc("GetLogicalDrives")
	procGetDriveTypeW    = modKernel32.NewProc("GetDriveTypeW")
)

// PDH_RAW_COUNTER_ITEM_W: 8 字节对齐后 Name* + Raw(PDH_RAW_COUNTER)
type pdhRawCounter struct {
	CStatus     uint32
	_           uint32
	TimeStamp   int64
	FirstValue  int64
	SecondValue int64
	MultiCount  uint32
	_           uint32
}

type pdhRawItem struct {
	Name *uint16
	Raw  pdhRawCounter
}

const driveFixed = 3

// enumerate 用通配符查询枚举所有 PhysicalDisk 实例, 返回 "1 E:" 这种名字 -> 累积字节。
//
// 踩过的坑: 不能用 `PdhAddCounterW(\PhysicalDisk(0 E:)\...)` 去"试"实例是否存在 ——
// PDH 对不存在的实例照样返回成功, 然后一路读 0, 看起来像"磁盘完全没写"。
// 只能拿 `*` 枚举出真实实例名再匹配。
func enumerate(leaf string) (map[string]uint64, error) {
	var q, c uintptr
	if r, _, _ := procPdhOpenQuery.Call(0, 0, uintptr(unsafe.Pointer(&q))); r != 0 {
		return nil, fmt.Errorf("PdhOpenQuery 失败: 0x%x", r)
	}
	defer procPdhCloseQuery.Call(q)
	p16, err := syscall.UTF16PtrFromString(`\PhysicalDisk(*)\` + leaf)
	if err != nil {
		return nil, err
	}
	if r, _, _ := procPdhAddCounter.Call(q, uintptr(unsafe.Pointer(p16)), 0, uintptr(unsafe.Pointer(&c))); r != 0 {
		return nil, fmt.Errorf("PdhAddCounterW 失败: 0x%x", r)
	}
	procPdhCollect.Call(q)
	time.Sleep(200 * time.Millisecond)
	procPdhCollect.Call(q)

	var size, count uint32
	procPdhGetRawArray.Call(c, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
	if size == 0 || count == 0 {
		return nil, fmt.Errorf("读不到 PhysicalDisk 计数器数组")
	}
	buf := make([]byte, size)
	if r, _, _ := procPdhGetRawArray.Call(c,
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)),
		uintptr(unsafe.Pointer(&buf[0]))); r != 0 {
		return nil, fmt.Errorf("PdhGetRawCounterArrayW 失败: 0x%x", r)
	}
	out := make(map[string]uint64, count)
	items := unsafe.Slice((*pdhRawItem)(unsafe.Pointer(&buf[0])), int(count))
	for i := range items {
		out[utf16str(items[i].Name)] = uint64(items[i].Raw.FirstValue)
	}
	runtime.KeepAlive(buf)
	return out, nil
}

func utf16str(p *uint16) string {
	if p == nil {
		return ""
	}
	var runes []rune
	for i := 0; ; i++ {
		c := *(*uint16)(unsafe.Add(unsafe.Pointer(p), i*2))
		if c == 0 {
			break
		}
		runes = append(runes, rune(c))
	}
	return string(runes)
}

// findInstance 按盘符后缀挑实例, 例如 "1 E:"。
func findInstance(all map[string]uint64, letter string) (string, bool) {
	suffix := strings.ToUpper(letter) + ":"
	for name := range all {
		if strings.ToUpper(strings.TrimSpace(name)) == suffix {
			return name, true
		}
		if strings.HasSuffix(strings.ToUpper(strings.TrimSpace(name)), " "+suffix) {
			return name, true
		}
	}
	return "", false
}

func rawBytes(c uintptr) (uint64, bool) {
	var size, count uint32
	procPdhGetRawArray.Call(c, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
	if size == 0 || count == 0 {
		return 0, false
	}
	buf := make([]byte, size)
	if r, _, _ := procPdhGetRawArray.Call(c,
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)),
		uintptr(unsafe.Pointer(&buf[0]))); r != 0 {
		return 0, false
	}
	items := unsafe.Slice((*pdhRawItem)(unsafe.Pointer(&buf[0])), int(count))
	v := uint64(items[0].Raw.FirstValue)
	runtime.KeepAlive(buf)
	return v, true
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintf(os.Stderr, "用法: %s <盘符> <秒数> [输出文件]\n", os.Args[0])
		os.Exit(2)
	}
	letter := os.Args[1]
	letter = letter[:1]
	secs, err := strconv.Atoi(os.Args[2])
	if err != nil || secs <= 0 {
		fmt.Fprintln(os.Stderr, "秒数不合法")
		os.Exit(2)
	}
	var f *os.File
	if len(os.Args) > 3 && os.Args[3] != "-" {
		f, err = os.Create(os.Args[3])
		if err != nil {
			fmt.Fprintf(os.Stderr, "建输出文件失败: %v\n", err)
			os.Exit(2)
		}
		defer f.Close()
	}
	kind := "write"
	if len(os.Args) > 4 {
		kind = strings.ToLower(os.Args[4])
	}
	leaf, unit := "Disk Write Bytes/sec", 1024*1024.0
	switch kind {
	case "write":
	case "read":
		leaf = "Disk Read Bytes/sec"
	case "transfers":
		// 事务数不是字节, 不要除以 1MB
		leaf, unit = "Disk Transfers/sec", 1
	default:
		fmt.Fprintf(os.Stderr, "未知类型 %q (write/read/transfers)\n", kind)
		os.Exit(2)
	}

	all, err := enumerate(leaf)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(2)
	}
	inst, found := findInstance(all, letter)
	if !found {
		names := make([]string, 0, len(all))
		for k := range all {
			names = append(names, k)
		}
		sort.Strings(names)
		fmt.Fprintf(os.Stderr, "错误: 找不到盘符 %s 对应的 PhysicalDisk 实例; 现有: %v\n", letter, names)
		os.Exit(2)
	}

	var q, c uintptr
	if r, _, _ := procPdhOpenQuery.Call(0, 0, uintptr(unsafe.Pointer(&q))); r != 0 {
		fmt.Fprintf(os.Stderr, "PdhOpenQuery 失败: 0x%x\n", r)
		os.Exit(2)
	}
	defer procPdhCloseQuery.Call(q)
	path := `\PhysicalDisk(` + inst + `)\` + leaf
	p16, _ := syscall.UTF16PtrFromString(path)
	if r, _, _ := procPdhAddCounter.Call(q, uintptr(unsafe.Pointer(p16)), 0, uintptr(unsafe.Pointer(&c))); r != 0 {
		fmt.Fprintf(os.Stderr, "加计数器失败: 0x%x\n", r)
		os.Exit(2)
	}

	// 先采两次建立基线: 第一次可能返回 0 或旧值, 不能当速率用。
	procPdhCollect.Call(q)
	time.Sleep(300 * time.Millisecond)
	procPdhCollect.Call(q)
	prev, ok := rawBytes(c)
	if !ok {
		fmt.Fprintln(os.Stderr, "读不到累积值")
		os.Exit(2)
	}
	fmt.Fprintf(os.Stderr, "[devsampler] 实例=%q 基线=%d\n", inst, prev)
	prevT := time.Now()

	for i := 1; i <= secs; i++ {
		time.Sleep(time.Second)
		procPdhCollect.Call(q)
		cur, ok := rawBytes(c)
		now := time.Now()
		dt := now.Sub(prevT).Seconds()
		mb := 0.0
		if ok && cur >= prev && dt > 0.01 {
			mb = float64(cur-prev) / dt / unit
		}
		if ok {
			prev, prevT = cur, now
		}
		line := fmt.Sprintf("%d %.1f", i, mb)
		fmt.Println(line)
		if f != nil {
			fmt.Fprintln(f, line)
		}
	}
}
