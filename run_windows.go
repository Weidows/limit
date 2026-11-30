// run_windows.go — Windows 平台胶水(后端实现在 jobs_windows.go)

//go:build windows

package main

import (
	"strings"
)

const backendDesc = "Windows Job Object(整棵进程树生效)"

// Windows 的 --io/--iops 都是整 Job 口径, 不支持按设备指定
const ioAcceptsDevices = false

func runPlatform(L *limits, cmdArgs []string) int { return runWindows(L, cmdArgs) }

// platformDriveToken: Windows 认盘符 D: / D(单字母) / all, 返回小写字母。
func platformDriveToken(tok string) (string, bool) {
	t := strings.TrimSpace(tok)
	if strings.EqualFold(t, "all") {
		return "all", true
	}
	d := strings.TrimSuffix(t, ":")
	if len(d) != 1 || !((d[0] >= 'a' && d[0] <= 'z') || (d[0] >= 'A' && d[0] <= 'Z')) {
		return "", false
	}
	return strings.ToLower(d), true
}

func usagePlatform(me string) {
	eprintf("\nWindows 后端说明:\n")
	eprintf("  --mem/--mem-total 是 commit 口径硬顶(撞顶时分配失败, 错误码 1455)\n")
	eprintf("  --io 三层: 内核级(直写精确) + 应用级(缓冲写, 占空比挂起) + 主动刷盘(卷 FlushFileBuffers)\n")
	eprintf("       主动刷盘要管理员(打开卷句柄); 没有就退化为前两层, 磁盘仍会被缓存刷写冲一下\n")
	eprintf("       可跟盘符只刷指定卷: --io 66 E:  (不给 = 所有固定卷)\n")
	eprintf("  --iops 不给盘符 = 所有固定卷; 也可 --iops 200 D: E: 只盯这两盘\n")
	eprintf("       计数器是整盘口径(同盘其他程序也计入); 任一被盯的盘超目标就冻结整棵树\n")
	eprintf("       靠占空比挂起/恢复实现, 极小概率让目标卡在内核等待(实测出现过);\n")
	eprintf("       大块顺序 IO 会触发自动停用; 只想让路用 --io-prio verylow(不挂起)\n")
	eprintf("  --best-effort       仅非 Windows 平台使用; Windows 上所有选项都原生支持\n")
}

func usageExamples(me string) {
	eprintf("  %s --cpu 25%% --mem 2G -- 7z x big.7z -oD:\\out\n", me)
	eprintf("  %s --io 50 -- robocopy S:\\ D:\\ /E /J\n", me)
	eprintf("  %s --iops 200 D: E: -- robocopy S:\\ D:\\backup /E   (任一盘超 200 事务/s 就压)\n", me)
	eprintf("  %s --timeout 2h -- robocopy S:\\ D:\\backup /E /J    (2 小时后强制收工)\n", me)
	eprintf("  %s --io-prio verylow -- robocopy S:\\ D:\\backup /E /J (后台慢慢拷, 不抢前台 IO)\n", me)
}

// shimExec: Windows 不用 shim(限制全部由 Job Object 施加), 走到这里说明参数被伪造了。
func shimExec(args []string) int {
	eprintf("[limit] 内部错误: Windows 后端不使用 shim 模式\n")
	return 1
}
