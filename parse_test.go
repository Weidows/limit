// parse_test.go — 平台无关的解析器单测(任何平台都可跑)

package main

import (
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want uintptr
		ok   bool
	}{
		{"512M", 512 * 1024 * 1024, true},
		{"4G", 4 * 1024 * 1024 * 1024, true},
		{"1024K", 1024 * 1024, true},
		{"1048576", 1048576, true},
		{"2MB", 2 * 1024 * 1024, true},
		{"1.5G", uintptr(1.5 * 1024 * 1024 * 1024), true},
		{"0M", 0, false},
		{"-5M", 0, false},
		{"abc", 0, false},
		{"12X", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		got, ok := parseSize(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("parseSize(%q) = (%d, %v), want (%d, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}
func TestParseCPU(t *testing.T) {
	cases := []struct {
		in   string
		want uint32
		ok   bool
	}{
		{"25%", 2500, true},
		{"25", 2500, true},
		{"2.5%", 250, true},
		{"100%", 10000, true},
		{"0.005%", 1, true},  // 0.5 四舍五入到 1(=0.01% API 下限), 与 C 版 (DWORD)(x+0.5) 一致
		{"0.001%", 0, false}, // 0.1 舍入后为 0, 低于下限
		{"150%", 0, false},
		{"abc", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		got, ok := parseCPU(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("parseCPU(%q) = (%d, %v), want (%d, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}
func TestParseAffinity(t *testing.T) {
	cases := []struct {
		in   string
		want uintptr
		ok   bool
	}{
		{"0x0F", 0x0F, true},
		{"0x1", 1, true},
		{"0", 1, true},
		{"0,2-5", 1 | 4 | 8 | 16 | 32, true},
		{"1", 2, true},
		{"7", 128, true},
		{"0x0", 0, false},
		{"abc", 0, false},
		{"", 0, false},
		{"5-2", 1 << 5, true}, // 反向区间按单核处理
	}
	for _, c := range cases {
		got, ok := parseAffinity(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("parseAffinity(%q) = (%#x, %v), want (%#x, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}
func TestParseDuration(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"90s", 90 * time.Second, true},
		{"10m", 10 * time.Minute, true},
		{"1h", time.Hour, true},
		{"1h30m", 90 * time.Minute, true},
		{"500ms", 500 * time.Millisecond, true},
		{"3600", time.Hour, true}, // 纯数字 = 秒
		{"0.5", 500 * time.Millisecond, true},
		{"0", 0, false},
		{"-5s", 0, false},
		{"abc", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		got, ok := parseDuration(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("parseDuration(%q) = (%v, %v), want (%v, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}
func TestQuoteArg(t *testing.T) {
	cases := []struct{ in, want string }{
		{"simple.exe", "simple.exe"},
		{`C:\Program Files\7-Zip\7z.exe`, `"C:\Program Files\7-Zip\7z.exe"`},
		{`a"b`, `"a\"b"`},
		{"", ""},
	}
	for _, c := range cases {
		if got := quoteArg(c.in); got != c.want {
			t.Errorf("quoteArg(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
