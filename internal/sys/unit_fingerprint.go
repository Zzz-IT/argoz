package sys

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
)

// 服务脚本指纹：模板头部写入 `# argoz:managed <version> sha256:<hex-of-body>`，
// 用于区分「官方安装的旧模板」与「用户自己改过的脚本」，只对前者做安全迁移。

const (
	managedPrefix      = "# argoz:managed "
	defaultTemplateBin = "/usr/local/bin/argoz"
	defaultTemplateDir = "/usr/local/etc/argoz"
)

// ManagedTemplateVersion 是写进服务脚本头部的版本号，必须与二进制版本一致。
// main 启动时用 config.Version（发布时由 ldflags 注入）覆盖它；默认值只用于
// 本地开发与单测。
var ManagedTemplateVersion = "v1.6.2"

// unitTemplate 是一份官方服务脚本模板正文（不含指纹头）。
type unitTemplate struct {
	Version string
	Kind    Kind
	Body    string
}

// historicalOpenRCV151 是 v1.5.1 及更早版本安装的官方 OpenRC 模板
// （need net + 固定 GOMEMLIMIT）。只用于识别旧安装，不参与生成。
const historicalOpenRCV151 = `#!/sbin/openrc-run
description="argoz - Argo WebSocket relay"
command="/usr/local/bin/argoz"
command_args="-d"
supervisor="supervise-daemon"
respawn_delay=3
respawn_max=0
pidfile="/run/argoz.pid"
output_log="/var/log/argoz.log"
error_log="/var/log/argoz.log"

export GOMEMLIMIT=96MiB
export GOGC=50

depend() {
    need net
    after firewall
    use dns
}
`

// templateBody 去掉指纹头后的正文；没有指纹头时原样返回。
func templateBody(raw string) string {
	lines := strings.Split(raw, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, managedPrefix) {
			return strings.Join(append(append([]string{}, lines[:i]...), lines[i+1:]...), "\n")
		}
	}
	return raw
}

func bodyHash(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// historicalOpenRCV151Rendered 是旧模板按默认路径渲染后的正文
// （旧版安装时会把 command_args 改成带 -dir 的形式）。
func historicalOpenRCV151Rendered(bin, dir string) string {
	s := strings.Replace(historicalOpenRCV151, `command="/usr/local/bin/argoz"`, `command="`+bin+`"`, 1)
	return strings.Replace(s, `command_args="-d"`, `command_args="-d -dir `+shellArg(dir)+`"`, 1)
}

// officialUnitTemplates 返回当前模板 + 最近几版历史模板（均为默认路径渲染后的正文）。
// 新版本发布时在列表里追加一项即可；判定与迁移共用这一张表。
func officialUnitTemplates() []unitTemplate {
	return []unitTemplate{
		{ManagedTemplateVersion, KindSystemd, templateBody(renderSystemdUnit(defaultTemplateBin, defaultTemplateDir))},
		{ManagedTemplateVersion, KindOpenRC, templateBody(renderOpenRC(defaultTemplateBin, defaultTemplateDir))},
		{"v1.5.1", KindOpenRC, historicalOpenRCV151Rendered(defaultTemplateBin, defaultTemplateDir)},
	}
}

func isOfficialUnitBody(kind Kind, body string) bool {
	h := bodyHash(body)
	for _, t := range officialUnitTemplates() {
		if t.Kind == kind && bodyHash(t.Body) == h {
			return true
		}
	}
	return false
}

// parseManagedHeader 从已安装脚本里解析指纹头（版本 + 正文哈希）。
func parseManagedHeader(raw string) (version, hash string, ok bool) {
	for _, line := range strings.Split(raw, "\n") {
		if !strings.HasPrefix(line, managedPrefix) {
			continue
		}
		for _, f := range strings.Fields(strings.TrimPrefix(line, managedPrefix)) {
			if strings.HasPrefix(f, "sha256:") {
				hash = strings.TrimPrefix(f, "sha256:")
				continue
			}
			if version == "" {
				version = f
			}
		}
		return version, hash, true
	}
	return "", "", false
}

// isCurrentUnitHeader 判定已安装脚本是否为当前版本的正确模板：
// 头部版本等于当前二进制版本，且正文哈希与正文一致。
func isCurrentUnitHeader(raw string) bool {
	v, h, ok := parseManagedHeader(raw)
	return ok && v == ManagedTemplateVersion && h == bodyHash(templateBody(raw))
}

// canonicalUnitBody 把已安装脚本里的二进制/数据目录还原成模板默认值，
// 这样自定义安装路径也能和官方模板正文比较。
func canonicalUnitBody(kind Kind, body, bin, dir string) string {
	type repl struct{ from, to string }
	var pairs []repl
	add := func(actual, def string) {
		if actual == "" || actual == def {
			return
		}
		// systemd 会给带空格的路径加双引号，先整体还原成不带引号的默认值；
		// openrc 模板本身带引号，只需替换路径本体，保留引号。
		if kind == KindSystemd {
			pairs = append(pairs, repl{`"` + actual + `"`, def})
		}
		pairs = append(pairs, repl{`'` + actual + `'`, def}, repl{actual, def})
	}
	add(bin, defaultTemplateBin)
	add(dir, defaultTemplateDir)
	// 长的先替换，避免目录是二进制路径前缀时互相破坏。
	sort.Slice(pairs, func(i, j int) bool { return len(pairs[i].from) > len(pairs[j].from) })
	out := body
	for _, p := range pairs {
		out = strings.ReplaceAll(out, p.from, p.to)
	}
	return out
}

// parseUnitPaths 从已安装脚本里取出二进制路径与数据目录。
func parseUnitPaths(kind Kind, body string) (bin, dir string) {
	switch kind {
	case KindSystemd:
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "ExecStart=") {
				continue
			}
			fields := strings.Fields(strings.TrimPrefix(line, "ExecStart="))
			if len(fields) > 0 {
				bin = strings.Trim(fields[0], `"'`)
			}
			dir = flagValue(fields, "-dir")
		}
	case KindOpenRC:
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "command=") {
				bin = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "command=")), `"'`)
			}
			if strings.HasPrefix(line, "command_args=") {
				args := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "command_args=")), `"'`)
				dir = flagValue(strings.Fields(args), "-dir")
			}
		}
	}
	return bin, dir
}

func flagValue(fields []string, flag string) string {
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == flag {
			return strings.Trim(fields[i+1], `"'`)
		}
	}
	return ""
}

// stampUnit 给渲染后的正文加上指纹头（哈希覆盖正文本身）。
// OpenRC 脚本的 shebang 必须留在第一行，指纹头插在它后面。
func stampUnit(kind Kind, body string) string {
	header := managedPrefix + ManagedTemplateVersion + " sha256:" + bodyHash(body)
	if kind == KindOpenRC && strings.HasPrefix(body, "#!") {
		if i := strings.IndexByte(body, '\n'); i >= 0 {
			return body[:i+1] + header + "\n" + body[i+1:]
		}
	}
	return header + "\n" + body
}
