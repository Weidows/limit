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
	"os"
	"runtime"
	"strings"
	"sync"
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
	query uintptr
	count uintptr
}

func newDiskWriteProbe() *diskWriteProbe {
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
	procPdhCollectQuery.Call(q) // 建基线
	return &diskWriteProbe{query: q, count: c}
}

// total 返回所有物理盘累计写入字节之和(_total 实例跳过, 免得重复计)。
func (p *diskWriteProbe) total() (uint64, bool) {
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
	var sum uint64
	items := unsafe.Slice((*pdhRawCounterItem)(unsafe.Pointer(&buf[0])), int(count))
	for i := range items {
		if items[i].Raw.CStatus != 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(utf16PtrToString(items[i].Name)), "_total") {
			continue
		}
		if v := items[i].Raw.FirstValue; v > 0 {
			sum += uint64(v)
		}
	}
	runtime.KeepAlive(buf)
	return sum, true
}

func (p *diskWriteProbe) close() {
	if p != nil {
		procPdhCloseQuery.Call(p.query)
	}
}

// 应用级这层的调参(--iops 的那套常数不适用: 缓冲写进缓存是 memcpy 级速率,
// 目标 20MB/s 相对自然产出(GB/s 级)意味着占空比要压到 1% 左右,
// 所以冻结预算要比 --iops 的 900ms 深得多, 否则永远压不到目标)。
const (
	ioAppTick     = 20 * time.Millisecond // 达标时的采样周期
	ioAppChunkMin = 50 * time.Millisecond // 单次冻结下限
	ioAppChunkMax = 2 * time.Second       // 单次冻结上限: 冻结/恢复之间的采样开销(~10ms)占比要小, 块必须够长
	ioAppBudget   = 8 * time.Second       // 一轮最多连续冻结多久(占空比可达 99.9%)
	ioAppFreeWin  = 20 * time.Millisecond // 预算用尽后让出的固定时间片
	ioAppDebtCap  = 4.0                   // 欠账上限(目标×秒): 也等于单次允许的突发量上限
)

// ioAppLimiter 监视整个 Job 的累计读写字节, 超目标就占空比挂起。
type ioAppLimiter struct {
	job     syscall.Handle
	target  float64 // 字节/秒(读写合计, 与 --io 语义一致)
	frz     *freezer
	sampler *ioTreeSampler
	disk    *diskWriteProbe
	disk0   uint64
	disk0OK bool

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
	elapsed float64
	frozen  float64
	avg     float64
	max     float64
	total   uint64
	diskAvg float64 // 设备侧整盘口径实测写入(整盘其他程序也算)
	diskOK  bool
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
	total uint64
}

type ioTreeSampler struct {
	job         syscall.Handle
	procs       map[uint32]*ioProc
	retired     uint64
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
		}
		s.retired += p.total
		closeHandle(p.h)
		delete(s.procs, pid)
	}
	s.lastRefresh = time.Now()
}

// total 返回整棵树累计读写字节数(单调不减)。
func (s *ioTreeSampler) total() (uint64, bool) {
	if time.Since(s.lastRefresh) > iopsPidRefresh {
		s.refresh()
	}
	sum := s.retired
	for _, p := range s.procs {
		var c ioCounters
		if getProcessIoCounters(p.h, &c) == nil {
			p.total = c.ReadTransferCount + c.WriteTransferCount
		}
		sum += p.total
	}
	return sum, len(s.procs) > 0 || s.retired > 0
}

func (s *ioTreeSampler) close() {
	for pid, p := range s.procs {
		closeHandle(p.h)
		delete(s.procs, pid)
	}
}

func newIoAppLimiter(job syscall.Handle, targetMBps float64) *ioAppLimiter {
	return &ioAppLimiter{
		job:    job,
		target: targetMBps * 1024 * 1024,
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
}

// run 在子进程存活期间持续限速; 返回的 stop 给出实测数据。
// frz 由调用方创建并与 --iops 共用, 这里只申报自己的冻结意愿。
func (s *ioAppLimiter) run(frz *freezer) func() *ioAppReport {
	s.frz = frz
	s.sampler = newIoTreeSampler(s.job)
	s.disk = newDiskWriteProbe()
	if s.disk != nil {
		s.disk0, s.disk0OK = s.disk.total()
	}
	s.start = time.Now()
	go func() {
		defer close(s.done)
		prev, ok := s.sampler.total()
		if !ok {
			return
		}
		s.prevBytes = prev
		prevT := time.Now()
		tickStart := prevT
		var frozenInTick time.Duration
		var debt float64 // 欠账(字节)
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
			cur, ok := s.sampler.total()
			now := time.Now()
			dt := now.Sub(prevT).Seconds()
			if !ok || dt < 0.001 {
				time.Sleep(time.Millisecond)
				continue
			}
			prevT = now
			var delta uint64
			if cur >= prev {
				delta = cur - prev
			}
			prev = cur
			s.total += delta
			rate := float64(delta) / dt
			if rate > s.maxRate {
				s.maxRate = rate
			}
			// 全量记账(含冻结期间完成的在途 IO), 与 --iops 同一套控制律
			debt += float64(delta) - s.target*dt
			if debt < 0 {
				debt = 0
			} else if capB := s.target * ioAppDebtCap; debt > capB {
				debt = capB
			}
			if debt/s.target < 0.003 {
				budgetHits = 0
				// 达标: 补满本次采样周期, 让目标全速跑
				if r := ioAppTick - time.Since(tickStart); r > 0 {
					time.Sleep(r)
				}
				tickStart, frozenInTick = time.Now(), 0
				if debug && time.Since(lastDebug) > time.Second {
					lastDebug = time.Now()
					var sb strings.Builder
					for pid, p := range s.sampler.procs {
						fmt.Fprintf(&sb, " %d=%.1fMB", pid, float64(p.total)/1e6)
					}
					eprintf("[io-debug] rate=%.1fMB/s debt=%.0fMB frozen=%.0f%% handles=%d fails=%d procs:%s\n",
						rate/1e6, debt/1e6, 100*s.frozenTotal.Seconds()/time.Since(s.start).Seconds(),
						len(s.frz.handles), s.frz.fails, sb.String())
				}
				continue
			}
			if debug && time.Since(lastDebug) > time.Second {
				lastDebug = time.Now()
				var sb strings.Builder
				for pid, p := range s.sampler.procs {
					fmt.Fprintf(&sb, " %d=%.1fMB", pid, float64(p.total)/1e6)
				}
				eprintf("[io-debug] rate=%.1fMB/s debt=%.0fMB frozen=%.0f%% handles=%d fails=%d procs:%s\n",
					rate/1e6, debt/1e6, 100*s.frozenTotal.Seconds()/time.Since(s.start).Seconds(),
					len(s.frz.handles), s.frz.fails, sb.String())
			}
			// 还债: 按 欠账/目标 冻结, 分块, 冻完立刻复采样
			frz := time.Duration(debt / s.target * float64(time.Second))
			if frz < ioAppChunkMin {
				frz = ioAppChunkMin
			}
			if frz > ioAppChunkMax {
				frz = ioAppChunkMax
			}
			if left := ioAppBudget - frozenInTick; frz > left {
				frz = left
			}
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
		el := time.Since(s.start).Seconds()
		if el <= 0 {
			el = 1e-9
		}
		rep := &ioAppReport{
			elapsed: el,
			frozen:  s.frozenTotal.Seconds() / el,
			avg:     float64(s.total) / el,
			max:     s.maxRate,
			total:   s.total,
		}
		if s.disk != nil {
			if end, ok := s.disk.total(); ok && s.disk0OK && end > s.disk0 {
				rep.diskAvg = float64(end-s.disk0) / el
				rep.diskOK = true
			}
			s.disk.close()
		}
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
