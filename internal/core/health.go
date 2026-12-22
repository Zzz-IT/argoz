package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	l1Interval    = 15 * time.Second // L1 本地探针间隔
	l3BusyEvery   = 3                // ×15s = 45s，有连接时做端到端探活
	l3IdleEvery   = 6                // ×15s = 90s，空闲时做端到端探活
	sweepEvery    = 240              // ×15s = 60min，全量巡检
	l1Strike      = 3                // L1 连续失败阈值
	l3Strike      = 2                // L3 连续失败阈值
	probeTimeout  = 3 * time.Second  // L1 超时
	tunnelTimeout = 8 * time.Second  // L3 超时
	runtimeEvery  = 5 * time.Minute  // L4 采样间隔
	runtimeWindow = 15 * time.Minute // L4 观察窗口
	leakThreshold = 200              // L4 goroutine/fd 增长阈值

	// 低内存模式下的探针降频倍数：L1 每 2×15s 一次（30s），L3 busy/idle/sweep 各 4×稀疏。
	// 目的是让探针本身不成为内存/CPU 压力来源，同时保持 L1/L3 判定语义不变。
	lowMemL1Scale = 2
	lowMemL3Scale = 4
)

// probeIntervalL1 返回 L1 探针周期：低内存时放大 2 倍，正常保持 l1Interval。
func probeIntervalL1() time.Duration {
	if LowMemoryActive() {
		return l1Interval * lowMemL1Scale
	}
	return l1Interval
}

// lowMemEvery 对探针轮次计数模数进行低内存放大：返回放大后的模数。
// 调用方仍按 n%probeEveryXxx(…) 判定触发时机，只是低内存时更稀疏。
func lowMemEvery(base int) int {
	if LowMemoryActive() {
		if base <= 0 {
			return 1
		}
		return base * lowMemL3Scale
	}
	return base
}

// healthState 探针计数器
type healthState struct {
	mu      sync.Mutex
	l1Fails map[string]int
	l3Fails map[string]int
	lastL3  map[string]time.Time
}

func newHealthState() *healthState {
	return &healthState{
		l1Fails: map[string]int{},
		l3Fails: map[string]int{},
		lastL3:  map[string]time.Time{},
	}
}

func (h *healthState) bump(m map[string]int, id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	m[id]++
	return m[id]
}

func (h *healthState) reset(m map[string]int, id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m[id] = 0
}

func (e *Engine) bumpL1(id string) int { return e.health.bump(e.health.l1Fails, id) }
func (e *Engine) resetL1(id string)    { e.health.reset(e.health.l1Fails, id) }
func (e *Engine) bumpL3(id string) int { return e.health.bump(e.health.l3Fails, id) }
func (e *Engine) resetL3(id string)    { e.health.reset(e.health.l3Fails, id) }

// ---------- L1：本地监听探针 ----------

// probeL1 对本地监听发一次 HTTP 请求，任何合法 HTTP 响应都算存活
func probeL1(addr, path string, timeout time.Duration) error {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return fmt.Errorf("连接失败: %w", err)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(timeout))
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: probe\r\nConnection: close\r\n\r\n", path)
	if _, err := conn.Write([]byte(req)); err != nil {
		return fmt.Errorf("写请求失败: %w", err)
	}

	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return fmt.Errorf("读响应失败: %w", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(line), "HTTP/1.") {
		return fmt.Errorf("非法响应: %q", strings.TrimSpace(line))
	}
	return nil
}

// ---------- L3：端到端域名探针 ----------

var probeClient = &http.Client{
	Timeout: tunnelTimeout,
	Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// probeL3 通过 Cloudflare 边缘访问域名，判断隧道是否真的通了
func probeL3(domain, path string, timeout time.Duration) error {
	if domain == "" {
		return nil
	}
	client := *probeClient
	client.Timeout = timeout

	req, err := http.NewRequest("GET", "https://"+domain+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "argoz-probe")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))

	// CF 侧 5xx 基本都意味着隧道/源站异常
	if resp.StatusCode >= 500 {
		if bytes.Contains(body, []byte("1033")) || bytes.Contains(body, []byte("not found")) {
			return fmt.Errorf("隧道不存在 (HTTP %d)", resp.StatusCode)
		}
		return fmt.Errorf("边缘返回 %d", resp.StatusCode)
	}
	return nil
}

// ---------- 探针调度 ----------

// oomEngineHookRegistered 保证 OOM 降级引擎钩子只注册一次，StartHealth 多次调用不会叠加。
var oomEngineHookRegistered atomic.Bool

func (e *Engine) StartHealth() {
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.cancel = cancel
	e.mu.Unlock()

	// 首次 StartHealth 时注册引擎级 UDP 清理钩子；RegisterOOMDegradeEngine 是覆盖式写入，
	// 但用 once 语义避免多次 StartHealth 重复构造闭包带来的无谓开销。
	if oomEngineHookRegistered.CompareAndSwap(false, true) {
		RegisterOOMDegradeEngine(e)
	}

	go e.probeLoop(ctx)
	go e.runtimeLoop(ctx)
	go e.recoveryLoop(ctx)
	// 后台自更新：仅 daemon 且非低内存模式生效，内部自行判定开关与到期时间。
	e.startAutoUpdate(ctx)
}

func (e *Engine) StopHealth() {
	e.mu.Lock()
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *Engine) probeLoop(ctx context.Context) {
	t := time.NewTicker(probeIntervalL1())
	defer t.Stop()

	n := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		n++
		e.probeRound(true, false, true) // L1 每轮都做

		sweepN := lowMemEvery(sweepEvery)
		l3IdleN := lowMemEvery(l3IdleEvery)
		l3BusyN := lowMemEvery(l3BusyEvery)

		switch {
		case n%sweepN == 0:
			e.probeRound(false, true, true)
			LogInfo("每小时全量巡检完成（%d 个节点）", len(e.Statuses()))
		case n%l3IdleN == 0:
			e.probeRound(false, true, false)
		case n%l3BusyN == 0:
			e.probeRound(false, true, true)
		}
	}
}

// probeRound 跑一轮探针；doL1 本地探活，doL3 端到端，busyOnly 仅探测有活跃连接的节点
func (e *Engine) probeRound(doL1, doL3, busyOnly bool) {
	list := e.Statuses()
	if len(list) == 0 {
		return
	}
	settings := e.Settings()

	var wg sync.WaitGroup
	for _, st := range list {
		st := st
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.probeOne(st, settings, doL1, doL3, busyOnly)
		}()
	}
	wg.Wait()
}

func (e *Engine) probeOne(st NodeStatus, settings Settings, doL1, doL3, busyOnly bool) {
	if doL1 {
		addr := net.JoinHostPort(settings.Listen, strconv.Itoa(st.Node.Port))
		if err := probeL1(addr, st.Node.Path, probeTimeout); err != nil {
			if e.bumpL1(st.Node.ID) >= l1Strike {
				e.resetL1(st.Node.ID)
				LogWarn("节点 [%s] 本地探针连续失败（%v），重建监听", st.Node.Name, err)
				e.repairListener(st.Node.ID)
			}
		} else {
			e.resetL1(st.Node.ID)
		}
	}

	if !doL3 || st.State != "up" || st.Node.Tunnel.Domain == "" {
		return
	}
	if busyOnly && st.Conns == 0 {
		return
	}

	if err := probeL3(st.Node.Tunnel.Domain, st.Node.Path, tunnelTimeout); err != nil {
		if e.bumpL3(st.Node.ID) >= l3Strike {
			e.resetL3(st.Node.ID)
			LogWarn("节点 [%s] 端到端探活失败（%v），重启隧道", st.Node.Name, err)
			_ = e.RestartTunnel(st.Node.ID)
		}
	} else {
		e.resetL3(st.Node.ID)
	}
}

// repairListener 重建本地监听（端口可能漂移）
func (e *Engine) repairListener(id string) {
	rt := e.runtimeOf(id)
	if rt == nil {
		return
	}
	node, ok := e.Node(id)
	if !ok {
		return
	}
	settings := e.Settings()

	rt.stopServer()
	ln, port, err := e.bindNode(&node, settings)
	if err != nil {
		rt.setState("err", "重建监听失败: "+err.Error())
		LogErr("节点 [%s] 重建监听失败: %v", node.Name, err)
		return
	}
	if port != node.Port {
		old := node.Port
		node.Port = port
		e.mu.Lock()
		if p := e.cfg.Find(id); p != nil {
			p.Port = port
		}
		_ = e.cfg.Save()
		e.mu.Unlock()
		LogWarn("节点 [%s] 端口已迁移: %d -> %d", node.Name, old, port)
	}

	rt.mu.Lock()
	rt.node = node
	rt.state = "up"
	rt.mu.Unlock()

	rt.startServer(ln)
	LogOK("节点 [%s] 监听已重建 (%s:%d)", node.Name, settings.Listen, port)
}

// recoveryLoop 每 5 分钟评估是否已离开低内存降级。独立于 L4 采样周期：
// 低内存模式下 L4 会降频到 10 分钟，不能因此把 3 次确认（约 15 分钟）拉成半小时。
// 只读内存数据，恢复时不重启进程、不断开已有连接。
func (e *Engine) recoveryLoop(ctx context.Context) {
	t := time.NewTicker(memoryRecoveryEvery)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		if !LowMemoryActive() {
			lowMemStreak.Store(0)
			continue
		}
		info := currentMemInfo()
		avail := info.EffectiveAvailableMB()
		exitMB := lowMemoryExitThresholdMB(info.EffectiveLimitMB())
		n, reached := nextRecoveryStreak(avail, exitMB, int(lowMemStreak.Load()))
		lowMemStreak.Store(int64(n))
		if !reached {
			LogDebug("低内存恢复检查：可用 %dMB / 退出阈值 %dMB（连续 %d/%d），保持降级",
				avail, exitMB, n, lowMemRecoverSamples)
			continue
		}
		restored, ok := TryExitLowMemory()
		if !ok {
			lowMemStreak.Store(0)
			continue
		}
		e.applyRecoveredSettings(restored)
		LogWarn("已恢复低内存降级 → normal（可用 %dMB ≥ 阈值 %dMB，连续 %d 次采样）；连接预算与 UDP 按原配置恢复",
			avail, exitMB, n)
	}
}

// ---------- L4：运行时自检 ----------

type runtimeSample struct {
	at    time.Time
	gor   int
	fd    int
	conns int
}

// L4 判据：用「窗口内地板（最小值）」相对进程基线抬升，并按活跃连接数扣除
// 正常增长；只有连续多个窗口都抬升才算泄漏。现场症状是流量突发把窗口起点
// 落在谷底，旧的「当前值 - 最早值」必然误判。
const (
	leakGorPerConn = 3  // 每条活跃连接大约带来的 goroutine 数
	leakFDPerConn  = 2  // 每条活跃连接大约带来的 fd 数
	leakSlack      = 32 // 固定余量，避免小基数下的噪声
	// leakConfirmWindows 个连续窗口地板抬升 -> 告警 + 落 goroutine profile（不退出）。
	leakConfirmWindows = 3
	// leakExitWindows 个连续窗口仍持续抬升 -> 才把「退出进程」作为最后手段。
	leakExitWindows = 6
	leakProfileKeep = 5
)

// leakBaseline 记录进程启动以来归一化值（goroutine/fd 扣除连接开销）的最低点。
type leakBaseline struct {
	gor int
	fd  int
	ok  bool
}

func (b *leakBaseline) observe(s runtimeSample) {
	g := s.gor - s.conns*leakGorPerConn
	f := s.fd - s.conns*leakFDPerConn
	if !b.ok || g < b.gor {
		b.gor = g
	}
	if !b.ok || f < b.fd {
		b.fd = f
	}
	b.ok = true
}

type leakVerdict struct {
	gorRise   int
	fdRise    int
	escalated bool
}

// assessRuntimeLeak 用窗口内最小归一化值对比基线：真泄漏的地板会持续上移，
// 突发流量会回落，因此不会触发。
func assessRuntimeLeak(samples []runtimeSample, b leakBaseline) leakVerdict {
	if !b.ok || len(samples) == 0 {
		return leakVerdict{}
	}
	gorFloor := 0
	fdFloor := 0
	for i, s := range samples {
		g := s.gor - s.conns*leakGorPerConn
		f := s.fd - s.conns*leakFDPerConn
		if i == 0 || g < gorFloor {
			gorFloor = g
		}
		if i == 0 || f < fdFloor {
			fdFloor = f
		}
	}
	gv := gorFloor - b.gor
	fv := fdFloor - b.fd
	return leakVerdict{
		gorRise:   gv,
		fdRise:    fv,
		escalated: gv >= leakThreshold+leakSlack || fv >= leakThreshold,
	}
}

type leakAction int

const (
	leakNone leakAction = iota
	leakAlert
	leakExit
)

func leakActionFor(streak int) leakAction {
	switch {
	case streak <= 0:
		return leakNone
	case streak >= leakExitWindows:
		return leakExit
	default:
		return leakAlert
	}
}

// runtimeInterval 返回 L4 采样间隔；低内存时降低采样频率，减少自检本身的开销。
func runtimeInterval() time.Duration {
	if LowMemoryActive() {
		return 10 * time.Minute
	}
	return runtimeEvery
}

func (e *Engine) runtimeLoop(ctx context.Context) {
	t := time.NewTicker(runtimeInterval())
	defer t.Stop()

	var samples []runtimeSample
	var base leakBaseline
	streak := 0
	profiled := false

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		// 复查 cgroup memory.high：容器重启或外部重置后自动补回软上限。
		ensureMemoryHigh()

		_, conns, _, _ := e.Totals()
		s := runtimeSample{at: time.Now(), gor: runtime.NumGoroutine(), fd: countFDs(), conns: conns}

		// OOM 事件驱动降级：cgroup oom_kill 计数增长时立即切换低内存策略并关闭 UDP 会话。
		if actions := OOMDegrade(); len(actions) > 0 {
			LogWarn("runtimeLoop 触发 OOM 降级：%s", strings.Join(actions, "；"))
		}

		cutoff := time.Now().Add(-runtimeWindow)
		kept := samples[:0]
		for _, x := range samples {
			if x.at.After(cutoff) {
				kept = append(kept, x)
			}
		}
		samples = append(kept, s)
		base.observe(s)

		LogInfo("自检: goroutine=%d fd=%d conns=%d", s.gor, s.fd, s.conns)

		// 窗口内至少 3 个样本才有判定意义（5 分钟 × 3 = 15 分钟）。
		if len(samples) < 3 {
			continue
		}
		v := assessRuntimeLeak(samples, base)
		if !v.escalated {
			streak, profiled = 0, false
			continue
		}
		streak++
		if !profiled {
			// 先落证据再谈动作：profile 是判断「真泄漏 / 突发」的关键材料。
			profiled = true
			path := e.writeLeakProfile()
			LogWarn("检测到 L4 地板抬升（goroutine 地板 +%d / fd 地板 +%d，连续 %d/%d 个窗口），已落 goroutine profile: %s；不退出进程",
				v.gorRise, v.fdRise, streak, leakExitWindows, path)
		}
		switch leakActionFor(streak) {
		case leakAlert:
			continue
		case leakExit:
			LogErr("资源泄漏持续 %d 个窗口（goroutine 地板 +%d / fd 地板 +%d），作为最后手段触发自愈", streak, v.gorRise, v.fdRise)
			if e.daemon {
				LogErr("守护模式：请求主进程优雅退出，交由 systemd/OpenRC 拉起")
				// 不能在这里 os.Exit：会跳过 main 的 defer，留下 lock/socket/心跳。
				e.ReportFatal(fmt.Errorf("资源泄漏：goroutine 地板 +%d / fd 地板 +%d（连续 %d 个窗口）", v.gorRise, v.fdRise, streak))
				return
			}
			// 非守护模式没有外部拉起者，退出只会让节点消失；继续观察并周期告警。
			streak = leakConfirmWindows
		}
	}
}

// writeLeakProfile 把当前 goroutine 栈写到数据目录并只保留最近几份。
func (e *Engine) writeLeakProfile() string {
	dir := e.dataDir
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, "goroutine-"+time.Now().Format("20060102-150405")+".pprof")
	f, err := os.Create(path)
	if err != nil {
		LogWarn("写 goroutine profile 失败: %v", err)
		return ""
	}
	defer f.Close()
	// debug=1 输出可读的调用栈文本，便于现场直接 grep。
	if err := pprof.Lookup("goroutine").WriteTo(f, 1); err != nil {
		LogWarn("写 goroutine profile 失败: %v", err)
		return ""
	}
	pruneLeakProfiles(dir, leakProfileKeep)
	return path
}

func pruneLeakProfiles(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, en := range entries {
		if !en.IsDir() && strings.HasPrefix(en.Name(), "goroutine-") && strings.HasSuffix(en.Name(), ".pprof") {
			names = append(names, en.Name())
		}
	}
	sort.Strings(names)
	for len(names) > keep {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}

// countFDs 统计当前进程打开的文件描述符（仅 Linux 有效）
func countFDs() int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0
	}
	return len(entries)
}
