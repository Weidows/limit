package main

import "time"

// 速率限制的控制律 —— 与平台无关, 因此可以单测。
//
// 这里的每条规则都是踩坑踩出来的(见 docs/MEASURED.md「二轮」):
//
//  1. 债务上限必须按目标给足。每轮"恢复 → 采样 → 再挂起"之间有个采样间隙(Windows 上 ~15ms),
//     缓冲写在这个间隙里能吐几十 MB; 上限太小 → 单次冻结被压到几百毫秒 → 占空比压不下去。
//     实测: 上限 0.5s 时目标 20MB/s 只做到 70MB/s(3.5 倍)。
//  2. 冻结块要够长。占空比上限 ≈ 块长/(块长+间隙), 250ms 块最多只能到 94%。
//  3. 达标判定按相对量(欠账/目标 < 3ms), 不用绝对值 —— 目标可大可小。
const (
	ioAppTick     = 20 * time.Millisecond // 达标时的采样周期
	ioAppChunkMin = 50 * time.Millisecond // 单次冻结下限
	// 单次冻结上限 = 一轮预算: 冻结块越短, "恢复→采样→再挂起"的间隙越多, 每个间隙里缓冲写
	// 都会吐出 natural*gap 字节, 于是"能做到的最低平均速率 ≈ natural*gap/(块长+gap)"。
	// 块长 2s 时, 自然 2GB/s 的负载最低只能压到 ~15MB/s(实测就是这么被卡住的);
	// 放到 8s 后下限降到 ~4MB/s。想让目标更低就得同时放大 budget。
	ioAppChunkMax = ioAppBudget
	ioAppBudget   = 8 * time.Second       // 一轮最多连续冻结多久(占空比可达 99.9%)
	ioAppFreeWin  = 20 * time.Millisecond // 预算用尽后让出的固定时间片
	ioAppDebtCap  = 8.0                   // 欠账上限(目标×秒), 见上面第 1 条

	devSampleEvery = 1000 * time.Millisecond // 设备侧计数器(PDH)一秒刷新一次, 采样比它快没有意义

	// minDebtCap 是债务上限的绝对下限: 目标很小时(比如 --io 1), 突发量总有几 MB,
	// 上限低于它就变成"永远在冻结", 反而不动了。
	minDebtCap = 4 << 20

	// idleRatio 视为"已达标"的欠账比例(欠账/目标 < 3ms 就当没有欠账)。
	idleRatio = 0.003
)

// debtAccrue 累计欠账: 观测到 delta 字节、耗时 dt 秒, 目标是 target 字节/秒。
func debtAccrue(debt, delta, target, dt float64) float64 {
	return debt + delta - target*dt
}

// debtClamp 把欠账夹到 [0, capB]。
func debtClamp(debt, capB float64) float64 {
	if debt < 0 {
		return 0
	}
	if debt > capB {
		return capB
	}
	return debt
}

// debtCapBytes 单次允许的突发量(字节)。
func debtCapBytes(target float64) float64 {
	if capB := target * ioAppDebtCap; capB > minDebtCap {
		return capB
	}
	return minDebtCap
}

// freezeFor 还这笔欠账要冻多久(未按 ioAppChunkMin/Max 与剩余预算夹紧)。
func freezeFor(debt, target float64) time.Duration {
	if target <= 0 || debt <= 0 {
		return 0
	}
	return time.Duration(debt / target * float64(time.Second))
}

// clampFreeze 按单次冻结上下限与一轮剩余预算夹紧冻结时长。
func clampFreeze(d, budgetLeft time.Duration) time.Duration {
	if d < ioAppChunkMin {
		d = ioAppChunkMin
	}
	if d > ioAppChunkMax {
		d = ioAppChunkMax
	}
	if d > budgetLeft {
		d = budgetLeft
	}
	if d < 0 {
		d = 0
	}
	return d
}

// rateIdle 欠账是否小到可以"放它全速跑"。
func rateIdle(debt, target float64) bool {
	if target <= 0 {
		return true
	}
	return debt/target < idleRatio
}

// meanRate 平均速率(字节/秒); elapsed 为 0 时返回 0 而不是 Inf。
func meanRate(total uint64, elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return 0
	}
	return float64(total) / elapsed.Seconds()
}
