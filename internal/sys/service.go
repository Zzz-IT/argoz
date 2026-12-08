package sys

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type Kind int

const (
	KindNone Kind = iota
	KindSystemd
	KindOpenRC
)

func DetectServiceKind() Kind {
	if runtime.GOOS != "linux" {
		return KindNone
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		return KindSystemd
	}
	if _, err := exec.LookPath("rc-update"); err == nil {
		return KindOpenRC
	}
	return KindNone
}

func shellArg(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\"'\\$`") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func systemdArg(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\"") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

func renderSystemdUnit(bin, dir string) string {
	unit := strings.Replace(systemdServiceTemplate,
		"ExecStart=/usr/local/bin/argoz -d",
		"ExecStart="+systemdArg(bin)+" -d -dir "+systemdArg(dir), 1)
	unit = strings.ReplaceAll(unit, "ReadWritePaths=/usr/local/etc/argoz", "ReadWritePaths="+systemdArg(dir))
	return stampUnit(KindSystemd, templateBody(unit))
}

func renderOpenRC(bin, dir string) string {
	script := strings.Replace(openrcServiceTemplate,
		`command="/usr/local/bin/argoz"`,
		`command="`+bin+`"`, 1)
	script = strings.Replace(script, `command_args="-d"`, `command_args="-d -dir `+shellArg(dir)+`"`, 1)
	return stampUnit(KindOpenRC, templateBody(script))
}

func RunServiceCommand(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
		}
		return fmt.Errorf("%s %s: %w（%s）", name, strings.Join(args, " "), err, msg)
	}
	return nil
}

type ServiceOptions struct {
	Binary  string
	DataDir string
	NoStart bool
}

func ServiceInstall(opts ServiceOptions) error {
	if runtime.GOOS != "linux" {
		return errors.New("当前系统不支持 systemd/OpenRC 服务托管")
	}
	if os.Geteuid() != 0 {
		return errors.New("安装服务需要 root 权限")
	}

	bin, err := filepath.Abs(opts.Binary)
	if err != nil {
		return err
	}
	dir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return err
	}
	if st, err := os.Stat(bin); err != nil || st.IsDir() {
		return fmt.Errorf("argoz 二进制不存在或不可用: %s", bin)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("创建数据目录失败: %w", err)
	}

	switch DetectServiceKind() {
	case KindSystemd:
		path := "/etc/systemd/system/argoz.service"
		if err := os.WriteFile(path, []byte(renderSystemdUnit(bin, dir)), 0o644); err != nil {
			return fmt.Errorf("写入 %s 失败: %w", path, err)
		}
		if err := RunServiceCommand("systemctl", "daemon-reload"); err != nil {
			return err
		}
		if err := RunServiceCommand("systemctl", "enable", "argoz"); err != nil {
			return err
		}
		if !opts.NoStart {
			if err := RunServiceCommand("systemctl", "restart", "argoz"); err != nil {
				return err
			}
		}
		fmt.Printf("已安装 systemd 服务: %s\n", path)
		ReportShortcut(bin)
		return nil

	case KindOpenRC:
		path := "/etc/init.d/argoz"
		if err := os.WriteFile(path, []byte(renderOpenRC(bin, dir)), 0o755); err != nil {
			return fmt.Errorf("写入 %s 失败: %w", path, err)
		}
		if err := RunServiceCommand("rc-update", "add", "argoz", "default"); err != nil {
			return fmt.Errorf("OpenRC 服务脚本已写入 %s，但 rc-update add 失败: %w\n"+
				"建议: 确认 /etc/runlevels/default 存在且可写，或手动执行 rc-update add argoz default", path, err)
		}
		if !opts.NoStart {
			if err := RunServiceCommand("rc-service", "argoz", "restart"); err != nil {
				return openrcStartFailure(err)
			}
		}
		fmt.Printf("已安装 OpenRC 服务: %s\n", path)
		ReportShortcut(bin)
		return nil

	default:
		return installNoInitFallback(bin, dir, opts.NoStart)
	}
}

// openrcStartFailure 在 rc-service restart 失败时把 status 与常见原因带进错误，
// 让用户能区分「net 依赖缺失」「端口占用」「数据目录不可写」等情况。
func openrcStartFailure(cause error) error {
	var b strings.Builder
	fmt.Fprintf(&b, "OpenRC 服务已注册，但 rc-service argoz restart 失败: %v", cause)
	if out, err := exec.Command("rc-service", "argoz", "status").CombinedOutput(); len(strings.TrimSpace(string(out))) > 0 {
		fmt.Fprintf(&b, "\nrc-service argoz status: %s", strings.TrimSpace(string(out)))
		_ = err
	} else {
		b.WriteString("\nrc-service argoz status: （无输出）")
	}
	b.WriteString("\n常见原因: init 依赖缺失（精简 LXC 里 net 服务可能没有提供者）、数据目录不可写、监听端口被占用、cloudflared 无法执行。")
	b.WriteString("\n建议: 1) 前台试跑 argoz -d -dir <数据目录> 查看真实报错；2) rc-service argoz status 确认退出原因；" +
		"3) 检查 /etc/init.d/argoz 的 command 路径是否可执行。")
	return errors.New(b.String())
}

// installNoInitFallback 在无 systemd/OpenRC 的容器里安装「自守护兜底」：
// cron 优先，其次 /etc/rc.local；都没有时明确报错并打印可复制的手工方案。
func installNoInitFallback(bin, dir string, noStart bool) error {
	trigger, err := installFallbackTrigger(bin, dir)
	if err != nil {
		return err
	}
	if trigger == "" {
		printManualFallback(bin, dir)
		return errNoFallback
	}
	fmt.Printf("未检测到 systemd/OpenRC，已安装无 init 自守护兜底: %s\n", trigger)
	if !noStart {
		if err := EnsureSupervisor(dir); err != nil {
			return err
		}
	}
	ReportShortcut(bin)
	return nil
}

func printManualFallback(bin, dir string) {
	fmt.Println("未检测到可用的持久化触发方式（cron / /etc/rc.local），未安装任何兜底。")
	fmt.Println("请手动二选一，然后执行一次启动命令：")
	fmt.Println("  1) root crontab（crontab -e）追加：")
	for _, l := range cronLines(bin, dir) {
		fmt.Printf("     %s\n", l)
	}
	fmt.Println("  2) 或写入 /etc/rc.local（放在 exit 0 之前）：")
	fmt.Printf("     %s\n", rcLine(bin, dir))
	fmt.Printf("启动一次: %s\n", ensureCommand(bin, dir))
}

func ServiceStatus(dir string) error {
	switch DetectServiceKind() {
	case KindSystemd:
		if _, err := os.Stat("/etc/systemd/system/argoz.service"); err != nil {
			fmt.Println("systemd 服务未安装")
			return nil
		}
		out, err := exec.Command("systemctl", "is-active", "argoz").CombinedOutput()
		status := strings.TrimSpace(string(out))
		if status == "" {
			status = "unknown"
		}
		fmt.Printf("systemd: %s\n", status)
		printFallbackStatusIfAny(dir)
		if err != nil {
			return nil
		}
		return nil

	case KindOpenRC:
		if _, err := os.Stat("/etc/init.d/argoz"); err != nil {
			fmt.Println("OpenRC 服务未安装")
			printFallbackStatusIfAny(dir)
			return nil
		}
		out, err := exec.Command("rc-service", "argoz", "status").CombinedOutput()
		status := strings.TrimSpace(string(out))
		if status == "" {
			status = "unknown"
		}
		fmt.Printf("OpenRC: %s\n", status)
		printFallbackStatusIfAny(dir)
		if err != nil {
			return nil
		}
		return nil

	default:
		for _, line := range FallbackStatus(dir) {
			fmt.Println(line)
		}
		return nil
	}
}

// printFallbackStatusIfAny 在 systemd/OpenRC 环境里只在确实装了兜底时才报告，
// 避免误导用户以为还有第二套守护。
func printFallbackStatusIfAny(dir string) {
	if !fallbackInstalled() {
		return
	}
	for _, line := range FallbackStatus(dir) {
		if strings.HasPrefix(line, "自守护兜底") {
			fmt.Println(line)
		}
	}
}

func ServiceUninstall(dir string) error {
	if runtime.GOOS != "linux" {
		return errors.New("当前系统不支持服务卸载")
	}
	if os.Geteuid() != 0 {
		return errors.New("卸载服务需要 root 权限")
	}
	var lines []string
	logf := func(f string, a ...any) {
		lines = append(lines, fmt.Sprintf(f, a...))
	}
	RemoveService(logf)
	RemoveFallbacks(dir, logf)
	if len(lines) == 0 {
		fmt.Println("没有发现已安装的 systemd/OpenRC 服务或自守护兜底")
		return nil
	}
	for _, line := range lines {
		fmt.Println("· " + line)
	}
	if RemoveShortcutAny() {
		fmt.Println("· 已删除快捷命令 az")
	}
	return nil
}

// reportShortcut 创建 az 快捷命令并输出结果
func ReportShortcut(bin string) {
	p, err := EnsureShortcut(bin)
	if err != nil {
		fmt.Printf("提示: %v\n", err)
		return
	}
	if p != "" {
		fmt.Printf("已创建快捷命令: %s（直接输入 az 唤出面板）\n", shortcutName)
	}
}

func RunServiceCommandLine(args []string, defaultDir string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("用法: argoz service install|status|uninstall|diff [-bin PATH] [-dir DIR] [--no-start]")
		return nil
	}
	switch args[0] {
	case "install":
		fs := flag.NewFlagSet("service install", flag.ContinueOnError)
		bin := fs.String("bin", "", "argoz 二进制路径（默认当前可执行文件）")
		dir := fs.String("dir", defaultDir, "数据目录")
		noStart := fs.Bool("no-start", false, "只安装并 enable，不立即启动")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		b := strings.TrimSpace(*bin)
		if b == "" {
			exe, err := os.Executable()
			if err != nil {
				return fmt.Errorf("定位当前二进制失败: %w", err)
			}
			b = exe
		}
		return ServiceInstall(ServiceOptions{Binary: b, DataDir: *dir, NoStart: *noStart})

	case "status":
		fs := flag.NewFlagSet("service status", flag.ContinueOnError)
		dir := fs.String("dir", defaultDir, "数据目录")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		return ServiceStatus(*dir)

	case "uninstall":
		fs := flag.NewFlagSet("service uninstall", flag.ContinueOnError)
		dir := fs.String("dir", defaultDir, "数据目录")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		return ServiceUninstall(*dir)

	case "migrate-units":
		fs := flag.NewFlagSet("service migrate-units", flag.ContinueOnError)
		dir := fs.String("dir", defaultDir, "数据目录")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		lines, err := MigrateManagedUnits(*dir)
		for _, l := range lines {
			fmt.Println(l)
		}
		return err

	case "diff":
		fs := flag.NewFlagSet("service diff", flag.ContinueOnError)
		bin := fs.String("bin", "", "argoz 二进制路径（默认当前可执行文件）")
		dir := fs.String("dir", defaultDir, "数据目录")
		if err := fs.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		b := strings.TrimSpace(*bin)
		if b == "" {
			exe, err := os.Executable()
			if err != nil {
				return fmt.Errorf("定位当前二进制失败: %w", err)
			}
			b = exe
		}
		return ServiceDiff(b, *dir)

	default:
		return fmt.Errorf("未知 service 子命令: %s（可用: install/status/uninstall/diff/migrate-units）", args[0])
	}
}
