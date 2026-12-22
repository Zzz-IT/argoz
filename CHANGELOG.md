# Changelog

本项目遵循 [Semantic Versioning](https://semver.org/lang/zh-CN/) 与 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/) 格式。

## [1.6.4] - 2026-12-23

### 新增

- **自动设置 cgroup v2 `memory.high` 软上限**：daemon 启动时与每 5 分钟自检时读取 `memory.max`，若为有限值则把 `memory.high` 设为 75%（128MiB 容器 → 96MiB）；已被外部设为更低值时不覆盖，写失败只打 debug。软上限让内核先回收 page cache/节流而不是 OOM kill，实测 `memory.current` 从 132.9MB 降到 80–88MB。
- **cloudflared 子进程 GOMEMLIMIT**：按 cgroup 有效上限推导（上限/3 向下取整到 8MiB，夹到 24–96MiB；128MiB → 40MiB），只设 `GOMEMLIMIT`、不改 `GOGC`，外部已设置时不覆盖，启动时 debug 打印实际值。

### 变更

- **OOM 后快速拉起**：`oomRetryDelay` 从 3min→6→12→24min 改为 **5s → 15s → 60s → 5min 封顶**（保留 ±20% 抖动与稳定 10 分钟清零），云端节点被内核杀掉后秒级重连。
- **内存吃紧时暂停后台自更新**：后台本体更新的每一轮在 `memory.current ≥ memory.high 的 90%` 或有效可用内存 <24MB 时跳过并打 debug，避免几十 MB 更新包把容器顶到 OOM；手动 `argoz update` 不受限制。
- `DaemonInfo` 增加 `memory_high_mb`，面板可看到软上限当前值。

## [1.6.3] - 2026-12-19

### 修复

- **page cache 被当成已用内存**：cgroup 容器的 `memory.current` 含可回收 page cache（现场 128MB 容器里 127MB 有 88MB 是缓存），旧逻辑按 `max-current` 算可用只剩 1MB，触发 `ServeHTTP` 的 503 `low memory`。现在读取 `memory.stat` 的 `inactive_file`（v1 `total_inactive_file`）作为保守可回收量，`EffectiveAvailableMB` 改为 `max - (current - reclaimable)` 再与 `MemAvailable` 取 min。纯只读，非 Linux 回退不变。
- **memory_mode=normal 被 OOM 降级强行覆盖**：旧实现 `OOMDegrade()` 无视配置直接切进低内存基线并降低连接准入，导致「配了 normal 却 503 且要重启」。现在 OOM 事件按配置模式分流：`normal` 只做不改变准入的清理（关闭 UDP 会话、记录事件），绝不置低内存标志、不降连接预算；`auto/low` 才进入低内存基线（auto 可自动恢复）。
- **低内存降级无法自动退出**：`lowMemoryProfile` 一旦被 OOM 降级置真就没有复位路径，必须重启进程。现在每 5 分钟评估一次：有效可用内存 ≥ `max(48MB, 有效上限/4)` 且连续 3 次采样达标时，清除降级标志与 OOM 连接上限、按 `memory_mode` 还原用户原始 Settings（连接预算、UDP 能力）、恢复默认 GC 参数，并打「已恢复低内存降级 → normal」日志。显式 `memory_mode=low` 不会被自动退出；恢复过程不重启进程、不断开连接。
- **cloudflared 错误摘要把 INFO 横幅当错误**：`summariseCloudflared` 改为只从输出尾部倒序找真正的错误行（`ERR/FTL/error=/failed/panic` 等），找不到就返回「cloudflared 退出（无错误输出）：<退出状态>」，不再把 `INFO ... PASS API is reachable` 当成错误显示。
- **面板显示已恢复的历史错误**：`Statuses()` 在隧道 up 时清空历史错误与重试计划；节点列表与详情只在非 up 状态展示错误，up 时最多显示灰色「累计重连 N 次」。设置页内存模式行附带运行期状态（`oom-degraded` / `auto-low` / `config-low`）。

### 变更

- `sys.MemInfo` 新增 `CgroupReclaimableMB`；`DaemonInfo` 新增 `memory_mode`、`memory_state`（normal / config-low / auto-low / oom-degraded）与最近一次降级/恢复的 `memory_event_at` / `memory_event`，面板设置页展示。

## [1.6.2] - 2026-12-09

### 修复

- **服务脚本迁移改到「新版本首次启动」**：升级的执行者是旧版本二进制，它不认识迁移逻辑，所以 <v1.6.0 升到 v1.6.x 需要跑两次 `argoz update --force`。现在 daemon 启动后（RPC/心跳就绪之后）在后台 goroutine 里执行一次 `EnsureUnitsMigratedOnce`，与升级路径共用 `MigrateManagedUnits`；每个二进制版本最多尝试一次，结果记入 `<数据目录>/units_migrated.json`，不会在重启循环里反复改写系统文件。**v1.6.2 起不再需要跑两次。**
  - 非 root / 未使用 systemd·OpenRC / 未安装脚本 / 用户改过脚本都会写明确日志（非 root 为 warn，面板可见），不再静默跳过。
  - 迁移失败由 `MigrateManagedUnits` 立即回滚脚本，结果记 `failed`，同一版本不再重试。
  - 迁移成功后不重启服务，脚本改动下次重启生效。
- **脚本头部版本与二进制版本一致**：`managedTemplateVersion` 常量换成 `sys.ManagedTemplateVersion`，main 启动时用 `config.Version` 覆盖；「已是当前模板」判定改为「头部版本 == 当前版本且正文哈希一致」，版本不同即使正文相同也会刷新头部（旧 v1.6.0 头部会被改写为当前版本）。

## [1.6.1] - 2026-12-09

### 修复

- **OpenRC 服务脚本指纹头把 shebang 顶掉，导致 rc-service exec format error**：v1.6.0 把 `# argoz:managed ...` 写在 `#!/sbin/openrc-run` 之前，`rc-service argoz status` 立即报 `Failed executing '/etc/init.d/argoz': Exec format error`，自动迁移因此校验失败并回滚（现场升级时发现）。现在指纹头固定插在 shebang 之后；`templateBody` 按行移除指纹头，systemd/OpenRC 渲染与历史模板比对逻辑不变。
- 新增回归断言：OpenRC 模板与迁移结果的首行必须是 shebang，第二行才是指纹头。

## [1.6.0] - 2026-12-09

### 修复

- **L4 资源自检误杀 daemon（现场 17 次自愈退出）**：旧判据是「当前值 - 窗口最早值 ≥200」，流量突发让窗口起点落在谷底时必然误判。现在改为：
  - 用**窗口内最小值**（地板）对比进程启动以来的最低基线，突发会回落、不会触发；
  - 判定前按活跃连接数扣除正常增长（goroutine ≈ 3/连接、fd ≈ 2/连接 + 固定余量）；
  - 需要**连续 3 个窗口（约 15 分钟）**地板持续抬升才告警，告警时先落 `goroutine-<时间>.pprof` 到数据目录（保留最近 5 份），**不退出进程**；
  - 只有连续 6 个窗口仍持续抬升才把「优雅退出交 systemd/OpenRC」作为最后手段，退出前同样已落 profile；非守护模式永不因此退出。

### 新增

- **服务脚本按指纹安全自动迁移**：`argoz.service` / `argoz.openrc` 模板头部写入 `# argoz:managed <version> sha256:<hex-of-body>`；二进制内嵌「当前 + 最近几版」官方模板哈希表（`officialUnitTemplates`，新版本只追加一项）。`argoz update`（含后台自更新）替换二进制成功后，用**新二进制**执行 `argoz service migrate-units`：
  - 已安装脚本命中任一官方历史模板 → 重写为新模板（保留原安装路径；systemd 补 `daemon-reload`，OpenRC 保留运行级别），提示重启生效。
  - 未命中（用户改过）→ 不改动文件，写 `<unit>.new` 提示比对。
  - 事务性：改写前备份 `<数据目录>/unit.bak`，改写后用 `systemctl is-active` / `rc-service argoz status` 校验，失败立即回滚并告警；仅 root 且存在已安装脚本时才尝试。
  - 新增 `argoz service diff`：并排显示已安装脚本与当前模板差异。
- **退避探测目标改为隧道自身边缘**：临时隧道探 `<domain>:443`，固定隧道从 Token 解出 tunnelID 后探 `<tunnelID>.cfargotunnel.com:7844`，都拿不到才回退 `1.1.1.1:443`；连续 20 次探测失败（约 5 分钟）自动停探，只保留定时器并写一条 debug。设置页新增「13 退避探测」「14 探测目标」（`probe_enabled` / `probe_target`）。
- **crontab 兜底改为确认后写入**：有 tty 时先列出两行并要求确认；无 tty 只打印不写。写入前把整份 root crontab 备份到 `<数据目录>/crontab.bak.<时间戳>`（保留最近 5 份），并记录安装后内容；卸载时当前 crontab 与安装后一致则整体还原（安装前没有 crontab 则整体删除），否则只删除本程序的两行标记。

### 变更

- 配置升到 v4：老配置补齐 `probe_enabled=true` 默认值。

## [1.5.2] - 2026-12-09

### 修复

- **stderr 文本误判导致节点永久停试（LXC 主因）**：`classifyFailureText` 不再把 cloudflared 输出里的 `permission denied` / `operation not permitted` / `segmentation fault` 等文本判为 `tunnelFailureBinaryFatal`。这些文本在非特权 LXC 里常来自瞬时的 EPERM/EACCES，现在归为可重试的 `tunnelFailureBinarySuspect`：先按原阶梯退避，连续 5 次后转入 20 分钟低频重试，**永不彻底停止**，日志明确写出降级原因。只有 `os/exec` 真的无法执行（`cmd.Start` 的 ENOEXEC/EACCES/ENOENT，或 `artifact.IsFatalBinaryError` 判定的文件损坏）才保留永久停试。artifact 下载校验语义不变。
- **长退避期间没有提前唤醒**：L3 端到端探针只在 `state=="up"` 时运行，down/degraded 节点网络恢复后最长仍要等满一个退避周期。`waitRetry` 在 ≥30s 的退避里每 15s 做一次 3s TCP dial（`1.1.1.1:443`，低成本可达性检查），探测到恢复立即重试，日志与面板能看到原计划时间与实际等待。
- **`isHardFail` 过宽**：移除 `unauthorized`、`failed to unmarshal` 等宽泛子串，只保留 `1033` / `tunnel not found` / `no such tunnel` / `invalid tunnel secret` / `invalid token` 这些明确的隧道级错误，避免边缘瞬时错误直接跳到最长档。
- **Pdeathsig 误杀 cloudflared**：`Pdeathsig` 实际按「创建子进程的 OS 线程」投递，Go 运行时回收 M 会提前触发。`Tunnel.runOnce` 与 `runSupervisor` 现在用 `runtime.LockOSThread` 把子进程生命周期固定在当前线程（保留孤儿保护，代价是每条活跃隧道一个 OS 线程）。

### 新增

- **无 init 自守护兜底**：`argoz service install` 在既无 systemd 也无 OpenRC 时不再报错退出，改为安装持久化触发（root crontab 的 `@reboot` + 每分钟两条带唯一标记 `argoz-supervise-ensure` 的记录，其次 `/etc/rc.local`）；两者都没有时打印可直接复制的手工方案并明确失败，不假装成功。
- **`argoz supervise --ensure`**（隐藏子命令）：幂等——supervisor 锁存活则立即退出 0，否则脱离终端（`Setsid`）拉起 `-supervise`，日志落到数据目录 `supervisor.log`。
- **`service status` 新增兜底与进程信息**：报告无 init 兜底是否在位（crontab / rc.local / 未安装）、supervisor 与 daemon 的 pid；`service uninstall` 会移除 crontab 标记行与 rc.local 兜底行。

### 优化

- **OpenRC 模板适配精简 LXC**：`depend()` 的 `need net` 改为软依赖 `use net`，容器里没有 `net` 服务提供者时 `rc-service argoz start` 仍能成功；移除硬编码的 `GOMEMLIMIT=96MiB` / `GOGC=50`，改由程序内 `ConfigureMemory` 按 cgroup 有效上限推导（64MB 容器不再被固定成 96MiB）。
- **OpenRC 启动失败可诊断**：`rc-service argoz restart` 失败时，错误信息带上 `rc-service argoz status` 输出、常见原因（net 依赖缺失 / 数据目录不可写 / 端口占用 / 二进制不可执行）与可执行的修复建议；`rc-update add` 失败也单独说明。

### 文档

- **退避阶梯描述更正**：README 与 CHANGELOG 里的 `2s→4s→8s→3min×20→60min` 与实际代码不符（`ultra` 自 v1.3.3 起已是 10 分钟），统一改为 `2s→4s→8s→3min×20→10min`；并补上「疑似权限/二进制文本连续 5 次后转 20 分钟低频重试、不会停试」。下方 v1.3.0 历史条目保留原文并标注当前值。

## [1.5.1] - 2026-11-15

### 新增

- **后台自更新（正常模式）**：设置页新增 `11 本体自更新` / `12 CF 自更新`，默认开启，低内存模式下两项直接隐藏。
  - **本体**由 argoz 自行检查：每日一次，**先下载安装、空闲时再重启**（WS 连接与 UDP 会话都计入忙碌判定），一直有流量最多等 7 天强制生效。检查/安装失败按 `1h→2h→4h→6h` 退避，成功回到 24h。状态落盘到 `update_state.json`，跨 daemon 重启保留。非 Linux / 非 amd64·arm64 平台直接跳过，不再每小时重试报错。
  - **升级验证与自动回滚**：新版本记为「待验证」，稳定运行 3 分钟才确认；同一版本连续启动 2 次仍未确认则自动回滚到最近备份并重启，避免无人值守时陷入崩溃—重启循环。
  - **cloudflared** 交给其自带自更新：开启后不再传 `--no-autoupdate`，由 cloudflared 按自身周期（默认 24h）检查替换；关闭则恢复 `--no-autoupdate`，版本完全由 `argoz update --component cloudflared` 控制。开关变更在下次隧道启动/重连时生效。
  - 孤儿清理不再依赖 `--no-autoupdate` 作为识别标志：新增 `isOurCloudflared`，按「cloudflared + tunnel 子命令 + `--url`/`--token`」识别；pidfile 路径还会先按节点 ID 精确匹配，避免 PID 复用时误杀。
  - 新增 `argoz update --status`：展示当前通道、低内存状态、两项开关、下次检查时间、连续失败原因与待验证版本；面板「7 本体维护」新增 `8 后台自更新状态` 展示同一份信息。
- **发布签名校验（Ed25519）**：发布流水线可用私钥对 `checksums.txt` 生成 `checksums.txt.sig`，客户端用通过 ldflags 注入的内置公钥强制校验；缺失或不匹配直接拒绝升级。未注入公钥的构建跳过校验，保持对旧发布产物的兼容。签名工具为 `tools/sign`，仅依赖标准库。未配置私钥时不会生成签名文件（GitHub 拒绝 0 字节资产）。
- **配置 v3 迁移**：旧配置没有 `auto_update_self` / `auto_update_cloudflared`，反序列化后是零值 false，与「默认开启」不符。`fixup()` 升到 v3 时按当前机器的默认基线补齐（小内存机器仍为 false），已是 v3 的配置不再改写，用户手动关闭会被保留。
- **低内存模式固定手动**：低内存基线默认关闭两个开关；运行期（含 OOM 降级后）跳过本体检查，且**无论配置如何都强制给 cloudflared 传 `--no-autoupdate`**——面板此时隐藏开关，靠配置取值会让用户既关不掉又挡不住下载。

### 变更

- 后台自更新只在 release 通道执行：发布构建由 CI 注入 `config.Channel=release`，本地 `go build`（dev）不参与，避免开发构建被发布版覆盖。
- 后台自更新固定使用官方仓库，忽略 `ARGOZ_REPO`；手动 `argoz update` 仍支持该变量。
- 面板 RPC 在 `Decode` 失败时重连重试一次，避免 daemon 自更新重启期间报一次「读取 daemon 响应失败」。

## [1.4.1] - 2026-11-11

### 修复

- **daemon 自愈退出会留下陈旧 lock/socket/心跳**：资源泄漏检测不再在 goroutine 里直接 `os.Exit`，改为向 main 上报 fatal，由 main 正常返回并执行 defer 清理；`Shutdown` 改为幂等。
- **僵尸进程导致 daemon 无法重启**：Linux 下 `/proc/<pid>/stat` 状态为 `Z`/`X` 视为死亡；锁文件新增 `.meta` 记录 pid 启动 ticks，能接管僵尸锁和 PID 复用后的陈旧锁，并清理旧 RPC socket/addr。
- **升级/自守护路径同样跳过清理**：supervisor、update 的退出路径不再 `os.Exit`，改为返回错误或 `RequestExit`；`ReloadSelf` 失败时恢复实例锁。
- **保活复查**：supervisor 连续秒退使用 2s→5s→15s→30s 退避，稳定运行 1 分钟后复位；信号处理只关闭一次 done channel；低内存下 L4 自检降频到 10 分钟。

## [1.4.0] - 2026-01-08

### 新增

- **cgroup 内存感知**：`internal/sys` 新增 `MemInfo` / `ReadMemInfo`，覆盖 cgroup v1 + v2 与非 Linux 兜底。读取 `memory.max` / `memory.current` / `memory.events`（`oom_kill` 累计）与 statfs inode 信息，`EffectiveLimitMB()` / `EffectiveAvailableMB()` 给出「有效内存上限」而非裸 MemTotal——容器被限到 64MB 而宿主 16GB 时也能正确判定低内存。
- **低内存判定按 cgroup 上限优先**：`config.detectTotalMemoryMB` 与 `doctor` 自检都改用有效上限，避免容器里自检说「内存充足」但实际已启用低内存模式。
- **自检新增 4 个检查项**：cgroup 内存限制（用量 ≥80% 告警）、OOM 事件（`oom_kill` 累计 >0 告警）、磁盘 inode（可用 <4096 告警）、出口连通性（探测公共 DNS:53，离线降级为 warn 不影响 Healthy）。`DoctorReport` 新增 `cgroup_max_mb` / `cgroup_current_mb` / `oom_kills` / `inodes_free` / `inodes_total` 五个字段。
- **`oom-recover` 修复动作**：面板识别该动作并给出中文映射「OOM 后降低负载」；`core.Repair` 实现为调用 `OOMDegrade()` 生成动作清单，无 OOM 事件时也返回可见反馈。
- **OOM 事件驱动降级**：`runtimeLoop` 周期调用 `OOMDegrade()`，`oom_kill` 增长时切换低内存策略并关闭各节点 UDP 会话。`StartHealth` 幂等注册引擎级 UDP 清理钩子。
- **Go 1.27**：`go.mod` 从 `go 1.22` 提到 `go 1.27`，CI / Release workflow 同步到 `go-version: '1.27'`。

### 优化

- **GC 堆上限按 cgroup 推导**：低内存模式下 `debug.SetMemoryLimit` / `GOMEMLIMIT` 从固定 40MB/32MiB 改为有效内存上限的 75%（夹到 16–512 MiB），避免小容器顶到 cgroup 上限被 OOM kill、大容器过度约束 GC。`GOGC=50` 不变。
- **热路径减负（低内存档位）**：WS relay 缓冲 16KB→4KB、WS 帧上限 1MB→256KB、cloudflared 日志扫描缓冲 64KB/1MB→16KB/256KB、tail 行数 40→20、UDP 读缓冲 64KB→4KB、UDP socket 读写缓冲 64KB→16KB。缓冲池按档位分池，旧长度 buffer 自然淘汰不混池。
- **连接准入**：`ServeHTTP` 建连前调 `ConnectionBudgetOK`，低内存超预算时返回 503 并保留已有连接。
- **UDP `touch` 时间戳粗化**：距上次写 >1s 才更新，减少热路径原子写争用；idle 回收最多延迟 1s，可接受。
- **探针降频**：低内存模式下 L1 间隔放大 2 倍（15s→30s）、L3/sweep 轮次模数放大 4 倍，探针本身不成为内存/CPU 压力来源；L1/L3 判定语义不变。
- **`artifact.SkipHash`**：调用方已知 SHA256 时跳过全文件重算，直接复用已知哈希；未知哈希仍走全文件校验，不改变默认行为。
- **日志轻量化**：`logx.SetLowMemory` 低内存时轮转阈值 5MB→1MB；写入行改惰性拼接，文件不可写或等级被过滤时不产生额外字符串分配。

### 修复

- **supervisor 崩溃退避**：稳定运行 ≥1min 视为健康、清零计数并复位 1s 退避；连续秒退按 2s→5s→15s→30s 拉长，避免刷屏与反复抢锁。
- **孤儿进程组清理**：`terminatePID` 改为对进程组发信号（`Kill(-pid)`），配合 `setProcessGroup` 让 cloudflared 自成进程组，避免只杀主进程留下孙进程继续占隧道端口。
- **heartbeat 低内存不漏写**：心跳写入失败或检测到 OOM 时打告警但**仍然继续写**，避免 `HeartbeatStale` 误判 daemon 死亡触发 supervisor 重启风暴。
- **`config_test.go` 格式串笔误**：两处 `Fatalf` 的 `%v` 被写成 `%<tab>v`，`go vet` 报 unknown verb，CI 会红。

## [1.3.6] - 2026-10-30

### 新增

- **mihomo VLESS UDP（可选）**：新增 `UDP 转发` 设置开关、`UDP 空闲` 和 `UDP 会话上限`；默认关闭，只支持 mihomo 标准 VLESS UDP（`cmd=0x02`），不支持 XUDP/mux。
- UDP 按每流独立 VLESS/WS 连接处理，使用已连接 UDP socket、64KB 缓冲和 32 个默认会话上限，避免 128MB VPS 内存和 fd 压力。
- 统一资源管理：argoz / cloudflared 共用缓存、跨进程锁、SHA256/ELF 校验、原子安装、备份与失败冷却。
- 事务化升级：下载超时与断点、替换前备份、替换后健康验证、失败回滚。
- 自检与修复页：只读检查 daemon/RPC、二进制权限、配置、Alpine 依赖、内存、磁盘和端口；用户确认后执行有限修复。
- 本体维护页：argoz 与 cloudflared 分开检查更新、升级、强制重装和查看版本/路径/缓存。
- 低内存模式：总内存不超过 96MB 时自动降低并发、UDP 会话和 GC 目标。
- 启动顺序修复：daemon 先启动 RPC/心跳，再初始化节点；环境检查后台执行。

### 修复

- **永久性 cloudflared 错误不再无限重试**：permission/ELF/segfault 归类为二进制致命错误，停止自动重试并提示修复；OOM 使用更长退避。
- **Alpine 环境检查不再虚报成功**：逐包安装并验证实际文件，gcompat 或安装失败只告警。
- **安装脚本幂等**：已有健康二进制时跳过下载，只有 `--force` 才强制重装。

### 说明

- `mihomo` 需要设置 `udp: true`；建议单独 UDP outbound + 规则选择性使用，DNS 优先 DoH/DoT。

## [1.3.5] - 2026-10-23

### 新增

- **守护进程自愈重启**：面板启动时比对 daemon 版本，落后则自动发起原地重启（RPC `reload` → `execve`），**PID 不变**；10 分钟内最多自动重启 2 次，失败才回退到原来的黄色警告。
- **更新后自动生效**：`argoz update` 与面板「检查更新」在无活跃连接时直接 execve 换版本，不再依赖 systemd / OpenRC / supervisor。

### 说明

- execve 仅 Linux 支持；其他平台回退到服务重启或提示手动重启。
- 原地重启前会主动释放 `argoz.lock` 与心跳文件，避免新镜像把自己判为“已有实例”而拒绝启动。
- 有活跃连接时不自动重启，保持流量不中断。

## [1.3.4] - 2026-10-23

### 新增

- **VLESS UDP 转发（实验性，默认关闭）**：实现 VLESS `cmd=0x02`，把 UDP 数据报（`[2B 长度][载荷]`）转成真实 UDP 发出并回填。
  - 每条 VLESS 连接对应一条独立 UDP 会话，互不干扰
  - 64KB 缓冲池、空闲回收、会话数上限、包/字节统计
  - 设置页新增 `7 UDP 转发`、`8 UDP 空闲`（默认 60s）、`9 UDP 会话上限`（默认 32，最大 128）
  - 节点详情页显示 UDP 会话 / 包数 / 字节
  - 生成的 mihomo 片段中 `udp:` 跟随开关；Trojan 恒为 false

### 说明

- 仅支持 **mihomo / sing-box 的标准 VLESS UDP**；不支持 XUDP（`xudp`）、mux
- Trojan UDP（UDP ASSOCIATE）尚未实现
- Cloudflare 隧道本身不支持原生 UDP，此处为 UDP over TCP

## [1.3.3] - 2026-10-23

### 新增

- **心跳与假死检测**：daemon 每 10 秒写 `<数据目录>/argoz.heartbeat`，并发送 systemd `WATCHDOG=1`。
  - systemd 单元改用 `Type=notify` + `NotifyAccess=main` + `WatchdogSec=120`，进程卡死会被系统强杀重启
  - `argoz --supervise` 每 15 秒检查心跳，超过 90 秒未更新即判定假死，强杀后重启

### 调整

- **退避上限从 60 分钟降到 10 分钟**：网络恢复后最多等 10 分钟即可重连，不再可能挂 1 小时。
- **端到端探活提速**：有连接时 60s → **45s**，空闲 180s → **90s**，隧道异常发现更早。

## [1.3.2] - 2026-10-22

### 新增

- **控制通道握手**：新增 `hello` 命令，返回协议版本 + daemon 版本 + pid；面板据此判断对端是否过旧。

### 修复

- daemon 过旧（不支持 `hello`）时，主菜单明确提示「守护进程版本过旧，请执行 argoz service install」，不再静默显示 `进程号 0 · 内存 0B`。
- `argoz update` 在 supervisor 模式下更新完成后主动退出，由父进程拉起新版本；此前只打印提示，daemon 一直跑旧代码。

## [1.3.1] - 2026-10-22

### 修复

- **升级后残留旧 daemon**：`argoz service install` 由 `start` 改为 `restart`（systemd / OpenRC 同步）。此前服务已在运行时 `start` 是空操作，新面板会连到旧版本 daemon，检查更新报 `未知命令: updateCheck`。
- **版本一致性提示**：面板启动时读取 daemon 版本，与自身不一致时在主菜单红字提示并给出重启命令。

## [1.3.0] - 2026-10-22

### 新增

- **快捷命令 `az`**：安装时自动创建 `/usr/local/bin/az -> argoz` 符号链接，输入 `az` 即唤出面板；`install.sh` 与 `argoz service install` 都会补齐，卸载时一并删除（同名非链接文件不覆盖）。
- **内置服务托管**：`argoz service install | status | uninstall`，自动适配 systemd 与 OpenRC；`install.sh` 改为调用该命令，避免两套模板漂移。
- **自更新**：`argoz update` 从 GitHub Release 下载对应架构二进制，校验 SHA256 与 ELF 后原子替换，并尝试重启已安装服务；`argoz update --check` 只检查版本。
- **Alpine 运行时自检**：daemon 启动时检查 `ca-certificates` / `tzdata` / `gcompat`，root 下尝试 `apk add`，非 root 或失败只告警。
- **孤儿 cloudflared 清理**：Linux 下给 cloudflared 与 supervisor→daemon 子进程设置 `Pdeathsig`，daemon 启动时按节点端口 / Token 精确清理遗留进程，不使用宽泛 `pkill -f`。
- **运行状态页（`6`）**：采样 1 秒计算每节点实时上下行速率。
- **检查更新页（`5`）**：查询 GitHub Releases、展示更新说明、一键下载校验替换并重启服务。

### 变更（界面）

- 状态与标签全面中文化：固定隧道 / 临时隧道、运行中 / 未运行 / 启动中 / 降级 / 错误、30 秒 / 5 分钟等；**配置里仍存 `fixed`/`temp`/`vless`**，不影响兼容性。
- 节点列表：按终端宽度自适应（≥96 列显示域名，≥76 列显示协议），15 行分页，`/` 搜索，`r` 刷新。
- 节点详情：超长分享链接主动折行缩进；内容超过一屏时用 `n/p` 翻屏。
- 日志：分页 + 级别过滤（`e` 错误 / `w` 警告 / `i` 信息 / `d` 调试 / `a` 全部 / `g` 最新）。
- 设置页底部显示守护进程进程号、运行时长、内存占用。
- 主菜单改为两行状态（服务 + 守护进程），增加降级告警行与新版本提示行。

### 变更（代码结构）

- 单体 63 个文件拆成 8 个包：`internal/{config,core,rpc,panel,protocol,sys,logx,xutil}`，`main` 仅保留入口（约 190 行）。
- 依赖单向：`panel → rpc → core → 基础包`，无循环。
- 测试随包迁移（config / core / logx / rpc / sys）。
- 版本变量移到 `config.Version`，发布流水线 ldflags 同步更新为 `-X argoz/internal/config.Version`。

### 修复

- 自更新替换二进制后对目标目录执行 fsync，降低掉电丢目录项的风险。
- 非 Alpine 系统缺少 CA 证书时输出明确告警。
- 非 root 运行时，孤儿 cloudflared 清理只处理同用户进程并记录调试日志。
- 降低 daemon 被 `kill -9` 后重复启动 cloudflared、重复隧道的风险。

## [1.2.0] - 2026-10-22

### 变更

- **改为双进程模型**：\`argoz\` 变成纯客户端面板，\`argoz -d\` 是常驻 daemon（跑节点与保活），两者通过本地 socket（unix socket，失败退化本地 TCP）通信。
  - 面板退出不再影响服务；面板崩溃也不会带走节点
  - 面板启动时若没有 daemon，会自动在后台拉起一个
  - 多个面板可以同时连接，写操作由 daemon 串行执行
- 新增 \`argoz --supervise\`：自带看护的父进程，daemon 崩溃后按 1s→30s 退避重启，适合没有 systemd/OpenRC 的容器。
- 单实例锁拆成两把：\`argoz.lock\`（daemon）与 \`argoz-supervisor.lock\`（supervisor），互不干扰。

### 说明

- systemd / OpenRC 仍然直接托管 \`argoz -d\`，不需要 supervisor

## [1.1.2] - 2026-10-22

### 修复

- **多实例互相抢端口**：新增单实例锁 `<数据目录>/argoz.lock`。已有实例在运行时，第二个 `argoz` 会直接退出并提示 `已有 argoz 实例在运行（pid X）`；进程崩溃留下的陈旧锁会自动接管。
  此前反复手动启动会堆出多个进程，它们互相抢占端口并把"顺延后的端口"写回配置，导致端口自己乱跳、8080 永远改不动。
- **端口段允许写单个端口**：`8080-8080` 现在合法（此前要求起始必须小于结束）。
- **端口占用提示更明确**：附带排查命令 `ss -lntp | grep :PORT`。

## [1.1.1] - 2026-10-22

### 修复

- **VLESS 地址类型编号错误**：VLESS 是 `1=IPv4 / 2=域名 / 3=IPv6`，此前误用了 SOCKS5 的编号（`3=域名 / 4=IPv6`），导致所有以域名为目标的 VLESS 连接握手失败，日志报 `handshake: 不支持的地址类型: 2`。
- **固定隧道误报 up**：改为必须收到 cloudflared 的 `Registered tunnel connection`（临时隧道抓到域名亦可）才置为 up；45 秒未注册自动杀掉重试。
- **编辑端口静默顺延**：手改端口冲突时现在明确报错并回滚，不再偷偷换成别的端口。

### 变更

- 默认端口段从 `20000-20100` 放开为 **`1-65535`**，自动分配从 1024 起（避开特权端口），旧配置自动迁移一次。
- 节点详情新增 **`7 自检`**：本地监听 / DNS / 端到端 HTTPS（显示状态码、CF-Ray、响应片段），并提示 CF 路由与 ECH 注意事项。

## [1.1.0] - 2026-10-22

### 变更

- **移除全屏 TUI**：删除 bubbletea / lipgloss 及全部间接依赖，界面回到纯文本行式菜单，**重新变成零第三方依赖**。
- 二进制 8.47MB → 约 7.5MB；常驻内存减少 2~5MB；CI 不再需要下载依赖。
- `--classic` 保留为兼容参数（现在默认就是行式菜单）。

### 新增

- 新建节点支持**手填端口 / WS 路径 / UUID（或密码）**，留空则自动生成，创建前有确认页。
- 节点列表新增「状态 / 连接」列、错误信息与重试倒计时，按 `r` 刷新。
- 详情页显示重启次数与下次重试时间。

### 修复

- 隧道错误提示改为优先提取真正的错误行，不再显示 usage 末尾的 `--help, -h`。

## [1.0.1] - 2026-10-22

### 修复

- **cloudflared 启动参数顺序错误**：`--no-autoupdate` 是全局 flag，必须位于子命令之前。此前写成 `tunnel --no-autoupdate ...`，cloudflared 会以 `flag provided but not defined` 退出，导致**所有隧道都无法建立**、节点长期停留在降级状态。
- **隧道错误提示不可读**：以前取 cloudflared 输出的最后一行，常显示 usage 末尾的 `--help, -h`；现在优先提取真正的错误行（Incorrect Usage / failed / error 等）。
- **TUI 窄窗口错位**：面板宽度少算了边框与内边距，右侧被截断、表格与快捷键条折行。现在按终端宽度自适应：依次收起「域名 → 协议 → 端口」列，页头与页脚按剩余宽度裁剪。
- **节点信息行跑出面板**：错误/重试提示现按面板宽度截断。

## [1.0.0] - 2026-10-22

首个正式版本：把 Argo（Cloudflare Tunnel）与 WebSocket 代理节点合成一个单二进制工具。

### 新增

- **全屏 TUI 面板**（bubbletea + lipgloss）：卡片式布局、状态色、每秒刷新、vim 键位、8 FPS 限帧
- **经典行式菜单**（`--classic`），并在无 TTY（管道/重定向）时自动降级
- **节点即隧道**：新建节点只需回答名称/协议/隧道模式，端口、WS 路径、UUID 全自动生成
- **协议**：VLESS over WS、Trojan over WS，兼容 mihomo / xray / v2rayN / sing-box 客户端
- **隧道模式**：临时隧道（trycloudflare 自动域名，域名漂移自动回写）与固定隧道（Token + 自有域名）
- **链接与 Clash 同源生成**：URI 与 YAML 由同一数据结构渲染，杜绝两处不一致
- **复制能力**：OSC 52 直达系统剪贴板，另可导出到 `nodes.txt`
- **节点编辑**：名称 / 端口 / WS 路径 / UUID（或密码），热生效不重启进程
- **端口自愈**：启动时端口被占用自动顺延并回写配置
- **5 级保活**：连接级 ping、监听级探针、进程级监督、端到端 HTTPS 探针、进程自愈
- **分层重试**：2s → 4s → 8s → 3min×20 → 10min（v1.3.3 起；该版本发布时为 60min），±20% 抖动，稳定运行 10 分钟清零
- **永久错误快通道**：1033 / tunnel not found / Token 无效第二次即转最长档（现为 10 分钟）重试
- **每小时全量巡检**：所有节点重跑 L1 + L3，纠正状态机漂移
- **日志系统**：4 级过滤、5MB 轮转、TUI 模式静音，面板内可查看
- **卸载**：面板 `u`、菜单 `9`、`install.sh --uninstall [--purge]` 三种入口，需输入 DELETE 确认
- **部署**：systemd 与 OpenRC 双支持，开机自启，`GOMEMLIMIT`/`GOGC`/`MemoryMax` 内存护栏
- **cloudflared 三处兜底**：安装脚本预装 / 进程启动预热 / 节点启动兜底（失败缓存 30s）

### 说明

- Argo 隧道仅转发 TCP，因此不支持 UDP 协议（Hysteria2 / TUIC 不在范围内）
- 本地监听为纯 HTTP，TLS 由 Cloudflare 边缘终结，无需任何证书
- 面向 Linux（x86_64 / aarch64），Windows / macOS 仅用于开发调试

[Unreleased]: https://github.com/Zzz-IT/argoz/compare/v1.4.1...HEAD
[1.4.1]: https://github.com/Zzz-IT/argoz/releases/tag/v1.4.1
[1.4.0]: https://github.com/Zzz-IT/argoz/releases/tag/v1.4.0
[1.3.6]: https://github.com/Zzz-IT/argoz/releases/tag/v1.3.6
[1.3.5]: https://github.com/Zzz-IT/argoz/releases/tag/v1.3.5
[1.3.4]: https://github.com/Zzz-IT/argoz/releases/tag/v1.3.4
[1.3.3]: https://github.com/Zzz-IT/argoz/releases/tag/v1.3.3
[1.3.2]: https://github.com/Zzz-IT/argoz/releases/tag/v1.3.2
[1.3.1]: https://github.com/Zzz-IT/argoz/releases/tag/v1.3.1
[1.3.0]: https://github.com/Zzz-IT/argoz/releases/tag/v1.3.0
[1.2.0]: https://github.com/Zzz-IT/argoz/releases/tag/v1.2.0
[1.1.2]: https://github.com/Zzz-IT/argoz/releases/tag/v1.1.2
[1.1.1]: https://github.com/Zzz-IT/argoz/releases/tag/v1.1.1
[1.1.0]: https://github.com/Zzz-IT/argoz/releases/tag/v1.1.0
[1.0.1]: https://github.com/Zzz-IT/argoz/releases/tag/v1.0.1
[1.0.0]: https://github.com/Zzz-IT/argoz/releases/tag/v1.0.0
