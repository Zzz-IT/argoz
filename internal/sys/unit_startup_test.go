package sys

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readRec(t *testing.T, dir string) unitMigrationRecord {
	t.Helper()
	rec, ok := readUnitMigrationRecord(filepath.Join(dir, unitMigrationStateFile))
	if !ok {
		t.Fatal("应写入 units_migrated.json")
	}
	return rec
}

// A: 旧官方模板（无指纹头）在首次启动时自动迁移，并记录 ok。
func TestEnsureUnitsMigratedOnceMigratesOldTemplate(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	old := renderHistoricalOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	if err := os.WriteFile(unitPath, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true, true})

	EnsureUnitsMigratedOnce(dataDir)

	got, _ := os.ReadFile(unitPath)
	ver, _, ok := parseManagedHeader(string(got))
	if !ok || ver != ManagedTemplateVersion {
		t.Fatalf("迁移后头部版本应为 %s，实际 %q（ok=%v）", ManagedTemplateVersion, ver, ok)
	}
	if !strings.Contains(string(got), "use net") || strings.Contains(string(got), "export GOMEMLIMIT") {
		t.Fatalf("迁移后应为新模板:\n%s", string(got))
	}
	rec := readRec(t, dataDir)
	if rec.Version != ManagedTemplateVersion || rec.Result != "ok" {
		t.Fatalf("记录异常: %+v", rec)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "unit.bak")); err != nil {
		t.Fatalf("应保留 unit.bak: %v", err)
	}
}

// B: 同版本重复启动不重复写 unit（记录生效）。
func TestEnsureUnitsMigratedOnceSkipsRepeat(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	old := renderHistoricalOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	if err := os.WriteFile(unitPath, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true, true})

	EnsureUnitsMigratedOnce(dataDir)
	first, _ := os.Stat(unitPath)
	firstCalls := len(*calls)

	EnsureUnitsMigratedOnce(dataDir)
	second, _ := os.Stat(unitPath)
	if !first.ModTime().Equal(second.ModTime()) {
		t.Fatal("同版本重复启动不应再次写 unit")
	}
	if len(*calls) != firstCalls {
		t.Fatalf("同版本重复启动不应再调用 init 命令，实际多出 %d 次", len(*calls)-firstCalls)
	}
}

// C: 用户改过的脚本不覆盖，写 .new 并记录 skipped。
func TestEnsureUnitsMigratedOnceKeepsUserEdited(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	edited := renderHistoricalOpenRC("/opt/argoz/bin/argoz", "/srv/argoz") + "\n# 用户自定义\nexec /opt/health.sh\n"
	if err := os.WriteFile(unitPath, []byte(edited), 0o755); err != nil {
		t.Fatal(err)
	}
	withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true})

	EnsureUnitsMigratedOnce(dataDir)

	got, _ := os.ReadFile(unitPath)
	if string(got) != edited {
		t.Fatal("用户改过的脚本不能被覆盖")
	}
	if _, err := os.Stat(unitPath + ".new"); err != nil {
		t.Fatal("应写入 .new 供比对")
	}
	rec := readRec(t, dataDir)
	if rec.Result != "skipped:user-edited" {
		t.Fatalf("结果应记为 skipped:user-edited，实际 %q", rec.Result)
	}
}

// D: 校验失败回滚脚本、记录 failed，同版本不再重试。
func TestEnsureUnitsMigratedOnceRecordsFailureAndStops(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	old := renderHistoricalOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	if err := os.WriteFile(unitPath, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true, false})

	EnsureUnitsMigratedOnce(dataDir)

	got, _ := os.ReadFile(unitPath)
	if string(got) != old {
		t.Fatal("校验失败应回滚脚本")
	}
	rec := readRec(t, dataDir)
	if !strings.HasPrefix(rec.Result, "failed:") {
		t.Fatalf("结果应记为 failed，实际 %q", rec.Result)
	}
	firstCalls := len(*calls)

	EnsureUnitsMigratedOnce(dataDir)
	if len(*calls) != firstCalls {
		t.Fatal("同一版本失败后不应再次尝试")
	}
}

// 非 root：只提示并记录，不改脚本。
func TestEnsureUnitsMigratedOnceSkipsNonRoot(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	old := renderHistoricalOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	if err := os.WriteFile(unitPath, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	withUnitEnv(t, KindOpenRC, unitPath, 1000, nil)

	EnsureUnitsMigratedOnce(dataDir)

	if got, _ := os.ReadFile(unitPath); string(got) != old {
		t.Fatal("非 root 不应改脚本")
	}
	if rec := readRec(t, dataDir); rec.Result != "skipped:not-root" {
		t.Fatalf("结果应为 skipped:not-root，实际 %q", rec.Result)
	}
}

// 头部版本落后（如 v1.6.0）但正文是官方的：只刷新头部，不判为用户修改。
func TestMigrateRefreshesOldHeaderVersion(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	current := renderOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	oldHeader := strings.Replace(current, managedPrefix+ManagedTemplateVersion, managedPrefix+"v1.6.0", 1)
	if oldHeader == current {
		t.Fatal("构造旧头部失败")
	}
	if err := os.WriteFile(unitPath, []byte(oldHeader), 0o755); err != nil {
		t.Fatal(err)
	}
	withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true, true})

	lines, err := MigrateManagedUnits(dataDir)
	if err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "已迁移") {
		t.Fatalf("应重写头部: %v", lines)
	}
	got, _ := os.ReadFile(unitPath)
	if ver, _, _ := parseManagedHeader(string(got)); ver != ManagedTemplateVersion {
		t.Fatalf("头部版本应刷新为 %s，实际 %q", ManagedTemplateVersion, ver)
	}
}

// 记录的是旧版本：新版本启动时应再次尝试迁移。
func TestEnsureUnitsMigratedOnceRunsForNewVersion(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	if err := os.WriteFile(unitPath, []byte(renderHistoricalOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")), 0o755); err != nil {
		t.Fatal(err)
	}
	withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true, true})

	EnsureUnitsMigratedOnce(dataDir)
	// 模拟记录来自旧版本。
	rec := readRec(t, dataDir)
	rec.Version = "v0.0.1"
	if data, err := json.Marshal(rec); err == nil {
		_ = os.WriteFile(filepath.Join(dataDir, unitMigrationStateFile), data, 0o600)
	}

	EnsureUnitsMigratedOnce(dataDir)
	if got := readRec(t, dataDir); got.Version != ManagedTemplateVersion {
		t.Fatalf("新版本应重新记录，实际 %+v", got)
	}
}
