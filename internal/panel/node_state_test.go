package panel

import (
	"strings"
	"testing"
)

func TestDetailLinesUpStateHidesHistoryError(t *testing.T) {
	t.Setenv("ARGOZ_COLS", "100")
	node := Node{Name: "n", Protocol: "vless", Port: 21500, Path: "/x"}
	st := NodeStatus{Node: node, State: "up", Err: "旧错误：connection reset", Restarts: 3}

	joined := strings.Join(detailLines(node, st, Settings{}), "\n")
	if strings.Contains(joined, "错误 ") {
		t.Fatalf("up 状态不应展示错误: %s", joined)
	}
	if !strings.Contains(joined, "累计重连 3 次") {
		t.Fatalf("up 状态应显示弱提示: %s", joined)
	}
}

func TestDetailLinesDownStateShowsError(t *testing.T) {
	t.Setenv("ARGOZ_COLS", "100")
	node := Node{Name: "n", Protocol: "vless", Port: 21500, Path: "/x"}
	st := NodeStatus{Node: node, State: "down", Err: "connection reset", Restarts: 2}

	joined := strings.Join(detailLines(node, st, Settings{}), "\n")
	if !strings.Contains(joined, "错误 ") || !strings.Contains(joined, "connection reset") {
		t.Fatalf("down 状态应展示错误: %s", joined)
	}
}
