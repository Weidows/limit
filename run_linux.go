// run_linux.go — Linux 后端: cgroup v2 施加限制 + 子进程前设置 + 统计汇报

//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const backendDesc = "Linux cgroup v2"

// Linux 能按设备限速(io.max), 所以 --io / --iops 后面可以跟设备名
const ioAcceptsDevices = true

func runPlatform(L *limits, cmdArgs []string) int { return runLinux(L, cmdArgs) }

// platformDriveToken: 只认真实存在的块设备(sda / nvme0n1 / sda1 / /dev/sda ...)。
// 用 /sys 存在性判断, 避免把命令名当成设备名吃掉。
func platformDriveToken(tok string) (string, bool) {
	t := strings.TrimSpace(tok)
	if strings.EqualFold(t, "all") {
		return "all", true
	}
	name := filepath.Base(strings.TrimPrefix(t, "/dev/"))
	if name == "" || name == "." || name == "/" || strings.HasPrefix(name, "-") {
		return "", false
	}
	if _, err := os.Stat("/sys/block/" + name); err == nil {
		return name, true
	}
	if _, err := os.Stat("/sys/class/block/" + name); err == nil {
		return name, true
	}
	return "", false
}

func usagePlatform(me string) {
	eprintf("\nLinux 后端说明(实现在 cgroup v2 上):\n")
	eprintf("  --cpu       落到 cpu.max; 与 Windows 一致按整机算力百分比(100%% = 全部 CPU)\n")
	eprintf("  --mem       落到子进程 RLIMIT_DATA(私有匿名内存, 近似 commit 口径, 单进程)\n")
	eprintf("  --mem-total 落到 memory.max(整棵树); 撞顶由内核 OOM 杀, 不是分配失败\n")
	eprintf("  --io        落到 io.max rbps/wbps, 按物理盘; **含缓冲写回**(Windows 会穿透)\n")
	eprintf("  --iops      落到 io.max riops/wiops, 按物理盘, 内核节流, 不挂起进程\n")
	eprintf("              设备名用 sda / nvme0n1 / all, 不给 = 所有物理盘, 如 --iops 100 sda sdb\n")
	eprintf("  --procs     落到 pids.max\n")
	eprintf("  --affinity  子进程 sched_setaffinity(子孙全部继承)\n")
	eprintf("  --prio      子进程 nice(idle=19 below=10 above=-5 high=-10, 负值需 CAP_SYS_NICE)\n")
	eprintf("  --io-prio   落到 io.weight, 需要 BFQ/iocost 才真正生效(不然会提示)\n")
	eprintf("  --best-effort       限制施加失败时只警告不退出(默认明确报错, 不静默放行)\n")
	eprintf("  需要 cgroup: 本进程所在 cgroup 可写, 或 /sys/fs/cgroup 可写(需 root/委派)\n")
}

func usageExamples(me string) {
	eprintf("  %s --cpu 25%% --mem 2G -- 7z x big.7z -o/tmp/out\n", me)
	eprintf("  %s --io 50 -- rsync -a /srv/src/ /mnt/disk/dst/          (缓冲写也限得住)\n", me)
	eprintf("  %s --iops 100 sda -- tar czf /backup/x.tgz /data          (保护机械盘磁头)\n", me)
	eprintf("  %s --timeout 2h -- tar xf huge.tar -C /data              (2 小时后强制收工)\n", me)
	eprintf("  %s --cpu 10%% --prio below -- ffmpeg -i in.mp4 out.mkv     (后台转码让路)\n", me)
}

// ---------- 控制器需求 ----------

func cgControllers(L *limits) []string {
	set := map[string]bool{}
	add := func(c string) { set[c] = true }
	if L.haveCPU {
		add("cpu")
	}
	if L.memTotal != 0 {
		add("memory")
	}
	if L.procs != 0 {
		add("pids")
	}
	if L.ioMBps > 0 || L.ioIops > 0 || L.haveIoPrio {
		add("io")
	}
	var out []string
	for _, c := range []string{"cpu", "memory", "io", "pids"} {
		if set[c] {
			out = append(out, c)
		}
	}
	return out
}

// cgBlockedOptions 列出「没有 cgroup 就做不到」的选项, 用于报错信息。
func cgBlockedOptions(L *limits) []string {
	var out []string
	if L.haveCPU {
		out = append(out, "--cpu")
	}
	if L.memTotal != 0 {
		out = append(out, "--mem-total")
	}
	if L.ioMBps > 0 {
		out = append(out, "--io")
	}
	if L.ioIops > 0 {
		out = append(out, "--iops")
	}
	if L.procs != 0 {
		out = append(out, "--procs")
	}
	if L.haveIoPrio {
		out = append(out, "--io-prio")
	}
	return out
}

// ---------- 执行 ----------

func runLinux(L *limits, cmdArgs []string) int {
	start := time.Now()

	if L.noIoApp {
		eprintf("[limit] 提示: --no-io-app 只在 Windows 上有意义(Linux 的 --io 由内核 io.max 执行), 已忽略\n")
	}

	var cg *cgroup
	if need := cgControllers(L); len(need) > 0 {
		c, err := newCgroup(need)
		if err != nil {
			blocked := cgBlockedOptions(L)
			if !L.bestEffort {
				eprintf("[limit] 无法建立 cgroup: %v\n", err)
				eprintf("[limit] 因此这些限制无法执行: %s\n", strings.Join(blocked, " "))
				eprintf("[limit] 未执行目标命令(不静默放行)。可选: ①以 root 运行 ②systemd-run --user --scope -p CPUQuota=25%% -- <命令> ③加 --best-effort 只跑能生效的部分\n")
				return 1
			}
			for _, b := range blocked {
				eprintf("[limit] 警告: --best-effort: %s 未生效(建 cgroup 失败: %v)\n", b, err)
			}
		} else {
			cg = c
			defer cg.cleanup()
		}
	}

	fail := func(what string, err error) bool {
		if !L.bestEffort {
			eprintf("[limit] 设置 %s 失败: %v\n", what, err)
			return true
		}
		eprintf("[limit] 警告: --best-effort: 设置 %s 失败(已跳过): %v\n", what, err)
		return false
	}

	var head []string
	var ioDevs []blkDev
	if cg != nil {
		if L.haveCPU {
			s, err := cg.setCPU(L.cpuRate)
			if err != nil {
				if fail("--cpu", err) {
					return 1
				}
			} else {
				head = append(head, s)
			}
		}
		if L.memTotal != 0 {
			if err := cg.setMemTotal(L.memTotal); err != nil {
				if fail("--mem-total", err) {
					return 1
				}
			} else {
				head = append(head, fmt.Sprintf("mem_total<=%.0fMB", float64(L.memTotal)/1e6))
			}
		}
		if L.procs != 0 {
			if err := cg.setPids(L.procs); err != nil {
				if fail("--procs", err) {
					return 1
				}
			} else {
				head = append(head, fmt.Sprintf("procs<=%d", L.procs))
			}
		}
		if L.ioMBps > 0 || L.ioIops > 0 {
			devs, dlist, err := cg.applyIO(L)
			if err != nil {
				if fail("--io/--iops", err) {
					return 1
				}
			} else {
				ioDevs = dlist
				if L.ioMBps > 0 {
					head = append(head, fmt.Sprintf("io<=%.0fMB/s@[%s]", L.ioMBps, devs))
				}
				if L.ioIops > 0 {
					head = append(head, fmt.Sprintf("iops<=%.0f/s@[%s]", L.ioIops, devs))
				}
			}
		}
		if L.haveIoPrio {
			if err := cg.setIoWeight(L.ioPrio); err != nil {
				if fail("--io-prio", err) {
					return 1
				}
			} else {
				head = append(head, "io_prio="+L.ioPrio)
				if len(ioDevs) == 0 {
					ioDevs, _ = pickDevices(nil)
				}
				if !bfqAvailable(ioDevs) {
					eprintf("[limit] 提示: IO 调度器不支持权重(非 bfq/iocost), --io-prio 实际不限速; 要限速请用 --io/--iops\n")
				}
			}
		}
	}
	if L.mem != 0 {
		head = append(head, fmt.Sprintf("mem<=%.0fMB(rlimit)", float64(L.mem)/1e6))
	}
	if L.haveAff {
		head = append(head, fmt.Sprintf("affinity=%#x", L.affinity))
	}
	if L.havePrio {
		head = append(head, "prio="+L.prio)
	}
	if L.haveTmout {
		head = append(head, "timeout="+L.timeout.String())
	}

	// ---- 启动子进程(shim 负责 exec 前的 rlimit/nice/亲和性) ----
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
	if L.haveAff {
		// 用十六进制传给 shim: parseAffinity 的十进制写法是「CPU 编号」, 0x 前缀才是掩码
		shimArgs = append(shimArgs, "--affinity", fmt.Sprintf("%#x", uint64(L.affinity)))
	}
	shimArgs = append(shimArgs, "--")
	shimArgs = append(shimArgs, cmdArgs...)

	var cgFile *os.File
	if cg != nil {
		if f, err := os.Open(cg.dir); err == nil {
			cgFile = f
		}
	}
	newCmd := func(useCgroup bool) *exec.Cmd {
		cmd := exec.Command(self, shimArgs...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		sa := &syscall.SysProcAttr{Setpgid: true}
		if useCgroup && cgFile != nil {
			sa.UseCgroupFD = true // clone3(CLONE_INTO_CGROUP): 进程进来第一刻就在 cgroup 里
			sa.CgroupFD = int(cgFile.Fd())
		}
		if L.killOnClose {
			sa.Pdeathsig = syscall.SIGKILL // limit 被 SIGKILL 时至少带走直接子进程
		}
		cmd.SysProcAttr = sa
		return cmd
	}
	cmd := newCmd(true)
	err = cmd.Start()
	if err != nil && cgFile != nil {
		// 内核 <5.7 或 clone3 被 seccomp 拦掉: 退回「启动后再写 cgroup.procs」
		cgFile.Close()
		cgFile = nil
		eprintf("[limit] 提示: CLONE_INTO_CGROUP 不可用(%v), 改为启动后加入 cgroup\n", err)
		cmd = newCmd(false)
		err = cmd.Start()
		if err == nil && cg != nil {
			if e := cg.addPid(cmd.Process.Pid); e != nil {
				eprintf("[limit] 把子进程加入 cgroup 失败: %v\n", e)
				_ = cmd.Process.Kill()
				return 1
			}
		}
	}
	if err != nil {
		eprintf("[limit] 启动失败(%v): %s\n", err, strings.Join(cmdArgs, " "))
		return 1
	}
	if cgFile != nil {
		cgFile.Close()
	}
	pid := cmd.Process.Pid

	killTree := func() {
		if cg != nil {
			cg.killAll()
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL) // 进程组: cgroup 之外若跑了也一起带走
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}

	// --timeout: 墙钟计时, 到点整棵树终止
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

	// Ctrl+C / kill: 按 killOnClose 决定是否带走子进程。
	// 收到信号后不在这里 os.Exit, 让主流程跑完 cmd.Wait 再收尾(统计统一, 退出码也统一)。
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
		// 不陪葬: 目标继续跑, 我们直接走人
		if cg != nil {
			cg.cleanup()
		}
		os.Exit(code)
	}()

	summary := fmt.Sprintf("[limit] 运行中 (pid %d", pid)
	if cg != nil {
		summary += ", cgroup " + cg.dir
	}
	summary += "):"
	if len(head) > 0 {
		summary += " " + strings.Join(head, " ")
	}
	eprintf("%s\n", summary)

	werr := cmd.Wait()
	close(timeoutDone)
	code := exitCode(werr)
	el := time.Since(start)

	if L.killOnClose && cg != nil && len(cg.procs()) > 0 {
		cg.killAll()
		cg.waitEmpty(2 * time.Second)
	}

	// ---- 退出统计(cgroup 口径 = 整棵树) ----
	line := fmt.Sprintf("[limit] 退出码 %d | 运行 %.1fs", code, el.Seconds())
	cgCPUv := cgCPU{}
	hasTreeCPU := false
	if cg != nil {
		if v, ok := cg.cpuStat(); ok {
			cgCPUv = v
			hasTreeCPU = true
			line += fmt.Sprintf(" | 整棵树 CPU %.2fs", v.usageSec)
		}
		if peak, ok := cg.memPeak(); ok {
			line += fmt.Sprintf(" | 峰值内存 %.0f MB", float64(peak)/1e6)
		}
	}
	if !hasTreeCPU && cmd.ProcessState != nil {
		// 没建 cgroup(没请求 cgroup 类限制)时退回 rusage: 只有直接子进程, 不含子孙
		if ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok && ru != nil {
			cpu := float64(ru.Utime.Sec+ru.Stime.Sec) + float64(ru.Utime.Usec+ru.Stime.Usec)/1e6
			line += fmt.Sprintf(" | CPU %.2fs(仅直接子进程)", cpu)
		}
	}
	eprintf("%s\n", line)

	if cg != nil {
		if cgCPUv.periods > 0 && cgCPUv.throttled > 0 {
			ratio := 100 * float64(cgCPUv.throttled) / float64(cgCPUv.periods)
			eprintf("[limit] cpu 限流: %.1f%% 的周期被限流(累计 %.2fs)\n", ratio, cgCPUv.throttledSec)
		}
		if L.ioMBps > 0 || L.ioIops > 0 {
			st := cg.ioStat()
			if len(st) > 0 && el > 0 {
				var parts []string
				var names []string
				for mm := range st {
					names = append(names, mm)
				}
				sort.Strings(names)
				for _, mm := range names {
					r := st[mm]
					parts = append(parts, fmt.Sprintf("%s 读 %.1fMB/s 写 %.1fMB/s, 事务 读 %.0f/s 写 %.0f/s",
						devNameByMajMin(mm),
						float64(r.rbytes)/1e6/el.Seconds(), float64(r.wbytes)/1e6/el.Seconds(),
						float64(r.rios)/el.Seconds(), float64(r.wios)/el.Seconds()))
				}
				eprintf("[limit] io 实测(整棵树): %s\n", strings.Join(parts, " | "))
			}
		}
		if n := cg.oomKills(); n > 0 {
			eprintf("[limit] 警告: 内存撞顶触发 OOM kill %d 次(memory.max)\n", n)
		}
	}

	if timedOut.Load() != 0 {
		eprintf("[limit] 超时 %s: 已终止整棵进程树, 返回 124\n", L.timeout)
		return 124
	}
	if c := sigCode.Load(); c != 0 {
		return int(c)
	}
	return code
}
