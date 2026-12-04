package nodehealth

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// newHealthServer 起一个只回固定状态码的假节点。
func newHealthServer(t *testing.T, code int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestProbeOnceStateTransitions(t *testing.T) {
	r := New(nil, nil, slog.Default())
	r.loadNodes = func(context.Context) []string {
		return []string{"http://a:8000", "http://b:8000"}
	}
	healthy := map[string]bool{"http://a:8000": true, "http://b:8000": false}
	r.probe = func(_ context.Context, url string) bool { return healthy[url] }
	r.now = func() time.Time { return time.Unix(1700000000, 0) }

	r.ProbeOnce(context.Background())
	if st := r.state["http://a:8000"]; st == nil || !st.Healthy || st.FailCount != 0 || st.LastCheck != 1700000000 {
		t.Fatalf("a state = %+v", st)
	}
	if st := r.state["http://b:8000"]; st == nil || st.Healthy || st.FailCount != 1 {
		t.Fatalf("b state = %+v", st)
	}
	// 再失败一轮：fail_count 累加。
	r.ProbeOnce(context.Background())
	if st := r.state["http://b:8000"]; st.FailCount != 2 {
		t.Fatalf("b fail_count = %d, want 2", st.FailCount)
	}
	// 恢复：fail_count 清零。
	healthy["http://b:8000"] = true
	r.ProbeOnce(context.Background())
	if st := r.state["http://b:8000"]; !st.Healthy || st.FailCount != 0 {
		t.Fatalf("b recovered = %+v", st)
	}
	// 发布形状：JSON 字段与 node_health._node_health 一致。
	raw, err := json.Marshal(r.state)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]NodeState
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !back["http://a:8000"].Healthy || back["http://b:8000"].FailCount != 0 {
		t.Fatalf("roundtrip = %+v", back)
	}
}

func TestLoadNodesDefaults(t *testing.T) {
	r := New(nil, nil, slog.Default())
	// pool 为 nil（无 DB）→ 默认本机单节点（get_nodes 口径）。
	got := r.loadNodesFromDB(context.Background())
	if len(got) != 1 || got[0] != defaultNodeURL {
		t.Fatalf("default nodes = %v", got)
	}
}

func TestProbeHTTPStatus(t *testing.T) {
	// 200 → 健康；500 → 不健康（_check_one 口径）。
	r := New(nil, nil, slog.Default())
	srv := newHealthServer(t, 200)
	if !r.probeHTTP(context.Background(), srv) {
		t.Fatal("200 must be healthy")
	}
	srv2 := newHealthServer(t, 500)
	if r.probeHTTP(context.Background(), srv2) {
		t.Fatal("500 must be unhealthy")
	}
	if r.probeHTTP(context.Background(), "http://127.0.0.1:1") {
		t.Fatal("connection refused must be unhealthy")
	}
}
