package sys

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// 无 init（没有 systemd / OpenRC）环境下的自守护兜底：
// 把 `argoz supervise --ensure` 挂到 cron（@reboot + 每分钟）或 /etc/rc.local 上，
// ensure 本身幂等：supervisor 锁还在就立即退出，否则脱离终端拉起 `-supervise`。
//
// 兜底只负责「有人把 supervisor 拉起来」；daemon 由 supervisor 看护，
// 隧道重试由 daemon 内部退避负责，三者互不依赖。

const (
	cronTag = "argoz-supervise-ensure"
	rcTag   = cronTag
)

var (
	// 便于测试替换。
	lookPathFn        = exec.LookPath
	crontabReadFn     = crontabRead
	crontabWriteFn    = crontabWrite
	pidAliveFn        = pidAlive
	supervisorCommand = newSupervisorCommand
)

func ensureCommand(bin, dir string) string {
	return shellArg(bin) + " -dir " + shellArg(dir) + " supervise --ensure"
}

// cronLines 生成带唯一标记的两条 cron 记录，删除时按标记过滤，避免破坏用户其它条目。
func cronLines(bin, dir string) []string {
	cmd := ensureCommand(bin, dir)
	return []string{
		"@reboot " + cmd + " >/dev/null 2>&1  # " + cronTag,
		"* * * * * " + cmd + " >/dev/null 2>&1  # " + cronTag,
	}
}

// mergeCron 去掉旧的兜底行后追加新行；多次调用结果一致（幂等）。
func mergeCron(existing string, lines []string) string {
	var kept []string
	for _, l := range strings.Split(existing, "\n") {
		if strings.Contains(l, cronTag) {
			continue
		}
		kept = append(kept, l)
	}
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}
	out := strings.Join(kept, "\n")
	if out != "" {
		out += "\n"
	}
	return out + strings.Join(lines, "\n") + "\n"
}

func rcLine(bin, dir string) string {
	return ensureCommand(bin, dir) + " >/dev/null 2>&1  # " + rcTag
}

// mergeRCLocal 去掉旧的兜底行，并把新行插到最后的 exit 0 之前（没有则追加）。
func mergeRCLocal(existing, line string) string {
	var kept []string
	for _, l := range strings.Split(existing, "\n") {
		if strings.Contains(l, rcTag) {
			continue
		}
		kept = append(kept, l)
	}
	insertAt := -1
	for i, l := range kept {
		if strings.TrimSpace(l) == "exit 0" {
			insertAt = i
		}
	}
	if insertAt >= 0 {
		out := append([]string{}, kept[:insertAt]...)
		out = append(out, line)
		out = append(out, kept[insertAt:]...)
		return strings.Join(out, "\n")
	}
	out := strings.Join(kept, "\n")
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out + line + "\n"
}

func crontabRead() (string, error) {
	out, err := exec.Command("crontab", "-l").Output()
	return string(out), err
}

func crontabWrite(data string) error {
	cmd := exec.Command("crontab", "-")
	cmd.Stdin = strings.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("crontab - 写入失败: %w（%s）", err, msg)
		}
		return fmt.Errorf("crontab - 写入失败: %w", err)
	}
	return nil
}

func hasCrontab() bool {
	_, err := lookPathFn("crontab")
	return err == nil
}

func hasRCLocal() bool {
	st, err := os.Stat("/etc/rc.local")
	return err == nil && !st.IsDir()
}

// installFallbackTrigger 选择可用的持久化触发方式；都不可用时返回空字符串。
func installFallbackTrigger(bin, dir string) (string, error) {
	if hasCrontab() {
		// 没有 crontab 时 crontab -l 也返回非零，此时视为空表。
		existing, _ := crontabReadFn()
		if err := crontabWriteFn(mergeCron(existing, cronLines(bin, dir))); err != nil {
			return "", err
		}
		return "crontab（@reboot + 每分钟 ensure）", nil
	}
	if hasRCLocal() {
		path := "/etc/rc.local"
		st, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("读取 %s 失败: %w", path, err)
		}
		if err := os.WriteFile(path, []byte(mergeRCLocal(string(raw), rcLine(bin, dir))), st.Mode().Perm()); err != nil {
			return "", fmt.Errorf("写入 %s 失败: %w", path, err)
		}
		return path, nil
	}
	return "", nil
}

// RemoveFallbacks 移除 crontab 标记行与 rc.local 兜底行。
func RemoveFallbacks(logf func(string, ...any)) {
	if hasCrontab() {
		if existing, err := crontabReadFn(); err == nil && strings.Contains(existing, cronTag) {
			if err := crontabWriteFn(mergeCron(existing, nil)); err != nil {
				logf("移除 crontab 兜底失败: %v", err)
			} else {
				logf("已从 crontab 移除自守护兜底（%s）", cronTag)
			}
		}
	}
	if hasRCLocal() {
		path := "/etc/rc.local"
		if raw, err := os.ReadFile(path); err == nil && strings.Contains(string(raw), rcTag) {
			st, statErr := os.Stat(path)
			mode := os.FileMode(0o755)
			if statErr == nil {
				mode = st.Mode().Perm()
			}
			cleaned := stripRCLocal(string(raw))
			if err := os.WriteFile(path, []byte(cleaned), mode); err != nil {
				logf("移除 %s 兜底失败: %v", path, err)
			} else {
				logf("已从 %s 移除自守护兜底", path)
			}
		}
	}
}

// stripRCLocal 只删除兜底行，保留文件其余内容。
func stripRCLocal(existing string) string {
	var kept []string
	for _, l := range strings.Split(existing, "\n") {
		if strings.Contains(l, rcTag) {
			continue
		}
		kept = append(kept, l)
	}
	return strings.Join(kept, "\n")
}

// FallbackStatus 返回「无 init 兜底」的状态行：触发方式是否在位、
// supervisor 与 daemon 的 pid。
func FallbackStatus(dir string) []string {
	var lines []string
	switch {
	case hasCrontab() && cronHasFallback():
		lines = append(lines, "自守护兜底: crontab 已安装（@reboot + 每分钟 ensure）")
	case hasRCLocal() && rcHasFallback():
		lines = append(lines, "自守护兜底: /etc/rc.local 已安装")
	default:
		lines = append(lines, "自守护兜底: 未安装（无 systemd/OpenRC 时执行 argoz service install）")
	}
	if pid, ok := lockPid(dir, "argoz-supervisor.lock"); ok {
		lines = append(lines, fmt.Sprintf("supervisor: 运行中 pid %d", pid))
	} else {
		lines = append(lines, "supervisor: 未运行")
	}
	if pid, ok := lockPid(dir, "argoz.lock"); ok {
		lines = append(lines, fmt.Sprintf("daemon: 运行中 pid %d", pid))
	} else {
		lines = append(lines, "daemon: 未运行")
	}
	return lines
}

func cronHasFallback() bool {
	existing, err := crontabReadFn()
	if err != nil {
		return false
	}
	return strings.Contains(existing, cronTag)
}

func rcHasFallback() bool {
	raw, err := os.ReadFile("/etc/rc.local")
	if err != nil {
		return false
	}
	return strings.Contains(string(raw), rcTag)
}

func fallbackInstalled() bool {
	return (hasCrontab() && cronHasFallback()) || (hasRCLocal() && rcHasFallback())
}

// lockPid 读取锁文件里的 pid 并确认进程仍存活。
func lockPid(dir, name string) (int, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return 0, false
	}
	return pid, pidAliveFn(pid)
}

// EnsureSupervisor 幂等地保证后台 supervisor 在跑：锁已存活则立即返回 0；
// 否则脱离终端启动自身 `-supervise`，输出落到数据目录的 supervisor.log。
func EnsureSupervisor(dir string) error {
	if pid, ok := lockPid(dir, "argoz-supervisor.lock"); ok {
		fmt.Printf("supervisor 已在运行（pid %d），跳过\n", pid)
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("定位当前二进制失败: %w", err)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("创建数据目录失败: %w", err)
	}
	logPath := filepath.Join(dir, "supervisor.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("打开 %s 失败: %w", logPath, err)
	}
	defer f.Close()

	cmd := supervisorCommand(exe, dir)
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 supervisor 失败: %w", err)
	}
	fmt.Printf("已启动 supervisor（pid %d），日志: %s\n", cmd.Process.Pid, logPath)
	// 主动回收子进程句柄；supervisor 脱离会话后继续运行。
	_ = cmd.Process.Release()
	return nil
}

func newSupervisorCommand(exe, dir string) *exec.Cmd {
	cmd := exec.Command(exe, "-supervise", "-dir", dir)
	cmd.SysProcAttr = detachedProcAttr()
	return cmd
}

// errNoFallback 是「确实无法自动安装兜底」的明确错误，避免假装成功。
var errNoFallback = errors.New("未检测到 systemd/OpenRC/cron/rc.local，未能自动安装自守护兜底")
