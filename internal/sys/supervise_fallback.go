package sys

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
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
	crontabRemoveFn   = crontabRemove
	pidAliveFn        = pidAlive
	supervisorCommand = newSupervisorCommand
	stdinIsTTY        = func() bool { return isTerminal(os.Stdin) }
	confirmFn         = promptConfirm
)

// errFallbackDeclined 表示没有写入 crontab（非交互或用户拒绝），
// 与「没有可用机制」区分，调用方据此避免重复打印手工方案。
var errFallbackDeclined = errors.New("未写入 crontab：需要交互确认；请在有 tty 的终端重试，或手动追加上面两行")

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
// crontab 写入前必须有交互确认（无 tty 只打印），并备份原表以便卸载时整体还原。
func installFallbackTrigger(bin, dir string) (string, error) {
	if hasCrontab() {
		lines := cronLines(bin, dir)
		// 没有 crontab 时 crontab -l 也返回非零，此时视为空表。
		existing, readErr := crontabReadFn()
		hadCrontab := readErr == nil

		if !stdinIsTTY() {
			fmt.Println("检测到非交互环境，未写入 crontab。将写入的两行：")
			for _, l := range lines {
				fmt.Printf("  %s\n", l)
			}
			fmt.Println("请在有 tty 的终端执行 argoz service install，或手动 crontab -e 追加。")
			return "", errFallbackDeclined
		}
		fmt.Println("将写入 root crontab 的两行：")
		for _, l := range lines {
			fmt.Printf("  %s\n", l)
		}
		ok, err := confirmFn("确认写入？[y/N] > ")
		if err != nil {
			return "", err
		}
		if !ok {
			fmt.Println("已取消，未修改 crontab。")
			return "", errFallbackDeclined
		}
		backup, err := backupCrontab(dir, existing)
		if err != nil {
			return "", err
		}
		if !hadCrontab {
			if err := os.WriteFile(filepath.Join(dir, "crontab.none"), []byte("1\n"), 0o600); err != nil {
				return "", fmt.Errorf("记录 crontab 状态失败: %w", err)
			}
		}
		merged := mergeCron(existing, lines)
		if err := crontabWriteFn(merged); err != nil {
			return "", err
		}
		// 记录安装后的完整内容：卸载时若 crontab 未再被改动，可整体还原。
		if err := os.WriteFile(filepath.Join(dir, "crontab.installed"), []byte(merged), 0o600); err != nil {
			return "", fmt.Errorf("记录 crontab 安装状态失败: %w", err)
		}
		fmt.Printf("已写入 crontab（备份: %s）\n", backup)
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
// crontab 若自安装后未被其它程序改动，则整体还原安装前内容（或删除原本不存在的表）。
func RemoveFallbacks(dir string, logf func(string, ...any)) {
	if hasCrontab() {
		if existing, err := crontabReadFn(); err == nil && strings.Contains(existing, cronTag) {
			removeCrontabFallback(dir, existing, logf)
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

// removeCrontabFallback 优先整体还原（当前内容 == 安装后内容），
// 否则只删除本程序的两行标记，保留用户后来添加的内容。
func removeCrontabFallback(dir, existing string, logf func(string, ...any)) {
	installed, _ := os.ReadFile(filepath.Join(dir, "crontab.installed"))
	if len(installed) > 0 && string(installed) == existing {
		if _, err := os.Stat(filepath.Join(dir, "crontab.none")); err == nil {
			if err := crontabRemoveFn(); err != nil {
				logf("移除 crontab 兜底失败: %v", err)
			} else {
				logf("安装前没有 crontab，已整体删除本次写入的内容")
				clearCrontabState(dir)
				return
			}
		}
		if backup := latestCrontabBackup(dir); backup != "" {
			if raw, err := os.ReadFile(backup); err == nil {
				if err := crontabWriteFn(string(raw)); err != nil {
					logf("还原 crontab 失败: %v", err)
				} else {
					logf("crontab 未被改动，已整体还原安装前内容（%s）", backup)
					clearCrontabState(dir)
					return
				}
			}
		}
	}
	if err := crontabWriteFn(mergeCron(existing, nil)); err != nil {
		logf("移除 crontab 兜底失败: %v", err)
	} else {
		logf("crontab 已被其它程序修改，仅删除本程序的两行标记")
	}
	clearCrontabState(dir)
}

func crontabRemove() error {
	if err := exec.Command("crontab", "-r").Run(); err != nil {
		return fmt.Errorf("crontab -r 失败: %w", err)
	}
	return nil
}

// backupCrontab 把整份 root crontab 备份到数据目录，保留最近 5 份。
func backupCrontab(dir, content string) (string, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("创建数据目录失败: %w", err)
	}
	name := filepath.Join(dir, "crontab.bak."+time.Now().Format("20060102-150405"))
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		return "", fmt.Errorf("备份 crontab 失败: %w", err)
	}
	pruneCrontabBackups(dir, 5)
	return name, nil
}

func crontabBackups(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "crontab.bak.") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out
}

func pruneCrontabBackups(dir string, keep int) {
	list := crontabBackups(dir)
	for len(list) > keep {
		_ = os.Remove(list[0])
		list = list[1:]
	}
}

func latestCrontabBackup(dir string) string {
	list := crontabBackups(dir)
	if len(list) == 0 {
		return ""
	}
	return list[len(list)-1]
}

func clearCrontabState(dir string) {
	_ = os.Remove(filepath.Join(dir, "crontab.installed"))
	_ = os.Remove(filepath.Join(dir, "crontab.none"))
}

// promptConfirm 读取一次 y/N 确认。
func promptConfirm(prompt string) (bool, error) {
	fmt.Print(prompt)
	r := bufio.NewReader(os.Stdin)
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes", "是":
		return true, nil
	}
	return false, nil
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
