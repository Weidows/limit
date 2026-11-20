// pscpu_other.go — 用 ps 采样进程组 CPU 时间(macOS 没有 cgroup, 只能这样统计/限速)
//
// 这里只放纯解析逻辑, 平台无关, 便于单测。

//go:build !windows

package main

import (
	"os/exec"
	"strconv"
	"strings"
)

// parseCPUTime 解析 ps 的 cputime 字段:
//
//	"0:00.35"  "1:23.45"  "12:34:56"  "2-03:04:05.67"  "123"
//
// 从右往左按 60 进位, 小数部分只出现在最后一节。
func parseCPUTime(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	days := 0.0
	if i := strings.IndexByte(s, '-'); i > 0 {
		d, err := strconv.ParseFloat(s[:i], 64)
		if err != nil {
			return 0, false
		}
		days = d
		s = s[i+1:]
	}
	parts := strings.Split(s, ":")
	sec, mult := 0.0, 1.0
	for i := len(parts) - 1; i >= 0; i-- {
		v, err := strconv.ParseFloat(strings.TrimSpace(parts[i]), 64)
		if err != nil {
			return 0, false
		}
		sec += v * mult
		mult *= 60
	}
	return days*86400 + sec, true
}

// sumGroupCPUTime 把 ps 输出里属于 pgid 的进程的 CPU 秒数加总。
func sumGroupCPUTime(psOut string, pgid int) (float64, bool) {
	total, found := 0.0, false
	for _, line := range strings.Split(psOut, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		g, err := strconv.Atoi(f[0])
		if err != nil || g != pgid {
			continue
		}
		if v, ok := parseCPUTime(f[len(f)-1]); ok {
			total += v
			found = true
		}
	}
	return total, found
}

// groupCPUSeconds 采样一次进程组的累计 CPU 秒数(`ps -A -o pgid=,time=`)。
// 精度取决于 ps 的 cputime 分辨率(通常 10ms 级)。
func groupCPUSeconds(pgid int) (float64, bool) {
	out, err := exec.Command("ps", "-A", "-o", "pgid=,time=").Output()
	if err != nil {
		return 0, false
	}
	return sumGroupCPUTime(string(out), pgid)
}
