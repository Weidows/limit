// run_darwin.go — macOS 后端
//
// macOS 没有 cgroup, 也没有 per-process 的 commit 限额, 所以这里只做系统真正支持的:
//
//	--mem      子进程 RLIMIT_DATA(近似, 非硬保证)
//	--cpu      占空比挂起/恢复(SIGSTOP/SIGCONT), 用 ps 采样进程组 CPU 时间做反馈
//	--prio     子进程 nice
//	--timeout  墙钟超时, 杀掉进程组
//	--io-prio  taskpolicy -b(后台 IO 节流)
//
// --mem-total / --io / --iops / --procs / --affinity 在 macOS 上没有对等机制,
// 默认明确报错退出(不静默放行), 加 --best-effort 才降级为警告。

//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const backendDesc = "macOS rlimit + nice + 占空比挂起(系统无 cgroup)"

// macOS 没有设备级限速
const ioAcceptsDevices = false

func runPlatform(L *limits, cmdArgs []string) int { return runDarwin(L, cmdArgs) }

// platformDriveToken: macOS 不支持按设备限 IO, 一律不认设备 token。
func platformDriveToken(tok string) (string, bool) { return "", false }

func usagePlatform(me string) {
	eprintf("\nmacOS 后端说明(系统无 cgroup, 能力有限):\n")
	eprintf("  --mem       子进程 RLIMIT_DATA —— 近似, 不是硬保证(不是 commit 口径)\n")
	eprintf("  --cpu       占空比挂起/恢复实现, 精度受 ps 采样周期限制(约 ±1 个周期)\n")
	eprintf("  --prio      子进程 nice(idle=19 below=10 above=-5 high=-10)\n")
	eprintf("  --io-prio   verylow/low 用 taskpolicy -b 走后台 IO 节流; high 无对应机制\n")
	eprintf("  --timeout   墙钟超时, 杀掉整个进程组\n")
	eprintf("  不支持: --mem-total / --io / --iops / --procs / --affinity\n")
	eprintf("           (这些需要 cgroup 或内核接口, macOS 没有；默认直接报错, 加 --best-effort 才跳过)\n")
}

func usageExamples(me string) {
	eprintf("  %s --cpu 30%% -- HandBrakeCLI -i in.mkv -o out.mp4\n", me)
	eprintf("  %s --mem 2G --prio below -- some_tool\n", me)
	eprintf("  %s --io-prio verylow --timeout 2h -- rsync -a /src/ /Volumes/BK/dst/\n", me)
}

// ---------- CPU 占空比限速 ----------

const (
	cpuTick   = 200 * time.Millisecond
	cpuFrzMin = 20 * time.Millisecond
	cpuFrzMax = 500 * time.Millisecond
)

type cpuThrottle struct {
	target  float64 // 允许占用的核数 = 百分比 × 核数
	start   time.Time
	frozen  time.Duration // 累计冻结时长
	lastCPU float64       // 最近一次采样到的累计 CPU 秒
	ok      bool
	stopc   chan struct{}
	done    chan struct{}
	mu      chan struct{} // 只用来保护 frozen/lastCPU(单 goroutine 写, 读时拿锁)
}

func startCPUThrottle(pgid int, pct float64) *cpuThrottle {
	cores := pct / 100 * float64(runtime.NumCPU())
	if cores <= 0 {
		cores = 0.01
	}
	t := &cpuThrottle{
		target: cores,
		start:  time.Now(),
		stopc:  make(chan struct{}),
		done:   make(chan struct{}),
		mu:     make(chan struct{}, 1),
	}
	go t.run(pgid)
	return t
}

func (t *cpuThrottle) run(pgid int) {
	defer close(t.done)
	prev, ok := groupCPUSeconds(pgid)
	if !ok {
		// 采不到就明确说一声, 不假装在限速
		eprintf("[limit] 警告: 无法用 ps 采样进程组 CPU, --cpu 限速未生效\n")
		return
	}
	t.setLast(prev, true)
	prevT := time.Now()
	for {
		select {
		case <-t.stopc:
			return
		case <-time.After(cpuTick):
		}
		cur, ok := groupCPUSeconds(pgid)
		now := time.Now()
		dt := now.Sub(prevT).Seconds()
		if !ok {
			if dt > 5 { // 进程组没了
				return
			}
			continue
		}
		d := cur - prev
		if d < 0 {
			d = 0
		}
		prev, prevT = cur, now
		t.setLast(cur, true)
		allowed := t.target * dt
		if d <= allowed {
			continue
		}
		// 超了 (d-allowed) 秒 CPU: 按目标核数折算需要冻结多久
		frz := time.Duration((d - allowed) / t.target * float64(time.Second))
		if frz < cpuFrzMin {
			frz = cpuFrzMin
		}
		if frz > cpuFrzMax {
			frz = cpuFrzMax
		}
		if err := syscall.Kill(-pgid, syscall.SIGSTOP); err != nil {
			return
		}
		time.Sleep(frz)
		_ = syscall.Kill(-pgid, syscall.SIGCONT)
		t.addFrozen(frz)
	}
}

func (t *cpuThrottle) setLast(v float64, ok bool) {
	t.mu <- struct{}{}
	t.lastCPU, t.ok = v, ok
	<-t.mu
}

func (t *cpuThrottle) addFrozen(d time.Duration) {
	t.mu <- struct{}{}
	t.frozen += d
	<-t.mu
}

func (t *cpuThrottle) stop() (frozen time.Duration, cpu float64, ok bool) {
	close(t.stopc)
	<-t.done
	t.mu <- struct{}{}
	defer func() { <-t.mu }()
	return t.frozen, t.lastCPU, t.ok
}

// ---------- 执行 ----------

func runDarwin(L *limits, cmdArgs []string) int {
	start := time.Now()

	if L.noIoApp {
		eprintf("[limit] 提示: --no-io-app 只在 Windows 上有意义(macOS 没有 --io), 已忽略\n")
	}

	var unimpl []string
	if L.memTotal != 0 {
		unimpl = append(unimpl, "--mem-total")
	}
	if L.ioMBps > 0 {
		unimpl = append(unimpl, "--io")
	}
	if L.ioIops > 0 {
		unimpl = append(unimpl, "--iops")
	}
	if L.procs != 0 {
		unimpl = append(unimpl, "--procs")
	}
	if L.haveAff {
		unimpl = append(unimpl, "--affinity")
	}
	if len(unimpl) > 0 {
		if !L.bestEffort {
			eprintf("[limit] macOS 上这些选项没有对等机制: %s\n", strings.Join(unimpl, " "))
			eprintf("[limit] 未执行目标命令(不静默放行)。可用: --mem / --cpu / --prio / --io-prio / --timeout;\n")
			eprintf("[limit] 或加 --best-effort 让能生效的部分生效\n")
			return 1
		}
		for _, u := range unimpl {
			eprintf("[limit] 警告: --best-effort: %s 在 macOS 上无法实现, 已跳过\n", u)
		}
	}

	self, err := os.Executable()
	if err != nil || self == "" {
		self = os.Args[0]
	}
	shimArgs := []string{shimMarker}
	if L.mem != 0 {
		shimArgs = append(shimArgs, "--mem", strconv.FormatUint(uint64(L.mem), 10))
	}
	if L.havePrio {
		shimArgs = append(shimArgs, "--nice", strconv.Itoa(niceValue(L.prio)))
	}
	shimArgs = append(shimArgs, "--")
	shimArgs = append(shimArgs, cmdArgs...)

	cmd := exec.Command(self, shimArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		eprintf("[limit] 启动失败(%v): %s\n", err, strings.Join(cmdArgs, " "))
		return 1
	}
	pid := cmd.Process.Pid

	killTree := func() {
		_ = syscall.Kill(-pid, syscall.SIGCONT)
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}

	var thr *cpuThrottle
	if L.haveCPU {
		thr = startCPUThrottle(pid, float64(L.cpuRate)/100)
	}

	// --io-prio: verylow/low 走 taskpolicy 后台策略(节流 IO 与 CPU QoS)
	if L.haveIoPrio {
		switch L.ioPrio {
		case "verylow", "low":
			if err := exec.Command("/usr/sbin/taskpolicy", "-b", "-p", strconv.Itoa(pid)).Run(); err != nil {
				eprintf("[limit] 提示: taskpolicy -b 失败(IO 优先级未生效): %v\n", err)
			}
		default:
			eprintf("[limit] 提示: macOS 没有把进程提到前台 IO 优先级的接口, --io-prio %s 已忽略\n", L.ioPrio)
		}
	}

	var timedOut atomic.Int32
	timeoutDone := make(chan struct{})
	if L.haveTmout {
		go func() {
			t := time.NewTimer(L.timeout)
			defer t.Stop()
			select {
			case <-t.C:
				timedOut.Store(1)
				killTree()
			case <-timeoutDone:
			}
		}()
	}

	var sigCode atomic.Int32
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	go func() {
		s, ok := <-sigCh
		if !ok {
			return
		}
		code := 128
		if sig, ok := s.(syscall.Signal); ok {
			code += int(sig)
		}
		sigCode.Store(int32(code))
		eprintf("[limit] 收到 %v(killOnClose=%v), 退出 %d\n", s, L.killOnClose, code)
		if L.killOnClose {
			killTree()
			return
		}
		os.Exit(code)
	}()

	var head []string
	if L.haveCPU {
		head = append(head, fmt.Sprintf("cpu<=%.2f%% (占空比)", float64(L.cpuRate)/100))
	}
	if L.mem != 0 {
		head = append(head, fmt.Sprintf("mem<=%.0fMB(rlimit)", float64(L.mem)/1e6))
	}
	if L.havePrio {
		head = append(head, "prio="+L.prio)
	}
	if L.haveIoPrio {
		head = append(head, "io_prio="+L.ioPrio)
	}
	if L.haveTmout {
		head = append(head, "timeout="+L.timeout.String())
	}
	summary := fmt.Sprintf("[limit] 运行中 (pid %d):", pid)
	if len(head) > 0 {
		summary += " " + strings.Join(head, " ")
	}
	eprintf("%s\n", summary)

	werr := cmd.Wait()
	close(timeoutDone)
	code := exitCode(werr)
	el := time.Since(start)

	line := fmt.Sprintf("[limit] 退出码 %d | 运行 %.1fs", code, el.Seconds())
	if thr != nil {
		frozen, cpu, ok := thr.stop()
		if ok {
			line += fmt.Sprintf(" | 整棵树 CPU %.2fs", cpu)
		}
		eprintf("%s\n", line)
		if el > 0 {
			eprintf("[limit] cpu 占空比限速: 冻结 %.1f%% 的时间(目标 %.2f%%)\n",
				100*frozen.Seconds()/el.Seconds(), float64(L.cpuRate)/100)
		}
	} else {
		eprintf("%s\n", line)
	}

	if timedOut.Load() != 0 {
		eprintf("[limit] 超时 %s: 已终止进程组, 返回 124\n", L.timeout)
		return 124
	}
	if c := sigCode.Load(); c != 0 {
		return int(c)
	}
	return code
}
