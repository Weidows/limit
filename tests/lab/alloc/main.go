// alloc —— 内存分配负载: alloc <MB>
//
// 验收用: 按 1MB 一块逐块分配并写满(必须真的碰到页面, 否则只是虚拟地址),
// 撞到内存顶时分配失败并非零退出, 供 `--mem` / `--mem-total` 场景核对。
// 原来用 C 写(tests/alloc.c), 现在改成 Go —— 跑验收不该额外要求装 gcc。
package main

import (
	"fmt"
	"os"
	"strconv"
	"time"
)

const chunk = 1 << 20

func main() {
	mb := 512
	if len(os.Args) > 1 {
		if v, err := strconv.Atoi(os.Args[1]); err == nil && v > 0 {
			mb = v
		}
	}

	var blocks [][]byte
	for i := 0; i < mb; i++ {
		b := make([]byte, chunk)
		// 写一遍把页提交上去: Windows 上 commit 才算数, 只申请不碰页面测不出顶。
		for j := 0; j < len(b); j += 4096 {
			b[j] = byte(i)
		}
		blocks = append(blocks, b)

		if i%64 == 63 {
			fmt.Printf("ALLOC_OK %d MB\n", i+1)
			time.Sleep(10 * time.Millisecond)
		}
	}

	fmt.Printf("ALLOC_DONE %d MB (未撞顶)\n", mb)
	os.Exit(0)
}
