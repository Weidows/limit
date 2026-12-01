// main.go — limit: 通用程序资源限制器
//
// 用法:
//
//	limit [--cpu 25%] [--mem 512M] [--io 50MB/s] [--iops 200 sda] [--timeout 2h]
//	      [--procs 8] [--affinity 0,2-5] [--prio below] [--no-kill-on-close] -- 7z x a.7z -oout
//
// 平台后端(同一个二进制, 按 GOOS 选实现):
//   - Windows: Job Object, 整棵进程树生效 —— jobs_windows.go
//   - Linux:   cgroup v2 (cpu.max / memory.max / io.max / pids.max) —— cgroup_linux.go
//   - macOS:   rlimit + nice + 占空比挂起(系统没有 cgroup) —— run_darwin.go
//
// 每个后端能精确到什么程度、哪条限制在哪个平台上做不到, 写在 README「平台与语义」一节;
// 做不到的选项一律明确报错退出, 不做静默放行(除非显式 --best-effort)。
//
// 边界(与 C 版一致, README 有详细说明):
//   - --io:无缓冲/写穿透 IO 精确生效; Windows 上默认缓存写的回写会逃逸(Linux 不会)。
//   - --mem:Windows 是 commit 口径硬顶;Linux 用 RLIMIT_DATA(私有匿名内存, 近似 commit);
//     macOS 只有 rlimit 近似。
//   - --iops 面向 HDD 保护磁头: 限的是「设备层事务数/秒」(Windows 是整盘口径),
//     大文件事务少几乎不受影响, 大量小文件被削得最狠。
//   - --timeout 按墙钟计时, 到期整棵树终止, 退出码 124(与 coreutils timeout 一致)。
package main

import (
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

type limits struct {
	haveCPU     bool
	cpuRate     uint32
	mem         uintptr
	memTotal    uintptr
	ioMBps      float64
	ioIops      float64
	ioDrives    []string // --io 只盯这些设备(仅能按设备限速的后端); 空 = 所有物理盘
	iopsDrives  []string // --iops 只盯这些设备; 空 = 所有物理盘
	timeout     time.Duration
	haveTmout   bool
	procs       uint32
	affinity    uintptr
	haveAff     bool
	prio        string
	havePrio    bool
	ioPrio      string
	haveIoPrio  bool
	killOnClose bool
	bestEffort  bool
	noIoApp     bool // Windows: 关掉 --io 的应用级(占空比挂起)那层, 只留内核级
}

// shimMarker: 子进程「exec 前」的设置(rlimit/nice/亲和性)由本程序重入自己完成,
// 因为 Go 的 os/exec 没有 pre-exec 钩子。见 shim_other.go。
const shimMarker = "__limit_shim__"

// ---------- 解析(与 C 版语义一致) ----------

func parseSize(s string) (uintptr, bool) {
	num, mult := s, 1.0
	up := strings.ToUpper(strings.TrimSpace(s))
	// 两字母后缀要先匹配(KB 先于 K)
	for _, p := range []struct {
		suf string
		m   float64
	}{
		{"KB", 1024}, {"MB", 1024 * 1024}, {"GB", 1024 * 1024 * 1024}, {"TB", 1024 * 1024 * 1024 * 1024},
		{"K", 1024}, {"M", 1024 * 1024}, {"G", 1024 * 1024 * 1024}, {"T", 1024 * 1024 * 1024 * 1024},
	} {
		if strings.HasSuffix(up, p.suf) {
			mult = p.m
			num = strings.TrimSpace(s[:len(s)-len(p.suf)])
			break
		}
	}
	v, err := strconv.ParseFloat(num, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return uintptr(v * mult), true
}

// parseCPU: "25%"/"25" -> CpuRate(百分数*100, 合法区间 1..10000)
func parseCPU(s string) (uint32, bool) {
	num := strings.TrimSuffix(strings.TrimSpace(s), "%")
	v, err := strconv.ParseFloat(num, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	rate := math.Round(v * 100)
	if rate < 1 || rate > 10000 {
		return 0, false
	}
	return uint32(rate), true
}

// parseAffinity: "0x0F" 或 "0,2-5,7" -> 掩码
func parseAffinity(s string) (uintptr, bool) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		v, err := strconv.ParseUint(s[2:], 16, 64)
		if err != nil || v == 0 {
			return 0, false
		}
		return uintptr(v), true
	}
	var mask uintptr
	for _, tok := range strings.Split(s, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if i := strings.IndexByte(tok, '-'); i >= 0 {
			a, e1 := strconv.Atoi(tok[:i])
			b, e2 := strconv.Atoi(tok[i+1:])
			if e1 != nil || e2 != nil || a < 0 {
				return 0, false
			}
			if b < a {
				b = a
			}
			for k := a; k <= b && k < 64; k++ {
				mask |= 1 << uint(k)
			}
		} else {
			k, err := strconv.Atoi(tok)
			if err != nil || k < 0 || k >= 64 {
				return 0, false
			}
			mask |= 1 << uint(k)
		}
	}
	if mask == 0 {
		return 0, false
	}
	return mask, true
}

// parseDuration 解析 --timeout 的时长: 90s / 10m / 1h / 1h30m / 500ms, 纯数字按秒。
func parseDuration(s string) (time.Duration, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		if v <= 0 {
			return 0, false
		}
		return time.Duration(v * float64(time.Second)), true
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

// parseDriveList 吃掉参数流里连续的设备 token, 返回规范名和消耗个数。
// 什么算设备 token 由平台决定(platformDriveToken): Windows 认盘符 D:, Linux 认
// 真实块设备名 sda / nvme0n1(必须在 /sys/block 里存在), macOS 不支持设备级限速。
// 多设备限制靠它: --iops 200 D: E: 表示「这两盘任一超 200 事务/s 就压」。
func parseDriveList(args []string) ([]string, int) {
	var out []string
	n := 0
	for _, a := range args {
		name, ok := platformDriveToken(a)
		if !ok {
			break
		}
		out = append(out, name)
		n++
	}
	return out, n
}

func quoteArg(a string) string {
	if !strings.ContainsAny(a, " \t\"") {
		return a
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range a {
		if r == '"' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

func usage(me string) {
	eprintf("limit - 通用程序资源限制器 (后端: %s)\n\n", backendDesc)
	eprintf("用法: %s [选项] -- <命令> [参数...]\n\n", me)
	eprintf("通用选项:\n")
	eprintf("  --cpu <百分比>      CPU 硬顶, 如 25%% (1%%..100%%, 相对整机算力)\n")
	eprintf("  --mem <大小>        单进程内存硬顶, 如 512M / 4G\n")
	eprintf("  --mem-total <大小>  整棵树内存硬顶\n")
	eprintf("  --io <MB/s>         磁盘 IO 速率上限(读、写各自不超过它)\n")
	eprintf("  --iops <次数/s> [盘...]  设备层事务数/秒上限(≈ HDD 寻道频率)\n")
	eprintf("  --procs <个数>      进程数上限(整棵树)\n")
	eprintf("  --affinity <掩码>   CPU 亲和性, 如 0x0F 或 0,2-5\n")
	eprintf("  --prio <级别>       idle|below|normal|above|high\n")
	eprintf("  --io-prio <级别>    verylow|low|normal|high —— 让路给其他程序, 不挂起进程\n")
	eprintf("  --timeout <时长>    超时后终止整棵树并返回 124, 如 90s / 10m / 1h(纯数字=秒)\n")
	eprintf("  --no-kill-on-close  limit 被杀时不让子进程陪葬(默认陪葬)\n")
	eprintf("  --no-io-app         Windows: --io 只留内核那层(直写精确), 不要应用级占空比那层\n")
	usagePlatform(me)
	eprintf("\n示例:\n")
	usageExamples(me)
}

// ---------- main ----------

func main() {
	// shim 重入: 只做 exec 前的 rlimit/nice/亲和性设置, 然后 exec 真正的命令。
	if len(os.Args) > 1 && os.Args[1] == shimMarker {
		os.Exit(shimExec(os.Args[2:]))
	}
	os.Exit(run())
}

func run() int {
	args := os.Args[1:]
	var L limits
	L.killOnClose = true

	i := 0
optLoop:
	for i < len(args) {
		a := args[i]
		switch {
		case a == "--":
			i++
			break optLoop
		case a == "--cpu" && i+1 < len(args):
			v, ok := parseCPU(args[i+1])
			if !ok {
				eprintf("[limit] --cpu 值无效: %s\n", args[i+1])
				return 2
			}
			L.cpuRate, L.haveCPU = v, true
			i += 2
		case a == "--mem" && i+1 < len(args):
			v, ok := parseSize(args[i+1])
			if !ok {
				eprintf("[limit] --mem 值无效: %s\n", args[i+1])
				return 2
			}
			L.mem = v
			i += 2
		case a == "--mem-total" && i+1 < len(args):
			v, ok := parseSize(args[i+1])
			if !ok {
				eprintf("[limit] --mem-total 值无效: %s\n", args[i+1])
				return 2
			}
			L.memTotal = v
			i += 2
		case a == "--io" && i+1 < len(args):
			v, err := strconv.ParseFloat(args[i+1], 64)
			if err != nil || v <= 0 {
				eprintf("[limit] --io 值无效: %s\n", args[i+1])
				return 2
			}
			L.ioMBps = v
			// 后面可以跟一串设备名: Linux 用来点名要限的块设备, Windows 用来点名要主动刷盘的卷。
			// 不是设备名的 token 不会被吃掉(命令名一般不是单个字母/块设备名)。
			if drives, n := parseDriveList(args[i+2:]); n > 0 {
				L.ioDrives = append(L.ioDrives, drives...)
				i += n
			}
			i += 2
		case a == "--iops" && i+1 < len(args):
			v, err := strconv.ParseFloat(args[i+1], 64)
			if err != nil || v <= 0 {
				eprintf("[limit] --iops 值无效: %s\n", args[i+1])
				return 2
			}
			L.ioIops = v
			// 可选: 跟一串盘符, 只盯这些盘; 不写就盯所有固定卷
			if drives, n := parseDriveList(args[i+2:]); n > 0 {
				L.iopsDrives = append(L.iopsDrives, drives...)
				i += n
			}
			i += 2
		case a == "--procs" && i+1 < len(args):
			v, err := strconv.Atoi(args[i+1])
			if err != nil || v < 1 {
				eprintf("[limit] --procs 值无效: %s\n", args[i+1])
				return 2
			}
			L.procs = uint32(v)
			i += 2
		case a == "--affinity" && i+1 < len(args):
			v, ok := parseAffinity(args[i+1])
			if !ok {
				eprintf("[limit] --affinity 值无效: %s\n", args[i+1])
				return 2
			}
			L.affinity, L.haveAff = v, true
			i += 2
		case a == "--prio" && i+1 < len(args):
			p := strings.ToLower(args[i+1])
			switch p {
			case "idle", "below", "normal", "above", "high":
				L.prio = p
			default:
				eprintf("[limit] --prio 值无效: %s\n", args[i+1])
				return 2
			}
			L.havePrio = true
			i += 2
		case a == "--timeout" && i+1 < len(args):
			v, ok := parseDuration(args[i+1])
			if !ok {
				eprintf("[limit] --timeout 值无效: %s (示例: 90s / 10m / 1h / 3600)\n", args[i+1])
				return 2
			}
			L.timeout, L.haveTmout = v, true
			i += 2
		case a == "--io-prio" && i+1 < len(args):
			p := strings.ToLower(args[i+1])
			switch p {
			case "verylow", "low", "normal", "high":
				L.ioPrio, L.haveIoPrio = p, true
			default:
				eprintf("[limit] --io-prio 值无效: %s (verylow|low|normal|high)\n", args[i+1])
				return 2
			}
			i += 2
		case a == "--no-kill-on-close":
			L.killOnClose = false
			i++
		case a == "--no-io-app":
			L.noIoApp = true
			i++
		case a == "--best-effort":
			L.bestEffort = true
			i++
		case a == "-h" || a == "--help":
			usage(os.Args[0])
			return 0
		default:
			break optLoop // 第一个非选项: 命令开始
		}
	}
	if i >= len(args) {
		usage(os.Args[0])
		return 2
	}
	return runPlatform(&L, args[i:])
}
