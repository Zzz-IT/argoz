//go:build !linux

package sys

import "syscall"

// pidAlive 在非 Linux 平台不做进程探测（兜底能力仅 Linux 生效）。
func pidAlive(int) bool { return false }

func detachedProcAttr() *syscall.SysProcAttr { return nil }
