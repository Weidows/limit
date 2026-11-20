// shim_other.go — 子进程「exec 前」设置(非 Windows)
//
// Go 的 os/exec 没有 pre-exec 钩子, 而 rlimit / nice / CPU 亲和性只能在 exec 前施加
// (exec 后设 rlimit 对已分配的内存无效)。所以父进程把本程序自己再拉起来一次:
//
//	limit --mem 512M -- cmd        (父)
//	  └─ limit __limit_shim__ --mem 512M -- cmd   (shim: 设 rlimit/nice/亲和性)
//	       └─ syscall.Exec("cmd")                 (pid 不变, 限制随 exec 保留)
//
// shim 与目标同 pid, 所以父进程按 pid/进程组/cgroup 做的超时与杀树都照旧生效。

//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
)

type shimConf struct {
	mem      uintptr
	niceV    int
	haveNice bool
	affinity uintptr
	haveAff  bool
}

// niceValue: --prio → nice 值(与 Windows 的优先级级别对应)。
func niceValue(p string) int {
	switch p {
	case "idle":
		return 19
	case "below":
		return 10
	case "normal":
		return 0
	case "above":
		return -5
	default:
		return -10
	}
}

// exitCode 把 cmd.Wait() 的错误换算成进程退出码(被信号杀掉时按 128+信号)。
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		eprintf("[limit] 等待子进程失败: %v\n", err)
		return 1
	}
	if code := ee.ExitCode(); code >= 0 {
		return code
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return 1
}

// shimExec 在 shim 进程里跑: 施加 exec 前设置, 然后 exec 目标。
// 失败一律硬报错(不带着缺失的限制继续跑, 那等于静默放行)。
func shimExec(args []string) int {
	runtime.LockOSThread()
	var c shimConf
	cmdArgs := args

loop:
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			cmdArgs = args[i+1:]
			break loop
		case a == "--mem" && i+1 < len(args):
			v, ok := parseSize(args[i+1])
			if !ok {
				eprintf("[limit] shim: --mem 值无效\n")
				return 2
			}
			c.mem = v
			i++
		case a == "--nice" && i+1 < len(args):
			v, err := strconv.Atoi(args[i+1])
			if err != nil {
				eprintf("[limit] shim: --nice 值无效\n")
				return 2
			}
			c.niceV, c.haveNice = v, true
			i++
		case a == "--affinity" && i+1 < len(args):
			v, ok := parseAffinity(args[i+1])
			if !ok {
				eprintf("[limit] shim: --affinity 值无效\n")
				return 2
			}
			c.affinity, c.haveAff = v, true
			i++
		default:
			cmdArgs = args[i:]
			break loop
		}
	}
	if len(cmdArgs) == 0 {
		eprintf("[limit] shim: 缺少要执行的命令\n")
		return 2
	}

	if c.mem != 0 {
		if err := applyMemLimit(c.mem); err != nil {
			eprintf("[limit] shim: 设置内存 rlimit 失败: %v\n", err)
			return 1
		}
	}
	if c.haveAff {
		if err := applyAffinity(c.affinity); err != nil {
			eprintf("[limit] shim: 设置 CPU 亲和性失败: %v\n", err)
			return 1
		}
	}
	if c.haveNice {
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, 0, c.niceV); err != nil {
			// nice 是需要特权的软限制: 拿不到就提示后继续(与 Windows SetPriorityClass 一致)
			eprintf("[limit] 提示: 设置 nice=%d 失败(负值需要 CAP_SYS_NICE/root): %v\n", c.niceV, err)
		}
	}

	path, err := exec.LookPath(cmdArgs[0])
	if err != nil {
		eprintf("[limit] 找不到命令: %s (%v)\n", cmdArgs[0], err)
		return 127
	}
	if err := syscall.Exec(path, cmdArgs, os.Environ()); err != nil {
		eprintf("[limit] exec %s 失败: %v\n", path, err)
		return 126
	}
	return 0 // 走不到
}
