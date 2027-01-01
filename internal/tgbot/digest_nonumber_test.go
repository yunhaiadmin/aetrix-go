// digest_nonumber_test.go：无集号单集 digest 播报回归。
//
// 背景：TG「更新入库」播报连续 3 天静默，根因是 collectEpisodeGroups
// 把 EpisodeNumber 为 nil 的单集直接 continue 丢弃，且 episodeGroupUnits
// 在全组无集号时返回 nil；生产 208 条无集号单集就这样被静默吞掉。
// 修法：无集号单集正常成组、按集数渲染（不编造集号），丢弃行记数日志。
package tgbot

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func digestIntPtr(v int) *int              { return &v }
func digestInt64Ptr(v int64) *int64        { return &v }
func digestTimePtr(t time.Time) *time.Time { return &t }

func digestUnnumberedGroup() *EpisodeGroup {
	now := time.Now()
	series := &Item{ID: 900001, Name: "测试剧", ProductionYear: digestIntPtr(2024)}
	eps := []*Item{
		{ID: 900101, ItemType: "episode", SeriesID: digestInt64Ptr(900001), SeasonNumber: digestIntPtr(1), EpisodeNumber: nil, DateAdded: digestTimePtr(now.Add(-2 * time.Hour))},
		{ID: 900102, ItemType: "episode", SeriesID: digestInt64Ptr(900001), SeasonNumber: digestIntPtr(1), EpisodeNumber: nil, DateAdded: digestTimePtr(now.Add(-90 * time.Minute))},
		{ID: 900103, ItemType: "episode", SeriesID: digestInt64Ptr(900001), SeasonNumber: digestIntPtr(1), EpisodeNumber: nil, DateAdded: digestTimePtr(now.Add(-1 * time.Hour))},
	}
	return &EpisodeGroup{Series: series, Season: 1, Episodes: eps, FirstAdded: eps[0].DateAdded}
}

// 全组无集号：按集数渲染，不编造集号；分片与标记路径同样走通。
func TestDigestUnnumberedGroupRendersCount(t *testing.T) {
	g := digestUnnumberedGroup()
	line := FormatEpisodeLine(g)
	if want := "📺测试剧 (2024) S01 新增 3 集"; line != want {
		t.Fatalf("FormatEpisodeLine = %q, want %q", line, want)
	}
	if strings.Contains(line, "E0") {
		t.Fatalf("无集号行不应含集号段: %q", line)
	}
	units := episodeGroupUnits(g, true)
	if len(units) == 0 {
		t.Fatalf("episodeGroupUnits 全组无集号返回 nil，集被丢弃")
	}
	if !strings.Contains(units[0].Text, "新增 3 集") {
		t.Fatalf("unit 文本缺“新增 3 集”: %q", units[0].Text)
	}
	if len(units[0].TVGroups) == 0 || len(units[0].TVGroups[0].Episodes) != 3 {
		t.Fatalf("unit 应携带 3 集用于记 sent，实际 %+v", units[0].TVGroups)
	}
	msg := BuildDigestMessage([]*EpisodeGroup{g}, nil)
	if !strings.Contains(msg, "新增 3 集") || strings.Contains(msg, "E0") {
		t.Fatalf("BuildDigestMessage 未按集数渲染: %q", msg)
	}
	chunks := BuildDigestChunks([]*EpisodeGroup{g}, nil)
	if len(chunks) == 0 {
		t.Fatalf("BuildDigestChunks 全组无集号返回空")
	}
	sent := 0
	for _, c := range chunks {
		for _, cg := range c.TVGroups {
			sent += len(cg.Episodes)
		}
	}
	if sent != 3 {
		t.Fatalf("chunks 应携带 3 集，实际 %d", sent)
	}
}

// 混合组：有集号部分渲染逐字不变，无集号部分只追加计数。
func TestDigestMixedGroupKeepsNumberedRendering(t *testing.T) {
	now := time.Now()
	series := &Item{ID: 900002, Name: "测试剧", ProductionYear: digestIntPtr(2024)}
	numbered := &EpisodeGroup{Series: series, Season: 1, Episodes: []*Item{
		{ID: 900201, ItemType: "episode", SeriesID: digestInt64Ptr(900002), SeasonNumber: digestIntPtr(1), EpisodeNumber: digestIntPtr(1), DateAdded: digestTimePtr(now.Add(-3 * time.Hour))},
		{ID: 900202, ItemType: "episode", SeriesID: digestInt64Ptr(900002), SeasonNumber: digestIntPtr(1), EpisodeNumber: digestIntPtr(2), DateAdded: digestTimePtr(now.Add(-2 * time.Hour))},
		{ID: 900203, ItemType: "episode", SeriesID: digestInt64Ptr(900002), SeasonNumber: digestIntPtr(1), EpisodeNumber: digestIntPtr(3), DateAdded: digestTimePtr(now.Add(-1 * time.Hour))},
	}}
	if got := FormatEpisodeLine(numbered); got != "📺测试剧 (2024) S01E01-E03" {
		t.Fatalf("纯有集号组渲染被改动: %q", got)
	}
	mixed := &EpisodeGroup{Series: series, Season: 1, Episodes: []*Item{
		{ID: 900211, ItemType: "episode", SeriesID: digestInt64Ptr(900002), SeasonNumber: digestIntPtr(1), EpisodeNumber: digestIntPtr(1), DateAdded: digestTimePtr(now.Add(-3 * time.Hour))},
		{ID: 900212, ItemType: "episode", SeriesID: digestInt64Ptr(900002), SeasonNumber: digestIntPtr(1), EpisodeNumber: digestIntPtr(3), DateAdded: digestTimePtr(now.Add(-2 * time.Hour))},
		{ID: 900213, ItemType: "episode", SeriesID: digestInt64Ptr(900002), SeasonNumber: digestIntPtr(1), EpisodeNumber: nil, DateAdded: digestTimePtr(now.Add(-90 * time.Minute))},
		{ID: 900214, ItemType: "episode", SeriesID: digestInt64Ptr(900002), SeasonNumber: digestIntPtr(1), EpisodeNumber: nil, DateAdded: digestTimePtr(now.Add(-1 * time.Hour))},
	}}
	if got := FormatEpisodeLine(mixed); got != "📺测试剧 (2024) S01E01、E03、新增 2 集" {
		t.Fatalf("混合组渲染 = %q, want %q", got, "📺测试剧 (2024) S01E01、E03、新增 2 集")
	}
	units := episodeGroupUnits(mixed, true)
	if len(units) == 0 {
		t.Fatalf("episodeGroupUnits 混合组返回空")
	}
	joined := ""
	for _, u := range units {
		joined += u.Text
	}
	if !strings.Contains(joined, "E01、E03") || !strings.Contains(joined, "新增 2 集") {
		t.Fatalf("混合组 unit 文本不对: %q", joined)
	}
	sent := 0
	for _, u := range units {
		for _, cg := range u.TVGroups {
			sent += len(cg.Episodes)
		}
	}
	if sent != 4 {
		t.Fatalf("混合组 units 应携带 4 集（含 2 集无集号），实际 %d", sent)
	}
}

func digestNonumberTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	_, err = pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS system_configs (
			key text PRIMARY KEY, value text, description text, updated_at timestamptz
		);
		CREATE TABLE IF NOT EXISTS tg_update_digest_sent (
			id bigserial PRIMARY KEY, item_id bigint NOT NULL, kind text, sent_at timestamptz
		);
		CREATE TABLE IF NOT EXISTS emby_items (
			id bigint PRIMARY KEY, name text, item_type text, guid text,
			series_id bigint, parent_id bigint, season_number int, episode_number int,
			date_added timestamptz, production_year int, poster_path text,
			primary_image_url text, backdrop_path text, backdrop_image_url text,
			sort_name text, original_title text, aliases text, tags text,
			pinyin_full text, pinyin_initials text, pinyin_initials_variants text,
			genres text, studios text,
			is_hidden boolean, deleted_at timestamptz, merged_into_id bigint,
			has_identity boolean, file_path text, duration_ticks bigint, library_id bigint,
			is_announced boolean
		);
		ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS is_announced boolean;
		ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS has_identity boolean;
		ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS is_hidden boolean;`)
	if err != nil {
		t.Fatalf("建测试表失败: %v", err)
	}
	return pool
}

// collect 路径：无集号单集正常成组、能渲染、记 sent 后不再重复出现；
// 缺 series / 缺 season 的行仍丢弃（但不再静默——见 collect 内计数日志）。
func TestDigestCollectGroupsUnnumberedEpisodes(t *testing.T) {
	pool := digestNonumberTestPool(t)
	ctx := context.Background()
	now := time.Now().UTC()
	seriesID, seasonID := int64(900301), int64(900302)
	epIDs := []int64{900303, 900304, 900305}
	_, err := pool.Exec(ctx, `DELETE FROM emby_items WHERE id BETWEEN 900301 AND 900399;
		DELETE FROM tg_update_digest_sent WHERE item_id BETWEEN 900301 AND 900399`)
	if err != nil {
		t.Fatalf("清测试行失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM emby_items WHERE id BETWEEN 900301 AND 900399;
			DELETE FROM tg_update_digest_sent WHERE item_id BETWEEN 900301 AND 900399`)
	})
	_, err = pool.Exec(ctx, `
		INSERT INTO emby_items (id, name, item_type, series_id, date_added, production_year, has_identity, is_hidden, is_announced)
		VALUES ($1, '测试剧', 'series', NULL, $2, 2024, true, false, false),
		       ($3, '测试剧 S1', 'season', $1, $2, 2024, true, false, false)`,
		seriesID, now.Add(-2*time.Hour), seasonID)
	if err != nil {
		t.Fatalf("插 series/season 失败: %v", err)
	}
	for i, id := range epIDs {
		_, err = pool.Exec(ctx, `
			INSERT INTO emby_items (id, name, item_type, series_id, season_number, episode_number, date_added, has_identity, is_hidden, is_announced)
			VALUES ($1, '测试剧', 'episode', $2, 1, NULL, $3, true, false, false)`,
			id, seriesID, now.Add(time.Duration(-120+i*30)*time.Minute))
		if err != nil {
			t.Fatalf("插无集号单集失败: %v", err)
		}
	}
	// 仍应丢弃的行：缺 series 链接、缺 season。
	_, err = pool.Exec(ctx, `
		INSERT INTO emby_items (id, name, item_type, series_id, parent_id, season_number, episode_number, date_added, has_identity, is_hidden, is_announced)
		VALUES (900306, '孤儿集', 'episode', NULL, NULL, 1, NULL, $1, true, false, false),
		       (900307, '无季集', 'episode', $2, NULL, NULL, NULL, $1, true, false, false)`,
		now.Add(-1*time.Hour), seriesID)
	if err != nil {
		t.Fatalf("插丢弃对照行失败: %v", err)
	}

	bot := &Bot{Pool: pool}
	groups := bot.collectEpisodeGroups(ctx, now.AddDate(0, 0, -14), nil)
	var mine *EpisodeGroup
	for _, g := range groups {
		if g.Series != nil && g.Series.ID == seriesID {
			mine = g
			break
		}
		for _, ep := range g.Episodes {
			if ep.ID == 900306 || ep.ID == 900307 {
				t.Fatalf("缺 series/season 的行不应成组，出现在 series %d 的组里", g.Series.ID)
			}
		}
	}
	if mine == nil {
		t.Fatalf("无集号单集未成组（共 %d 组）", len(groups))
	}
	if len(mine.Episodes) != 3 {
		t.Fatalf("组内应有 3 集，实际 %d", len(mine.Episodes))
	}
	msg := BuildDigestMessage([]*EpisodeGroup{mine}, nil)
	if !strings.Contains(msg, "新增 3 集") {
		t.Fatalf("collect 出的组渲染缺“新增 3 集”: %q", msg)
	}
	chunks := BuildDigestChunks([]*EpisodeGroup{mine}, nil)
	if len(chunks) == 0 {
		t.Fatalf("collect 出的组分片为空")
	}
	bot.markDigestSent(ctx, nil, []*EpisodeGroup{mine})
	var sentCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM tg_update_digest_sent WHERE item_id = ANY($1) AND kind = 'episode'`,
		epIDs).Scan(&sentCount); err != nil {
		t.Fatalf("查记 sent 失败: %v", err)
	}
	if sentCount != 3 {
		t.Fatalf("记 sent 应为 3 条，实际 %d", sentCount)
	}
	// 记 sent 后同一窗口不再取到（不再重复出现）。
	again := bot.collectEpisodeGroups(ctx, now.AddDate(0, 0, -14), nil)
	for _, g := range again {
		if g.Series != nil && g.Series.ID == seriesID {
			t.Fatalf("记 sent 后无集号组仍被取到，会重复播报")
		}
	}
}
