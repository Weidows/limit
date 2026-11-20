// cgroup_linux_test.go — cgroup 文件解析单测(不需要真 cgroup, 用临时目录冒充)
//
// 注意: 写/建 cgroup 的行为只能在真机上验(root + cgroup v2), 这里只测纯解析。

//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCountCPUs(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"0-15", 16},
		{"0", 1},
		{"0,2-5", 5},
		{"0-3,8,10-11", 7},
		{"", 0},
		{"9-1", 0},   // 反向区间不算
		{"x,y", 0},   // 垃圾输入不 panic
		{"0-1\n", 2}, // 文件末尾换行
	}
	for _, c := range cases {
		if got := countCPUs(c.in); got != c.want {
			t.Errorf("countCPUs(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// fakeCgroup 造一个只有文本文件的假 cgroup 目录。
func fakeCgroup(t *testing.T, files map[string]string) *cgroup {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return &cgroup{dir: dir, back: dir}
}

func TestCgroupCPUStat(t *testing.T) {
	cg := fakeCgroup(t, map[string]string{"cpu.stat": `usage_usec 1234567
user_usec 1000000
system_usec 234567
nr_periods 40
nr_throttled 30
throttled_usec 3000000
`})
	st, ok := cg.cpuStat()
	if !ok {
		t.Fatal("cpuStat 应该成功")
	}
	if st.usageSec != 1.234567 {
		t.Errorf("usageSec = %v, want 1.234567", st.usageSec)
	}
	if st.periods != 40 || st.throttled != 30 {
		t.Errorf("periods/throttled = %d/%d, want 40/30", st.periods, st.throttled)
	}
	if st.throttledSec != 3 {
		t.Errorf("throttledSec = %v, want 3", st.throttledSec)
	}
}

func TestCgroupIoStat(t *testing.T) {
	cg := fakeCgroup(t, map[string]string{"io.stat": `259:0 rbytes=100 wbytes=200 rios=3 wios=4 dbytes=0 dios=0
8:0 rbytes=1 wbytes=2 rios=5 wios=6
`})
	st := cg.ioStat()
	if len(st) != 2 {
		t.Fatalf("ioStat 应为 2 台设备, 得到 %d", len(st))
	}
	r := st["259:0"]
	if r == nil || r.rbytes != 100 || r.wbytes != 200 || r.rios != 3 || r.wios != 4 {
		t.Errorf("259:0 解析错: %+v", r)
	}
	if got := st["8:0"]; got == nil || got.rios != 5 || got.wios != 6 {
		t.Errorf("8:0 解析错: %+v", got)
	}
}

func TestCgroupMemPeakAndOOM(t *testing.T) {
	cg := fakeCgroup(t, map[string]string{
		"memory.peak":   "268435456\n",
		"memory.events": "low 0\nhigh 0\nmax 12\noom 2\noom_kill 2\n",
	})
	if v, ok := cg.memPeak(); !ok || v != 268435456 {
		t.Errorf("memPeak = (%d,%v), want (268435456,true)", v, ok)
	}
	if n := cg.oomKills(); n != 2 {
		t.Errorf("oomKills = %d, want 2", n)
	}
	// 文件不存在时不能瞎报
	empty := fakeCgroup(t, map[string]string{})
	if _, ok := empty.memPeak(); ok {
		t.Error("没有 memory.peak 时不该返回 ok")
	}
	if n := empty.oomKills(); n != 0 {
		t.Errorf("没有 memory.events 时 oomKills 应为 0, 得到 %d", n)
	}
}

func TestCgroupProcs(t *testing.T) {
	cg := fakeCgroup(t, map[string]string{"cgroup.procs": "101\n102\n"})
	p := cg.procs()
	if len(p) != 2 || p[0] != 101 || p[1] != 102 {
		t.Errorf("procs = %v, want [101 102]", p)
	}
}
