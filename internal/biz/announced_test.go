package biz

// 未播出集占位行（W5 / PR-2）biz 侧回归（真库，
// MB_TEST_DATABASE_URL 门控）：
//   - 日历唯一可见处：占位行进日历（身份门靠建行时
//     has_identity=true 通过），DTO 带 IsAnnounced；
//   - 计数与下一集排除：seriesCounts/childCount/unplayedFor/
//     nextUpFirstUnwatched/episodeIDs 一律不含占位行。

import (
	"context"
	"encoding/json"
	"testing"
)

func TestAnnouncedVisibleInCalendar(t *testing.T) {
	pool := userEmbyPool(t)
	s, token := userEmbyServer(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries (id, guid, name, is_enabled) VALUES (10, 'lib-guid', '电影', true)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS emby_people (
		id bigint PRIMARY KEY, item_id bigint, name text, role text,
		image text, sort_order bigint, person_tmdb_id bigint)`); err != nil {
		t.Fatal(err)
	}
	seedItem(t, pool, 100, "g-series", "series", "剧集A", 10, "")
	seedItem(t, pool, 101, "g-ep1", "episode", "第1集", 10, "")
	seedItem(t, pool, 102, "announced:tmdb:999", "episode", "第2集", 10, "")
	if _, err := pool.Exec(ctx, `
		UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 1,
			premiere_date = '2026-12-10 02:00:00+00' WHERE id = 101;
		UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 2,
			premiere_date = '2026-12-20 02:00:00+00',
			is_announced = true, tmdb_id = '999' WHERE id = 102;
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
				ID          string `json:"Id"`
				IsAnnounced bool   `json:"IsAnnounced"`
			} `json:"items"`
		} `json:"days"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("calendar decode: %v", err)
	}
	byDate := map[string][]string{}
	announced := map[string]bool{}
	for _, d := range resp.Days {
		for _, it := range d.Items {
			byDate[d.Date] = append(byDate[d.Date], it.ID)
			if it.IsAnnounced {
				announced[it.ID] = true
			}
		}
	}
	found := func(date, id string) bool {
		for _, v := range byDate[date] {
			if v == id {
				return true
			}
		}
		return false
	}
	if !found("2026-12-10", "g-ep1") {
		t.Errorf("日历 2026-12-10 缺真实集 g-ep1: %+v", byDate)
	}
	if !found("2026-12-20", "announced:tmdb:999") {
		t.Errorf("日历 2026-12-20 缺占位行 announced:tmdb:999: %+v", byDate)
	}
	if !announced["announced:tmdb:999"] {
		t.Errorf("占位行 DTO 缺 IsAnnounced=true")
	}
	if announced["g-ep1"] {
		t.Errorf("真实集 g-ep1 不应带 IsAnnounced")
	}
}

func TestAnnouncedExcludedFromCountsAndNextUp(t *testing.T) {
	pool := userEmbyPool(t)
	s, _ := userEmbyServer(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries (id, guid, name, is_enabled) VALUES (10, 'lib-guid', '电影', true)`); err != nil {
		t.Fatal(err)
	}
	seedItem(t, pool, 100, "g-series", "series", "剧集A", 10, "")
	seedItem(t, pool, 103, "g-season1", "season", "第 1 季", 10, "")
	seedItem(t, pool, 101, "g-ep1", "episode", "第1集", 10, "")
	seedItem(t, pool, 102, "announced:tmdb:999", "episode", "第2集", 10, "")
	seedItem(t, pool, 200, "g-series2", "series", "只有占位行的剧", 10, "")
	seedItem(t, pool, 201, "announced:tmdb:1001", "episode", "第1集", 10, "")
	if _, err := pool.Exec(ctx, `
		UPDATE emby_items SET series_id = 100, season_number = 1, parent_id = 100 WHERE id = 103;
		UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 1, parent_id = 103 WHERE id = 101;
		UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 2, parent_id = 103, is_announced = true, tmdb_id = '999' WHERE id = 102;
		UPDATE emby_items SET series_id = 200, season_number = 1, episode_number = 1, is_announced = true, tmdb_id = '1001' WHERE id = 201;
	`); err != nil {
		t.Fatal(err)
	}
	dc := s.newMlDtoCtx(ctx, 1, true)
	// seriesCounts：季数 1、集数 1（占位行不计）。
	seasons, eps, err := dc.seriesCounts(100)
	if err != nil {
		t.Fatalf("seriesCounts: %v", err)
	}
	if seasons != 1 || eps != 1 {
		t.Errorf("seriesCounts(100) = 季 %d/集 %d, want 1/1（占位行不计）", seasons, eps)
	}
	// childCount（季的 fallback 口径）：只计真实集。
	if n := dc.childCount(&mlItem{ID: 103, ItemType: "season"}); n == nil || *n != 1 {
		t.Errorf("childCount(季) = %v, want 1", n)
	}
	// unplayedFor：未看 1（占位行无 UMD 也不计）。
	if n := dc.unplayedFor(&mlItem{ID: 100, ItemType: "series"}); n != 1 {
		t.Errorf("unplayedFor(剧) = %d, want 1", n)
	}
	// nextUpFirstUnwatched：剧 100 下一集是真实集；剧 200 无下一集。
	next, err := s.nextUpFirstUnwatched(ctx, 1, []int64{100, 200})
	if err != nil {
		t.Fatalf("nextUpFirstUnwatched: %v", err)
	}
	if ep, ok := next[100]; !ok || ep == nil || ep.GUID != "g-ep1" {
		t.Errorf("剧 100 下一集 = %+v, want g-ep1", ep)
	}
	if _, ok := next[200]; ok {
		t.Errorf("剧 200 返回了下一集（只有占位行，应无下一集）")
	}
	// episodeIDs（播放状态聚集合）：只含真实集。
	ids := s.episodeIDs(ctx, 100)
	if len(ids) != 1 || ids[0] != 101 {
		t.Errorf("episodeIDs(100) = %v, want [101]", ids)
	}
}
