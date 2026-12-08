//go:build linux

package core

import "syscall"

// ChildDeathAttr 让子进程在父进程退出时收到信号，避免父进程被 kill -9 后留下孤儿。
// 仅 Linux 支持 Pdeathsig；其他平台返回 nil。
//
// 注意：Pdeathsig 实际是在「fork 出子进程的那个 OS 线程」退出时投递的，Go 运行时
// 回收 M 会提前触发，导致误杀仍然健康的子进程。调用方必须在创建子进程的 goroutine
// 上 runtime.LockOSThread 并一直持有到子进程退出（见 Tunnel.runOnce、runSupervisor）。
func ChildDeathAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
