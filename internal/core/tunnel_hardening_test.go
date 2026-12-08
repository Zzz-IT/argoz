package core

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"argoz/internal/artifact"
)

// 从 stderr 文本推断出来的权限/段错误必须可重试，不能永久停试。
func TestClassifyFailureTextPermissionRetryable(t *testing.T) {
	for _, s := range []string{
		`time=... level=error msg="failed to dial edge" error="permission denied"`,
		"failed to start: operation not permitted",
		"fatal error: unexpected signal during runtime execution: segmentation fault",
		"fork/exec /usr/local/bin/cloudflared: permission denied",
	} {
		kind := classifyFailureText(s)
		if kind == tunnelFailureBinaryFatal {
			t.Fatalf("stderr 文本不应判为永久二进制错误: %q", s)
		}
		if kind != tunnelFailureBinarySuspect {
			t.Fatalf("应归为可重试的 suspect: %q -> %v", s, kind)
		}
	}
	if kind := classifyFailureText("connection reset by peer"); kind != tunnelFailureSoft {
		t.Fatalf("普通网络错误应为 soft，实际 %v", kind)
	}
	if kind := classifyFailureText("runtime: out of memory"); kind != tunnelFailureOOM {
		t.Fatalf("OOM 应单独分类，实际 %v", kind)
	}
}

// artifact 校验失败（真正无法执行的文件）仍然是永久失败。
func TestClassifyTunnelFailureArtifactStillFatal(t *testing.T) {
	err := &artifact.BinaryError{Path: "/usr/local/bin/cloudflared", Kind: artifact.BinaryCorrupt, Detail: "bad elf"}
	if kind := classifyTunnelFailure(err); kind != tunnelFailureBinaryFatal {
		t.Fatalf("artifact 校验失败应永久停试，实际 %v", kind)
	}
	if kind := classifyTunnelFailure(fmt.Errorf("调用包装: %w", err)); kind != tunnelFailureBinaryFatal {
		t.Fatalf("包装后的 artifact 错误应永久停试，实际 %v", kind)
	}
	// 纯文本（没有 os/exec 或 artifact 证据）不得永久停试。
	if kind := classifyTunnelFailure(&tunnelFailure{kind: tunnelFailureBinarySuspect, msg: "permission denied"}); kind != tunnelFailureBinarySuspect {
		t.Fatalf("suspect 应保持可重试，实际 %v", kind)
	}
}

func TestUltraBackoffBounded(t *testing.T) {
	p := defaultPolicy()
	if p.ultra > 10*time.Minute {
		t.Fatalf("最长普通退避应降到 10 分钟量级，实际 %s", p.ultra)
	}
	if p.suspect < 15*time.Minute || p.suspect > 30*time.Minute {
		t.Fatalf("疑似二进制错误的低频重试应在 15–30 分钟，实际 %s", p.suspect)
	}
}

// 连续 5 次疑似权限/二进制错误后转入低频重试，且永不返回停试。
func TestPlanRetrySuspectLowFrequency(t *testing.T) {
	withNoJitter(t)
	p := defaultPolicy()
	st := retryState{}
	for i := 1; i < suspectSlowAfter; i++ {
		d, next, note := planRetry(p, st, tunnelFailureBinarySuspect, "permission denied", time.Second)
		if d <= 0 {
			t.Fatalf("第 %d 次仍应给出重试间隔，实际 %s", i, d)
		}
		if note != "" {
			t.Fatalf("第 %d 次尚未到阈值，不应提示降级: %s", i, note)
		}
		st = next
	}
	d, _, note := planRetry(p, st, tunnelFailureBinarySuspect, "permission denied", time.Second)
	if note == "" || !contains(note, "低频") {
		t.Fatalf("达到阈值后应说明降级原因，实际 %q", note)
	}
	if d != p.suspect {
		t.Fatalf("达到阈值后应为 %s，实际 %s", p.suspect, d)
	}
	// 再连续失败也必须继续给出低频间隔，而不是停止。
	for i := 0; i < 3; i++ {
		var note2 string
		d, st, note2 = planRetry(p, st, tunnelFailureBinarySuspect, "permission denied", time.Second)
		if d != p.suspect || note2 == "" {
			t.Fatalf("低频重试第 %d 次异常: delay=%s note=%q", i+1, d, note2)
		}
	}
}

func TestPlanRetrySuspectResetsOnSoftFailure(t *testing.T) {
	withNoJitter(t)
	p := defaultPolicy()
	st := retryState{suspect: 3}
	_, st, _ = planRetry(p, st, tunnelFailureSoft, "connection reset by peer", time.Second)
	if st.suspect != 0 {
		t.Fatalf("普通失败应清零 suspect 计数，实际 %d", st.suspect)
	}
	// 稳定运行 10 分钟后阶梯整体清零。
	d, st2, _ := planRetry(p, retryState{fastIdx: 2, slowCount: 5, suspect: 4}, tunnelFailureSoft, "x", stableRun)
	if st2 != (retryState{fastIdx: 1}) || d != p.fast[0] {
		t.Fatalf("稳定运行后应从 2s 档重新开始，实际 %+v delay=%s", st2, d)
	}
}

// 长退避期间探测到网络可达时应立即重试。
func TestWaitRetryProbeWakesEarly(t *testing.T) {
	e, _ := newTestEngine(t)
	tun := &Tunnel{eng: e, id: "wake"}

	oldProbe, oldEvery := retryProbe, retryProbeEvery
	retryProbe = func(context.Context, string) error { return nil }
	retryProbeEvery = 20 * time.Millisecond
	t.Cleanup(func() { retryProbe, retryProbeEvery = oldProbe, oldEvery })

	start := time.Now()
	if tun.waitRetry(context.Background(), 30*time.Second) {
		t.Fatal("不应因取消返回")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("探测成功应立即重试，实际等了 %s", elapsed)
	}
}

// 短退避不做探测，避免无意义的 dial 开销。
func TestWaitRetryShortDelaySkipsProbe(t *testing.T) {
	e, _ := newTestEngine(t)
	tun := &Tunnel{eng: e, id: "short"}

	oldProbe := retryProbe
	calls := 0
	retryProbe = func(context.Context, string) error { calls++; return nil }
	t.Cleanup(func() { retryProbe = oldProbe })

	start := time.Now()
	if tun.waitRetry(context.Background(), 80*time.Millisecond) {
		t.Fatal("不应因取消返回")
	}
	if calls != 0 {
		t.Fatalf("短退避不应触发探测，实际调用 %d 次", calls)
	}
	if elapsed := time.Since(start); elapsed < 60*time.Millisecond {
		t.Fatalf("应等满短退避，实际 %s", elapsed)
	}
}

func TestWaitRetryCancelled(t *testing.T) {
	e, _ := newTestEngine(t)
	tun := &Tunnel{eng: e, id: "cancel"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !tun.waitRetry(ctx, 10*time.Second) {
		t.Fatal("ctx 取消后应返回 true")
	}
}

// 假 cloudflared：永远打印 permission denied 后退出 1。
func TestFakeCloudflaredHelperPermission(t *testing.T) {
	if os.Getenv("ARGOZ_FAKE_CF_PERM") != "1" {
		t.Skip("helper process only")
	}
	fmt.Fprintln(os.Stderr, `time="2026-12-08T10:00:00Z" level=error msg="failed to dial edge" error="permission denied"`)
	os.Exit(1)
}

// 回归本单核心故障：permission denied 文本不再让节点永久停试，
// 而是继续重试并最终进入低频档（面板可见 degraded + 下次重试时间）。
func TestTunnelPermissionTextKeepsRetrying(t *testing.T) {
	e, _ := newTestEngine(t)

	oldLookup, oldCmd := cloudflaredLookup, commandContext
	cloudflaredLookup = func(context.Context) (string, error) { return "cloudflared-fake", nil }
	commandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=TestFakeCloudflaredHelperPermission")
		cmd.Env = append(os.Environ(), "ARGOZ_FAKE_CF_PERM=1")
		return cmd
	}
	t.Cleanup(func() { cloudflaredLookup, commandContext = oldLookup, oldCmd })

	withNoJitter(t)
	oldPolicy := tunnelPolicy
	tunnelPolicy = func() backoffPolicy {
		return backoffPolicy{
			fast:    []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
			slow:    5 * time.Millisecond,
			slowN:   2,
			ultra:   20 * time.Millisecond,
			suspect: 400 * time.Millisecond,
		}
	}
	t.Cleanup(func() { tunnelPolicy = oldPolicy })

	node, err := e.Create(NodeSpec{Name: "权限文本", Protocol: "vless", Mode: "temp"})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	rt := e.runtimeOf(node.ID)
	if rt == nil || rt.tun == nil {
		t.Fatal("隧道未启动")
	}

	deadline := time.Now().Add(15 * time.Second)
	var state string
	var next time.Time
	var restarts int
	for time.Now().Before(deadline) {
		state, _, next, restarts = rt.tun.Info()
		if restarts >= suspectSlowAfter+2 && state == "degraded" && !next.IsZero() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state == "err" {
		t.Fatal("permission denied 文本不应让节点永久停试")
	}
	if restarts < suspectSlowAfter {
		t.Fatalf("应持续重试，实际 restarts=%d state=%q", restarts, state)
	}
	if d := time.Until(next); d < 300*time.Millisecond || d > 700*time.Millisecond {
		t.Fatalf("连续疑似错误后应进入低频档（400ms），实际 %s", d)
	}
	// 面板可见：degraded + 错误文本 + 下次重试时间
	sts := e.Statuses()
	if len(sts) != 1 {
		t.Fatalf("状态数量异常: %d", len(sts))
	}
	if sts[0].State != "degraded" || sts[0].Err == "" || sts[0].NextRetry.IsZero() {
		t.Fatalf("面板状态应可见降级与下次重试: %+v", sts[0])
	}
	if hint := RetryHint(sts[0]); !contains(hint, "后重试") {
		t.Fatalf("面板应显示重试提示，实际 %q", hint)
	}
}

// 真正的永久错误（artifact 校验失败）仍然停试，避免无限重试损坏的二进制。
func TestTunnelArtifactFatalStillStops(t *testing.T) {
	e, _ := newTestEngine(t)

	oldLookup := cloudflaredLookup
	cloudflaredLookup = func(context.Context) (string, error) {
		return "", &artifact.BinaryError{Path: "/usr/local/bin/cloudflared", Kind: artifact.BinaryCorrupt, Detail: "bad elf"}
	}
	t.Cleanup(func() { cloudflaredLookup = oldLookup })

	node, err := e.Create(NodeSpec{Name: "坏二进制", Protocol: "vless", Mode: "temp"})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	rt := e.runtimeOf(node.ID)

	deadline := time.Now().Add(5 * time.Second)
	var state string
	var restarts int
	for time.Now().Before(deadline) {
		state, _, _, restarts = rt.tun.Info()
		if state == "err" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state != "err" {
		t.Fatalf("真正的二进制错误应停试，实际 %q", state)
	}
	time.Sleep(300 * time.Millisecond)
	if _, _, next, again := rt.tun.Info(); again != restarts || !next.IsZero() {
		t.Fatalf("停试后不应再有重试: restarts %d->%d next=%s", restarts, again, next)
	}
}

// Start 层面的 ENOEXEC/EACCES/ENOENT 才是永久失败，普通文本不是。
func TestClassifyStartError(t *testing.T) {
	perm := &os.PathError{Op: "fork/exec", Path: "/usr/local/bin/cloudflared", Err: os.ErrPermission}
	if kind := classifyStartError(perm); kind != tunnelFailureBinaryFatal {
		t.Fatalf("Start 的 EACCES 应判永久，实际 %v", kind)
	}
	if kind := classifyStartError(fmt.Errorf("启动 cloudflared 失败: permission denied")); kind == tunnelFailureBinaryFatal {
		t.Fatalf("纯文本 permission denied 不应判永久，实际 %v", kind)
	}
}

func TestTunnelIDFromToken(t *testing.T) {
	payload := `{"a":"acc","t":"abcd-1234","s":"secret"}`
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding} {
		if got := tunnelIDFromToken(enc.EncodeToString([]byte(payload))); got != "abcd-1234" {
			t.Fatalf("应解出 tunnel ID，实际 %q", got)
		}
	}
	for _, bad := range []string{"", "not-base64!!", base64.StdEncoding.EncodeToString([]byte("not json"))} {
		if got := tunnelIDFromToken(bad); got != "" {
			t.Fatalf("非法 Token 应返回空，实际 %q", got)
		}
	}
}

func TestProbeTargetSelection(t *testing.T) {
	e, _ := newTestEngine(t)
	e.cfg.Nodes = []*Node{
		{ID: "temp", Name: "temp", Tunnel: TunnelCfg{Mode: "temp", Domain: "demo.trycloudflare.com"}},
		{ID: "fixed", Name: "fixed", Tunnel: TunnelCfg{Mode: "fixed", Token: base64.StdEncoding.EncodeToString([]byte(`{"t":"tid-9"}`))}},
		{ID: "bare", Name: "bare", Tunnel: TunnelCfg{Mode: "temp"}},
	}
	cases := map[string]string{
		"temp":  "demo.trycloudflare.com:443",
		"fixed": "tid-9.cfargotunnel.com:7844",
		"bare":  defaultProbeTarget,
	}
	for id, want := range cases {
		tun := &Tunnel{eng: e, id: id}
		if got, ok := tun.probeTarget(); !ok || got != want {
			t.Fatalf("%s 探测目标应为 %q，实际 %q ok=%v", id, want, got, ok)
		}
	}

	// 目标覆盖：显式 host:port 优先。
	s := e.Settings()
	s.ProbeTarget = "edge.example.com:9999"
	if err := e.SaveSettings(s); err != nil {
		t.Fatal(err)
	}
	if got, _ := (&Tunnel{eng: e, id: "temp"}).probeTarget(); got != "edge.example.com:9999" {
		t.Fatalf("覆盖目标未生效: %q", got)
	}

	// 关闭探测：返回 ok=false。
	s.ProbeEnabled = false
	if err := e.SaveSettings(s); err != nil {
		t.Fatal(err)
	}
	if _, ok := (&Tunnel{eng: e, id: "temp"}).probeTarget(); ok {
		t.Fatal("关闭探测后不应返回目标")
	}
}

func TestWaitRetryDisablesProbeAfterFailures(t *testing.T) {
	e, _ := newTestEngine(t)
	e.cfg.Nodes = []*Node{{ID: "n", Name: "n", Tunnel: TunnelCfg{Mode: "temp", Domain: "probe.test"}}}
	tun := &Tunnel{eng: e, id: "n"}

	oldProbe, oldEvery, oldMin := retryProbe, retryProbeEvery, retryProbeMinDelay
	calls := 0
	retryProbe = func(context.Context, string) error { calls++; return errors.New("dial failed") }
	retryProbeEvery = 5 * time.Millisecond
	retryProbeMinDelay = time.Millisecond
	t.Cleanup(func() { retryProbe, retryProbeEvery, retryProbeMinDelay = oldProbe, oldEvery, oldMin })

	if tun.waitRetry(context.Background(), 200*time.Millisecond) {
		t.Fatal("不应因取消返回")
	}
	if calls != probeDisableAfter {
		t.Fatalf("连续失败 %d 次后应停探，实际探测 %d 次", probeDisableAfter, calls)
	}
	if !tun.probeDisabled {
		t.Fatal("停探后 probeDisabled 应为 true")
	}
}

func TestWaitRetryProbeDisabledBySetting(t *testing.T) {
	e, _ := newTestEngine(t)
	e.cfg.Nodes = []*Node{{ID: "n", Name: "n", Tunnel: TunnelCfg{Mode: "temp", Domain: "probe.test"}}}
	s := e.Settings()
	s.ProbeEnabled = false
	if err := e.SaveSettings(s); err != nil {
		t.Fatal(err)
	}
	tun := &Tunnel{eng: e, id: "n"}

	oldProbe, oldEvery, oldMin := retryProbe, retryProbeEvery, retryProbeMinDelay
	calls := 0
	retryProbe = func(context.Context, string) error { calls++; return nil }
	retryProbeEvery = 5 * time.Millisecond
	retryProbeMinDelay = time.Millisecond
	t.Cleanup(func() { retryProbe, retryProbeEvery, retryProbeMinDelay = oldProbe, oldEvery, oldMin })

	if tun.waitRetry(context.Background(), 60*time.Millisecond) {
		t.Fatal("不应因取消返回")
	}
	if calls != 0 {
		t.Fatalf("关闭探测后不应 dial，实际 %d 次", calls)
	}
}
