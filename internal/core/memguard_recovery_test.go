package core

import (
	"testing"
	"time"
)

func resetMemoryGlobals(t *testing.T) {
	t.Helper()
	prevProfile := lowMemoryProfile.Load()
	prevPinned := lowMemPinned.Load()
	prevOOM := oomDegraded.Load()
	prevStreak := lowMemStreak.Load()
	prevCap := oomConnCap.Load()
	prevNormal := normalSettings.Load()
	t.Cleanup(func() {
		lowMemoryProfile.Store(prevProfile)
		lowMemPinned.Store(prevPinned)
		oomDegraded.Store(prevOOM)
		lowMemStreak.Store(prevStreak)
		oomConnCap.Store(prevCap)
		if prevNormal != nil {
			normalSettings.Store(prevNormal)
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
