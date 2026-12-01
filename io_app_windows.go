// io_app_windows.go — 应用级磁盘字节速率限制(--io 在缓冲写场景的补齐)
//
// 为什么需要它:Windows Job 的 IO rate control(SetIoRateControlInformationJobObject)
// 只在无缓冲/直写时精确生效。缓冲写程序(7z 解压、xcopy/robocopy 默认模式)的 WriteFile
// 只进系统缓存就返回, 真正的落盘由内核回写器在 Job 之外全速发出 —— 实测 `--io 30` 下
// robocopy 814MB/s、7z 解压 419MB/s, 与不限速无异(见 docs/MEASURED.md)。
//
// 解法:从「应用产出速率」这一侧掐。Job 的 IoInfo 里有整棵树的累计读写字节数,
// 每 20ms 采一次算出实际速率, 超出目标就按欠账时长把整棵树挂起一小会(占空比还债)。
// 应用的写提交被压慢后, 缓存脏页增长的速率跟着降, 回写也就稳在目标附近。
//
// 已知边界:
//   - 这是「产出速率」而非「设备速率」: 起跑时缓存会先吃掉一批(表现为前几秒快),
//     稳态才是目标值;要看设备侧用 `--iops`。
//   - 靠挂起/恢复实现, 与 `--iops` 同一套机制与同一套风险(挂起撞上同步大块 IO 时
//     极小概率卡在内核等待, 见 README 要点 5)。不想承担就用 --no-io-app 关掉这层。
//   - 占空比空间约 97.8%(冻结预算 900ms + 每轮让出 20ms), 所以目标不能低于
//     自然速率的 2%;再低就只能把任务饿死, 程序会提示一次。

//go:build windows

package main

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// ---------- 设备侧对照: 整盘累计写入字节(PDH 原始累积值) ----------
//
// 应用级那个数字是「写提交速率」, 缓存会先吃掉突发, 所以它可能高于目标;
// 用户关心的是磁盘到底被压到多少 —— 这里用 PDH 读整盘写入字节, 退出时给个实测均值。
// 口径是整盘(同盘其他程序也算), 与 --iops 一致。

type diskWriteProbe struct {
	query  uintptr
	count  uintptr // \Disk Write Bytes/sec
	countR uintptr // \Disk Read Bytes/sec
	want   []string
}

// diskNameMatches 判断 PhysicalDisk 实例名("1 E:" / "2 E: F:")是否命中点名的盘符。
func diskNameMatches(name string, want []string) bool {
	for _, w := range want {
		suffix := strings.ToUpper(strings.TrimSuffix(w, ":")) + ":"
		u := strings.ToUpper(name)
		if u == suffix || strings.HasSuffix(u, " "+suffix) {
			return true
		}
	}
	return false
}

func newDiskWriteProbe(drives []string) *diskWriteProbe {
	if err := procPdhGetRawArray.Find(); err != nil {
		return nil
	}
	var q uintptr
	if r, _, _ := procPdhOpenQuery.Call(0, 0, uintptr(unsafe.Pointer(&q))); r != 0 {
		return nil
	}
	p16, err := syscall.UTF16PtrFromString(`\PhysicalDisk(*)\Disk Write Bytes/sec`)
	if err != nil {
		procPdhCloseQuery.Call(q)
		return nil
	}
	var c uintptr
	if r, _, _ := procPdhAddCounter.Call(q, uintptr(unsafe.Pointer(p16)), 0, uintptr(unsafe.Pointer(&c))); r != 0 {
		procPdhCloseQuery.Call(q)
		return nil
	}
	// 读计数器: --io 按「读、写各自」限, 只采写就没法分别记账, 报告里两个方向也对不上
	// 永远是两个不同口径 —— 实测应用侧 41.7MB/s、设备侧 21.9MB/s 并排出现, 看着像矛盾。
	p16r, err := syscall.UTF16PtrFromString(`\PhysicalDisk(*)\Disk Read Bytes/sec`)
	if err != nil {
		procPdhCloseQuery.Call(q)
		return nil
	}
	var cr uintptr
	if r, _, _ := procPdhAddCounter.Call(q, uintptr(unsafe.Pointer(p16r)), 0, uintptr(unsafe.Pointer(&cr))); r != 0 {
		procPdhCloseQuery.Call(q)
		return nil
	}
	procPdhCollectQuery.Call(q) // 建基线
	var want []string
	for _, d := range drives {
		d = strings.TrimRight(strings.TrimSpace(d), ":")
		if len(d) == 1 {
			want = append(want, d)
		}
	}
	return &diskWriteProbe{query: q, count: c, countR: cr, want: want}
}

// sumCounter 把单个计数器在 p.want 里的盘符上求和。
//
// 只统计 p.want 里点名的盘符: 早前对所有物理盘求和, 结果 C/D/F 上的系统写入
// (日志、索引、其他程序)也全算成"我们的超额", 于是 --io 40 被压到 22MB/s 还在
// 不停冻结。want 为空时才退化为全盘求和。
func (p *diskWriteProbe) sumCounter(h uintptr) (uint64, bool) {
	var size, count uint32
	procPdhGetRawArray.Call(h,
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
	if size == 0 || count == 0 {
		return 0, false
	}
	buf := make([]byte, size)
	if r, _, _ := procPdhGetRawArray.Call(h,
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)),
		uintptr(unsafe.Pointer(&buf[0]))); r != 0 {
		return 0, false
	}
	var sum uint64
	items := unsafe.Slice((*pdhRawCounterItem)(unsafe.Pointer(&buf[0])), int(count))
	for i := range items {
		// 注意: 不要按 Raw.CStatus 过滤 —— 频率计数器在"数据还没刷新"时会返回
		// PDH_CSTATUS_INVALID_DATA, 但 FirstValue 里的累积值依然有效;
		// 过滤掉就变成绝大多数采样点读不到数(实测设备侧反馈因此整层失效)。
		name := strings.TrimSpace(utf16PtrToString(items[i].Name))
		if strings.EqualFold(name, "_total") {
			continue
		}
		if len(p.want) > 0 && !diskNameMatches(name, p.want) {
			continue
		}
		if v := items[i].Raw.FirstValue; v > 0 {
			sum += uint64(v)
		}
	}
	runtime.KeepAlive(buf)
	return sum, true
}

// totals 返回目标盘上的 (读写合计, 只读, 只写) 累计字节数与是否读到数。
//
// 三个量共用同一个 query, 所以只 collect 一次: PDH 每次 collect 会把该 query
// 下所有计数器的原始值一起刷新, 分两次 collect 会让几个量落在不同采样时刻上。
func (p *diskWriteProbe) totals() (rw, rd, wr uint64, ok bool) {
	if r, _, _ := procPdhCollectQuery.Call(p.query); r != 0 {
		return 0, 0, 0, false
	}
	w, okW := p.sumCounter(p.count)
	r, okR := p.sumCounter(p.countR)
	if !okW && !okR {
		return 0, 0, 0, false
	}
	return w + r, r, w, true
}

func (p *diskWriteProbe) close() {
	if p != nil {
		procPdhCloseQuery.Call(p.query)
	}
}

// dirtyProbe 常驻查询脏页(Modified Page List)字节数。
//
// 为什么需要它: 只压"应用产出速率"是不够的 —— 实测应用侧稳定在 40MB/s(等于目标),
// 但脏页会一路积压到 800MB, 然后 lazy writer 一次性吐出去, 磁盘瞬间 172~246MB/s。
// 所以刷盘层要盯的是**脏页积压量**, 不是"有没有新产出": 冻结期间没有新产出, 但积压还在,
// 必须继续催。
//
// 不能每次新建 query: 那要 open+add+collect+sleep(20ms)+collect, 每秒 50 次, 既慢又
// 容易被 PDH 拒(实测刷盘线程因此一次都没触发, 日志里 flush-debug 零输出)。
// \Memory\Modified Page List Bytes 是瞬时值(RAWCOUNT), 常驻 query 每次 collect 后
// 直接读 FirstValue 即可, 不需要两次采集。
type dirtyProbe struct {
	query uintptr
	count uintptr
}

func newDirtyProbe() *dirtyProbe {
	if procPdhGetRawArray.Find() != nil {
		return nil
	}
	var q uintptr
	if r, _, _ := procPdhOpenQuery.Call(0, 0, uintptr(unsafe.Pointer(&q))); r != 0 {
		return nil
	}
	p16, err := syscall.UTF16PtrFromString(`\Memory\Modified Page List Bytes`)
	if err != nil {
		procPdhCloseQuery.Call(q)
		return nil
	}
	var c uintptr
	if r, _, _ := procPdhAddCounter.Call(q, uintptr(unsafe.Pointer(p16)), 0, uintptr(unsafe.Pointer(&c))); r != 0 {
		procPdhCloseQuery.Call(q)
		return nil
	}
	procPdhCollectQuery.Call(q)
	return &dirtyProbe{query: q, count: c}
}

func (p *dirtyProbe) read() (uint64, bool) {
	if r, _, _ := procPdhCollectQuery.Call(p.query); r != 0 {
		return 0, false
	}
	var size, count uint32
	procPdhGetRawArray.Call(p.count,
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)), 0)
	if size == 0 || count == 0 {
		return 0, false
	}
	buf := make([]byte, size)
	if r, _, _ := procPdhGetRawArray.Call(p.count,
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)),
		uintptr(unsafe.Pointer(&buf[0]))); r != 0 {
		return 0, false
	}
	items := unsafe.Slice((*pdhRawCounterItem)(unsafe.Pointer(&buf[0])), int(count))
	v := uint64(items[0].Raw.FirstValue)
	runtime.KeepAlive(buf)
	return v, true
}

// ---------- 主动刷盘: 把缓存里的脏页摊平到时间线上 ----------
//
// 只压住应用产出还不够: Windows 的文件缓存会把脏页攒到 GB 级(内存越大攒得越多),
// 然后由 lazy writer 一次性刷出去 —— 平均被压住了, 瞬间仍会冲到 200MB/s(Task Manager 看到的
// 就是这一下)。用户态没法逐字节平滑刷写, 但可以主动催: 对卷句柄调 FlushFileBuffers
// (MSDN: 传卷句柄即刷该卷所有打开文件), 每 200ms 一次, 让脏页只攒 200ms 的量。
//
// 打开卷句柄写权限需要管理员(C:\Windows\System32\sudo / 提权终端), 拿不到就只做应用侧限速并提示。

var (
	procCreateFileW      = kernel32.NewProc("CreateFileW")
	procFlushFileBuffers = kernel32.NewProc("FlushFileBuffers")
	procGetLogicalDrives = kernel32.NewProc("GetLogicalDrives")
	procGetDriveTypeW    = kernel32.NewProc("GetDriveTypeW")
)

const (
	genericWrite   = 0x40000000
	fileShareRead  = 0x00000001
	fileShareWrite = 0x00000002
	openExisting   = 3
	driveFixed     = 3
)

type volumeFlusher struct {
	hs    []syscall.Handle
	names []string
}

func newVolumeFlusher(letters []string) *volumeFlusher {
	if len(letters) == 0 {
		letters = fixedVolumes()
	}
	f := &volumeFlusher{}
	for _, l := range letters {
		l = strings.TrimRight(strings.TrimSpace(l), ":")
		if len(l) != 1 {
			continue
		}
		path := `\\.\` + strings.ToUpper(l) + ":"
		p16, err := syscall.UTF16PtrFromString(path)
		if err != nil {
			continue
		}
		h, _, _ := procCreateFileW.Call(
			uintptr(unsafe.Pointer(p16)),
			uintptr(genericWrite), // 0x40000000
			uintptr(fileShareRead|fileShareWrite),
			0, uintptr(openExisting), 0, 0)
		if h == 0 || h == uintptr(syscall.InvalidHandle) {
			continue
		}
		f.hs = append(f.hs, syscall.Handle(h))
		f.names = append(f.names, strings.ToUpper(l)+":")
	}
	if len(f.hs) == 0 {
		return nil
	}
	return f
}

// fixedVolumes 返回所有固定卷盘符(不含光驱/可移动盘)。
func fixedVolumes() []string {
	var out []string
	mask, _, _ := procGetLogicalDrives.Call()
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		root := string(rune('A'+i)) + `:\`
		p16, err := syscall.UTF16PtrFromString(root)
		if err != nil {
			continue
		}
		if t, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(p16))); t == driveFixed {
			out = append(out, string(rune('A'+i)))
		}
	}
	return out
}

func (f *volumeFlusher) flush() bool {
	if f == nil {
		return false
	}
	ok := true
	for _, h := range f.hs {
		if r, _, _ := procFlushFileBuffers.Call(uintptr(h)); r == 0 {
			ok = false
		}
	}
	return ok
}

func (f *volumeFlusher) close() {
	if f == nil {
		return
	}
	for _, h := range f.hs {
		closeHandle(h)
	}
	f.hs = nil
}

// 控制律的常数与纯函数都在 rate_control.go(与平台无关, 有单测)。

// ioAppLimiter 监视整个 Job 的累计读写字节, 超目标就占空比挂起。
type ioAppLimiter struct {
	job          syscall.Handle
	target       float64 // 字节/秒, 读、写各自的配额(与 --io 语义一致)
	frz          *freezer
	sampler      *ioTreeSampler
	disk         *diskWriteProbe
	disk0        uint64
	disk0R       uint64 // 起始: 只读累计
	disk0W       uint64 // 起始: 只写累计
	disk0OK      bool
	devPrev      uint64 // 设备侧读写合计累计值(仅用于报告)
	devPrevR     uint64 // 设备侧只读累计值
	devPrevW     uint64 // 设备侧只写累计值
	devPrevT     time.Time
	lastProdT    time.Time // 最近一次看到产出的时刻(判"设备侧超额算不算我的")
	devTotal     uint64
	devMax       float64
	wrote        uint64 // 只写累计字节(应用侧)
	read         uint64 // 只读累计字节(应用侧)
	maxWriteRate float64
	devRateBits  uint64 // 最近一次设备侧速率(float64 位), 供刷盘层门控
	flusher      *volumeFlusher
	dirty        *dirtyProbe
	produced     uint64   // 上次刷盘轮询以来产出的字节(原子)
	flushN       uint64   // 成功刷盘次数(原子)
	drives       []string // 用户点名的盘(空 = 所有固定卷)

	start       time.Time
	prevBytes   uint64
	total       uint64
	maxRate     float64
	frozenTotal time.Duration
	warned      bool
	warnMu      sync.Mutex

	stopCh chan struct{}
	done   chan struct{}
}

// ioAppReport 结束时的实测数据。
type ioAppReport struct {
	avgRead  float64 // 只读速率(应用侧)
	avgWrite float64 // 只写速率(应用侧)
	maxWrite float64
	wrote    uint64
	read     uint64
	elapsed  float64
	frozen   float64
	avg      float64 // 读写合计
	max      float64
	total    uint64
	diskAvg  float64 // 设备侧整盘口径实测(读写合计)
	diskAvgR float64 // 设备侧只读
	diskAvgW float64 // 设备侧只写
	diskMax  float64
	diskOK   bool
}

// ---------- 数据源: 整棵树的累计读写字节 ----------
//
// Job 的 JOBOBJECT_EXTENDED_LIMIT_INFORMATION.IoInfo 在 Query 时恒为 0(实测),
// 所以走进程级 GetProcessIoCounters 求和 —— 这也是本仓库测速唯一被验证过的口径
// (docs/MEASURED.md「要测速率只有一个可靠口径: 进程级 GetProcessIoCounters」)。
// 关键点: 进程退出时把最后读数并入 retired, 让总量保持单调不减, 否则欠账会被抹掉。

const processQueryLimited = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION

type ioProc struct {
	h     syscall.Handle
	total uint64 // 读+写合计(仅用于报告)
	read  uint64 // 只读
	wrote uint64 // 只写
}

type ioTreeSampler struct {
	job         syscall.Handle
	procs       map[uint32]*ioProc
	retired     uint64 // 已退出进程的读写合计
	retiredR    uint64 // 已退出进程的只读
	retiredW    uint64 // 已退出进程的只写
	lastRefresh time.Time
}

func newIoTreeSampler(job syscall.Handle) *ioTreeSampler {
	s := &ioTreeSampler{job: job, procs: map[uint32]*ioProc{}}
	s.refresh()
	return s
}

func (s *ioTreeSampler) refresh() {
	live := map[uint32]bool{}
	for _, pid := range pidsInJob(s.job) {
		live[pid] = true
		if _, ok := s.procs[pid]; ok {
			continue
		}
		h, _, _ := procOpenProcess.Call(processQueryLimited, 0, uintptr(pid))
		if h == 0 {
			continue
		}
		s.procs[pid] = &ioProc{h: syscall.Handle(h)}
	}
	for pid, p := range s.procs {
		if live[pid] {
			continue
		}
		// 已退出: 最后读一次(窗口句柄此时通常还能读), 并入 retired
		var c ioCounters
		if getProcessIoCounters(p.h, &c) == nil {
			p.total = c.ReadTransferCount + c.WriteTransferCount
			p.read = c.ReadTransferCount
			p.wrote = c.WriteTransferCount
		}
		s.retired += p.total
		s.retiredR += p.read
		s.retiredW += p.wrote
		closeHandle(p.h)
		delete(s.procs, pid)
	}
	s.lastRefresh = time.Now()
}

// totals 返回整棵树累计的 (读写合计, 只读, 只写) 字节数(单调不减)。
//
// 三个口径都要: 限制按「读、写各自」算(debtWorst 取欠得多的那条),
// 但报告里合计数也有用 —— 它等于"这条树一共搬了多少字节"。
func (s *ioTreeSampler) totals() (rw, rd, wr uint64, ok bool) {
	if time.Since(s.lastRefresh) > iopsPidRefresh {
		s.refresh()
	}
	rw, rd, wr = s.retired, s.retiredR, s.retiredW
	for _, p := range s.procs {
		var c ioCounters
		if getProcessIoCounters(p.h, &c) == nil {
			p.total = c.ReadTransferCount + c.WriteTransferCount
			p.read = c.ReadTransferCount
			p.wrote = c.WriteTransferCount
		}
		rw += p.total
		rd += p.read
		wr += p.wrote
	}
	return rw, rd, wr, len(s.procs) > 0 || s.retired > 0
}

func (s *ioTreeSampler) close() {
	for pid, p := range s.procs {
		closeHandle(p.h)
		delete(s.procs, pid)
	}
}

func newIoAppLimiter(job syscall.Handle, targetMBps float64, drives []string) *ioAppLimiter {
	return &ioAppLimiter{
		job:    job,
		target: targetMBps * 1024 * 1024,
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
		drives: drives,
	}
}

// run 在子进程存活期间持续限速; 返回的 stop 给出实测数据。
// frz 由调用方创建并与 --iops 共用, 这里只申报自己的冻结意愿。
func (s *ioAppLimiter) run(frz *freezer) func() *ioAppReport {
	s.frz = frz
	s.sampler = newIoTreeSampler(s.job)
	s.disk = newDiskWriteProbe(s.drives)
	if s.disk != nil {
		if v, r, w, ok := s.disk.totals(); ok {
			s.disk0, s.disk0OK = v, true
			s.disk0R, s.disk0W = r, w
			s.devPrev, s.devPrevR, s.devPrevW = v, r, w
			s.devPrevT = time.Now()
		}
	}
	// 主动刷盘: 让脏页攒不住, 磁盘才不会被缓存一次性刷满。
	// 打不开卷句柄(非管理员)就退化为纯应用侧限速, 并如实提示。
	s.flusher = newVolumeFlusher(s.drives)
	if s.flusher == nil {
		eprintf("[limit] 提示: 无法打开卷句柄(需要管理员权限), 只压应用产出; 磁盘仍可能被缓存刷写冲一下(平均值仍受限)\n")
	} else {
		// 刷盘节奏跟着**脏页积压量**走, 不是跟着"有没有新产出"走:
		// 冻结期间没有新产出, 但之前攒下的脏页还在, 不管它就会一路积到 GB 级再由 lazy writer
		// 一次性吐出(实测应用侧 40MB/s 稳如狗, 磁盘却冲到 172~246MB/s)。
		// 阈值随目标缩放(function 在 rate_control.go), 保证吐出时不成"一大波"。
		s.dirty = newDirtyProbe()
		// 起跑前系统里已经攒着的脏页不归我们管, 也拦不住(内核回写器在 Job 之外发出),
		// 但它们会让前几秒的设备侧速率直接冲到自然速度。这不是失效, 是既有存量 ——
		// 不提前喊一声, 用户只会看到"限 40 却冲到 190"。
		if v, ok := s.dirty.read(); ok && v > 256<<20 {
			eprintf("[limit] 提示: 开跑前系统里已积压 %dMB 待写脏页(内核回写器负责, 不在 Job 内), 前几秒设备侧可能超过目标\n", v>>20)
		}
		go func() {
			var fails int
			var dirtyWarned bool
			for {
				select {
				case <-s.stopCh:
					return
				default:
				}
				dirty, ok := uint64(0), false
				if s.dirty != nil {
					dirty, ok = s.dirty.read()
				}
				produced := atomic.LoadUint64(&s.produced)
				atomic.StoreUint64(&s.produced, 0)
				if !ok && produced == 0 {
					time.Sleep(50 * time.Millisecond)
					continue
				}
				if ok && dirty < flushDirtyHigh(s.target) && produced == 0 {
					time.Sleep(flushPollIdle)
					continue
				}
				// 门控: 磁盘已经被压到目标以上时先别刷 —— 一次 FlushFileBuffers 会把
				// 整卷脏页同步吐出去, 实测单次能冲到 485MB/s。等设备侧回落到目标以下
				// 再刷, 冲动就摊平到时间线上了。
				// 例外: 脏页超过 4 倍阈值说明快攒成波了, 宁可冲一下也必须刷。
				if devNow := math.Float64frombits(atomic.LoadUint64(&s.devRateBits)); devNow >= s.target &&
					(!ok || dirty < 4*flushDirtyHigh(s.target)) {
					time.Sleep(flushPollIdle)
					continue
				}
				if !s.flusher.flush() {
					if fails++; fails == 3 {
						eprintf("[limit] 提示: 主动刷盘调用失败(卷句柄权限不足?), 磁盘峰值仍可能有缓存突发\n")
					}
					time.Sleep(200 * time.Millisecond)
					continue
				}
				fails = 0
				atomic.AddUint64(&s.flushN, 1)
				if !ok && !dirtyWarned {
					dirtyWarned = true
					eprintf("[limit] 提示: 读不到脏页计数, 刷盘只能按产出节奏走, 峰值可能偏高\n")
				}
			}
		}()
	}
	s.start = time.Now()
	go func() {
		defer close(s.done)
		prev, prevR, prevW, ok := s.sampler.totals()
		if !ok {
			// 读不到计数 = 这层根本没在工作, 必须喊出来(不静默放行)
			eprintf("[limit] 警告: 读不到目标进程的 IO 计数, --io 应用级限速未生效(只剩内核层, 缓冲写仍会穿透)\n")
			return
		}
		s.prevBytes = prev
		prevT := time.Now()
		tickStart := prevT
		var frozenInTick time.Duration
		// 欠账按方向分开记: --io 的语义是「读、写各自不超过目标」。
		// 两条通道各自欠账, 冻结时取欠得多的那条(debtWorst)。
		var debtAppR, debtAppW float64 // 应用侧(整棵树字节数)
		var debtDevR, debtDevW float64 // 设备侧(PDH 整盘)
		budgetHits := 0
		debug := os.Getenv("LIMIT_IO_DEBUG") != ""
		lastDebug := time.Now()
		for {
			select {
			case <-s.stopCh:
				s.frz.set("ioapp", false)
				return
			default:
			}
			cur, curR, curW, ok := s.sampler.totals()
			now := time.Now()
			dt := now.Sub(prevT).Seconds()
			if !ok || dt < 0.001 {
				time.Sleep(time.Millisecond)
				continue
			}
			prevT = now
			var delta, deltaR, deltaW uint64
			if cur >= prev {
				delta = cur - prev
			}
			if curR >= prevR {
				deltaR = curR - prevR
			}
			if curW >= prevW {
				deltaW = curW - prevW
			}
			prev, prevR, prevW = cur, curR, curW
			s.total += delta
			s.read += deltaR
			s.wrote += deltaW
			atomic.AddUint64(&s.produced, delta)
			if delta > 1<<16 {
				s.lastProdT = now
			}
			rate := float64(delta) / dt
			if rate > s.maxRate {
				s.maxRate = rate
			}
			if wr := float64(deltaW) / dt; wr > s.maxWriteRate {
				s.maxWriteRate = wr
			}
			// 应用侧欠账: 读、写各记一笔(含冻结期间完成的在途 IO)
			debtAppR = debtAccrue(debtAppR, float64(deltaR), s.target, dt)
			debtAppW = debtAccrue(debtAppW, float64(deltaW), s.target, dt)

			// 设备侧欠账: 缓冲写先进缓存, 应用侧达标不等于磁盘没被打满 ——
			// 缓存把突发吐出来时磁盘会冲到自然速度, 所以再按整盘实际读写记一笔。
			// PDH 的 PhysicalDisk 对象一秒才刷新一次, 所以设备侧按 ~1s 采样, 不是每个 20ms tick。
			devRateR, devRateW := 0.0, 0.0
			if s.disk != nil && now.Sub(s.devPrevT) >= devSampleEvery {
				if devCur, devR, devW, ok2 := s.disk.totals(); ok2 {
					ddR, ddW := uint64(0), uint64(0)
					if devR >= s.devPrevR {
						ddR = devR - s.devPrevR
					}
					if devW >= s.devPrevW {
						ddW = devW - s.devPrevW
					}
					ddev := now.Sub(s.devPrevT).Seconds()
					s.devPrev, s.devPrevR, s.devPrevW = devCur, devR, devW
					s.devPrevT = now
					if ddev > 0.001 {
						devRateR = float64(ddR) / ddev
						devRateW = float64(ddW) / ddev
						// 供刷盘层门控用(它要知道磁盘现在是不是已经满负荷)。
						// 这里仍取读写合计: 刷盘看的是"磁盘忙不忙", 不是"哪个方向超了"。
						atomic.StoreUint64(&s.devRateBits, math.Float64bits(devRateR+devRateW))
						s.devTotal += ddR + ddW
						if m := devRateR + devRateW; m > s.devMax {
							s.devMax = m
						}
						// 只有本程序最近确实在产出时才把设备侧超额算到它头上,
						// 否则别的程序写盘会把我们的目标饿死。
						//
						// 注意不能用"本 tick 的 delta": 设备侧 1s 才采样一次, 采样点常常
						// 落在冻结窗口里(delta=0), 于是 173MB/s 的缓存刷写全被无视 ——
						// 实测就是这样漏掉的。改成看"最近 2 个设备采样周期内有没有产出"。
						//
						// 还要再加一道: 应用侧该方向自己已经低于目标时, 设备侧超出的部分
						// **不是我们的产出**(是之前攒下的脏页在回写, 或同盘别的程序)。
						// 不设这道, 就会出现死循环: 应用被冻到 6MB/s、设备侧却因脏页回写
						// 显示 74MB/s → 判成欠账 → 继续冻 → 应用更产不出。实测就是这样
						// 把 6GB 拷贝压到目标的一半(20 而目标 40)。
						appRateR := float64(deltaR) / dt
						appRateW := float64(deltaW) / dt
						if time.Since(s.lastProdT) < 2*devSampleEvery {
							// 应用侧自己已经低于目标 → 设备侧多出来的不是我们的账(是脏页回写
							// 或同盘别的程序)。这时仍然调用 debtAccrue 但只传 0 增量:
							// 让 `- target*ddev` 那部分**把债还掉**。
							//
							// 早前这里整个跳过 debtAccrue, 结果冻结期间债务一点不减 ——
							// 实测 debt 卡在 180MB 不动、frozen 99% 持续 40 秒,
							// 6GB 拷贝被压到 20MB/s(目标 40)。债务不衰减 = 永久冻结。
							accR, accW := 0.0, 0.0
							if appRateR >= s.target {
								accR = float64(ddR)
							}
							if appRateW >= s.target {
								accW = float64(ddW)
							}
							debtDevR = debtAccrue(debtDevR, accR, s.target, ddev)
							debtDevW = debtAccrue(debtDevW, accW, s.target, ddev)
						}
					}
				}
			}

			capB := debtCapBytes(s.target)
			debtAppR = debtClamp(debtAppR, capB)
			debtAppW = debtClamp(debtAppW, capB)
			debtDevR = debtClamp(debtDevR, capB)
			debtDevW = debtClamp(debtDevW, capB)
			// 设备侧实测明显低于目标 = 欠账记账偏多(冻结期间在途 IO 被重复计入)。
			// 四条欠账一起退, 否则取到大的那条照样冻着。
			if s.disk != nil && (devRateR > 0 || devRateW > 0) {
				debtAppR = debtCatchUp(debtAppR, devRateR, s.target)
				debtAppW = debtCatchUp(debtAppW, devRateW, s.target)
				debtDevR = debtCatchUp(debtDevR, devRateR, s.target)
				debtDevW = debtCatchUp(debtDevW, devRateW, s.target)
			}
			// 口径选择: 点了盘符就以**设备侧**为准, 没点才退回应用侧。
			//
			// 为什么不能一律取 max: 应用侧的 GetProcessIoCounters 把"命中缓存的读"
			// 也算成 IO, 而那些字节根本没落到盘上。实测 robocopy /J 拷 6GB 时应用侧
			// 稳定读到 40MB/s(20 读 + 20 写), 设备侧只有 21MB/s —— 取 max 就等于按
			// 两个不存在的读把额度吃掉一半, 写入被压到目标的一半。
			//
			// 反过来, 没点盘符时设备侧是"所有物理盘"口径, 别的程序的 IO 也会算进来
			// (这才是当初 --io 40 被压到 22MB/s 的原因), 所以那时只能用应用侧。
			//
			// 两个方向各取一条欠账, 再取更严重的那个(debtWorst): 语义是
			// 「读、写各自不超过目标」, 任一方超了就压。
			var debtR, debtW float64
			if s.disk != nil && len(s.drives) > 0 && (devRateR > 0 || devRateW > 0) {
				debtR, debtW = debtDevR, debtDevW
			} else {
				debtR, debtW = debtAppR, debtAppW
				if debtDevR > debtR {
					debtR = debtDevR
				}
				if debtDevW > debtW {
					debtW = debtDevW
				}
			}
			debt := debtWorst(debtR, debtW)
			dbg := func() {
				if !debug || time.Since(lastDebug) < time.Second {
					return
				}
				lastDebug = time.Now()
				eprintf("[io-debug] app=%.1f/%.1fMB/s dev=%.1f/%.1fMB/s debt=%.0fMB(读 %.0f 写 %.0f) frozen=%.0f%% t=%s\n",
					float64(deltaR)/dt/1e6, float64(deltaW)/dt/1e6,
					devRateR/1e6, devRateW/1e6,
					debt/1e6, debtR/1e6, debtW/1e6,
					100*s.frozenTotal.Seconds()/time.Since(s.start).Seconds(),
					time.Since(s.start).Round(time.Second))
			}
			if rateIdle(debt, s.target) {
				budgetHits = 0
				// 达标: 补满本次采样周期, 让目标全速跑
				if r := ioAppTick - time.Since(tickStart); r > 0 {
					time.Sleep(r)
				}
				tickStart, frozenInTick = time.Now(), 0
				dbg()
				continue
			}
			dbg()
			// 还债: 按 欠账/目标 冻结, 分块, 冻完立刻复采样
			want := freezeFor(debt, s.target)
			if want > 0 && want < ioAppChunkMin {
				// 欠账还不足一个冻结块: 先不冻, 让它继续攒。
				// 冻 3ms 却要付挂起+恢复的开销, 反而把占空比吃掉;
				// 攒够一块再一次性冻, 才是"还同样的债, 少付几次手续费"。
				if r := ioAppTick - time.Since(tickStart); r > 0 {
					time.Sleep(r)
				}
				tickStart = time.Now()
				continue
			}
			frz := clampFreeze(want, ioAppBudget-frozenInTick)
			if frz <= 0 {
				// 本轮冻结预算用尽: 让出固定时间片(不然目标会被一直冻着), 然后重开一轮
				if budgetHits++; budgetHits >= 3 {
					s.warnOnce()
				}
				time.Sleep(ioAppFreeWin)
				tickStart, frozenInTick = time.Now(), 0
				continue
			}
			if !s.frz.set("ioapp", true) {
				time.Sleep(ioAppTick)
				tickStart, frozenInTick = time.Now(), 0
				continue
			}
			time.Sleep(frz)
			s.frz.set("ioapp", false)
			frozenInTick += frz
			s.frozenTotal += frz
		}
	}()
	return func() *ioAppReport {
		close(s.stopCh)
		<-s.done
		s.sampler.close()
		elapsed := time.Since(s.start)
		el := elapsed.Seconds()
		if el <= 0 {
			el = 1e-9
		}
		rep := &ioAppReport{
			elapsed:  el,
			frozen:   s.frozenTotal.Seconds() / el,
			avg:      meanRate(s.total, elapsed),
			avgRead:  meanRate(s.read, elapsed),
			avgWrite: meanRate(s.wrote, elapsed),
			max:      s.maxRate,
			maxWrite: s.maxWriteRate,
			total:    s.total,
			read:     s.read,
			wrote:    s.wrote,
		}
		if s.disk != nil {
			if end, endR, endW, ok := s.disk.totals(); ok && s.disk0OK && end > s.disk0 {
				rep.diskAvgR = float64(endR-s.disk0R) / el
				rep.diskAvgW = float64(endW-s.disk0W) / el
				rep.diskAvg = float64(end-s.disk0) / el
				rep.diskOK = true
			}
			if s.devMax > rep.diskMax {
				rep.diskMax = s.devMax
			}
			s.disk.close()
		}
		s.flusher.close()
		return rep
	}
}

func (s *ioAppLimiter) warnOnce() {
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	if s.warned {
		return
	}
	s.warned = true
	eprintf("[limit] 提示: 冻结预算已用满(单轮可冻结 8s, 占空比上限约 99.9%%) —— 目标 %.1fMB/s 相对该负载偏低, "+
		"任务会明显变慢;想让它跑快点就把目标调高,或改用 --io-prio verylow(不挂起)\n", s.target/1024/1024)
}

// describe 供启动摘要行使用。
func (s *ioAppLimiter) describe() string {
	return fmt.Sprintf("io<=%.0fMB/s(应用级)", s.target/1024/1024)
}
