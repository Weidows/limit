// jobs_test.go — Win32 结构体布局断言 + Windows 盘符解析

//go:build windows

// 布局期望值来自 legacy/layout.c (gcc x86_64-w64-mingw32 在 Win11 x64 上的实测),
// 改 jobs_windows.go 的结构体前先重跑 layout.exe 核对, 不要凭记忆改字段。
package main

import (
	"testing"
	"unsafe"
)

func TestStructLayouts(t *testing.T) {
	sizes := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"jobObjectBasicLimitInformation", unsafe.Sizeof(jobObjectBasicLimitInformation{}), 64},
		{"ioCounters", unsafe.Sizeof(ioCounters{}), 48},
		{"jobObjectExtendedLimitInformation", unsafe.Sizeof(jobObjectExtendedLimitInformation{}), 144},
		{"jobObjectCpuRateControlInformation", unsafe.Sizeof(jobObjectCpuRateControlInformation{}), 8},
		{"jobObjectBasicAccountingInformation", unsafe.Sizeof(jobObjectBasicAccountingInformation{}), 48},
		{"ioRateControlInformation", unsafe.Sizeof(ioRateControlInformation{}), 40},
		{"startupInfo", unsafe.Sizeof(startupInfo{}), 104},
		{"processInformation", unsafe.Sizeof(processInformation{}), 24},
	}
	for _, c := range sizes {
		if c.got != c.want {
			t.Errorf("sizeof(%s) = %d, want %d", c.name, c.got, c.want)
		}
	}

	var b jobObjectBasicLimitInformation
	var e jobObjectExtendedLimitInformation
	var c jobObjectCpuRateControlInformation
	var a jobObjectBasicAccountingInformation
	offs := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"basic.LimitFlags", unsafe.Offsetof(b.LimitFlags), 16},
		{"basic.MinimumWorkingSetSize", unsafe.Offsetof(b.MinimumWorkingSetSize), 24},
		{"basic.MaximumWorkingSetSize", unsafe.Offsetof(b.MaximumWorkingSetSize), 32},
		{"basic.ActiveProcessLimit", unsafe.Offsetof(b.ActiveProcessLimit), 40},
		{"basic.Affinity", unsafe.Offsetof(b.Affinity), 48},
		{"basic.PriorityClass", unsafe.Offsetof(b.PriorityClass), 56},
		{"basic.SchedulingClass", unsafe.Offsetof(b.SchedulingClass), 60},
		{"extended.BasicLimitInformation", unsafe.Offsetof(e.BasicLimitInformation), 0},
		{"extended.IoInfo", unsafe.Offsetof(e.IoInfo), 64},
		{"extended.ProcessMemoryLimit", unsafe.Offsetof(e.ProcessMemoryLimit), 112},
		{"extended.JobMemoryLimit", unsafe.Offsetof(e.JobMemoryLimit), 120},
		{"extended.PeakProcessMemoryUsed", unsafe.Offsetof(e.PeakProcessMemoryUsed), 128},
		{"extended.PeakJobMemoryUsed", unsafe.Offsetof(e.PeakJobMemoryUsed), 136},
		{"cpu.ControlFlags", unsafe.Offsetof(c.ControlFlags), 0},
		{"cpu.CpuRate", unsafe.Offsetof(c.CpuRate), 4},
		{"acc.TotalUserTime", unsafe.Offsetof(a.TotalUserTime), 0},
		{"acc.TotalPageFaultCount", unsafe.Offsetof(a.TotalPageFaultCount), 32},
	}
	for _, o := range offs {
		if o.got != o.want {
			t.Errorf("offsetof(%s) = %d, want %d", o.name, o.got, o.want)
		}
	}
}

func TestParseDriveList(t *testing.T) {
	cases := []struct {
		args []string
		want []string
		n    int
	}{
		{[]string{"D:"}, []string{"d"}, 1},
		{[]string{"D:", "E:"}, []string{"d", "e"}, 2},
		{[]string{"c", "f:"}, []string{"c", "f"}, 2},
		{[]string{"all"}, []string{"all"}, 1},
		{[]string{"ALL", "D:"}, []string{"all", "d"}, 2},
		{[]string{"D:", "--", "robocopy"}, []string{"d"}, 1}, // 遇到 -- 停
		{[]string{"D:", "x"}, []string{"d", "x"}, 2},         // 单字母也算盘符(命令名一般不会只有一个字母)
		{[]string{"robocopy"}, nil, 0},                       // 根本不是盘符
		{[]string{""}, nil, 0},
	}
	for _, c := range cases {
		got, n := parseDriveList(c.args)
		if n != c.n || len(got) != len(c.want) {
			t.Errorf("parseDriveList(%q) = (%q, %d), want (%q, %d)", c.args, got, n, c.want, c.n)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("parseDriveList(%q)[%d] = %q, want %q", c.args, i, got[i], c.want[i])
			}
		}
	}
}
