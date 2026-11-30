// mkdata —— 生成"可压缩但解压吃 CPU"的源文件, 供 lzma-2g.7z 固件用。
//
// 为什么不能直接用 fsutil createnew: 全零文件 LZMA 压成几百 KB, 解压时 CPU 几乎不干活,
// 测不出"限速不稳定"。
//
// 也不能用"4KB 种子重复 16 次"那种块: 块内完全重复会被 LZMA 编成超长匹配, 解码几乎不花
// CPU(实测 256MB 只要 544ms, 等于 470MB/s, 根本不是 CPU 瓶颈)。
//
// 这里用"4 bit 字母表 + 随机排列": 每个字节只有 16 种取值, 压缩比约 2:1, 但解压时全是
// 字面量/短匹配, LZMA 得逐字节解码 —— 这才是真实的 CPU 密集解压。
//
// 用法: mkdata.exe <输出路径> <总字节数> [alphabet=16]
package main

import (
	"bufio"
	"math/rand"
	"os"
	"strconv"
)

func main() {
	if len(os.Args) < 3 {
		os.Stderr.WriteString("用法: mkdata.exe <输出路径> <总字节数> [字母表大小]\n")
		os.Exit(2)
	}
	total, err := strconv.ParseInt(os.Args[2], 10, 64)
	if err != nil || total <= 0 {
		os.Stderr.WriteString("总字节数不合法\n")
		os.Exit(2)
	}
	alpha := 16
	if len(os.Args) > 3 {
		if v, err := strconv.Atoi(os.Args[3]); err == nil && v >= 2 && v <= 255 {
			alpha = v
		}
	}
	f, err := os.Create(os.Args[1])
	if err != nil {
		os.Stderr.WriteString("建文件失败: " + err.Error() + "\n")
		os.Exit(2)
	}
	defer f.Close()

	rng := rand.New(rand.NewSource(20261130))
	w := bufio.NewWriterSize(f, 1<<20)
	const chunk = 1 << 20
	buf := make([]byte, chunk)
	var written int64
	for written < total {
		for i := range buf {
			buf[i] = byte(rng.Intn(alpha))
		}
		n := int64(chunk)
		if written+n > total {
			n = total - written
		}
		if _, err := w.Write(buf[:n]); err != nil {
			os.Stderr.WriteString("写失败: " + err.Error() + "\n")
			os.Exit(2)
		}
		written += n
	}
	if err := w.Flush(); err != nil {
		os.Stderr.WriteString("flush 失败: " + err.Error() + "\n")
		os.Exit(2)
	}
}
