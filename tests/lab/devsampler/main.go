package main

// devsampler —— 独立采「设备侧速率」, 用来验收 limit 到底限没限住。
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
// 用法: devsampler.exe <盘符[,盘符...]> <秒数> [输出文件|-] [write|read|both|transfers]
//   devsampler.exe E 20 series.txt
//   devsampler.exe D,E 20 series.txt both
// 每行一个采样点: "<秒序号> <速率>"，同时打印到 stdout。
//
// 为什么要支持多个盘符 + both: `--io` 限的是「读、写各自」, 而 D→E 拷贝时读走 D、
// 写走 E。所以 both 模式**分别**输出读和写的速率, 判据要按方向各自比目标 ——
// 把两个方向加起来比, 等于在验一个 limit 并不承诺的「合计」口径。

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
	modPdh             = syscall.NewLazyDLL("pdh.dll")
	procPdhOpenQuery   = modPdh.NewProc("PdhOpenQueryW")
	procPdhAddCounter  = modPdh.NewProc("PdhAddCounterW")
	procPdhCollect     = modPdh.NewProc("PdhCollectQueryData")
	procPdhGetRawArray = modPdh.NewProc("PdhGetRawCounterArrayW")
	procPdhCloseQuery  = modPdh.NewProc("PdhCloseQuery")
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

// sumInstances 把一条通配符计数器在命中 instances 的实例上求和。
//
// 踩过的坑: 不能用 `PdhAddCounterW(\PhysicalDisk(0 E:)\...)` 去"试"实例是否存在 ——
// PDH 对不存在的实例照样返回成功, 然后一路读 0, 看起来像"磁盘完全没写"。
// 只能用 `*` 枚举出真实实例名, 再按名字筛。
func sumInstances(c uintptr, instances map[string]bool) (uint64, bool) {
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
	var sum uint64
	items := unsafe.Slice((*pdhRawItem)(unsafe.Pointer(&buf[0])), int(count))
	for i := range items {
		if !instances[utf16str(items[i].Name)] {
			continue
		}
		if v := items[i].Raw.FirstValue; v > 0 {
			sum += uint64(v)
		}
	}
	runtime.KeepAlive(buf)
	return sum, true
}

// instancesFor 枚举所有 PhysicalDisk 实例, 返回命中给定盘符的那一批实例名。
// 一个物理盘可能挂着多个盘符(实例名形如 "1 E: F:"), 所以按后缀匹配。
func instancesFor(letters []string) (map[string]bool, []string, error) {
	var q, c uintptr
	if r, _, _ := procPdhOpenQuery.Call(0, 0, uintptr(unsafe.Pointer(&q))); r != 0 {
		return nil, nil, fmt.Errorf("PdhOpenQuery 失败: 0x%x", r)
	}
	defer procPdhCloseQuery.Call(q)
	p16, err := syscall.UTF16PtrFromString(`\PhysicalDisk(*)\Disk Write Bytes/sec`)
	if err != nil {
		return nil, nil, err
	}
	if r, _, _ := procPdhAddCounter.Call(q, uintptr(unsafe.Pointer(p16)), 0, uintptr(unsafe.Pointer(&c))); r != 0 {
		return nil, nil, fmt.Errorf("PdhAddCounterW 失败: 0x%x", r)
	}
	procPdhCollect.Call(q)
	time.Sleep(200 * time.Millisecond)
	procPdhCollect.Call(q)

	var size, count uint32
	procPdhGetRawArray.Call(c, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
	if size == 0 || count == 0 {
		return nil, nil, fmt.Errorf("读不到 PhysicalDisk 计数器数组")
	}
	buf := make([]byte, size)
	if r, _, _ := procPdhGetRawArray.Call(c,
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)),
		uintptr(unsafe.Pointer(&buf[0]))); r != 0 {
		return nil, nil, fmt.Errorf("PdhGetRawCounterArrayW 失败: 0x%x", r)
	}
	hit := map[string]bool{}
	var all []string
	items := unsafe.Slice((*pdhRawItem)(unsafe.Pointer(&buf[0])), int(count))
	for i := range items {
		name := utf16str(items[i].Name)
		if strings.EqualFold(name, "_Total") {
			continue
		}
		all = append(all, name)
		u := strings.ToUpper(name)
		for _, l := range letters {
			suffix := strings.ToUpper(strings.TrimSpace(l)) + ":"
			if u == suffix || strings.HasSuffix(u, " "+suffix) {
				hit[name] = true
				break
			}
		}
	}
	runtime.KeepAlive(buf)
	if len(hit) == 0 {
		sort.Strings(all)
		return nil, all, fmt.Errorf("找不到盘符 %v 对应的 PhysicalDisk 实例", letters)
	}
	return hit, all, nil
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintf(os.Stderr, "用法: %s <盘符[,盘符...]> <秒数> [输出文件|-] [write|read|both|transfers]\n", os.Args[0])
		os.Exit(2)
	}
	var letters []string
	for _, p := range strings.Split(os.Args[1], ",") {
		p = strings.TrimRight(strings.TrimSpace(p), ":")
		if p != "" {
			letters = append(letters, p)
		}
	}
	if len(letters) == 0 {
		fmt.Fprintln(os.Stderr, "盘符为空")
		os.Exit(2)
	}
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
	var leaves []string
	unit := 1024 * 1024.0
	switch kind {
	case "write":
		leaves = []string{"Disk Write Bytes/sec"}
	case "read":
		leaves = []string{"Disk Read Bytes/sec"}
	case "both":
		leaves = []string{"Disk Write Bytes/sec", "Disk Read Bytes/sec"}
	case "transfers":
		// 事务数不是字节, 不要除以 1MB
		leaves, unit = []string{"Disk Transfers/sec"}, 1
	default:
		fmt.Fprintf(os.Stderr, "未知类型 %q (write/read/both/transfers)\n", kind)
		os.Exit(2)
	}

	inst, all, err := instancesFor(letters)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v; 现有实例: %v\n", err, all)
		os.Exit(2)
	}
	names := make([]string, 0, len(inst))
	for k := range inst {
		names = append(names, k)
	}
	sort.Strings(names)

	var q uintptr
	if r, _, _ := procPdhOpenQuery.Call(0, 0, uintptr(unsafe.Pointer(&q))); r != 0 {
		fmt.Fprintf(os.Stderr, "PdhOpenQuery 失败: 0x%x\n", r)
		os.Exit(2)
	}
	defer procPdhCloseQuery.Call(q)
	counters := make([]uintptr, 0, len(leaves))
	for _, leaf := range leaves {
		p16, _ := syscall.UTF16PtrFromString(`\PhysicalDisk(*)\` + leaf)
		var c uintptr
		if r, _, _ := procPdhAddCounter.Call(q, uintptr(unsafe.Pointer(p16)), 0, uintptr(unsafe.Pointer(&c))); r != 0 {
			fmt.Fprintf(os.Stderr, "加计数器 %s 失败: 0x%x\n", leaf, r)
			os.Exit(2)
		}
		counters = append(counters, c)
	}

	// 先采两次建立基线: 第一次可能返回 0 或旧值, 不能当速率用。
	procPdhCollect.Call(q)
	time.Sleep(300 * time.Millisecond)
	procPdhCollect.Call(q)
	prev := make([]uint64, len(counters))
	for i, c := range counters {
		v, ok := sumInstances(c, inst)
		if !ok {
			fmt.Fprintln(os.Stderr, "读不到累积值")
			os.Exit(2)
		}
		prev[i] = v
	}
	fmt.Fprintf(os.Stderr, "[devsampler] 实例=%v 类型=%s\n", names, kind)
	prevT := time.Now()

	for i := 1; i <= secs; i++ {
		time.Sleep(time.Second)
		procPdhCollect.Call(q)
		now := time.Now()
		dt := now.Sub(prevT).Seconds()
		// 逐计数器求差, 不要先加总: both 模式要分别输出读和写两个方向的速率。
		rates := make([]float64, len(counters))
		okAll := true
		for j, c := range counters {
			cur, ok := sumInstances(c, inst)
			if !ok {
				okAll = false
				continue
			}
			if cur >= prev[j] {
				rates[j] = float64(cur-prev[j]) / dt / unit
			}
			prev[j] = cur
		}
		prevT = now
		var line string
		if !okAll || dt <= 0.01 {
			// 读不到就照旧输出 0, 别静默跳过(否则序列长度对不上秒数)
			zeros := make([]string, len(rates))
			for j := range zeros {
				zeros[j] = "0.0"
			}
			line = fmt.Sprintf("%d %s", i, strings.Join(zeros, " "))
		} else {
			parts := make([]string, len(rates))
			for j, r := range rates {
				parts[j] = fmt.Sprintf("%.1f", r)
			}
			line = fmt.Sprintf("%d %s", i, strings.Join(parts, " "))
		}
		fmt.Println(line)
		if f != nil {
			fmt.Fprintln(f, line)
		}
	}
}
