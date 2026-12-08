package biz

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
)

// 2026-12-09 日历数据落地 W4 回归：日历按 premiere_date（播出日）
// 分组，不再按 date_added（入库日）分组；premiere_date 为空的
// 行不进日历。分组的 +8h 换算不变。
func TestCalendarGroupsByPremiereDate(t *testing.T) {
	pool := userEmbyPool(t)
	s, token := userEmbyServer(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries (id, guid, name, is_enabled) VALUES (10, 'lib-guid', '电影', true)`); err != nil {
		t.Fatal(err)
	}
	// 日历 prefetch 查演职表（personCols 七列）；夹具里没有，
	// 本测试自备一张空表（不改共享 userEmbyPool 夹具）。
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS emby_people (
		id bigint PRIMARY KEY, item_id bigint, name text, role text,
		image text, sort_order bigint, person_tmdb_id bigint)`); err != nil {
		t.Fatal(err)
	}
	seedItem(t, pool, 100, "g-series", "series", "剧集A", 10, "")
	seedItem(t, pool, 101, "g-ep1", "episode", "第1集", 10, "")
	seedItem(t, pool, 102, "g-ep2", "episode", "第2集", 10, "")
	seedItem(t, pool, 103, "g-ep3", "episode", "第3集", 10, "")
	seedItem(t, pool, 200, "g-movie", "movie", "电影B", 10, "")
	// 入库日全部钉在 2026-11-21（迁移导入日）；播出日各不相同，
	// 以此区分两种分组口径。
	if _, err := pool.Exec(ctx, `
		UPDATE emby_items SET date_added = '2026-11-21 10:00:00+00' WHERE id IN (101, 102, 103, 200);
		UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 1,
			premiere_date = '2026-12-10 02:00:00+00' WHERE id = 101;
		UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 2,
			premiere_date = '2026-12-10 20:00:00+00' WHERE id = 102;
		UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 3 WHERE id = 103;
		UPDATE emby_items SET premiere_date = '2026-12-10 10:00:00+00' WHERE id = 200;
	`); err != nil {
		t.Fatal(err)
	}
	rec := doUserReq(s.Handler(), "GET", "/api/user/emby/calendar?start=2026-12-01&end=2026-12-31", token, "")
	if rec.Code != 200 {
		t.Fatalf("calendar = %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Days []struct {
			Date  string `json:"date"`
			Count int    `json:"count"`
			Items []struct {
				ID string `json:"Id"`
			} `json:"items"`
		} `json:"days"`
		Types map[string]int `json:"types"`
		Total int            `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, rec.Body.String())
	}
	byDay := map[string][]string{}
	for _, d := range resp.Days {
		for _, it := range d.Items {
			byDay[d.Date] = append(byDay[d.Date], it.ID)
		}
	}
	// 101 播出 12-10 02:00 UTC（+8h 仍在 12-10），200 同日：
	// 若仍按 date_added 分组，两者会落在 11-21（不在请求区间内）。
	if !calendarContainsAll(byDay["2026-12-10"], "g-ep1", "g-movie") {
		t.Errorf("2026-12-10 = %v, want [g-ep1 g-movie]", byDay["2026-12-10"])
	}
	// 102 播出 12-10 20:00 UTC（+8h 跨到 12-11）：分组换算仍用 +8h。
	if !calendarContainsAll(byDay["2026-12-11"], "g-ep2") {
		t.Errorf("2026-12-11 = %v, want [g-ep2]", byDay["2026-12-11"])
	}
	// 103 无 premiere_date：不进日历。
	for day, ids := range byDay {
		for _, id := range ids {
			if id == "g-ep3" {
				t.Errorf("无播出日期的 g-ep3 不应出现在日历（见于 %s）", day)
			}
		}
	}
	if resp.Total != 3 {
		t.Errorf("total = %d, want 3", resp.Total)
	}
	if resp.Types["episode"] != 2 || resp.Types["movie"] != 1 {
		t.Errorf("types = %v, want episode 2 / movie 1", resp.Types)
	}
}

func calendarContainsAll(got []string, want ...string) bool {
	for _, w := range want {
		found := false
		for _, g := range got {
			if g == w {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// ensureCalendarPremiereIndex 幂等：跑两次不报错，索引恰好一个。
func TestEnsureCalendarPremiereIndex(t *testing.T) {
	pool := userEmbyPool(t)
	srv := &Server{pool: pool, log: slog.Default()}
	ctx := context.Background()
	if err := srv.ensureCalendarPremiereIndex(ctx); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := srv.ensureCalendarPremiereIndex(ctx); err != nil {
		t.Fatalf("ensure again: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes
		WHERE schemaname = 'public' AND tablename = 'emby_items'
		  AND indexname = 'idx_item_premiere'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("idx_item_premiere count = %d, want 1", n)
	}
}
