package sys

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"argoz/internal/logx"
)

// 服务脚本迁移的触发时机：daemon 启动后异步执行一次。
// 升级流程由「旧版本二进制」执行，它不认识新版本的迁移逻辑；把迁移挂到
// 新版本自己的首次启动上，才能让 <v1.6.0 的机器一次升级到位。
// 每个二进制版本最多尝试一次，记录在 <数据目录>/units_migrated.json，
// 因此不会在重启循环里反复改写系统文件。

const unitMigrationStateFile = "units_migrated.json"

type unitMigrationRecord struct {
	Version string `json:"version"`
	Result  string `json:"result"`
	At      string `json:"at,omitempty"`
}

func readUnitMigrationRecord(path string) (unitMigrationRecord, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return unitMigrationRecord{}, false
	}
	var rec unitMigrationRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return unitMigrationRecord{}, false
	}
	return rec, true
}

// EnsureUnitsMigratedOnce 供 daemon 启动后的后台 goroutine 调用：
// root + 有已安装 unit + 当前版本未记录过 才执行迁移；任一不满足都写一条
// 可见日志（非 root 为 warn），并把结果记入 units_migrated.json。
// 迁移失败时 MigrateManagedUnits 已回滚脚本；这里记录 failed，同一版本不再重试。
func EnsureUnitsMigratedOnce(dataDir string) {
	statePath := filepath.Join(dataDir, unitMigrationStateFile)
	if rec, ok := readUnitMigrationRecord(statePath); ok && rec.Version == ManagedTemplateVersion {
		logx.LogDebug("服务脚本迁移：%s 已处理过（%s），跳过", rec.Version, rec.Result)
		return
	}
	record := func(result string) {
		rec := unitMigrationRecord{
			Version: ManagedTemplateVersion,
			Result:  result,
			At:      time.Now().Format(time.RFC3339),
		}
		if data, err := json.Marshal(rec); err == nil {
			_ = writeFileAtomic(statePath, data, 0o600)
		}
	}

	if goosFn() != "linux" {
		logx.LogDebug("服务脚本迁移：非 Linux 平台，跳过")
		record("skipped:not-linux")
		return
	}
	if euidFn() != 0 {
		logx.LogWarn("服务脚本迁移：当前非 root，跳过（需要 root 才能更新 /etc 下的服务脚本）")
		record("skipped:not-root")
		return
	}
	kind := detectKindFn()
	path, has := unitPaths[kind]
	if kind == KindNone || !has {
		logx.LogDebug("服务脚本迁移：未使用 systemd/OpenRC，跳过")
		record("skipped:no-init")
		return
	}
	if _, err := os.Stat(path); err != nil {
		logx.LogDebug("服务脚本迁移：未发现已安装脚本 %s，跳过", path)
		record("skipped:no-unit")
		return
	}

	lines, err := MigrateManagedUnits(dataDir)
	if err != nil {
		logx.LogWarn("服务脚本迁移失败（%s 不再重试）：%v", ManagedTemplateVersion, err)
		record("failed:" + err.Error())
		return
	}
	result := "ok"
	for _, l := range lines {
		if strings.Contains(l, "不是官方模板") {
			result = "skipped:user-edited"
			logx.LogWarn("服务脚本迁移：检测到用户自定义脚本，未覆盖；新模板已写入 %s.new", path)
			continue
		}
		logx.LogInfo("服务脚本迁移: %s", l)
	}
	record(result)
}
