package core

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 用确定性抖动跑退避表
func withNoJitter(t *testing.T) {
	t.Helper()
	old := jitterFn
	jitterFn = func(d time.Duration) time.Duration { return d }
	t.Cleanup(func() { jitterFn = old })
}

func TestBackoffSchedule(t *testing.T) {
	withNoJitter(t)
	p := defaultPolicy()

	fastIdx, slowCount := 0, 0
	var got []time.Duration

	// 前 3 次：2s / 4s / 8s
	for i := 0; i < len(p.fast); i++ {
		d, fi, sc := p.next(fastIdx, slowCount, false)
		fastIdx, slowCount = fi, sc
		got = append(got, d)
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("快退避第 %d 次应为 %s，实际 %s", i+1, want[i], got[i])
		}
	}

	// 接下来 20 次：一律 3 分钟
	for i := 0; i < p.slowN; i++ {
		d, fi, sc := p.next(fastIdx, slowCount, false)
		fastIdx, slowCount = fi, sc
		if d != p.slow {
			t.Fatalf("慢重试第 %d 次应为 %s，实际 %s", i+1, p.slow, d)
		}
	}

	// 之后：60 分钟
	for i := 0; i < 3; i++ {
		d, fi, sc := p.next(fastIdx, slowCount, false)
		fastIdx, slowCount = fi, sc
		if d != p.ultra {
			t.Fatalf("超慢重试第 %d 次应为 %s，实际 %s", i+1, p.ultra, d)
		}
	}
}

func TestBackoffHardFailJumpsToHourly(t *testing.T) {
	withNoJitter(t)
	p := defaultPolicy()

	// 第 1 次失败（hard）仍走 2s，给人一次机会
	d, fi, sc := p.next(0, 0, true)
	if d != 2*time.Second {
		t.Fatalf("首次 hard 失败应为 2s，实际 %s", d)
	}
	// 第 2 次 hard 失败直接跳到 60 分钟
	d2, _, _ := p.next(fi, sc, true)
	if d2 != p.ultra {
		t.Fatalf("hard 失败第二次应为 %s，实际 %s", p.ultra, d2)
	}
}

func TestJitterWithinTwentyPercent(t *testing.T) {
	for _, base := range []time.Duration{2 * time.Second, 30 * time.Second, 60 * time.Minute} {
		lo := time.Duration(float64(base) * 0.8)
		hi := time.Duration(float64(base) * 1.2)
		for i := 0; i < 200; i++ {
			got := jitterFn(base)
			if got < lo || got > hi {
				t.Fatalf("抖动越界: base=%s got=%s 允许区间 [%s,%s]", base, got, lo, hi)
			}
		}
	}
}

func TestIsHardFail(t *testing.T) {
	hard := []string{
		"failed to authenticate: invalid tunnel secret",
		"error 1033",
		"tunnel not found",
	}
	soft := []string{
		"connection reset by peer",
		"network is unreachable",
		"等待 Cloudflare 分配域名超时",
		// 宽泛的 unauthorized 可能来自 CF 边缘瞬时抖动，不再触发最长档退避。
		"Unauthorized",
	}
	for _, s := range hard {
		if !isHardFail(s) {
			t.Fatalf("应判定为永久错误: %s", s)
		}
	}
	for _, s := range soft {
		if isHardFail(s) {
			t.Fatalf("不应判定为永久错误: %s", s)
		}
	}
}

func TestProbeL1HealthyAndBroken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}
	rt := &nodeRuntime{
		node:     Node{ID: "p1", Protocol: "vless", Path: "/p", UUID: newUUID()},
		settings: defaultSettings(),
	}
	rt.startServer(ln)
	addr := ln.Addr().String()

	if err := probeL1(addr, "/p", time.Second); err != nil {
		t.Fatalf("健康节点探针应通过: %v", err)
	}

	rt.stopServer()
	time.Sleep(50 * time.Millisecond)

	if err := probeL1(addr, "/p", 500*time.Millisecond); err == nil {
		t.Fatal("已关闭的监听应探测失败")
	}
}

func TestProbeL3InvalidDomain(t *testing.T) {
	// .invalid 是 RFC 保留后缀，必定解析失败
	if err := probeL3("argoz-probe.invalid", "/x", 800*time.Millisecond); err == nil {
		t.Fatal("无效域名应探测失败")
	}
}

func TestRelayBufferPool(t *testing.T) {
	b := getRelayBuf()
	if len(*b) != relayBufSize {
		t.Fatalf("缓冲大小应为 %d，实际 %d", relayBufSize, len(*b))
	}
	if relayBufSize != 16<<10 {
		t.Fatalf("缓冲应为 16KB，实际 %d", relayBufSize)
	}
	putRelayBuf(b)

	b2 := getRelayBuf()
	if len(*b2) != relayBufSize {
		t.Fatal("池化复用后大小异常")
	}
	putRelayBuf(b2)
}

func TestRetryHint(t *testing.T) {
	if got := retryHint(NodeStatus{}); got != "" {
		t.Fatalf("无重试计划时应为空，实际 %q", got)
	}
	st := NodeStatus{NextRetry: time.Now().Add(3*time.Minute + 30*time.Second)}
	got := retryHint(st)
	if !contains(got, "后重试") || !contains(got, "3m") {
		t.Fatalf("重试提示异常: %q", got)
	}
	if got := retryHint(NodeStatus{NextRetry: time.Now().Add(-time.Second)}); !contains(got, "即将重试") {
		t.Fatalf("过期重试提示异常: %q", got)
	}
}

// 流量突发：窗口起点在谷底、终点在高峰，但窗口内地板没有抬升 -> 不触发。
func TestRuntimeLeakIgnoresTrafficSpike(t *testing.T) {
	now := time.Now()
	samples := []runtimeSample{
		{at: now.Add(-10 * time.Minute), gor: 13, fd: 12, conns: 0},
		{at: now.Add(-5 * time.Minute), gor: 268, fd: 114, conns: 100},
		{at: now, gor: 13, fd: 12, conns: 0},
	}
	var base leakBaseline
	for _, s := range samples {
		base.observe(s)
	}
	v := assessRuntimeLeak(samples, base)
	if v.escalated {
		t.Fatalf("流量突发不应触发：gor+%d fd+%d", v.gorRise, v.fdRise)
	}
}

// 突发期间（窗口内全部是高峰）也不触发：扣除活跃连接对应的正常增长。
func TestRuntimeLeakSubtractsActiveConnections(t *testing.T) {
	now := time.Now()
	samples := []runtimeSample{
		{at: now.Add(-10 * time.Minute), gor: 300, fd: 220, conns: 100},
		{at: now.Add(-5 * time.Minute), gor: 310, fd: 225, conns: 100},
		{at: now, gor: 305, fd: 222, conns: 100},
	}
	base := leakBaseline{gor: 13, fd: 12, ok: true} // 空闲时的基线
	v := assessRuntimeLeak(samples, base)
	if v.escalated {
		t.Fatalf("活跃连接带来的增长应被扣除：gor+%d fd+%d", v.gorRise, v.fdRise)
	}
}

// 真泄漏：地板持续抬升 -> 触发。
func TestRuntimeLeakEscalatesOnSustainedFloorRise(t *testing.T) {
	now := time.Now()
	base := leakBaseline{gor: 13, fd: 12, ok: true}
	for i := 0; i < 3; i++ {
		floor := 300 + i*20
		samples := []runtimeSample{
			{at: now.Add(-10 * time.Minute), gor: floor, fd: 60, conns: 0},
			{at: now.Add(-5 * time.Minute), gor: floor + 5, fd: 62, conns: 0},
			{at: now, gor: floor + 3, fd: 61, conns: 0},
		}
		if v := assessRuntimeLeak(samples, base); !v.escalated {
			t.Fatalf("地板抬升 +%d 应触发，实际 gor+%d fd+%d", floor, v.gorRise, v.fdRise)
		}
	}
}

// 连续窗口语义：3 个窗口告警不退出，6 个窗口才作为最后手段退出。
func TestLeakStreakActions(t *testing.T) {
	cases := map[int]leakAction{
		0: leakNone,
		1: leakAlert,
		2: leakAlert,
		3: leakAlert,
		5: leakAlert,
		6: leakExit,
		9: leakExit,
	}
	for streak, want := range cases {
		if got := leakActionFor(streak); got != want {
			t.Fatalf("streak=%d 应为 %v，实际 %v", streak, want, got)
		}
	}
}

// 基线只记录历史最低点：泄漏期间的新高不会把基线抬高。
func TestLeakBaselineNeverRises(t *testing.T) {
	var b leakBaseline
	b.observe(runtimeSample{gor: 20, fd: 15})
	b.observe(runtimeSample{gor: 500, fd: 300})
	b.observe(runtimeSample{gor: 400, fd: 260})
	if b.gor != 20 || b.fd != 15 {
		t.Fatalf("基线应保持最低点，实际 gor=%d fd=%d", b.gor, b.fd)
	}
	// 正常回落后基线继续下探。
	b.observe(runtimeSample{gor: 10, fd: 9})
	if b.gor != 10 || b.fd != 9 {
		t.Fatalf("回落后基线应更新为更低值，实际 gor=%d fd=%d", b.gor, b.fd)
	}
}

func TestWriteLeakProfile(t *testing.T) {
	e, dir := newTestEngine(t)
	path := e.writeLeakProfile()
	if path == "" {
		t.Fatal("应写出 goroutine profile")
	}
	if filepath.Dir(path) != dir {
		t.Fatalf("profile 应落在数据目录，实际 %s", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 profile 失败: %v", err)
	}
	if !strings.Contains(string(raw), "goroutine profile") {
		t.Fatalf("profile 内容异常（前 80 字节）: %q", string(raw[:min(len(raw), 80)]))
	}
}
