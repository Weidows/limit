// pscpu_other_test.go — ps cputime 解析单测(macOS 的 --cpu 限速依赖它)

//go:build !windows

package main

import "testing"

func TestParseCPUTime(t *testing.T) {
	cases := []struct {
		in   string
		want float64
		ok   bool
	}{
		{"0:00.35", 0.35, true},
		{"0:01", 1, true},
		{"1:23.45", 83.45, true},
		{"12:34:56", 12*3600 + 34*60 + 56, true},
		{"2-03:04:05.67", 2*86400 + 3*3600 + 4*60 + 5.67, true},
		{"123", 123, true},
		{"  0:02.50  ", 2.5, true},
		{"", 0, false},
		{"abc", 0, false},
		{"1:x", 0, false},
	}
	for _, c := range cases {
		got, ok := parseCPUTime(c.in)
		if ok != c.ok {
			t.Errorf("parseCPUTime(%q) ok = %v, want %v", c.in, ok, c.ok)
			continue
		}
		if ok && (got < c.want-0.001 || got > c.want+0.001) {
			t.Errorf("parseCPUTime(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestSumGroupCPUTime(t *testing.T) {
	// ps -A -o pgid=,time= 的真实样子(首列进程组, 末列 cputime)
	out := `    1  10:00.00
  400  0:01.50
  400  0:02.50
  500  9:00.00
`
	got, ok := sumGroupCPUTime(out, 400)
	if !ok {
		t.Fatal("应该找到 pgid=400 的进程")
	}
	if got < 3.999 || got > 4.001 {
		t.Errorf("sumGroupCPUTime = %v, want 4.00", got)
	}
	if _, ok := sumGroupCPUTime(out, 999); ok {
		t.Error("不存在的 pgid 应返回 ok=false")
	}
}
