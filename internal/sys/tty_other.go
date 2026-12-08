//go:build !linux

package sys

import "os"

// isTerminal 在非 Linux 平台退化为字符设备判断（无法用 STDIO ioctl 探测）。
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
