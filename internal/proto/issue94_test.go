package proto

import "testing"

// TestHealthyStreamNodes 对齐 pick_node 的候选集口径：无记录默认
// 健康、不健康的摘除、全不健康降级回全部。
func TestHealthyStreamNodes(t *testing.T) {
	nodes := []streamNode{
		{url: "http://a", weight: 100},
		{url: "http://b", weight: 100},
		{url: "http://c", weight: 100},
	}
	if got := healthyStreamNodes(nodes, nil); len(got) != 3 {
		t.Fatalf("nil health: got %d nodes", len(got))
	}
	got := healthyStreamNodes(nodes, map[string]bool{"http://b": false})
	if len(got) != 2 || got[0].url != "http://a" || got[1].url != "http://c" {
		t.Fatalf("filtered: %+v", got)
	}
	got = healthyStreamNodes(nodes, map[string]bool{
		"http://a": false, "http://b": false, "http://c": false,
	})
	if len(got) != 3 {
		t.Fatalf("all unhealthy must fall back to all: got %d", len(got))
	}
	if got := healthyStreamNodes(nil, map[string]bool{"http://a": false}); got != nil {
		t.Fatalf("empty nodes: %+v", got)
	}
}
