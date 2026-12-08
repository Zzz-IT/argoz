package sys

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderOpenRCSoftNetDependency(t *testing.T) {
	script := renderOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	for _, want := range []string{
		`command="/opt/argoz/bin/argoz"`,
		`command_args="-d -dir /srv/argoz"`,
		"supervise-daemon",
		// 精简 LXC 里没有 net 服务提供者时，硬依赖会让服务起不来。
		"use net",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("openrc script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "\n    need net") || strings.Contains(script, "\nneed net") {
		t.Fatalf("openrc 不应硬依赖 net:\n%s", script)
	}
	if strings.Contains(script, "export GOMEMLIMIT") || strings.Contains(script, "export GOGC") {
		t.Fatalf("openrc 不应硬编码 GOMEMLIMIT/GOGC（应由 cgroup 推导）:\n%s", script)
	}
}

func TestMergeCronIdempotent(t *testing.T) {
	existing := "0 3 * * * /usr/bin/backup.sh\n"
	lines := cronLines("/opt/argoz", "/srv/argoz")
	once := mergeCron(existing, lines)
	twice := mergeCron(once, lines)
	if once != twice {
		t.Fatalf("重复安装应保持幂等:\n--once--\n%s\n--twice--\n%s", once, twice)
	}
	if !strings.Contains(once, "/usr/bin/backup.sh") {
		t.Fatal("不应破坏用户已有 crontab 条目")
	}
	if n := strings.Count(once, cronTag); n != 2 {
		t.Fatalf("应有且仅有两条兜底记录，实际 %d 条:\n%s", n, once)
	}
	if !strings.Contains(once, "@reboot") || !strings.Contains(once, "* * * * *") {
		t.Fatalf("应同时包含 @reboot 与每分钟记录:\n%s", once)
	}
	if !strings.Contains(once, "supervise --ensure") {
		t.Fatalf("兜底命令应为 supervise --ensure:\n%s", once)
	}
}

func TestMergeCronRemovesOldPaths(t *testing.T) {
	old := mergeCron("", cronLines("/old/argoz", "/old/data"))
	updated := mergeCron(old, cronLines("/new/argoz", "/new/data"))
	if strings.Contains(updated, "/old/argoz") {
		t.Fatalf("旧路径记录应被替换:\n%s", updated)
	}
	if n := strings.Count(updated, cronTag); n != 2 {
		t.Fatalf("应只剩两条记录，实际 %d:\n%s", n, updated)
	}
	cleared := mergeCron(updated, nil)
	if strings.TrimSpace(cleared) != "" {
		t.Fatalf("清空后应为空，实际 %q", cleared)
	}
}

func TestMergeRCLocalBeforeExit(t *testing.T) {
	existing := "#!/bin/sh\nmount -a\nexit 0\n"
	line := rcLine("/opt/argoz", "/srv/argoz")
	got := mergeRCLocal(existing, line)
	idxLine := strings.Index(got, line)
	idxExit := strings.Index(got, "exit 0")
	if idxLine < 0 || idxExit < 0 || idxLine > idxExit {
		t.Fatalf("兜底行应插在 exit 0 之前:\n%s", got)
	}
	again := mergeRCLocal(got, line)
	if again != got {
		t.Fatalf("重复写入应幂等:\n--got--\n%s\n--again--\n%s", got, again)
	}
	if strip := stripRCLocal(got); strings.Contains(strip, rcTag) {
		t.Fatalf("strip 后不应残留标记:\n%s", strip)
	}
}

func TestOpenRCStartFailureCarriesDiagnosis(t *testing.T) {
	err := openrcStartFailure(exec.Command("false").Run())
	if err == nil {
		t.Fatal("应返回错误")
	}
	msg := err.Error()
	for _, want := range []string{"rc-service argoz status", "常见原因", "建议", "net"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("错误信息缺少 %q:\n%s", want, msg)
		}
	}
}

func TestFallbackStatusReportsPIDs(t *testing.T) {
	dir := t.TempDir()

	oldAlive := pidAliveFn
	pidAliveFn = func(pid int) bool { return pid == 4242 }
	t.Cleanup(func() { pidAliveFn = oldAlive })

	lines := FallbackStatus(dir)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "未安装") {
		t.Fatalf("无兜底时应报告未安装:\n%s", joined)
	}
	if !strings.Contains(joined, "supervisor: 未运行") || !strings.Contains(joined, "daemon: 未运行") {
		t.Fatalf("缺进程时应报告未运行:\n%s", joined)
	}

	if err := os.WriteFile(filepath.Join(dir, "argoz-supervisor.lock"), []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "argoz.lock"), []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(FallbackStatus(dir), "\n")
	if !strings.Contains(joined, "supervisor: 运行中 pid 4242") || !strings.Contains(joined, "daemon: 运行中 pid 4242") {
		t.Fatalf("应报告 supervisor/daemon pid:\n%s", joined)
	}
}

func TestEnsureSupervisorIdempotent(t *testing.T) {
	dir := t.TempDir()

	oldAlive, oldCmd := pidAliveFn, supervisorCommand
	t.Cleanup(func() { pidAliveFn, supervisorCommand = oldAlive, oldCmd })
	pidAliveFn = func(pid int) bool { return pid == 4242 }

	spawned := 0
	supervisorCommand = func(exe, dir string) *exec.Cmd {
		spawned++
		return exec.Command(os.Args[0], "-test.run=^$")
	}

	if err := os.WriteFile(filepath.Join(dir, "argoz-supervisor.lock"), []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSupervisor(dir); err != nil {
		t.Fatalf("已有 supervisor 时应直接成功: %v", err)
	}
	if spawned != 0 {
		t.Fatalf("已有 supervisor 时不应重复拉起，实际 spawn %d 次", spawned)
	}
}

func TestEnsureSupervisorSpawnsWhenMissing(t *testing.T) {
	dir := t.TempDir()

	oldAlive, oldCmd := pidAliveFn, supervisorCommand
	t.Cleanup(func() { pidAliveFn, supervisorCommand = oldAlive, oldCmd })
	pidAliveFn = func(int) bool { return false }

	spawned := 0
	supervisorCommand = func(exe, dir string) *exec.Cmd {
		spawned++
		return exec.Command(os.Args[0], "-test.run=^$")
	}
	if err := EnsureSupervisor(dir); err != nil {
		t.Fatalf("锁不存在时应拉起 supervisor: %v", err)
	}
	if spawned != 1 {
		t.Fatalf("应拉起一次 supervisor，实际 %d", spawned)
	}
	if _, err := os.Stat(filepath.Join(dir, "supervisor.log")); err != nil {
		t.Fatalf("应把日志落到数据目录: %v", err)
	}
}

func TestInstallFallbackTriggerUsesCron(t *testing.T) {
	oldLook, oldRead, oldWrite := lookPathFn, crontabReadFn, crontabWriteFn
	oldTTY, oldConfirm := stdinIsTTY, confirmFn
	t.Cleanup(func() {
		lookPathFn, crontabReadFn, crontabWriteFn = oldLook, oldRead, oldWrite
		stdinIsTTY, confirmFn = oldTTY, oldConfirm
	})
	stdinIsTTY = func() bool { return true }
	confirmFn = func(string) (bool, error) { return true, nil }

	lookPathFn = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	crontabReadFn = func() (string, error) { return "0 3 * * * /usr/bin/backup.sh\n", nil }
	var written string
	crontabWriteFn = func(s string) error { written = s; return nil }

	kind, err := installFallbackTrigger("/opt/argoz", t.TempDir())
	if err != nil {
		t.Fatalf("安装失败: %v", err)
	}
	if !strings.Contains(kind, "crontab") {
		t.Fatalf("应报告 crontab 兜底，实际 %q", kind)
	}
	if n := strings.Count(written, cronTag); n != 2 {
		t.Fatalf("应写入两条记录，实际 %d:\n%s", n, written)
	}
	if !strings.Contains(written, "/usr/bin/backup.sh") {
		t.Fatal("不应覆盖用户已有 crontab 条目")
	}
}
