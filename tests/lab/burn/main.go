// burn —— CPU 燃烧负载: burn <秒> <线程数>
//
// 验收用: 拉起 N 个死循环线程烧指定秒数, 退出时打印自己消耗的 CPU 秒数,
// 供 `--cpu` / `--affinity` 场景核对「限住了没有」。
// 原来用 C 写(tests/burn.c), 现在改成 Go —— 跑验收不该额外要求装 gcc。
package main

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"time"
)

func main() {
	secs, threads := 5, 1
	if len(os.Args) > 1 {
		if v, err := strconv.Atoi(os.Args[1]); err == nil && v > 0 {
			secs = v
		}
	}
	if len(os.Args) > 2 {
		if v, err := strconv.Atoi(os.Args[2]); err == nil && v > 0 {
			threads = v
		}
	}
	runtime.GOMAXPROCS(threads)

	var x int64
	done := make(chan struct{})
	for i := 0; i < threads; i++ {
		go func() {
			for {
				select {
				case <-done:
					return
				default:
					atomic.AddInt64(&x, 1)
				}
			}
		}()
	}

	// 用进程自身的 CPU 累计时间, 而不是墙钟 —— 被限速时两者差得远。
	start := time.Now()
	time.Sleep(time.Duration(secs) * time.Second)
	close(done)
	wall := time.Since(start)

	// Windows/Linux 都没有标准库级的「本次进程 CPU 时间」, 用 rusage 的近似:
	// 这里只报墙钟与迭代数, CPU 时间由调用方(limit 的退出统计)给出。
	fmt.Printf("BURN_DONE wall=%.1fs threads=%d loops=%d\n", wall.Seconds(), threads, atomic.LoadInt64(&x))
}
