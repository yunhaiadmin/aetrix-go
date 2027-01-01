package biz

// 播放统计统一视图单测：纯函数口径（窗口收敛、样本门槛、
// 成功率 null 语义、排序稳定性）+ relay 取数容错（httptest
// 替身，不碰真 proto 进程）。真库分组查询与 player_gate 同
// harness 思路，本文件不重复搭库：SQL 形状靠 CI 全量与生产
// 亲验兜底，分区容错保证单表缺失不整页挂。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPlaybackStatsWindowHours(t *testing.T) {
	cases := map[string]int64{
		"":     168,
		"24":   24,
		"1":    24,
		"25":   168,
		"168":  168,
		"720":  168,
		"abc":  168,
		"-5":   168,
		" 24 ": 24,
	}
	for raw, want := range cases {
		if got := playbackStatsWindowHours(raw); got != want {
			t.Errorf("hours=%q: got %d, want %d", raw, got, want)
		}
	}
}

func TestPlaybackRateSampleDiscipline(t *testing.T) {
	// 分母为 0：成功率必须为 nil，不许显 0% 冒充全失败。
	rate, sufficient := playbackRate(0, 0)
	if rate != nil || sufficient {
		t.Errorf("empty: rate=%v sufficient=%v, want nil/false", rate, sufficient)
	}
	// 样本不足：率照常给，但 sufficient=false，前端标「样本不足」不上色。
	rate, sufficient = playbackRate(1, 1)
	if rate == nil || *rate != 1 || sufficient {
		t.Errorf("tiny sample: rate=%v sufficient=%v, want 1/false", rate, sufficient)
	}
	// 恰达门槛：sufficient=true。
	rate, sufficient = playbackRate(19, playbackStatsMinSample)
	if rate == nil || *rate != 0.95 || !sufficient {
		t.Errorf("at threshold: rate=%v sufficient=%v, want 0.95/true", rate, sufficient)
	}
}

func TestPlaybackStatsRowShape(t *testing.T) {
	row := playbackStatsRow("Rex", "国际线路", 30, 27)
	if row["failed"] != int64(3) || row["sufficient"] != true {
		t.Errorf("row = %v, want failed=3 sufficient=true", row)
	}
}

func TestSortPlaybackRowsStable(t *testing.T) {
	rows := []map[string]any{
		playbackStatsRow("B", "国际线路", 10, 9),
		playbackStatsRow("A", "国内直连", 10, 8),
		playbackStatsRow("C", "国际线路", 50, 49),
	}
	sortPlaybackRows(rows)
	if rows[0]["dim_a"] != "C" || rows[1]["dim_a"] != "A" || rows[2]["dim_a"] != "B" {
		t.Errorf("order = %v/%v/%v, want C/A/B",
			rows[0]["dim_a"], rows[1]["dim_a"], rows[2]["dim_a"])
	}
}

func TestFetchRelayStats(t *testing.T) {
	old := relayStatsURL
	defer func() { relayStatsURL = old }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"hit_requests":30,"miss_requests":10}`))
	}))
	defer srv.Close()
	relayStatsURL = srv.URL
	stats, err := fetchRelayStats(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if stats["hit_rate"] != 0.75 {
		t.Errorf("hit_rate = %v, want 0.75", stats["hit_rate"])
	}

	// 分母为 0：hit_rate 为 nil，不冒充 0%。
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"hit_requests":0,"miss_requests":0}`))
	}))
	defer srv2.Close()
	relayStatsURL = srv2.URL
	stats, err = fetchRelayStats(context.Background())
	if err != nil {
		t.Fatalf("fetch empty: %v", err)
	}
	if stats["hit_rate"] != nil {
		t.Errorf("hit_rate = %v, want nil", stats["hit_rate"])
	}

	// 非 200：回 error，调用方明示取不到。
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv3.Close()
	relayStatsURL = srv3.URL
	if _, err := fetchRelayStats(context.Background()); err == nil {
		t.Error("non-200: want error, got nil")
	}
}
