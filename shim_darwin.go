// shim_darwin.go — shim 的 macOS 侧实现

//go:build darwin

package main

import (
	"errors"
	"syscall"
)

// applyMemLimit: --mem 落到 RLIMIT_DATA。
// macOS 没有 commit 口径的 per-process 硬顶; RLIMIT_DATA 只对部分分配路径生效,
// 是「近似」而非硬保证 —— 这一点在 README「平台与语义」里写明, 不假装它等价 Windows。
func applyMemLimit(bytes uintptr) error {
	rl := syscall.Rlimit{Cur: uint64(bytes), Max: uint64(bytes)}
	return syscall.Setrlimit(syscall.RLIMIT_DATA, &rl)
}

// applyAffinity: macOS 不支持把进程绑定到指定 CPU(nice/affinity tag 是另一套语义)。
func applyAffinity(mask uintptr) error {
	return errors.New("macOS 不支持 CPU 亲和性绑定(--affinity)")
}
