package sys

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cronEnv 替换 crontab/tty/确认相关的可注入点，返回记录器。
type cronEnv struct {
	dir     string
	writes  []string
	removed int
	current string
	readErr error
	logs    []string
}

func newCronEnv(t *testing.T) *cronEnv {
	t.Helper()
	env := &cronEnv{dir: t.TempDir(), current: "0 3 * * * /usr/bin/backup.sh\n"}
	oldLook, oldRead, oldWrite, oldRemove := lookPathFn, crontabReadFn, crontabWriteFn, crontabRemoveFn
	oldTTY, oldConfirm := stdinIsTTY, confirmFn
	lookPathFn = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	crontabReadFn = func() (string, error) { return env.current, env.readErr }
	crontabWriteFn = func(s string) error { env.writes = append(env.writes, s); env.current = s; return nil }
	crontabRemoveFn = func() error { env.removed++; env.current = ""; return nil }
	stdinIsTTY = func() bool { return true }
	confirmFn = func(string) (bool, error) { return true, nil }
	t.Cleanup(func() {
		lookPathFn, crontabReadFn, crontabWriteFn, crontabRemoveFn = oldLook, oldRead, oldWrite, oldRemove
		stdinIsTTY, confirmFn = oldTTY, oldConfirm
	})
	return env
}

func (e *cronEnv) logf(f string, a ...any) {
	e.logs = append(e.logs, strings.TrimSpace(strings.ReplaceAll(f, "%v", "")))
}

func TestCronInstallNonInteractivePrintsOnly(t *testing.T) {
	env := newCronEnv(t)
	stdinIsTTY = func() bool { return false }

	_, err := installFallbackTrigger("/opt/argoz", env.dir)
	if !errors.Is(err, errFallbackDeclined) {
		t.Fatalf("非交互环境应返回 errFallbackDeclined，实际 %v", err)
	}
	if len(env.writes) != 0 {
		t.Fatalf("非交互环境不应写入 crontab，实际写入 %d 次", len(env.writes))
	}
	if _, err := os.Stat(filepath.Join(env.dir, "crontab.bak."+"")); err == nil {
		t.Fatal("未写入时不应产生备份")
	}
}

func TestCronInstallDeclined(t *testing.T) {
	env := newCronEnv(t)
	confirmFn = func(string) (bool, error) { return false, nil }

	_, err := installFallbackTrigger("/opt/argoz", env.dir)
	if !errors.Is(err, errFallbackDeclined) {
		t.Fatalf("拒绝后应返回 errFallbackDeclined，实际 %v", err)
	}
	if len(env.writes) != 0 {
		t.Fatal("拒绝后不应写入")
	}
}

func TestCronInstallConfirmsBacksUpAndRemembers(t *testing.T) {
	env := newCronEnv(t)
	before := env.current

	kind, err := installFallbackTrigger("/opt/argoz", env.dir)
	if err != nil {
		t.Fatalf("安装失败: %v", err)
	}
	if kind != "crontab（@reboot + 每分钟 ensure）" {
		t.Fatalf("兜底类型异常: %q", kind)
	}
	if len(env.writes) != 1 {
		t.Fatalf("应写入一次，实际 %d", len(env.writes))
	}
	if n := strings.Count(env.writes[0], cronTag); n != 2 {
		t.Fatalf("应写入两条标记，实际 %d", n)
	}
	// 整份原表备份
	backups := crontabBackups(env.dir)
	if len(backups) != 1 {
		t.Fatalf("应保留一份备份，实际 %d", len(backups))
	}
	if raw, _ := os.ReadFile(backups[0]); string(raw) != before {
		t.Fatalf("备份内容应为安装前整份 crontab:\n%q\n%q", string(raw), before)
	}
	// 记录安装后内容，供卸载还原
	installed, err := os.ReadFile(filepath.Join(env.dir, "crontab.installed"))
	if err != nil || string(installed) != env.writes[0] {
		t.Fatalf("应记录安装后内容: %v", err)
	}
}

func TestCrontabRestoreWhenUnchanged(t *testing.T) {
	env := newCronEnv(t)
	before := env.current
	if _, err := installFallbackTrigger("/opt/argoz", env.dir); err != nil {
		t.Fatal(err)
	}

	// 安装后 crontab 未被其它程序改动 -> 整体还原
	beforeCalls := len(env.writes)
	RemoveFallbacks(env.dir, env.logf)
	if len(env.writes) != beforeCalls+1 {
		t.Fatalf("卸载应写入一次还原内容，实际 %d", len(env.writes)-beforeCalls)
	}
	if got := env.writes[len(env.writes)-1]; got != before {
		t.Fatalf("应还原安装前内容，实际 %q", got)
	}
	joined := strings.Join(env.logs, "\n")
	if !strings.Contains(joined, "整体还原") {
		t.Fatalf("应提示整体还原: %v", env.logs)
	}
	if _, err := os.Stat(filepath.Join(env.dir, "crontab.installed")); err == nil {
		t.Fatal("卸载后应清理状态文件")
	}
	if len(crontabBackups(env.dir)) != 1 {
		t.Fatal("备份文件应保留供用户回看")
	}
}

func TestCrontabRestoreOnlyOwnLinesWhenChanged(t *testing.T) {
	env := newCronEnv(t)
	if _, err := installFallbackTrigger("/opt/argoz", env.dir); err != nil {
		t.Fatal(err)
	}
	env.current += "5 4 * * * /usr/bin/other\n"

	RemoveFallbacks(env.dir, env.logf)
	got := env.current
	if strings.Contains(got, cronTag) {
		t.Fatalf("应删除本程序的两行: %q", got)
	}
	if !strings.Contains(got, "/usr/bin/other") || !strings.Contains(got, "/usr/bin/backup.sh") {
		t.Fatalf("不应破坏其它条目: %q", got)
	}
	if joined := strings.Join(env.logs, "\n"); !strings.Contains(joined, "仅删除") {
		t.Fatalf("应提示仅删除本程序标记: %v", env.logs)
	}
}

func TestCrontabRestoreRemovesWhenNoCrontabBefore(t *testing.T) {
	env := newCronEnv(t)
	env.current = ""
	env.readErr = errors.New("no crontab for root")
	// 无 crontab 时 readErr 非零，安装仍应基于空内容进行。
	kind, err := installFallbackTrigger("/opt/argoz", env.dir)
	if err != nil || kind == "" {
		t.Fatalf("空 crontab 也应能安装: %q %v", kind, err)
	}
	if _, err := os.Stat(filepath.Join(env.dir, "crontab.none")); err != nil {
		t.Fatalf("应记录安装前没有 crontab: %v", err)
	}

	env.readErr = nil
	RemoveFallbacks(env.dir, env.logf)
	if env.removed != 1 {
		t.Fatalf("安装前无 crontab 时应整体删除，实际 crontab -r 调用 %d 次", env.removed)
	}
	if joined := strings.Join(env.logs, "\n"); !strings.Contains(joined, "整体删除") {
		t.Fatalf("应提示整体删除: %v", env.logs)
	}
}
