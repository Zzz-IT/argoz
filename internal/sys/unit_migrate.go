package sys

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	// 便于测试替换：真实路径与 init 命令。
	unitPaths = map[Kind]string{
		KindSystemd: "/etc/systemd/system/argoz.service",
		KindOpenRC:  "/etc/init.d/argoz",
	}
	detectKindFn = DetectServiceKind
	euidFn       = os.Geteuid
	goosFn       = func() string { return runtime.GOOS }
	runInitCmd   = func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}
)

// MigrateManagedUnits 在 argoz 二进制替换成功后调用（由新二进制执行，
// 因为它内嵌的是新版本模板）。仅处理官方旧模板；用户改过的一律不动，
// 只写 <unit>.new 提示比对。返回给用户看的日志行。
func MigrateManagedUnits(dataDir string) ([]string, error) {
	if goosFn() != "linux" {
		return []string{"非 Linux 平台，跳过服务脚本迁移"}, nil
	}
	if euidFn() != 0 {
		return []string{"非 root 运行，跳过服务脚本迁移（可稍后以 root 执行 argoz service migrate-units）"}, nil
	}
	kind := detectKindFn()
	if kind == KindNone {
		return []string{"未使用 systemd/OpenRC，没有需要迁移的服务脚本"}, nil
	}
	path := unitPaths[kind]
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []string{fmt.Sprintf("未发现已安装的服务脚本 %s，跳过迁移", path)}, nil
		}
		return nil, fmt.Errorf("读取 %s 失败: %w", path, err)
	}
	installed := string(raw)
	body := templateBody(installed)
	bin, dir := parseUnitPaths(kind, body)
	if bin == "" {
		bin = defaultTemplateBin
	}
	if dir == "" {
		dir = defaultTemplateDir
	}
	canonical := canonicalUnitBody(kind, body, bin, dir)

	if !isOfficialUnitBody(kind, canonical) {
		newPath := path + ".new"
		if err := writeFileAtomic(newPath, []byte(renderUnit(kind, bin, dir)), 0o644); err != nil {
			return nil, fmt.Errorf("写入 %s 失败: %w", newPath, err)
		}
		return []string{fmt.Sprintf("已安装的服务脚本不是官方模板（可能被手动修改），未改动 %s；新模板已写入 %s，请自行比对后替换", path, newPath)}, nil
	}
	if isCurrentUnitBody(kind, canonical) {
		return []string{fmt.Sprintf("服务脚本已是最新模板（%s），无需迁移", path)}, nil
	}

	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, fmt.Errorf("创建数据目录失败: %w", err)
	}
	backup := filepath.Join(dataDir, "unit.bak")
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := os.WriteFile(backup, raw, 0o600); err != nil {
		return nil, fmt.Errorf("备份 %s 失败: %w", path, err)
	}

	wasActive := unitActive(kind)
	if err := writeFileAtomic(path, []byte(renderUnit(kind, bin, dir)), mode); err != nil {
		return nil, fmt.Errorf("写入 %s 失败: %w", path, err)
	}
	if kind == KindSystemd {
		_, _ = runInitCmd("systemctl", "daemon-reload")
	}
	if wasActive && !unitActive(kind) {
		// 校验失败：立即回滚，保持用户原来的可用状态。
		_ = writeFileAtomic(path, raw, mode)
		if kind == KindSystemd {
			_, _ = runInitCmd("systemctl", "daemon-reload")
		}
		return nil, fmt.Errorf("迁移后校验失败（迁移前服务为 active），已回滚 %s 并保留备份 %s", path, backup)
	}
	return []string{fmt.Sprintf("已迁移服务脚本 %s → %s（备份 %s），重启服务后生效", path, managedTemplateVersion, backup)}, nil
}

func renderUnit(kind Kind, bin, dir string) string {
	switch kind {
	case KindSystemd:
		return renderSystemdUnit(bin, dir)
	case KindOpenRC:
		return renderOpenRC(bin, dir)
	}
	return ""
}

// unitActive 判断服务当前是否在运行（未安装/已停止都算 false）。
func unitActive(kind Kind) bool {
	switch kind {
	case KindSystemd:
		out, err := runInitCmd("systemctl", "is-active", "argoz")
		return err == nil && strings.TrimSpace(string(out)) == "active"
	case KindOpenRC:
		_, err := runInitCmd("rc-service", "argoz", "status")
		return err == nil
	}
	return false
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".argoz-unit-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ServiceDiff 并排显示已安装脚本与当前模板的差异。
func ServiceDiff(bin, dir string) error {
	text, err := unitDiffText(bin, dir)
	if err != nil {
		return err
	}
	fmt.Print(text)
	return nil
}

func unitDiffText(bin, dir string) (string, error) {
	kind := detectKindFn()
	if kind == KindNone {
		return "", errors.New("未检测到 systemd/OpenRC 服务脚本")
	}
	path := unitPaths[kind]
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("未找到已安装的服务脚本 %s: %w", path, err)
	}
	installed := string(raw)
	instBin, instDir := parseUnitPaths(kind, templateBody(installed))
	if instBin == "" {
		instBin = bin
	}
	if instDir == "" {
		instDir = dir
	}
	current := renderUnit(kind, instBin, instDir)

	var b strings.Builder
	fmt.Fprintf(&b, "已安装: %s\n", path)
	fmt.Fprintf(&b, "当前模板: %s（按 %s / %s 渲染）\n\n", managedTemplateVersion, instBin, instDir)
	leftW := 46
	fmt.Fprintf(&b, "%-*s | %s\n", leftW, "已安装", "当前模板")
	b.WriteString(strings.Repeat("-", leftW) + "-+-" + strings.Repeat("-", leftW) + "\n")
	for _, row := range sideBySide(strings.Split(installed, "\n"), strings.Split(current, "\n")) {
		fmt.Fprintf(&b, "%s | %s\n", padRunes(row[0], leftW), truncRunes(row[1], leftW))
	}
	return b.String(), nil
}

// sideBySide 按 LCS 对齐两份文本，返回 [左侧, 右侧] 行对。
func sideBySide(a, b []string) [][2]string {
	n, m := len(a), len(b)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var out [][2]string
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			out = append(out, [2]string{a[i], b[j]})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			out = append(out, [2]string{a[i], ""})
			i++
		default:
			out = append(out, [2]string{"", b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, [2]string{a[i], ""})
	}
	for ; j < m; j++ {
		out = append(out, [2]string{"", b[j]})
	}
	return out
}

func padRunes(s string, w int) string {
	n := len([]rune(s))
	if n >= w {
		return truncRunes(s, w)
	}
	return s + strings.Repeat(" ", w-n)
}

func truncRunes(s string, w int) string {
	r := []rune(s)
	if len(r) <= w {
		return s
	}
	if w <= 1 {
		return string(r[:w])
	}
	return string(r[:w-1]) + "…"
}
