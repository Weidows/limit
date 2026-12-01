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
	ioAppChunkMin = 50 * time.Millisecond // 值得冻的最小量: 不足这个就先攒着, 不冻
	// 单次冻结上限 = 一轮预算: 冻结块越短, "恢复→采样→再挂起"的间隙越多, 每个间隙里缓冲写
	// 都会吐出 natural*gap 字节, 于是"能做到的最低平均速率 ≈ natural*gap/(块长+gap)"。
	// 块长 2s 时, 自然 2GB/s 的负载最低只能压到 ~15MB/s(实测就是这么被卡住的);
	// 放到 8s 后下限降到 ~4MB/s。想让目标更低就得同时放大 budget。
	ioAppChunkMax = ioAppBudget
	ioAppBudget   = 8 * time.Second       // 一轮最多连续冻结多久(占空比可达 99.9%)
	ioAppFreeWin  = 20 * time.Millisecond // 预算用尽后让出的固定时间片
	ioAppDebtCap  = 8.0                   // 欠账上限(目标×秒), 见上面第 1 条

	devSampleEvery = 1000 * time.Millisecond // 设备侧计数器(PDH)一秒刷新一次, 采样比它快没有意义

	// 刷盘层的两个门槛(见 io_app_windows.go 里 dirtyProbe 的注释):
	//   flushDirtyHigh 脏页积压超过它就必须催一次 —— 太小让刷盘线程空转并过度限速,
	//                  太大又会攒成一波突发。
	//   flushPollIdle  没积压时的轮询间隔。
	//
	// 阈值随目标缩放, 但下限不能太小: 实测 --io 40 + 4MB 阈值时稳定段只有 12.5MB/s
	// (目标 40), 因为每 100ms 就 FlushFileBuffers 一次, 磁盘光忙着刷、产出被反复打断。
	// 16MB 是实测能同时满足"不攒成波"和"不压死吞吐"的取值。
	flushDirtyHighMin = 16 << 20
	flushDirtyHighMax = 64 << 20
	flushDirtyWindow  = 400 * time.Millisecond
	flushPollIdle     = 20 * time.Millisecond

	// minDebtCap 是债务上限的绝对下限: 目标很小时(比如 --io 1), 突发量总有几 MB,
	// 上限低于它就变成"永远在冻结", 反而不动了。
	minDebtCap = 4 << 20

	// idleRatio 视为"已达标"的欠账比例(欠账/目标 < 3ms 就当没有欠账)。
	idleRatio = 0.003

	// 欠账纠正(见 debtCatchUp):
	//   实测低于目标 underRatio 倍时才动手 —— 只纠正"明显压过了头", 不干预正常抖动。
	//   每次乘 catchUpDecay, 约每秒放掉 45%, 三秒内收敛, 不会跳变。
	underRatio   = 0.60
	catchUpDecay = 0.55
)

// debtAccrue 累计欠账: 观测到 delta 字节、耗时 dt 秒, 目标是 target 字节/秒。
func debtAccrue(debt, delta, target, dt float64) float64 {
	return debt + delta - target*dt
}

// debtWorst 返回读、写两条欠账里更严重的那个。
//
// --io 的语义是「读、写各自不超过目标」, 不是「读写合计不超过目标」:
// 跨盘拷贝(读 A 写 B)时读和写是两条独立的通道, 合起来算等于让它们互相抢额度 ——
// 目标 40 的拷贝会变成"读 20 + 写 20", 盘上写入只有目标的一半。
// 按方向各记一笔、取欠得多的那条来冻, 才是"任一方超了就压"。
func debtWorst(debtRead, debtWrite float64) float64 {
	if debtRead > debtWrite {
		return debtRead
	}
	return debtWrite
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

// debtCatchUp 在「设备侧实测明显低于目标」时放掉一部分欠账。
//
// 为什么需要: 同步大块 IO(robocopy /J、部分解压路径)在进程被挂起时, 那次
// WriteFile 仍在内核里继续, 完成后的字节会被算进下一次采样。于是欠账在冻结期间
// 继续增长 → 冻得更久 → 实测速率掉到目标的一半(实测 --io 40 的 /J 只有 18.7)。
//
// 这是"欠账记账偏多"的自我纠正: 只有在真的低于目标 60% 时才退, 正常达标时不干预,
// 所以不会把限速放松掉。devRate<=0(没设备侧数据)时不动。
func debtCatchUp(debt, devRate, target float64) float64 {
	if debt <= 0 || devRate <= 0 || target <= 0 {
		return debt
	}
	if devRate >= target*underRatio {
		return debt
	}
	return debt * catchUpDecay
}

// freezeFor 还这笔欠账要冻多久(未按 ioAppChunkMin/Max 与剩余预算夹紧)。
func freezeFor(debt, target float64) time.Duration {
	if target <= 0 || debt <= 0 {
		return 0
	}
	return time.Duration(debt / target * float64(time.Second))
}

// clampFreeze 把冻结时长夹到 [0, budgetLeft] 与单块上限。
//
// 这里**不做下限抬升**: 早前把"欠账只够冻 3ms"也抬到 250ms, 于是
// 每轮都白冻 250ms, 一秒四轮就把时间吃干净 —— 实测 robocopy /J 出现
// "debt=0MB 但 frozen=97%", 写入被压到目标的一半。
// 欠账不够一块时该做的是"先不冻、让它攒", 由调用方判断(见 io_app_windows.go)。
func clampFreeze(d, budgetLeft time.Duration) time.Duration {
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

// flushDirtyHigh 是"该催刷盘了"的脏页阈值, 随目标缩放。
//
// 固定阈值的问题: --io 40 时 32MB 等于 0.8 秒的产出, 一次 FlushFileBuffers 在几十毫秒内
// 吐完, 设备侧看到的仍是接近自然速度的尖峰。按"目标 × flushDirtyWindow"取, 单次吐出量
// 就被限制在 200ms 的量级, 尖峰幅度和目标同数量级。
func flushDirtyHigh(target float64) uint64 {
	v := target * flushDirtyWindow.Seconds()
	if v < flushDirtyHighMin {
		return flushDirtyHighMin
	}
	if v > flushDirtyHighMax {
		return flushDirtyHighMax
	}
	return uint64(v)
}
