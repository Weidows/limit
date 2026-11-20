// shim_linux.go — shim 的 Linux 侧实现: 内存 rlimit + CPU 亲和性

//go:build linux

package main

import (
	"syscall"
	"unsafe"
)

// applyMemLimit: --mem 落到 RLIMIT_DATA。
// Linux 没有「commit 限额」的 per-process 接口, RLIMIT_DATA(≥4.7)限的是 brk + 私有匿名映射,
// 也就是 glibc/Go 真正用来放堆的那部分, 最接近 Windows 的 commit 口径(不含文件映射与共享内存)。
func applyMemLimit(bytes uintptr) error {
	rl := syscall.Rlimit{Cur: uint64(bytes), Max: uint64(bytes)}
	return syscall.Setrlimit(syscall.RLIMIT_DATA, &rl)
}

// applyAffinity: 把掩码写进当前线程的 CPU 亲和性。必须在 LockOSThread 的线程上调用,
// exec() 之后新程序继承该线程的掩码, 子孙进程全部继承。
func applyAffinity(mask uintptr) error {
	const size = 128 // cpu_set_t 上限 1024 位
	var set [size]byte
	for b := 0; b < 63; b++ {
		if mask&(uintptr(1)<<uint(b)) != 0 {
			set[b/8] |= 1 << uint(b%8)
		}
	}
	// sched_setaffinity(0, sizeof(set), &set) — 只对调用线程生效
	if _, _, errno := syscall.RawSyscall(syscall.SYS_SCHED_SETAFFINITY, 0,
		uintptr(size), uintptr(unsafe.Pointer(&set[0]))); errno != 0 {
		return errno
	}
	return nil
}
