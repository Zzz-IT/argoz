//go:build linux

package sys

import (
	"os"
	"syscall"
	"unsafe"
)

// isTerminal 用 TCGETS ioctl 判断 fd 是否为终端。
// 只看 ModeCharDevice 不够：/dev/null 也是字符设备，会把非交互环境误判成 tty。
func isTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	return errno == 0
}
