package core

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"argoz/internal/artifact"
	"argoz/internal/xutil"
)

var domainRe = regexp.MustCompile(`https://[a-zA-Z0-9-]+\.trycloudflare\.com`)

const (
	stableRun = 10 * time.Minute

	// suspectSlowAfter 次连续「从 stderr 文本推断出的权限/二进制类错误」后，
	// 转入低频重试。这类文本在受限容器（LXC）里常常来自瞬时的 EPERM/EACCES，
	// 只用来降低重试频率，绝不作为永久停试依据。
	suspectSlowAfter = 5

	// 退避期间的轻量可达性探测：只有间隔足够长才值得探测，
	// 单次 3 秒 TCP dial，避免 down/degraded 节点只能干等定时器。
	retryProbeTimeout = 3 * time.Second
	// probeWakeCooldown 限制「探测提前唤醒」的频率：隧道本身持续故障而公网
	// 一直可达时，没有冷却就会把 10 分钟退避退化成十几秒一次的循环。
	probeWakeCooldown = 5 * time.Minute
	// probeDisableAfter 次连续探测失败（约 1.5 分钟 × 20 ≈ 5 分钟）后停用
	// 提前唤醒，只保留定时器，避免无意义 dial 长跑。
	probeDisableAfter = 20
	// defaultProbeTarget 是隧道类型无法给出更精确目标时的兜底。
	defaultProbeTarget = "1.1.1.1:443"
)

// retryProbeMinDelay 是启用探测的最小退避间隔；测试可缩短。
var retryProbeMinDelay = 30 * time.Second

// backoffPolicy 分层重试：快退避 -> 分钟级 -> 低频重试
type backoffPolicy struct {
	fast  []time.Duration
	slow  time.Duration
	slowN int
	// ultra 是普通失败的最长重试间隔。原 60 分钟会在网络恢复后留下
	// 长达一小时的空窗（daemon 活着但没人重试），降到 10 分钟量级。
	ultra time.Duration
	// suspect 是「疑似二进制/权限问题」连续出现后的低频重试间隔，
	// 永远不会彻底停止重试。
	suspect time.Duration
}

func defaultPolicy() backoffPolicy {
	return backoffPolicy{
		fast:    []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second},
		slow:    3 * time.Minute,
		slowN:   20,
		ultra:   10 * time.Minute,
		suspect: 20 * time.Minute,
	}
}

// tunnelPolicy 允许测试替换退避阶梯；生产始终是 defaultPolicy。
var tunnelPolicy = defaultPolicy

// next 计算下一次重试间隔，返回新的计数状态
func (p backoffPolicy) next(fastIdx, slowCount int, hard bool) (time.Duration, int, int) {
	// 明确的隧道级永久性错误（Token 无效 / 隧道被删）快速跳到最长档
	if hard && fastIdx >= 1 {
		return jitterFn(p.ultra), fastIdx, slowCount
	}
	if fastIdx < len(p.fast) {
		return jitterFn(p.fast[fastIdx]), fastIdx + 1, slowCount
	}
	if slowCount < p.slowN {
		return jitterFn(p.slow), fastIdx, slowCount + 1
	}
	return jitterFn(p.ultra), fastIdx, slowCount
}

// jitterFn 给间隔加 ±20% 抖动，避免多节点同时重连
var jitterFn = func(d time.Duration) time.Duration {
	delta := int64(float64(d) * 0.2)
	if delta <= 0 {
		return d
	}
	n := time.Now().UnixNano()
	if n < 0 {
		n = -n
	}
	return d - time.Duration(delta) + time.Duration(n%(2*delta))
}

// isHardFail 只认明确的隧道级配置错误，边缘瞬时错误（如 unauthorized）
// 不再触发最长档退避。
func isHardFail(msg string) bool {
	m := strings.ToLower(msg)
	for _, k := range []string{"1033", "tunnel not found", "no such tunnel", "invalid tunnel secret", "invalid token"} {
		if strings.Contains(m, k) {
			return true
		}
	}
	return false
}

type tunnelFailureKind int

const (
	tunnelFailureSoft tunnelFailureKind = iota
	tunnelFailureBinaryFatal
	// tunnelFailureBinarySuspect 是从 stderr 文本猜出来的二进制/权限类失败：
	// 可重试，连续出现只降频、不停试。
	tunnelFailureBinarySuspect
	tunnelFailureOOM
	tunnelFailureStartupTimeout
)

// tunnelFailure keeps the display message and the underlying wait/start error
// together so the supervisor can classify fatal binary and OOM failures
// without parsing a flattened error string.
type tunnelFailure struct {
	kind tunnelFailureKind
	msg  string
	err  error
}

func (e *tunnelFailure) Error() string { return e.msg }
func (e *tunnelFailure) Unwrap() error { return e.err }

// binarySuspectMarkers 是 cloudflared 输出里可能指向二进制/权限问题的片段。
// 它们在非特权容器里同样可能来自瞬时的 EPERM/EACCES（capabilities 受限、
// socket 选项、/proc 访问），所以只能作为「降频信号」，不能当作永久失败。
var binarySuspectMarkers = []string{
	"permission denied", "operation not permitted", "access is denied",
	"exec format error", "executable file format", "invalid elf", "cannot execute binary file",
	"not a valid win32 application", "segmentation fault", "sigsegv",
}

// classifyFailureText 对 cloudflared 的输出/退出文本分类。
// 关键语义：文本里出现 permission/segfault 只归为可重试的 suspect，
// 只有 os/exec 层真的无法执行（见 classifyStartError / artifact.IsFatalBinaryError）
// 才算永久失败。
func classifyFailureText(s string) tunnelFailureKind {
	m := strings.ToLower(s)
	for _, k := range []string{
		"out of memory", "cannot allocate memory", "oom-kill", "oom kill",
		"killed process", "signal: killed", "exit status 137", "exit status 9", "memory allocation failed",
		"runtime: out of memory",
	} {
		if strings.Contains(m, k) {
			return tunnelFailureOOM
		}
	}
	for _, k := range binarySuspectMarkers {
		if strings.Contains(m, k) {
			return tunnelFailureBinarySuspect
		}
	}
	return tunnelFailureSoft
}

// classifyStartError 只把 os/exec 层面真正无法执行二进制的错误判为永久失败
// （ENOEXEC/EACCES/ENOENT 或 artifact 的格式/权限校验错误）。
// Start 之外的一切 stderr 文本都走可重试分类。
func classifyStartError(err error) tunnelFailureKind {
	if err == nil {
		return tunnelFailureSoft
	}
	if artifact.IsFatalBinaryError(err) || isExecStartFatal(err) {
		return tunnelFailureBinaryFatal
	}
	return classifyFailureText(err.Error())
}

// isExecStartFatal 判定 cmd.Start 返回的是否为「这个文件根本没法执行」。
// 其他平台一律返回 false：宁可多试，也不因为平台差异永久停试。
func isExecStartFatal(err error) bool {
	// os.IsPermission 只匹配带错误类型的权限失败（*PathError 等），不会误伤
	// cloudflared stderr 里的 "permission denied" 文本。
	return errors.Is(err, syscall.ENOEXEC) || errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.ENOENT) || os.IsPermission(err)
}

func classifyTunnelFailure(err error) tunnelFailureKind {
	if err == nil {
		return tunnelFailureSoft
	}
	if artifact.IsFatalBinaryError(err) {
		return tunnelFailureBinaryFatal
	}
	var tf *tunnelFailure
	if errors.As(err, &tf) {
		switch tf.kind {
		case tunnelFailureBinaryFatal:
			return tunnelFailureBinaryFatal
		case tunnelFailureBinarySuspect:
			return tunnelFailureBinarySuspect
		case tunnelFailureOOM:
			return tunnelFailureOOM
		case tunnelFailureStartupTimeout:
			return tunnelFailureStartupTimeout
		}
	}
	return classifyFailureText(err.Error())
}

// oomRetryDelay 是 OOM 后的快速重启阶梯：5s → 15s → 60s → 5min 封顶。
// 旧阶梯从 3 分钟起步，用户看到的是「OOM 后三分钟连不上」；cloudflared 被
// 内核杀掉后应尽快重连，连续 OOM 才逐步退避（稳定 10 分钟后由 planRetry 清零）。
func oomRetryDelay(n int) time.Duration {
	n = xutil.ClampInt(n, 1, 4)
	ladder := []time.Duration{5 * time.Second, 15 * time.Second, 60 * time.Second, 5 * time.Minute}
	return jitterFn(ladder[n-1])
}

// cloudflaredGoMemLimit 按 cgroup 有效上限推导 cloudflared 的 GOMEMLIMIT：
// 上限/3 向下取整到 8MiB 并夹到 [24MiB, 96MiB]（128MiB 容器 -> 40MiB）。
// 只设 GOMEMLIMIT、不动 GOGC；外部已设置时调用方不覆盖。
func cloudflaredGoMemLimit(limitMB int) string {
	if limitMB <= 0 {
		return ""
	}
	mb := limitMB / 3
	mb = (mb / 8) * 8
	if mb < 24 {
		mb = 24
	}
	if mb > 96 {
		mb = 96
	}
	return fmt.Sprintf("%dMiB", mb)
}

// cloudflaredMemoryEnv 返回需要追加给 cloudflared 的环境变量。
func cloudflaredMemoryEnv() []string {
	if strings.TrimSpace(os.Getenv("GOMEMLIMIT")) != "" {
		return nil
	}
	v := cloudflaredGoMemLimit(CurrentMemInfo().EffectiveLimitMB())
	if v == "" {
		return nil
	}
	return []string{"GOMEMLIMIT=" + v}
}

// Tunnel 一条隧道的监督器（cloudflared 子进程）
type Tunnel struct {
	eng *Engine
	id  string

	mu        sync.Mutex
	cancel    context.CancelFunc
	state     string
	lastErr   string
	nextRetry time.Time
	restarts  int
	// 以下几个字段只在 run goroutine 里读写：探测提前唤醒的冷却与停探计数。
	lastEarlyWake time.Time
	probeFails    int
	probeDisabled bool

	wg sync.WaitGroup
}

func NewTunnel(e *Engine, id string) *Tunnel {
	return &Tunnel{eng: e, id: id, state: "down"}
}

func (t *Tunnel) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	t.mu.Lock()
	t.cancel = cancel
	t.state = "starting"
	t.nextRetry = time.Time{}
	t.mu.Unlock()

	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		t.run(ctx)
	}()
}

func (t *Tunnel) Stop() {
	t.mu.Lock()
	cancel := t.cancel
	t.state = "down"
	t.nextRetry = time.Time{}
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	t.wg.Wait()
}

// Info 返回面板需要的状态快照
func (t *Tunnel) Info() (state, errMsg string, next time.Time, restarts int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state, t.lastErr, t.nextRetry, t.restarts
}

func (t *Tunnel) name() string {
	if n, ok := t.eng.Node(t.id); ok {
		return n.Name
	}
	return t.id
}

func (t *Tunnel) run(ctx context.Context) {
	p := tunnelPolicy()
	var st retryState

	for {
		if ctx.Err() != nil {
			return
		}

		t.mu.Lock()
		t.state = "starting"
		t.nextRetry = time.Time{}
		t.mu.Unlock()

		start := time.Now()
		err := t.runOnce(ctx)
		ranFor := time.Since(start)
		if ctx.Err() != nil {
			return
		}

		msg := "cloudflared 进程退出"
		if err != nil && err.Error() != "" {
			msg = err.Error()
		}
		kind := classifyTunnelFailure(err)

		// 只有 os/exec 真的无法执行、或 artifact 校验判定文件损坏时才永久停试。
		// 从 stderr 文本猜出来的权限/段错误不算（见 classifyFailureText）。
		if kind == tunnelFailureBinaryFatal {
			t.mu.Lock()
			t.lastErr = msg
			t.nextRetry = time.Time{}
			t.state = "err"
			t.restarts++
			t.mu.Unlock()
			t.eng.SetNodeError(t.id, msg)
			t.eng.persistLastError(t.id, msg)
			LogErr("节点 [%s] cloudflared 无法执行或二进制校验失败，已停止自动重试: %s；请重装/修复 cloudflared 后手动重启该节点", t.name(), msg)
			return
		}

		if ranFor >= stableRun {
			// 稳定运行后重新允许探测提前唤醒。
			t.probeFails, t.probeDisabled = 0, false
		}

		var delay time.Duration
		var note string
		delay, st, note = planRetry(p, st, kind, msg, ranFor)

		t.mu.Lock()
		t.lastErr = msg
		t.restarts++
		t.nextRetry = time.Now().Add(delay)
		if kind == tunnelFailureOOM || delay >= p.slow {
			t.state = "degraded"
		} else {
			t.state = "down"
		}
		t.mu.Unlock()

		t.eng.SetNodeError(t.id, msg)
		t.eng.persistLastError(t.id, msg)

		switch {
		case kind == tunnelFailureOOM:
			LogWarn("节点 [%s] cloudflared 疑似 OOM/被系统杀死，延长退避：%s；%s 后重试", t.name(), msg, roundDelay(delay))
		case note != "":
			LogWarn("节点 [%s] 隧道异常：%s；%s（约 %s 后重试，不会停止重试）", t.name(), msg, note, roundDelay(delay))
		default:
			LogWarn("节点 [%s] 隧道异常：%s；%s 后重试", t.name(), msg, roundDelay(delay))
		}

		if t.waitRetry(ctx, delay) {
			return
		}
	}
}

// retryState 记录连续失败的重试阶梯位置。
type retryState struct {
	fastIdx   int
	slowCount int
	oomCount  int
	suspect   int
}

// planRetry 计算下一次重试间隔并推进阶梯计数。
// 稳定运行 10 分钟后计数清零（沿用原有语义）；疑似二进制/权限文本连续
// suspectSlowAfter 次后转入低频重试，但始终保留重试。
func planRetry(p backoffPolicy, st retryState, kind tunnelFailureKind, msg string, ranFor time.Duration) (time.Duration, retryState, string) {
	if ranFor >= stableRun {
		st = retryState{}
	}
	switch kind {
	case tunnelFailureOOM:
		st.oomCount++
		// 释放已经积累的快速重试计数，OOM 恢复需要更长时间。
		st.fastIdx, st.slowCount = 0, 0
		return oomRetryDelay(st.oomCount), st, ""
	case tunnelFailureBinarySuspect:
		st.suspect++
	default:
		st.suspect = 0
	}

	hard := kind == tunnelFailureSoft && isHardFail(msg)
	delay, fi, sc := p.next(st.fastIdx, st.slowCount, hard)
	st.fastIdx, st.slowCount = fi, sc

	note := ""
	if kind == tunnelFailureBinarySuspect && st.suspect >= suspectSlowAfter {
		delay = jitterFn(p.suspect)
		note = fmt.Sprintf("cloudflared 输出疑似权限/二进制错误，已连续 %d 次；容器里的瞬时 EPERM/EACCES 也可能这样报，故降级为低频重试而不是停试", st.suspect)
	}
	return delay, st, note
}

// retryProbe 低成本可达性探测：只判断「目标是否已经能连上」，
// 用于在长退避期间提前唤醒。
var retryProbe = func(ctx context.Context, target string) error {
	d := net.Dialer{Timeout: retryProbeTimeout}
	conn, err := d.DialContext(ctx, "tcp", target)
	if err != nil {
		return err
	}
	return conn.Close()
}

// probeTarget 选探测目标：临时隧道探自身域名，固定隧道探
// <tunnelID>.cfargotunnel.com:7844，都拿不到才回退 1.1.1.1:443。
// 返回 ok=false 表示用户关闭了探测。
func (t *Tunnel) probeTarget() (string, bool) {
	settings := t.eng.Settings()
	if !settings.ProbeEnabled {
		return "", false
	}
	if override := strings.TrimSpace(settings.ProbeTarget); override != "" {
		return override, true
	}
	node, ok := t.eng.Node(t.id)
	if !ok {
		return defaultProbeTarget, true
	}
	switch node.Tunnel.Mode {
	case "temp":
		if d := strings.TrimSpace(node.Tunnel.Domain); d != "" {
			return net.JoinHostPort(d, "443"), true
		}
	case "fixed":
		if id := tunnelIDFromToken(node.Tunnel.Token); id != "" {
			return id + ".cfargotunnel.com:7844", true
		}
	}
	return defaultProbeTarget, true
}

// tunnelIDFromToken 从 Cloudflare Tunnel Token 里解出 tunnel ID。
// Token 是 base64(JSON)（常见字段 a/t/s）；解析失败只返回空，绝不记录 Token。
func tunnelIDFromToken(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	var raw []byte
	var err error
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if raw, err = enc.DecodeString(token); err == nil {
			break
		}
	}
	if err != nil {
		return ""
	}
	var payload struct {
		T string `json:"t"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return strings.TrimSpace(payload.T)
}

// retryProbeEvery 是长退避期间的探测间隔；测试可缩短。
var retryProbeEvery = 15 * time.Second

// waitRetry 等待退避结束，返回 true 表示 ctx 被取消。
// 间隔较长时用 retryProbe 提前唤醒：L3 端到端探针只在 state=="up" 时运行，
// down/degraded 节点否则只能干等定时器，网络恢复后最长仍要等满一个 ultra 周期。
func (t *Tunnel) waitRetry(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() != nil
	}
	target, probeOK := t.probeTarget()
	if !probeOK || t.probeDisabled || delay < retryProbeMinDelay || time.Since(t.lastEarlyWake) < probeWakeCooldown {
		select {
		case <-ctx.Done():
			return true
		case <-time.After(delay):
			return false
		}
	}

	started := time.Now()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	tick := time.NewTicker(retryProbeEvery)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return true
		case <-timer.C:
			return false
		case <-tick.C:
			if t.probeDisabled {
				continue
			}
			pctx, cancel := context.WithTimeout(ctx, retryProbeTimeout)
			err := retryProbe(pctx, target)
			cancel()
			if err == nil {
				t.probeFails = 0
				t.lastEarlyWake = time.Now()
				LogInfo("节点 [%s] 退避期间探测到 %s 已可达，提前重试（原计划 %s 后，已等 %s）",
					t.name(), target, roundDelay(delay), roundDelay(time.Since(started)))
				return false
			}
			t.probeFails++
			if t.probeFails >= probeDisableAfter {
				t.probeDisabled = true
				LogDebug("节点 [%s] 连续 %d 次探测 %s 失败，停用提前唤醒，仅按定时器重试", t.name(), t.probeFails, target)
			}
		}
	}
}

func roundDelay(d time.Duration) string {
	if d >= time.Minute {
		return fmt.Sprintf("%d 分钟", int(d.Round(time.Minute).Minutes()))
	}
	return fmt.Sprintf("%d 秒", int(d.Round(time.Second).Seconds()))
}

func (t *Tunnel) runOnce(ctx context.Context) error {
	// Pdeathsig 是在「创建子进程的那个 OS 线程」退出时投递的（见 proc_linux.go）。
	// 把整个 cloudflared 生命周期固定在当前线程上，避免运行时回收 M 时误杀
	// 仍然健康的 cloudflared；代价是每条活跃隧道多占用一个 OS 线程。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	node, ok := t.eng.Node(t.id)
	if !ok {
		return errors.New("节点不存在")
	}

	bin, err := cloudflaredLookup(ctx)
	if err != nil {
		return err
	}

	// 低内存模式下强制禁用 cloudflared 自带自更新（配置里开着也不生效）。
	args, err := tunnelArgs(node, cloudflaredAutoUpdateEnabled(t.eng.Settings()))
	if err != nil {
		return err
	}
	LogDebug("执行: %s %s", bin, strings.Join(args, " "))

	cmd := commandContext(ctx, bin, args...)
	// Go 运行时按堆软上限更积极地 GC：cgroup memory.high 负责节流，GOMEMLIMIT
	// 让 cloudflared 自己提前回收，两者配合降低突发峰值。
	if extra := cloudflaredMemoryEnv(); len(extra) > 0 {
		// 保留调用方已设置的 Env（测试/覆写场景），生产下为 nil 时继承 os.Environ。
		if cmd.Env == nil {
			cmd.Env = append(os.Environ(), extra...)
		} else {
			cmd.Env = append(cmd.Env, extra...)
		}
		LogDebug("cloudflared 环境：%s", strings.Join(extra, " "))
	}
	cmd.SysProcAttr = ChildDeathAttr()
	// 自成独立进程组，配合 orphan_linux.go 的进程组 kill 清理孤儿。
	setProcessGroup(cmd)
	pr, pw := io.Pipe()
	defer pr.Close()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		kind := classifyStartError(err)
		return &tunnelFailure{kind: kind, msg: fmt.Sprintf("启动 cloudflared 失败: %v", err), err: err}
	}

	pidPath := tunnelPIDPath(t.eng, t.id)
	if err := writeTunnelPID(pidPath, cmd.Process.Pid); err != nil {
		LogWarn("写入 cloudflared pid 文件失败: %v", err)
	}
	defer removeTunnelPID(pidPath)

	waitCh := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = pw.Close()
		waitCh <- err
	}()

	// 45 秒内没有注册到 Cloudflare 边缘就杀掉重来（避免"进程活着但根本没连上"）。
	// 单独记录这是启动超时，不能把随之而来的 signal: killed 误判为 OOM。
	var startupTimedOut atomic.Bool
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		case <-time.After(45 * time.Second):
			t.mu.Lock()
			up := t.state == "up"
			t.mu.Unlock()
			if !up && cmd.Process != nil {
				startupTimedOut.Store(true)
				_ = cmd.Process.Kill()
			}
		}
	}()

	sc := bufio.NewScanner(pr)
	// 低内存时收紧扫描缓冲，正常档保持 64KB/1MB。
	initSz, maxSz := tunnelScanInitBuf(), tunnelScanMaxBuf()
	sc.Buffer(make([]byte, initSz), maxSz)

	var tail []string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		tail = append(tail, line)
		if len(tail) > 20 {
			tail = tail[1:]
		}

		// cloudflared 打印 "Registered tunnel connection" 才代表真的连上了边缘
		low := strings.ToLower(line)
		if strings.Contains(low, "registered tunnel connection") || strings.Contains(low, "connection registered") {
			t.mu.Lock()
			t.state = "up"
			t.lastErr = ""
			t.nextRetry = time.Time{}
			t.mu.Unlock()
		}

		if node.Tunnel.Mode == "temp" {
			if m := domainRe.FindString(line); m != "" {
				domain := strings.TrimPrefix(m, "https://")
				if domain != node.Tunnel.Domain {
					t.eng.SetDomain(t.id, domain)
				}
				// 抓到域名说明隧道已建立
				t.mu.Lock()
				if t.state != "up" {
					t.state = "up"
					t.lastErr = ""
					t.nextRetry = time.Time{}
				}
				t.mu.Unlock()
			}
		}
	}

	waitErr := <-waitCh
	fullText := strings.Join(tail, "\n")
	if startupTimedOut.Load() {
		return &tunnelFailure{
			kind: tunnelFailureStartupTimeout,
			msg:  "cloudflared 45 秒内未注册到 Cloudflare 边缘，已重启",
		}
	}
	if msg := summariseCloudflared(tail, waitErr); msg != "" {
		kind := classifyFailureText(fullText + "\n" + errorString(waitErr))
		if (kind == tunnelFailureBinarySuspect || kind == tunnelFailureOOM) && waitErr != nil && !strings.Contains(msg, waitErr.Error()) {
			msg += "；" + waitErr.Error()
		}
		return &tunnelFailure{kind: kind, msg: msg, err: waitErr}
	}
	if waitErr != nil {
		kind := classifyFailureText(fullText + "\n" + waitErr.Error())
		return &tunnelFailure{kind: kind, msg: fmt.Sprintf("cloudflared 退出: %v", waitErr), err: waitErr}
	}
	return nil
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// tunnelArgs 构造 cloudflared 参数。
// autoUpdate 为 true 时不传 --no-autoupdate，交给 cloudflared 自带的周期性自更新；
// 为 false 时显式禁用，由 argoz 统一管理版本。
// 注意：--no-autoupdate 是全局 flag，必须放在子命令之前，
// 否则 cloudflared 会报 "flag provided but not defined" 并打印 usage。
func tunnelArgs(n Node, autoUpdate bool) ([]string, error) {
	var args []string
	if !autoUpdate {
		args = append(args, "--no-autoupdate")
	}
	if n.Tunnel.Mode == "fixed" {
		token := strings.TrimSpace(n.Tunnel.Token)
		if token == "" {
			return nil, errors.New("固定隧道缺少 Token")
		}
		return append(args, "tunnel", "run", "--token", token), nil
	}
	return append(args, "tunnel", "--url", fmt.Sprintf("http://127.0.0.1:%d", n.Port)), nil
}

// tunnelScanInitBuf 返回 cloudflared 日志扫描缓冲初始长度；低内存时降为 16KB。
func tunnelScanInitBuf() int {
	if LowMemoryActive() {
		return 16 << 10
	}
	return 64 << 10
}

// tunnelScanMaxBuf 返回 cloudflared 日志扫描缓冲上限；低内存时降为 256KB。
func tunnelScanMaxBuf() int {
	if LowMemoryActive() {
		return 256 << 10
	}
	return 1 << 20
}

// summariseCloudflared 从输出尾部挑一行最有诊断价值的错误。
// 只从末尾往前找真正的错误行；INFO/WRN 横幅（例如 "PASS API is reachable"）
// 哪怕出现在 tail 里也绝不当作错误返回。没有错误行时明确说明「无错误输出」，
// 并把退出状态带上——旧实现退化为 lines[0]，会把启动横幅当错误显示。
func summariseCloudflared(lines []string, exitErr error) string {
	keys := []string{
		"incorrect usage", "flag provided but not defined", "unknown flag",
		"err=", "error", "failed", "failure", "fatal", "ftl", "panic",
		"out of memory", "oom", "segmentation fault", "sigsegv",
	}
	for i := len(lines) - 1; i >= 0; i-- {
		low := strings.ToLower(lines[i])
		for _, k := range keys {
			if strings.Contains(low, k) {
				return strings.TrimSpace(lines[i])
			}
		}
	}
	if exitErr != nil {
		return fmt.Sprintf("cloudflared 退出（无错误输出）：%v", exitErr)
	}
	return ""
}

// cloudflaredLookup / commandContext 可被测试替换
var (
	cloudflaredLookup = EnsureCloudflared
	commandContext    = exec.CommandContext
)

func cloudflaredBinaryName() string {
	if runtime.GOOS == "windows" {
		return "cloudflared.exe"
	}
	return "cloudflared"
}

// cloudflaredSpec 构造 cloudflared 的统一下载规格。version 为空或 latest
// 时跟随 GitHub 最新发布，否则使用精确 tag，避免检查与下载之间换版。
func cloudflaredSpec(version string) (artifact.Spec, error) {
	if runtime.GOOS != "linux" {
		return artifact.Spec{}, fmt.Errorf("cloudflared 自动安装仅支持 Linux（当前 %s）", runtime.GOOS)
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return artifact.Spec{}, fmt.Errorf("不支持的架构: %s", runtime.GOARCH)
	}
	version = strings.TrimSpace(version)
	asset := "cloudflared-linux-" + runtime.GOARCH
	base := strings.TrimRight(githubWebBase, "/") + "/cloudflare/cloudflared/releases"
	baseURL := base + "/latest/download/" + asset
	cacheVersion := "latest"
	if version != "" && !strings.EqualFold(version, "latest") {
		cacheVersion = version
		baseURL = base + "/download/" + version + "/" + asset
	}
	return artifact.Spec{
		Name:    "cloudflared",
		Version: cacheVersion,
		Asset:   asset,
		URL:     baseURL,
		MinSize: 1 << 20,
		MaxSize: 256 << 20,
		Format:  artifact.FormatELF,
	}, nil
}

func cloudflaredCandidates() []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	if p, err := exec.LookPath(cloudflaredBinaryName()); err == nil {
		add(p)
	}
	if runtime.GOOS == "windows" {
		add(filepath.Join(DefaultDataDir(), cloudflaredBinaryName()))
	} else {
		add(filepath.Join("/usr/local/bin", cloudflaredBinaryName()))
		add(filepath.Join(DefaultDataDir(), cloudflaredBinaryName()))
	}
	return out
}

func validateCloudflaredAt(ctx context.Context, path string) error {
	opts := artifact.ValidateOptions{
		Format:         artifact.FormatELF,
		MinSize:        1 << 20,
		MaxSize:        256 << 20,
		RunVersion:     true,
		VersionArgs:    []string{"--version"},
		VersionTimeout: 12 * time.Second,
	}
	if runtime.GOOS != "linux" {
		opts.Format = artifact.FormatAny
	}
	return artifact.ValidateBinary(ctx, path, opts)
}

// findUsableCloudflared 只查找并验证，不触发下载。权限不足时仅尝试 chmod
// 一次；其他损坏候选被忽略，绝不把未通过 --version 的路径返回给节点。
func findUsableCloudflared(ctx context.Context) (string, error) {
	var fatal error
	var last error
	for _, path := range cloudflaredCandidates() {
		err := validateCloudflaredAt(ctx, path)
		if err == nil {
			return path, nil
		}
		last = err
		if artifact.IsPermissionError(err) {
			if chmodErr := os.Chmod(path, 0o755); chmodErr == nil {
				if retryErr := validateCloudflaredAt(ctx, path); retryErr == nil {
					LogWarn("已修复 cloudflared 可执行权限: %s", path)
					return path, nil
				} else {
					err = fmt.Errorf("%w；chmod 后仍校验失败: %v", err, retryErr)
				}
			} else {
				err = fmt.Errorf("%w；chmod 0755 失败: %v", err, chmodErr)
			}
		}
		if artifact.IsFatalBinaryError(err) && fatal == nil {
			fatal = err
		}
	}
	if fatal != nil {
		return "", fatal
	}
	if last != nil {
		return "", last
	}
	return "", os.ErrNotExist
}

func writableDir(dir string) bool {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".argoz-write-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func cloudflaredInstallPath() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(DefaultDataDir(), cloudflaredBinaryName())
	}
	dir := "/usr/local/bin"
	if writableDir(dir) {
		return filepath.Join(dir, cloudflaredBinaryName())
	}
	return filepath.Join(DefaultDataDir(), cloudflaredBinaryName())
}

// EnsureCloudflared 先验证 PATH 与 /usr/local/bin，再通过 artifact 管理器
// 单飞下载/缓存/安装。权限、ELF 损坏和 --version 段错误都不会被当成可用路径。
func EnsureCloudflared(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if path, err := findUsableCloudflared(ctx); err == nil {
		return path, nil
	}

	spec, err := cloudflaredSpec("latest")
	if err != nil {
		return "", err
	}
	mgr := artifactManagerFor(DefaultDataDir())
	target := cloudflaredInstallPath()
	st, err := mgr.Ensure(ctx, spec, artifact.Options{
		Force:           false,
		Offline:         false,
		Cooldown:        30 * time.Second,
		Timeout:         4 * time.Minute,
		ValidateVersion: true,
		VersionArgs:     []string{"--version"},
		VersionTimeout:  12 * time.Second,
		InstallPath:     target,
		BackupDir:       filepath.Join(DefaultDataDir(), "backups", "cloudflared"),
	})
	if err != nil {
		return "", fmt.Errorf("未找到可用 cloudflared 且自动安装失败: %w", err)
	}
	path := strings.TrimSpace(st.Path)
	if path == "" {
		path = strings.TrimSpace(st.CachePath)
	}
	if path == "" {
		return "", errors.New("cloudflared 安装后没有返回可用路径")
	}
	if err := validateCloudflaredAt(ctx, path); err != nil {
		return "", fmt.Errorf("cloudflared 安装后复验失败: %w", err)
	}
	LogOK("cloudflared 已就绪: %s", path)
	return path, nil
}

// downloadCloudflared 保留为包内兼容入口，实际下载/校验/安装全部交给
// artifact 管理器，避免与 install.sh、update 产生第二套逻辑。
func downloadCloudflared(ctx context.Context, dest string) error {
	spec, err := cloudflaredSpec("latest")
	if err != nil {
		return err
	}
	mgr := artifactManagerFor(filepath.Dir(dest))
	_, err = mgr.Ensure(ctx, spec, artifact.Options{
		Force:              true,
		Offline:            false,
		Timeout:            4 * time.Minute,
		ValidateVersion:    true,
		ValidateVersionSet: true,
		VersionArgs:        []string{"--version"},
		VersionTimeout:     12 * time.Second,
		InstallPath:        dest,
		BackupDir:          filepath.Join(filepath.Dir(dest), "backups", "cloudflared"),
	})
	return err
}
