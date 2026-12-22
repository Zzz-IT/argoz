package core

import (
	"strings"
	"testing"
	"time"

	"argoz/internal/sys"
)

func resetMemoryGlobals(t *testing.T) {
	t.Helper()
	prevProfile := lowMemoryProfile.Load()
	prevPinned := lowMemPinned.Load()
	prevOOM := oomDegraded.Load()
	prevStreak := lowMemStreak.Load()
	prevCap := oomConnCap.Load()
	prevNormal := normalSettings.Load()
	prevMode := memoryModeCfg.Load()
	prevEvent := memoryEvent.Load()
	t.Cleanup(func() {
		lowMemoryProfile.Store(prevProfile)
		lowMemPinned.Store(prevPinned)
		oomDegraded.Store(prevOOM)
		lowMemStreak.Store(prevStreak)
		oomConnCap.Store(prevCap)
		if prevNormal != nil {
			normalSettings.Store(prevNormal)
		}
		if prevMode != nil {
			memoryModeCfg.Store(prevMode)
		}
		if prevEvent != nil {
			memoryEvent.Store(prevEvent)
		}
	})
}

func TestLowMemoryExitThreshold(t *testing.T) {
	cases := []struct {
		limit, want int
	}{
		{0, 48},
		{64, 48},
		{128, 48},
		{256, 64},
		{512, 128},
	}
	for _, tc := range cases {
		if got := lowMemoryExitThresholdMB(tc.limit); got != tc.want {
			t.Fatalf("limit=%d 退出阈值应为 %d，实际 %d", tc.limit, tc.want, got)
		}
	}
}

func TestNextRecoveryStreakHysteresis(t *testing.T) {
	exit := 48
	streak := 0
	// 低于阈值立即清零，且不退出。
	for i := 0; i < 3; i++ {
		var exitNow bool
		streak, exitNow = nextRecoveryStreak(40+i, exit, streak)
		if streak != 0 || exitNow {
			t.Fatalf("低于阈值应清零，实际 streak=%d exit=%v", streak, exitNow)
		}
	}
	// 阈值附近震荡：50, 47, 55 -> 只有第二次被清零，不会累积到 3。
	steps := []struct {
		avail int
		want  int
	}{
		{50, 1},
		{47, 0},
		{55, 1},
		{56, 2},
		{57, 3},
	}
	var exitNow bool
	for i, st := range steps {
		streak, exitNow = nextRecoveryStreak(st.avail, exit, streak)
		if streak != st.want {
			t.Fatalf("第 %d 步 streak 应为 %d，实际 %d", i+1, st.want, streak)
		}
	}
	if !exitNow {
		t.Fatal("连续 3 次高于阈值后应允许退出")
	}
}

func TestTryExitLowMemoryRestoresSettings(t *testing.T) {
	resetMemoryGlobals(t)
	lowMemoryProfile.Store(true)
	lowMemPinned.Store(false)
	oomDegraded.Store(true)
	lowMemStreak.Store(3)
	oomConnCap.Store(8)
	normal := defaultSettings()
	normal.MaxConns = 200
	normal.UDPEnabled = true
	normalSettings.Store(normal)

	restored, ok := TryExitLowMemory()
	if !ok {
		t.Fatal("满足条件时应退出降级")
	}
	if LowMemoryActive() {
		t.Fatal("退出后不应再是低内存模式")
	}
	if oomConnCap.Load() != 0 {
		t.Fatalf("OOM 连接上限应清零，实际 %d", oomConnCap.Load())
	}
	if restored.MaxConns != 200 || !restored.UDPEnabled {
		t.Fatalf("应还原用户原始设置，实际 MaxConns=%d UDP=%v", restored.MaxConns, restored.UDPEnabled)
	}
	if LowMemoryState() != "normal" {
		t.Fatalf("状态应为 normal，实际 %q", LowMemoryState())
	}
}

func TestTryExitLowMemoryHonorsExplicitLowMode(t *testing.T) {
	resetMemoryGlobals(t)
	lowMemoryProfile.Store(true)
	lowMemPinned.Store(true)
	oomConnCap.Store(8)

	if _, ok := TryExitLowMemory(); ok {
		t.Fatal("显式 memory_mode=low 不应自动退出")
	}
	if !LowMemoryActive() {
		t.Fatal("显式低内存模式应保持开启")
	}
	if LowMemoryState() != "config-low" {
		t.Fatalf("状态应为 config-low，实际 %q", LowMemoryState())
	}
}

func TestLowMemoryStateValues(t *testing.T) {
	resetMemoryGlobals(t)
	lowMemoryProfile.Store(false)
	if got := LowMemoryState(); got != "normal" {
		t.Fatalf("normal 期望 normal，实际 %q", got)
	}
	lowMemoryProfile.Store(true)
	lowMemPinned.Store(false)
	oomDegraded.Store(true)
	if got := LowMemoryState(); got != "oom-degraded" {
		t.Fatalf("OOM 降级期望 oom-degraded，实际 %q", got)
	}
	oomDegraded.Store(false)
	if got := LowMemoryState(); got != "auto-low" {
		t.Fatalf("自动降级期望 auto-low，实际 %q", got)
	}
}

// 隧道 up 时 Statuses 不应再带历史错误或重试计划。
func TestStatusesClearErrorWhenUp(t *testing.T) {
	e, _ := newTestEngine(t)
	e.cfg.Nodes = []*Node{{ID: "n1", Name: "up-node", Protocol: "vless", Port: 21500}}
	rt := &nodeRuntime{eng: e, node: *e.cfg.Nodes[0], settings: defaultSettings(), state: "up", lastErr: "旧错误：connection reset"}
	e.rt["n1"] = rt

	sts := e.Statuses()
	if len(sts) != 1 {
		t.Fatalf("状态数量异常: %d", len(sts))
	}
	if sts[0].State != "up" {
		t.Fatalf("状态应为 up，实际 %q", sts[0].State)
	}
	if sts[0].Err != "" || !sts[0].NextRetry.IsZero() {
		t.Fatalf("up 状态不应展示历史错误/重试: err=%q next=%s", sts[0].Err, sts[0].NextRetry)
	}
	// down 状态仍带错误，便于排查。
	rt.mu.Lock()
	rt.state = "down"
	rt.mu.Unlock()
	sts = e.Statuses()
	if len(sts) != 1 {
		t.Fatalf("状态数量异常: %d", len(sts))
	}
	if sts[0].Err == "" {
		t.Fatal("down 状态应保留错误信息")
	}
}

func TestRuntimeIntervalUnaffectedByRecoveryLoop(t *testing.T) {
	if memoryRecoveryEvery != 5*time.Minute {
		t.Fatalf("恢复检查节拍应为 5 分钟，实际 %s", memoryRecoveryEvery)
	}
}

// memory_mode=normal：OOM 事件不得切低内存、不得降低连接准入。
func TestOOMDegradeHonorsNormalMode(t *testing.T) {
	resetMemoryGlobals(t)
	lowMemoryProfile.Store(false)
	normalPinned.Store(true)
	lowMemPinned.Store(false)
	oomDegraded.Store(false)
	oomConnCap.Store(0)
	memoryModeCfg.Store("normal")

	actions := applyOOMDegrade(0, 1)

	if LowMemoryActive() {
		t.Fatal("normal 模式不得进入低内存基线")
	}
	if oomConnCap.Load() != 0 {
		t.Fatalf("normal 模式不得降低连接准入，oomConnCap=%d", oomConnCap.Load())
	}
	if LowMemoryState() != "normal" {
		t.Fatalf("状态应为 normal，实际 %q", LowMemoryState())
	}
	joined := strings.Join(actions, "；")
	if !strings.Contains(joined, "normal") || !strings.Contains(joined, "UDP") {
		t.Fatalf("动作应说明保持准入并关闭 UDP，实际: %s", joined)
	}
	mode, state, _, reason := MemoryStatus()
	if mode != "normal" && mode != "" {
		t.Fatalf("配置模式应为 normal，实际 %q", mode)
	}
	if state != "normal" || reason == "" {
		t.Fatalf("状态/事件异常: state=%q reason=%q", state, reason)
	}
}

// auto 模式：OOM 事件仍会降级，并记录可恢复的 oom-degraded 状态。
func TestOOMDegradeAutoModeSetsLowMemory(t *testing.T) {
	resetMemoryGlobals(t)
	lowMemoryProfile.Store(false)
	normalPinned.Store(false)
	lowMemPinned.Store(false)
	oomDegraded.Store(false)
	oomConnCap.Store(0)
	memoryModeCfg.Store("auto")

	applyOOMDegrade(0, 2)

	if !LowMemoryActive() {
		t.Fatal("auto 模式 OOM 后应进入低内存基线")
	}
	if oomConnCap.Load() != int64(oomDegradeMaxConns) {
		t.Fatalf("连接上限应降到 %d，实际 %d", oomDegradeMaxConns, oomConnCap.Load())
	}
	if LowMemoryState() != "oom-degraded" {
		t.Fatalf("状态应为 oom-degraded，实际 %q", LowMemoryState())
	}
	if _, _, _, reason := MemoryStatus(); !strings.Contains(reason, "OOM 降级") {
		t.Fatalf("应记录降级原因，实际 %q", reason)
	}
}

func TestCloudflaredGoMemLimit(t *testing.T) {
	cases := map[int]string{
		0:   "",
		64:  "24MiB",
		96:  "32MiB",
		128: "40MiB",
		256: "80MiB",
		512: "96MiB",
	}
	for limit, want := range cases {
		if got := cloudflaredGoMemLimit(limit); got != want {
			t.Fatalf("limit=%d 期望 %q，实际 %q", limit, want, got)
		}
	}
	// 外部已设置 GOMEMLIMIT 时不覆盖。
	t.Setenv("GOMEMLIMIT", "64MiB")
	if extra := cloudflaredMemoryEnv(); len(extra) != 0 {
		t.Fatalf("外部 GOMEMLIMIT 不应被覆盖，实际 %v", extra)
	}
}

func TestOOMRetryDelayLadder(t *testing.T) {
	withNoJitter(t)
	want := []time.Duration{5 * time.Second, 15 * time.Second, 60 * time.Second, 5 * time.Minute}
	for i, w := range want {
		if got := oomRetryDelay(i + 1); got != w {
			t.Fatalf("第 %d 次 OOM 重试应为 %s，实际 %s", i+1, w, got)
		}
	}
	for _, n := range []int{5, 9, 100} {
		if got := oomRetryDelay(n); got != 5*time.Minute {
			t.Fatalf("第 %d 次应封顶 5 分钟，实际 %s", n, got)
		}
	}
	if got := oomRetryDelay(0); got != 5*time.Second {
		t.Fatalf("计数 0 应按第 1 档 5s，实际 %s", got)
	}
}

func TestUpdateMemoryBlockReason(t *testing.T) {
	cases := []struct {
		name  string
		info  sys.MemInfo
		block bool
	}{
		{"电流达 high 90%", sys.MemInfo{CgroupHighMB: 96, CgroupCurrentMB: 90}, true},
		{"电流未达 high 90%", sys.MemInfo{CgroupHighMB: 96, CgroupCurrentMB: 80}, false},
		{"可用低于 24MB", sys.MemInfo{AvailableMB: 10}, true},
		{"可用充足", sys.MemInfo{AvailableMB: 100}, false},
		{"无数据不阻塞", sys.MemInfo{}, false},
	}
	for _, tc := range cases {
		block, reason := updateMemoryBlockReason(tc.info)
		if block != tc.block {
			t.Fatalf("%s: 期望 block=%v，实际 %v（%s）", tc.name, tc.block, block, reason)
		}
		if block && reason == "" {
			t.Fatalf("%s: 阻塞时必须给出原因", tc.name)
		}
	}
}
