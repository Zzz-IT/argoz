//go:build linux

package sys

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// pidAlive 判断 pid 是否仍是一个活进程（僵尸/已退出都算死亡）。
func pidAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && err != syscall.EPERM {
		return false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(raw)
	if i := strings.LastIndexByte(s, ')'); i > 0 && i+2 < len(s) {
		switch s[i+2] {
		case 'Z', 'X':
			return false
		}
	}
	return true
}

// detachedProcAttr 让 supervisor 脱离当前会话与终端，父进程退出后继续运行。
func detachedProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
