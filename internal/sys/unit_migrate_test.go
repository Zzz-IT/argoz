package sys

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withUnitEnv 替换服务脚本环境（路径/平台判定/root/命令执行）。
// activeSeq 依次用于 is-active / status 调用，取尽后按 false 处理。
func withUnitEnv(t *testing.T, kind Kind, path string, euid int, activeSeq []bool) *[]string {
	t.Helper()
	oldKind, oldEuid, oldRun, oldGOOS := detectKindFn, euidFn, runInitCmd, goosFn
	oldPath, hadPath := unitPaths[kind]
	unitPaths[kind] = path
	goosFn = func() string { return "linux" }
	detectKindFn = func() Kind { return kind }
	euidFn = func() int { return euid }
	var calls []string
	idx := 0
	runInitCmd = func(name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if len(args) > 0 && (args[0] == "is-active" || args[len(args)-1] == "status") {
			active := false
			if idx < len(activeSeq) {
				active = activeSeq[idx]
			}
			idx++
			if active {
				if name == "systemctl" {
					return []byte("active\n"), nil
				}
				return []byte(" * status: started"), nil
			}
			if name == "systemctl" {
				return []byte("inactive\n"), errors.New("exit status 3")
			}
			return []byte(" * status: stopped"), errors.New("exit status 3")
		}
		return nil, nil
	}
	t.Cleanup(func() {
		detectKindFn, euidFn, runInitCmd, goosFn = oldKind, oldEuid, oldRun, oldGOOS
		if hadPath {
			unitPaths[kind] = oldPath
		} else {
			delete(unitPaths, kind)
		}
	})
	return &calls
}

func renderHistoricalOpenRC(bin, dir string) string {
	s := strings.Replace(historicalOpenRCV151, `command="/usr/local/bin/argoz"`, `command="`+bin+`"`, 1)
	return strings.Replace(s, `command_args="-d"`, `command_args="-d -dir `+dir+`"`, 1)
}

func TestTemplateFingerprints(t *testing.T) {
	for name, raw := range map[string]string{"systemd": systemdServiceTemplate, "openrc": openrcServiceTemplate} {
		var header string
		for _, l := range strings.Split(raw, "\n") {
			if strings.HasPrefix(l, managedPrefix) {
				header = l
				break
			}
		}
		if header == "" {
			t.Fatalf("%s 模板缺少指纹头", name)
		}
		if !strings.Contains(header, " "+managedTemplateVersion+" ") {
			t.Fatalf("%s 模板版本标记异常: %q", name, header)
		}
		if !strings.HasSuffix(header, "sha256:"+bodyHash(templateBody(raw))) {
			t.Fatalf("%s 模板指纹与正文不符: %q", name, header)
		}
	}
	// OpenRC 脚本必须以 shebang 开头，否则 rc-service 会 exec format error。
	if !strings.HasPrefix(openrcServiceTemplate, "#!/sbin/openrc-run\n"+managedPrefix) {
		t.Fatalf("openrc 模板的指纹头必须位于 shebang 之后，实际开头: %q", openrcServiceTemplate[:60])
	}
	// 渲染后指纹覆盖渲染正文，且自定义路径能归类回官方模板。
	u := renderSystemdUnit("/opt/argoz/bin/argoz", "/srv/argoz")
	first, rest, _ := strings.Cut(u, "\n")
	if !strings.HasSuffix(first, "sha256:"+bodyHash(rest)) {
		t.Fatalf("渲染后的指纹与正文不符: %q", first)
	}
	canonical := canonicalUnitBody(KindSystemd, rest, "/opt/argoz/bin/argoz", "/srv/argoz")
	if !isCurrentUnitBody(KindSystemd, canonical) {
		t.Fatal("自定义路径渲染后应能匹配当前官方模板")
	}
	o := renderOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	if !isCurrentUnitBody(KindOpenRC, canonicalUnitBody(KindOpenRC, templateBody(o), "/opt/argoz/bin/argoz", "/srv/argoz")) {
		t.Fatal("OpenRC 自定义路径渲染后应能匹配当前官方模板")
	}
}

func TestParseUnitPaths(t *testing.T) {
	u := renderSystemdUnit("/opt/argoz/bin/argoz", "/srv/argoz")
	bin, dir := parseUnitPaths(KindSystemd, templateBody(u))
	if bin != "/opt/argoz/bin/argoz" || dir != "/srv/argoz" {
		t.Fatalf("systemd 路径解析错误: %q %q", bin, dir)
	}
	o := renderOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	bin, dir = parseUnitPaths(KindOpenRC, templateBody(o))
	if bin != "/opt/argoz/bin/argoz" || dir != "/srv/argoz" {
		t.Fatalf("openrc 路径解析错误: %q %q", bin, dir)
	}
}

func TestMigrateRewritesOfficialUnit(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	old := renderHistoricalOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	if err := os.WriteFile(unitPath, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true, true})

	lines, err := MigrateManagedUnits(dataDir)
	if err != nil {
		t.Fatalf("迁移失败: %v", err)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "已迁移") {
		t.Fatalf("应报告迁移成功: %v", lines)
	}
	got, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), "#!/sbin/openrc-run\n"+managedPrefix+managedTemplateVersion) {
		t.Fatalf("应写入新指纹头且保留 shebang:\n%s", string(got)[:120])
	}
	if !strings.Contains(string(got), "use net") || strings.Contains(string(got), "need net\n") {
		t.Fatalf("应写入新模板（use net）:\n%s", string(got))
	}
	if !strings.Contains(string(got), `/opt/argoz/bin/argoz`) || !strings.Contains(string(got), `/srv/argoz`) {
		t.Fatal("迁移必须保留原安装路径")
	}
	backup, err := os.ReadFile(filepath.Join(dataDir, "unit.bak"))
	if err != nil || string(backup) != old {
		t.Fatalf("备份内容应与迁移前一致: %v", err)
	}
	if len(*calls) == 0 {
		t.Fatal("应调用 rc-service 校验")
	}
}

func TestMigrateKeepsUserEditedUnit(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	edited := renderHistoricalOpenRC("/opt/argoz/bin/argoz", "/srv/argoz") + "\n# 用户自定义健康检查\nexec /opt/health.sh\n"
	if err := os.WriteFile(unitPath, []byte(edited), 0o755); err != nil {
		t.Fatal(err)
	}
	withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true})

	lines, err := MigrateManagedUnits(dataDir)
	if err != nil {
		t.Fatalf("不应失败: %v", err)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "不是官方模板") {
		t.Fatalf("应提示脚本被修改: %v", lines)
	}
	got, _ := os.ReadFile(unitPath)
	if string(got) != edited {
		t.Fatal("用户改过的脚本不能被覆盖")
	}
	if _, err := os.Stat(unitPath + ".new"); err != nil {
		t.Fatalf("应写入 .new 供比对: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "unit.bak")); err == nil {
		t.Fatal("未迁移时不应产生备份")
	}
}

func TestMigrateAlreadyCurrent(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	current := renderOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	if err := os.WriteFile(unitPath, []byte(current), 0o755); err != nil {
		t.Fatal(err)
	}
	withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true})

	lines, err := MigrateManagedUnits(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "已是最新模板") {
		t.Fatalf("应报告无需迁移: %v", lines)
	}
}

func TestMigrateRollbackOnVerifyFailure(t *testing.T) {
	dataDir := t.TempDir()
	unitPath := filepath.Join(t.TempDir(), "argoz")
	old := renderHistoricalOpenRC("/opt/argoz/bin/argoz", "/srv/argoz")
	if err := os.WriteFile(unitPath, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	// 迁移前 active，迁移后校验失败 -> 必须回滚。
	withUnitEnv(t, KindOpenRC, unitPath, 0, []bool{true, false})

	_, err := MigrateManagedUnits(dataDir)
	if err == nil || !strings.Contains(err.Error(), "回滚") {
		t.Fatalf("应返回回滚错误: %v", err)
	}
	got, _ := os.ReadFile(unitPath)
	if string(got) != old {
		t.Fatal("校验失败后应恢复原脚本")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "unit.bak")); err != nil {
		t.Fatalf("回滚也要保留备份: %v", err)
	}
}

func TestMigrateSkipsWithoutRoot(t *testing.T) {
	unitPath := filepath.Join(t.TempDir(), "argoz")
	if err := os.WriteFile(unitPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	withUnitEnv(t, KindOpenRC, unitPath, 1000, nil)

	lines, err := MigrateManagedUnits(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) == 0 || !strings.Contains(lines[0], "非 root") {
		t.Fatalf("非 root 应只提示: %v", lines)
	}
	if got, _ := os.ReadFile(unitPath); string(got) != "x" {
		t.Fatal("非 root 不应改动脚本")
	}
}

func TestUnitDiffShowsSideBySide(t *testing.T) {
	unitPath := filepath.Join(t.TempDir(), "argoz")
	old := renderHistoricalOpenRC("/usr/local/bin/argoz", "/usr/local/etc/argoz")
	if err := os.WriteFile(unitPath, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	withUnitEnv(t, KindOpenRC, unitPath, 0, nil)

	text, err := unitDiffText("/usr/local/bin/argoz", "/usr/local/etc/argoz")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"已安装", "当前模板", "|", "need net", "use net"} {
		if !strings.Contains(text, want) {
			t.Fatalf("diff 缺少 %q:\n%s", want, text)
		}
	}
}
