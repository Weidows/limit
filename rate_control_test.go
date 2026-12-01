// rate_control_test.go —— 控制律的纯函数单测 + 闭环收敛仿真
//
// 这些用例的来历: 目标 20MB/s 时程序实际跑到 70MB/s(3.5 倍), 原因是债务上限被设成
// 0.5s×目标, 而每轮"恢复→采样→再挂起"的间隙里缓冲写能吐几十 MB, 单次冻结被压到几百毫秒。
// 见 docs/MEASURED.md「二轮:为什么 --io 66 还是冲到 100 多 MB/s」。
package main

import (
	"math"
	"testing"
	"time"
)

func TestDebtAccrueAndClamp(t *testing.T) {
	// 目标 20MB/s, 15ms 内写了 30MB → 欠账 30MB - 0.3MB
	debt := debtAccrue(0, 30e6, 20e6, 0.015)
	if math.Abs(debt-(30e6-20e6*0.015)) > 1 {
		t.Fatalf("debtAccrue = %.0f, want %.0f", debt, 30e6-20e6*0.015)
	}
	// 没写东西、过了 1s → 欠账按目标减少(accrue 本身不夹, 由 debtClamp 收口)
	if got := debtClamp(debtAccrue(1e6, 0, 20e6, 1.0), 160e6); got != 0 {
		t.Fatalf("debt 应被夹到 0, got %.0f", got)
	}
	// 夹上限
	if got := debtClamp(999e6, 160e6); got != 160e6 {
		t.Fatalf("debtClamp = %.0f, want 160e6", got)
	}
	if got := debtClamp(-5, 160e6); got != 0 {
		t.Fatalf("debtClamp 负数 = %.0f, want 0", got)
	}
}

// TestDebtCapCoversSamplingGap 是「上限不能太小」的回归守卫:
// 上限(字节)折算成时间必须够长, 否则单次冻结被 ioAppChunkMax 之外的因素压到几百毫秒,
// 占空比压不下去 —— 这正是目标 20 只做到 70MB/s 的根因。
func TestDebtCapCoversSamplingGap(t *testing.T) {
	for _, mbps := range []float64{2, 5, 20, 66, 200} {
		target := mbps * 1024 * 1024
		capB := debtCapBytes(target)
		if capB < minDebtCap {
			t.Errorf("target %.0fMB/s: cap %.0f 低于绝对下限", mbps, capB)
		}
		if secs := capB / target; secs < 2.0 {
			t.Errorf("target %.0fMB/s: 上限只有 %.2fs, 低于 2s —— 冻结会被压短, 占空比压不住", mbps, secs)
		}
	}
	// 目标很小时按绝对下限走(不能是 0, 否则永远在冻结)
	if got := debtCapBytes(100e3); got != minDebtCap {
		t.Errorf("target 0.1MB/s: cap = %.0f, want %d", got, minDebtCap)
	}
	// 但下限也不能无限兜: 1MB/s 时 8s×目标=8MB 已高于下限, 应当用 8s 口径
	if got := debtCapBytes(1e6); got != 8e6 {
		t.Errorf("target 1MB/s: cap = %.0f, want 8e6", got)
	}
}

// TestFreezeFor: 欠账/目标 = 冻结时长。
func TestFreezeFor(t *testing.T) {
	cases := []struct {
		debt, target float64
		want         time.Duration
	}{
		{30e6, 20e6, 1500 * time.Millisecond},
		{20e6, 20e6, 1000 * time.Millisecond},
		{0, 20e6, 0},
		{1e6, 0, 0},
	}
	for _, c := range cases {
		if got := freezeFor(c.debt, c.target); got != c.want {
			t.Errorf("freezeFor(%.0f,%.0f) = %v, want %v", c.debt, c.target, got, c.want)
		}
	}
}

func TestClampFreeze(t *testing.T) {
	// 不足一块就原样返回(不抬到 250ms) —— 抬升会让每轮白冻 250ms,
	// 实测把 robocopy /J 压到目标的一半; 调用方据此判断"还不够冻, 先攒着"。
	if got := clampFreeze(1*time.Millisecond, time.Second); got != time.Millisecond {
		t.Errorf("不足一块时应原样返回, got %v", got)
	}
	if got := clampFreeze(time.Minute, time.Minute); got != ioAppChunkMax {
		t.Errorf("上限没夹住: %v", got)
	}
	// 一轮预算不够时按预算走
	if got := clampFreeze(2*time.Second, 300*time.Millisecond); got != 300*time.Millisecond {
		t.Errorf("预算没夹住: %v", got)
	}
	// 预算耗尽 → 0(调用方据此让出时间片)
	if got := clampFreeze(time.Second, 0); got != 0 {
		t.Errorf("预算为 0 时应返回 0, got %v", got)
	}
}

func TestRateIdle(t *testing.T) {
	// 欠账 3ms×目标 以下视为达标
	if !rateIdle(0.002*20e6, 20e6) {
		t.Error("欠账 2ms 应判为达标")
	}
	if rateIdle(0.005*20e6, 20e6) {
		t.Error("欠账 5ms 不应判为达标")
	}
	if !rateIdle(999, 0) {
		t.Error("目标为 0 时不应要求冻结")
	}
}

func TestDebtCatchUp(t *testing.T) {
	const target = 40e6
	// 达标或高于目标: 一点都不能退, 否则限速会自己放松
	for _, dev := range []float64{target, target * 0.8, target * 1.5} {
		if got := debtCatchUp(100e6, dev, target); got != 100e6 {
			t.Errorf("dev=%.0f 不该退欠账, got %.0f", dev, got)
		}
	}
	// 明显低于目标(60% 以下): 退
	if got := debtCatchUp(100e6, target*0.3, target); got >= 100e6 {
		t.Errorf("实测 30%% 目标时应退欠账, got %.0f", got)
	}
	// 没有设备侧数据 / 没欠账: 不动
	if got := debtCatchUp(100e6, 0, target); got != 100e6 {
		t.Errorf("devRate=0 不该动, got %.0f", got)
	}
	if got := debtCatchUp(0, target*0.1, target); got != 0 {
		t.Errorf("欠账为 0 不该动, got %.0f", got)
	}
	if got := debtCatchUp(100e6, target*0.1, 0); got != 100e6 {
		t.Errorf("目标为 0 不该动, got %.0f", got)
	}
}

// TestDebtWorst 守住 --io 的语义: 读、写各自不超过目标, 不是读写合计。
//
// 若退回「合计」口径, 跨盘拷贝(读 40 + 写 40 = 80)会被当成超目标 2 倍而
// 过度冻结, 盘上写入只剩目标的一半 —— 这正是这版要修的问题。
func TestDebtWorst(t *testing.T) {
	const target = 40e6
	// 只有读超了: 取读
	if got := debtWorst(10e6, 1e6); got != 10e6 {
		t.Errorf("读超时应取读, got %.0f", got)
	}
	// 只有写超了: 取写
	if got := debtWorst(1e6, 10e6); got != 10e6 {
		t.Errorf("写超时应取写, got %.0f", got)
	}
	// 两个都超: 取更严重的
	if got := debtWorst(30e6, 5e6); got != 30e6 {
		t.Errorf("应取更严重的读, got %.0f", got)
	}
	// 都没超: 取大的那个(仍是 0 附近, 不冻结)
	if got := debtWorst(0, 0); got != 0 {
		t.Errorf("都没欠账应为 0, got %.0f", got)
	}
	// 关键回归: 读 40 + 写 40 在旧口径下是 80(超目标 1 倍),
	// 新口径下各自 40 = 恰好达标, 一点都不该冻。
	if got := debtWorst(target, target); got > target {
		t.Errorf("读写各自恰好达标时不该产生额外欠账, got %.0f", got)
	}
}

func TestMeanRate(t *testing.T) {
	if got := meanRate(100e6, 2*time.Second); math.Abs(got-50e6) > 1 {
		t.Errorf("meanRate = %.0f, want 50e6", got)
	}
	if got := meanRate(100e6, 0); got != 0 {
		t.Errorf("elapsed=0 应返回 0, got %v", got)
	}
}

// TestConstantsSanity 守住那几个"调小就出事"的常数。
func TestConstantsSanity(t *testing.T) {
	// 冻结块必须够长: 占空比上限 ≈ 块/(块+采样间隙). 250ms 块 + 10ms 间隙只能到 96%,
	// 而目标 20MB/s 相对 GB/s 级自然产出需要 99%+。
	if ioAppChunkMax < time.Second {
		t.Errorf("ioAppChunkMax=%v 太短: 占空比压不到 99%%", ioAppChunkMax)
	}
	// 一轮预算要能连续冻结数秒, 否则会在"预算用尽→让出→再冻"之间来回, 拉低占空比
	if ioAppBudget < 4*time.Second {
		t.Errorf("ioAppBudget=%v 太短", ioAppBudget)
	}
	// 单次冻结下限不能低于采样周期, 否则每轮都白冻
	if ioAppChunkMin < ioAppTick {
		t.Errorf("ioAppChunkMin=%v 小于采样周期 %v", ioAppChunkMin, ioAppTick)
	}
	// PDH 的 PhysicalDisk/LogicalDisk 一秒刷新一次, 采样间隔不该更短
	if devSampleEvery < time.Second {
		t.Errorf("devSampleEvery=%v 短于计数器刷新周期", devSampleEvery)
	}
}

// TestClosedLoopConverges 用仿真守"闭环能收敛到目标"这条契约。
//
// 模型: 每个周期先让目标进程跑 gap(采样间隙 + 剩余时间片), 期间以自然的 natural 速率吐字节;
// 然后按控制律冻结 f; 欠账按 delta - target*周期 累计并被上限夹住。
// 关键点: natural 是 1~2GB/s 级(缓冲写进缓存是 memcpy), 目标只有几十 MB/s,
// 所以占空比必须能压到 1%~2% —— 上限给小了就永远压不到。
func TestClosedLoopConverges(t *testing.T) {
	const gap = 15 * time.Millisecond // 每轮"恢复→采样→再挂起"的固有间隙
	sim := func(target, natural float64) (achieved float64) {
		var debt float64
		const cycles = 400
		var elapsed time.Duration
		var produced float64
		for i := 0; i < cycles; i++ {
			// 恢复状态: 跑 gap, 吐 natural*gap
			delta := natural * gap.Seconds()
			produced += delta
			elapsed += gap
			// 冻结: 按控制律算
			debt = debtAccrue(debt, delta, target, gap.Seconds())
			debt = debtClamp(debt, debtCapBytes(target))
			if rateIdle(debt, target) {
				continue
			}
			f := clampFreeze(freezeFor(debt, target), ioAppBudget)
			if f <= 0 {
				continue
			}
			elapsed += f
			// 冻结期间不再产出, 但欠账按目标"回血"
			debt = debtAccrue(debt, 0, target, f.Seconds())
			debt = debtClamp(debt, debtCapBytes(target))
		}
		return produced / elapsed.Seconds()
	}

	cases := []struct{ targetMB, naturalGB float64 }{
		{10, 2}, {20, 2}, {20, 0.7}, {66, 2}, {100, 1.5},
	}
	for _, c := range cases {
		target := c.targetMB * 1e6
		got := sim(target, c.naturalGB*1e9)
		// 允许 ±35%: 模型里 gap 是固定值, 真实系统的采样开销会浮动
		if got > target*1.35 || got < target*0.65 {
			t.Errorf("目标 %.0fMB/s(自然 %.1fGB/s): 仿真收敛到 %.1fMB/s, 超出 ±35%%",
				c.targetMB, c.naturalGB, got/1e6)
		}
	}

	// 目标极低时有物理下限: 每轮采样间隙里必然吐 natural*gap 字节, 而单轮最多冻 budget。
	// 所以能做到的最低平均速率 ≈ natural*gap/(budget+gap)。低于它的目标只能"尽量慢",
	// 这一点写进 AGENTS.md 与 README, 不要以为是 bug。
	for _, targetMB := range []float64{1, 2, 5} {
		target := targetMB * 1e6
		floor := 2e9 * gap.Seconds() / (ioAppBudget.Seconds() + gap.Seconds())
		got := sim(target, 2e9)
		if target < floor && got > floor*1.5 {
			t.Errorf("目标 %.0fMB/s: 仿真 %.1fMB/s 超过物理下限 %.1fMB/s 太多",
				targetMB, got/1e6, floor/1e6)
		}
	}

	// 反证: 上限退回到历史上那个 0.5s 时, 同样的仿真根本压不住 —— 这条断言防止回调。
	broken := func(target, natural float64) float64 {
		var debt float64
		const cycles = 400
		var elapsed time.Duration
		var produced float64
		capB := target * 0.5
		if capB < minDebtCap {
			capB = minDebtCap
		}
		for i := 0; i < cycles; i++ {
			delta := natural * gap.Seconds()
			produced += delta
			elapsed += gap
			debt = debtClamp(debtAccrue(debt, delta, target, gap.Seconds()), capB)
			if rateIdle(debt, target) {
				continue
			}
			f := clampFreeze(freezeFor(debt, target), ioAppBudget)
			if f <= 0 {
				continue
			}
			elapsed += f
			debt = debtClamp(debtAccrue(debt, 0, target, f.Seconds()), capB)
		}
		return produced / elapsed.Seconds()
	}
	if got := broken(20e6, 2e9); got < 20e6*2 {
		t.Fatalf("反证用例失效: 0.5s 上限下仿真只到 %.1fMB/s, 应该明显超标(历史实测 70MB/s)", got/1e6)
	}
}
