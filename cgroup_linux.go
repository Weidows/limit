// cgroup_linux.go — Linux cgroup v2(统一层级)绑定, 纯标准库直写 /sys/fs/cgroup
//
// 语义映射(与 Windows 后端对照):
//
//	--cpu       -> cpu.max           quota/period, 与 Windows 一样按「整机算力百分比」
//	--mem       -> RLIMIT_DATA       子进程私有匿名内存(近似 commit 口径, 单进程)
//	--mem-total -> memory.max        整棵树; 撞顶由内核 OOM 杀(Windows 是分配失败)
//	--io        -> io.max rbps/wbps  按物理盘; 含缓冲写回(Linux 比 Windows 精确)
//	--iops      -> io.max riops/wiops 按物理盘; 内核节流, 不需要挂起进程
//	--procs     -> pids.max          整棵树
//	--affinity  -> sched_setaffinity 子进程(见 shim_linux.go)
//	--prio      -> nice              子进程(见 shim_other.go)
//	--io-prio   -> io.weight         需 bfq/iocost, 否则无效(run_linux.go 会提示)
//
// 控制器启用: cgroup v2 的 no-internal-process 约束下, 只有「本进程所在 cgroup 的父级」
// 或 cgroup 根能开控制器。所以先试本进程所在 cgroup(有 systemd 委派时可用),
// 不行再退到 /sys/fs/cgroup(需 root 或容器内); 都不行就明确报错, 不静默放行。

//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	cgRoot   = "/sys/fs/cgroup"
	cgPeriod = 100000 // cpu.max 的默认 period(微秒)
)

type cgroup struct {
	dir  string
	back string // 本进程原本所在的 cgroup 路径(probe 用)
}

// ---------- 探测 ----------

func cgroupV2() bool {
	_, err := os.Stat(cgRoot + "/cgroup.controllers")
	return err == nil
}

// ownCgroup 读 /proc/self/cgroup 里的 v2 路径(形如 /user.slice/user-0.slice/session-1.scope)。
func ownCgroup() string {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "/"
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "0::") {
			p := strings.TrimSpace(strings.TrimPrefix(line, "0::"))
			if p == "" {
				return "/"
			}
			return p
		}
	}
	return "/"
}

func cgJoin(p string) string {
	if p == "" || p == "/" {
		return cgRoot
	}
	return filepath.Join(cgRoot, p)
}

// countCPUs 解析 "0-3,8,10-11" 形态的 CPU 列表。
func countCPUs(s string) int {
	n := 0
	for _, tok := range strings.Split(strings.TrimSpace(s), ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if i := strings.IndexByte(tok, '-'); i >= 0 {
			a, e1 := strconv.Atoi(tok[:i])
			b, e2 := strconv.Atoi(tok[i+1:])
			if e1 != nil || e2 != nil || b < a {
				continue
			}
			n += b - a + 1
			continue
		}
		if _, err := strconv.Atoi(tok); err == nil {
			n++
		}
	}
	return n
}

// cpuCountEffective 返回本进程可用 CPU 数(cpuset 生效值, 容器/亲和性环境下才准)。
func cpuCountEffective() int {
	if b, err := os.ReadFile(cgRoot + "/cpuset.cpus.effective"); err == nil {
		if n := countCPUs(string(b)); n > 0 {
			return n
		}
	}
	if n := runtime.NumCPU(); n > 0 {
		return n
	}
	return 1
}

// ---------- 建立/拆除 ----------

// newCgroup 建一个子 cgroup 并确保 need 里的控制器可用。
func newCgroup(need []string) (*cgroup, error) {
	if !cgroupV2() {
		return nil, errors.New("未挂载 cgroup v2(unified hierarchy)")
	}
	cands := []string{ownCgroup()}
	if cands[0] != "/" {
		cands = append(cands, "/")
	}
	var errs []string
	for _, cand := range cands {
		parent := cgJoin(cand)
		if err := ensureControllers(parent, need); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", parent, err))
			continue
		}
		name := fmt.Sprintf("limit.%d.%d", os.Getpid(), time.Now().UnixNano()%1e6)
		dir := filepath.Join(parent, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", dir, err))
			continue
		}
		cg := &cgroup{dir: dir, back: parent}
		if !cg.probe() {
			_ = os.Remove(dir)
			errs = append(errs, fmt.Sprintf("%s: 子 cgroup 放不进进程(父级可能已是 domain invalid 状态)", dir))
			continue
		}
		return cg, nil
	}
	return nil, errors.New(strings.Join(errs, " | "))
}

// probe 用自己当小白鼠确认这个子 cgroup 真能接收进程: 移进去, 再移回原 cgroup。
// 内核只在有新进程真正落地时才暴露 domain invalid, 光看 mkdir 成功是看不出来的。
func (c *cgroup) probe() bool {
	self := strconv.Itoa(os.Getpid())
	if err := c.write("cgroup.procs", self); err != nil {
		return false
	}
	if err := os.WriteFile(filepath.Join(c.back, "cgroup.procs"), []byte(self), 0o644); err != nil {
		// 回不去就留在原地(同在一棵树里, 只是多了层), 不影响后续限制
		eprintf("[limit] 提示: 无法把自己移回 %s: %v\n", c.back, err)
	}
	return true
}

// ensureControllers 在 parent 的 subtree_control 里打开缺失的控制器。
//
// 实测陷阱(内核 6.8): 给「自己还带着进程」的 cgroup 开域控制器, 写操作会返回成功,
// 但这个 cgroup 就此变成 domain invalid 状态 —— 之后它的子 cgroup 再也放不进进程
// (EOPNOTSUPP), 连原会话的 IO 都可能写坏。所以写之前必须先确认它没有进程;
// systemd 的委派场景(subtree_control 已经由 systemd 开好)不需要我们写, 自然绕开。
func ensureControllers(parent string, need []string) error {
	avail, err := os.ReadFile(filepath.Join(parent, "cgroup.controllers"))
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, f := range strings.Fields(string(avail)) {
		have[f] = true
	}
	onRaw, err := os.ReadFile(filepath.Join(parent, "cgroup.subtree_control"))
	if err != nil {
		return err
	}
	enabled := map[string]bool{}
	for _, f := range strings.Fields(string(onRaw)) {
		enabled[strings.TrimPrefix(f, "+")] = true
	}
	var add, missing []string
	for _, c := range need {
		switch {
		case !have[c]:
			missing = append(missing, c)
		case !enabled[c]:
			add = append(add, "+"+c)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("该 cgroup 没有控制器 %s", strings.Join(missing, "/"))
	}
	if len(add) == 0 {
		return nil
	}
	if parent != cgRoot {
		if p, err := os.ReadFile(filepath.Join(parent, "cgroup.procs")); err == nil &&
			strings.TrimSpace(string(p)) != "" {
			return errors.New("父 cgroup 里还有进程, 不能给它开控制器(no-internal-process 约束)")
		}
	}
	if err := os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"),
		[]byte(strings.Join(add, " ")), 0o644); err != nil {
		return fmt.Errorf("启用控制器 [%s] 失败(父 cgroup 里有进程, 需 root 或 systemd 委派): %w",
			strings.Join(add, " "), err)
	}
	return nil
}

func (c *cgroup) write(file, val string) error {
	if err := os.WriteFile(filepath.Join(c.dir, file), []byte(val), 0o644); err != nil {
		return fmt.Errorf("%s <= %q: %w", file, val, err)
	}
	return nil
}

func (c *cgroup) readStr(file string) string {
	b, err := os.ReadFile(filepath.Join(c.dir, file))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// cleanup 杀掉残留(按 killOnClose 语义交给调用方决定)并尝试删除本 cgroup。
func (c *cgroup) cleanup() {
	if c == nil || c.dir == "" {
		return
	}
	for i := 0; i < 20; i++ {
		if err := os.Remove(c.dir); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	if p := c.procs(); len(p) > 0 {
		eprintf("[limit] 注意: cgroup %s 里还有 %d 个进程(未随 limit 退出), 未删除\n", c.dir, len(p))
	}
}

// procs 列出 cgroup 里的全部 pid(含子 cgroup)。
func (c *cgroup) procs() []int {
	b, err := os.ReadFile(filepath.Join(c.dir, "cgroup.procs"))
	if err != nil {
		return nil
	}
	var out []int
	for _, f := range strings.Fields(string(b)) {
		if v, err := strconv.Atoi(f); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// killAll 用 cgroup.kill 一次性干掉整棵树(内核 5.14+); 老内核退回逐个 SIGKILL。
func (c *cgroup) killAll() {
	if err := c.write("cgroup.kill", "1"); err == nil {
		return
	}
	for _, pid := range c.procs() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// addPid 把 pid 放进本 cgroup(老内核没有 CLONE_INTO_CGROUP 时的退路)。
func (c *cgroup) addPid(pid int) error {
	return c.write("cgroup.procs", strconv.Itoa(pid))
}

// waitEmpty 等 cgroup 排空, 返回是否排空。
func (c *cgroup) waitEmpty(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if len(c.procs()) == 0 {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return len(c.procs()) == 0
}

// ---------- 各项限制 ----------

// setCPU: --cpu 按「整机算力的百分比」, cgroup 的 quota 是「核数 × period」。
func (c *cgroup) setCPU(rate uint32) (string, error) {
	ncpu := cpuCountEffective()
	pct := float64(rate) / 100 // rate 是 百分数×100
	if pct >= 100 {
		if err := c.write("cpu.max", "max"); err != nil {
			return "", err
		}
		return "cpu=max", nil
	}
	cores := pct / 100 * float64(ncpu)
	quota := int(cores * cgPeriod)
	if quota < 1000 {
		quota = 1000
	}
	if err := c.write("cpu.max", fmt.Sprintf("%d %d", quota, cgPeriod)); err != nil {
		return "", err
	}
	return fmt.Sprintf("cpu<=%.2f%% (%.2f/%d 核)", pct, cores, ncpu), nil
}

// setMemTotal: memory.max 是硬顶, 撞顶时内核 OOM 杀(memory.oom.group 让整棵树一起被杀,
// 比随机挑一个进程好预测)。memory.swap.max=0 让它可以当 commit 硬顶用。
func (c *cgroup) setMemTotal(bytes uintptr) error {
	if err := c.write("memory.max", strconv.FormatUint(uint64(bytes), 10)); err != nil {
		return err
	}
	_ = c.write("memory.oom.group", "1")
	if _, err := os.Stat(filepath.Join(c.dir, "memory.swap.max")); err == nil {
		// 允许写不进去(部分内核/容器没 swap 控制器): 有 swap 时本来就不是硬顶, 只提示不失败
		if err := c.write("memory.swap.max", "0"); err != nil {
			eprintf("[limit] 提示: memory.swap.max 设置失败, 有 swap 时内存可能被换出而不是被杀: %v\n", err)
		}
	}
	return nil
}

// setPids: pids.max 计的是「任务数」—— Linux 上线程也算一个任务(与 Windows 的
// ActiveProcessLimit 按进程数计不同)。所以 Go/Java 这类多线程目标必须给足值。
func (c *cgroup) setPids(n uint32) error {
	if err := c.write("pids.max", strconv.FormatUint(uint64(n), 10)); err != nil {
		return err
	}
	eprintf("[limit] 提示: Linux 的 --procs 按任务计(线程也算一个), 多线程程序要给足值, 否则会线程创建失败\n")
	return nil
}

// ---------- 块设备 ----------

type blkDev struct {
	name string
	mm   string // major:minor
}

// 只盯真实物理盘: dm-/md 是上层映射, 对它们限速会和底层盘重复记账,
// loop/ram/zram/sr 是虚拟设备或光驱, 没必要限。
var blkAllowPrefix = []string{"sd", "hd", "vd", "xvd", "nvme", "mmcblk", "vblk", "dasd"}

func isPhysicalBlock(name string) bool {
	for _, p := range blkAllowPrefix {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func blockMajMin(name string) (string, bool) {
	for _, base := range []string{"/sys/block/", "/sys/class/block/"} {
		if b, err := os.ReadFile(base + name + "/dev"); err == nil {
			mm := strings.TrimSpace(string(b))
			if mm != "" {
				return mm, true
			}
		}
	}
	return "", false
}

// resolveDevice 把 sda / sda1 / /dev/sda 统一成整盘的 name+major:minor。
func resolveDevice(tok string) (blkDev, error) {
	name := filepath.Base(strings.TrimPrefix(strings.TrimSpace(tok), "/dev/"))
	if name == "" {
		return blkDev{}, fmt.Errorf("空设备名")
	}
	if _, err := os.Stat("/sys/block/" + name); err == nil {
		mm, ok := blockMajMin(name)
		if !ok {
			return blkDev{}, fmt.Errorf("%s: 读不到 major:minor", name)
		}
		return blkDev{name, mm}, nil
	}
	// 可能是分区: 顺着 /sys/class/block 的符号链接找到整盘
	p := "/sys/class/block/" + name
	if real, err := filepath.EvalSymlinks(p); err == nil {
		disk := filepath.Base(filepath.Dir(real))
		if mm, ok := blockMajMin(disk); ok {
			return blkDev{disk, mm}, nil
		}
	}
	return blkDev{}, fmt.Errorf("%s: 不是块设备(/sys/block 里没有)", name)
}

func allPhysicalDevices() []blkDev {
	ents, err := os.ReadDir("/sys/block")
	if err != nil {
		return nil
	}
	var out []blkDev
	for _, e := range ents {
		if !isPhysicalBlock(e.Name()) {
			continue
		}
		if mm, ok := blockMajMin(e.Name()); ok {
			out = append(out, blkDev{e.Name(), mm})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// pickDevices 解析用户点的设备; 空 = 全部物理盘。
func pickDevices(toks []string) ([]blkDev, error) {
	if len(toks) == 0 {
		devs := allPhysicalDevices()
		if len(devs) == 0 {
			return nil, errors.New("找不到可限速的物理块设备")
		}
		return devs, nil
	}
	seen := map[string]bool{}
	var out []blkDev
	for _, t := range toks {
		if strings.EqualFold(t, "all") {
			for _, d := range allPhysicalDevices() {
				if !seen[d.name] {
					seen[d.name] = true
					out = append(out, d)
				}
			}
			continue
		}
		d, err := resolveDevice(t)
		if err != nil {
			return nil, err
		}
		if !seen[d.name] {
			seen[d.name] = true
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("没有可限速的设备")
	}
	return out, nil
}

// applyIO 把 --io / --iops 落成 io.max。一次写入多行, 未指定的字段保持原值。
// --io 和 --iops 各带自己的设备列表, 取并集, 每台设备只写它需要的字段。
func (c *cgroup) applyIO(L *limits) (string, []blkDev, error) {
	type ent struct {
		d         blkDev
		bw, iopsQ bool
	}
	m := map[string]*ent{}
	var order []string
	add := func(toks []string, forBW, forIops bool) error {
		devs, err := pickDevices(toks)
		if err != nil {
			return err
		}
		for _, d := range devs {
			e := m[d.mm]
			if e == nil {
				e = &ent{d: d}
				m[d.mm] = e
				order = append(order, d.mm)
			}
			if forBW {
				e.bw = true
			}
			if forIops {
				e.iopsQ = true
			}
		}
		return nil
	}
	if L.ioMBps > 0 {
		if err := add(L.ioDrives, true, false); err != nil {
			return "", nil, err
		}
	}
	if L.ioIops > 0 {
		if err := add(L.iopsDrives, false, true); err != nil {
			return "", nil, err
		}
	}
	var lines []string
	var devs []blkDev
	for _, mm := range order {
		e := m[mm]
		var f []string
		if e.bw {
			bw := int64(L.ioMBps * 1024 * 1024)
			f = append(f, fmt.Sprintf("rbps=%d", bw), fmt.Sprintf("wbps=%d", bw))
		}
		if e.iopsQ {
			n := int64(L.ioIops)
			f = append(f, fmt.Sprintf("riops=%d", n), fmt.Sprintf("wiops=%d", n))
		}
		lines = append(lines, mm+" "+strings.Join(f, " "))
		devs = append(devs, e.d)
	}
	if len(lines) == 0 {
		return "", nil, errors.New("没有可限速的设备")
	}
	// 实测坑: Go 用 os.WriteFile 一次写多行 io.max 会 EINVAL(bash 用 > 重定向写同样的
	// 多行内容反而成功); 一台设备一次 write 稳定生效, 且后续写入不会冲掉前面的设备。
	var okDevs []string
	var hardErr error
	for i, line := range lines {
		if err := c.write("io.max", line); err != nil {
			if len(L.ioDrives) > 0 || len(L.iopsDrives) > 0 {
				hardErr = err // 用户点名的设备必须生效
				break
			}
			eprintf("[limit] 提示: 设备 %s 不支持节流, 已跳过(%v)\n", devs[i].name, err)
			continue
		}
		okDevs = append(okDevs, devs[i].name)
	}
	if hardErr != nil {
		return "", nil, hardErr
	}
	if len(okDevs) == 0 {
		return "", nil, errors.New("没有一台设备接受 io.max 限制")
	}
	// 回读确认内核真的收下了
	got := c.readStr("io.max")
	for _, name := range okDevs {
		mm := ""
		for _, d := range devs {
			if d.name == name {
				mm = d.mm
			}
		}
		if mm != "" && !strings.Contains(got, mm) {
			return "", nil, fmt.Errorf("io.max 回读异常: %q(缺 %s)", got, mm)
		}
	}
	return strings.Join(okDevs, ","), devs, nil
}

// setIoWeight: --io-prio。只在 IO 调度器支持权重(bfq/iocost)时有效, 由调用方检查。
func (c *cgroup) setIoWeight(p string) error {
	w := 100
	switch p {
	case "verylow":
		w = 1
	case "low":
		w = 10
	case "high":
		w = 1000
	}
	return c.write("io.weight", fmt.Sprintf("default %d", w))
}

// bfqAvailable 判断有没有支持权重的 IO 调度器(bfq 或已启用的 iocost)。
func bfqAvailable(devs []blkDev) bool {
	for _, d := range devs {
		b, err := os.ReadFile("/sys/block/" + d.name + "/queue/scheduler")
		if err != nil {
			continue
		}
		if strings.Contains(string(b), "bfq") {
			return true
		}
	}
	return false
}

// ---------- 统计 ----------

type cgCPU struct {
	usageSec     float64
	periods      uint64
	throttled    uint64
	throttledSec float64
}

func (c *cgroup) cpuStat() (cgCPU, bool) {
	s := c.readStr("cpu.stat")
	if s == "" {
		return cgCPU{}, false
	}
	var out cgCPU
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		v, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "usage_usec":
			out.usageSec = float64(v) / 1e6
		case "nr_periods":
			out.periods = v
		case "nr_throttled":
			out.throttled = v
		case "throttled_usec":
			out.throttledSec = float64(v) / 1e6
		}
	}
	return out, true
}

// memPeak 读峰值内存(内核 5.19+ 才有 memory.peak)。
func (c *cgroup) memPeak() (uint64, bool) {
	s := c.readStr("memory.peak")
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func (c *cgroup) oomKills() uint64 {
	var n uint64
	for _, line := range strings.Split(c.readStr("memory.events"), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "oom_kill" {
			n, _ = strconv.ParseUint(f[1], 10, 64)
		}
	}
	return n
}

type ioRow struct {
	name           string
	rbytes, wbytes uint64
	rios, wios     uint64
}

// ioStat 读本 cgroup 的 io.stat(整棵树按设备累计)。
func (c *cgroup) ioStat() map[string]*ioRow {
	out := map[string]*ioRow{}
	for _, line := range strings.Split(c.readStr("io.stat"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		row := &ioRow{name: f[0]}
		for _, kv := range f[1:] {
			i := strings.IndexByte(kv, '=')
			if i < 0 {
				continue
			}
			v, err := strconv.ParseUint(kv[i+1:], 10, 64)
			if err != nil {
				continue
			}
			switch kv[:i] {
			case "rbytes":
				row.rbytes = v
			case "wbytes":
				row.wbytes = v
			case "rios":
				row.rios = v
			case "wios":
				row.wios = v
			}
		}
		out[row.name] = row
	}
	return out
}

// devNameByMajMin 反查 major:minor 对应的设备名, 只用于打印。
func devNameByMajMin(mm string) string {
	if devs := allPhysicalDevices(); len(devs) > 0 {
		for _, d := range devs {
			if d.mm == mm {
				return d.name
			}
		}
	}
	return mm
}
