package enrich

// 批 4（工程攻坚）：enrich 认领增量组表对拍测试。
// 新路径：触发器同步维护 enrich_claim_groups 变体表
// （queue×skip_episode×ban_hold），认领查表排序取组；
// 旧路径：ENRICH_CLAIM_GROUPS_TABLE=0 时对全部 pending 现算
// GROUP BY。钉住：
//   - 同数据新旧 ClaimBatch 认领 id 序列逐条一致
//     （queue 三档 × limit 两档，含 due 中间态组、NULL 优先级、
//     NULL date_added、软删行照常认领的现行口径）；
//   - 变体表内容与旧 GROUP BY oracle 逐变体一致
//     （due=epoch 对 A 集、due=infinity 对 A∪T 集）；
//   - 状态变迁全覆盖：插入/认领/完成/锁定/软删/合并/优先级/
//     队列翻转/重试时间/解绑/换库/换剧/占位/跨组父级/批量更新，
//     每步变体表仍与 oracle 一致；
//   - 大积压下新路径取组显著快于旧现算（日志留数）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），专用库
// enrich_claim（fixture 每次重建 emby_items）。

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const claimGroupsTestDDL = `
DROP TABLE IF EXISTS enrich_claim_groups;
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, guid text, library_id bigint,
	item_type text, name text, original_title text, sort_name text,
	overview text, tagline text, parent_id bigint, series_id bigint,
	season_number bigint, episode_number bigint, production_year bigint,
	community_rating double precision, official_rating text,
	genres text, tags text, studios text, networks text,
	studios_logos text, networks_logos text, platforms text,
	tmdb_id text, imdb_id text, tvdb_id text, tmdb_loose_repair_at timestamptz,
	aliases text, pinyin_full text, pinyin_initials text,
	pinyin_initials_variants text,
	countries text, languages text, file_path text, drive_file_id text,
	source_id bigint, provider_file_id text, scan_title text,
	scan_year text, content_hash text, content_hash_algo text,
	identity_json text, chapters_json text, drive_share_ok boolean,
	drive_share_checked_at timestamptz, container text, size bigint,
	file_mtime timestamptz, duration_ticks bigint,
	metadata_runtime_ticks bigint, bitrate bigint, width bigint,
	height bigint, video_codec text, audio_codec text,
	audio_languages text, subtitle_languages text,
	video_resolution text, media_source text, poster_path text,
	backdrop_path text, primary_image_url text, backdrop_image_url text,
	primary_image_source text, poster_blur_hash text,
	backdrop_blur_hash text, last_probed_at timestamptz,
	moov_position text, probe_status text, probe_priority bigint,
	probe_attempts bigint, probe_next_retry_at timestamptz,
	probe_claimed_at timestamptz, probe_last_error text,
	last_scraped_at timestamptz, repair_requested_at timestamptz,
	is_hidden boolean, date_added timestamptz,
	last_content_added_at timestamptz, premiere_date timestamptz,
	date_modified timestamptz, file_fingerprint text,
	enrich_status text, enrich_attempts bigint DEFAULT 0,
	enrich_next_retry_at timestamptz, enrich_claimed_at timestamptz,
	enrich_claim_token text, enrich_last_error text,
	enrich_failed_reschedules bigint DEFAULT 0,
	enrich_none_reschedules bigint DEFAULT 0,
	enrich_priority bigint DEFAULT 0,
	enrich_field_refill_done boolean, metadata_locked boolean,
	manual_unbound boolean, metadata_source text, external_ids text,
	identity_bound boolean, has_identity boolean, is_announced boolean,
	deleted_at timestamptz, missing_since timestamptz,
	missing_count bigint, merged_into_id bigint,
	upstream_source_id bigint);
CREATE INDEX idx_item_series ON emby_items (series_id);
CREATE INDEX idx_item_parent ON emby_items (parent_id);`

func claimGroupsTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	if _, err := pool.Exec(ctx, claimGroupsTestDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	return pool
}

func claimTestEnv(pool *pgxpool.Pool) *Env {
	return &Env{Pool: pool, Tuning: NewTuning(nil), Log: slog.Default()}
}

// seedClaimFixture 铺覆盖全部认领谓词分支的种子（见文件头）。
func seedClaimFixture(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	fresh := func(min int) time.Time { return now.Add(-time.Duration(min) * time.Minute) }
	old := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	type row struct {
		id, lib, series, parent int64
		typ, status             string
		prio                    *int64
		added                   *time.Time
		extra                   string // 额外 SET 片段（字面量）
		args                    []any
	}
	p := func(v int64) *int64 { return &v }
	tm := func(v time.Time) *time.Time { return &v }
	rows := []row{
		{101, 1, 0, 0, "series", "pending", p(10), tm(fresh(10)), "", nil},
		{102, 1, 101, 101, "season", "pending", p(10), tm(fresh(11)), "season_number=1", nil},
		{103, 1, 101, 102, "episode", "pending", p(10), tm(fresh(12)), "season_number=1,episode_number=1", nil},
		{104, 1, 101, 102, "episode", "pending", p(10), tm(fresh(13)), "season_number=1,episode_number=2", nil},
		{105, 1, 101, 102, "episode", "pending", p(10), tm(fresh(14)), "season_number=1,episode_number=3", nil},
		{201, 1, 0, 0, "series", "done", p(0), tm(old(200)), "tmdb_id='201'", nil},
		{202, 1, 201, 201, "season", "done", p(0), tm(old(200)), "season_number=1,tmdb_id='201'", nil},
		{203, 1, 201, 202, "episode", "pending", p(0), tm(old(90)), "season_number=1,episode_number=1,tmdb_id='201'", nil},
		{204, 1, 201, 202, "episode", "pending", p(0), tm(old(91)), "season_number=1,episode_number=2,tmdb_id='201'", nil},
		{205, 1, 201, 202, "episode", "pending", p(0), tm(old(92)), "season_number=1,episode_number=3,tmdb_id='201'", nil},
		{206, 1, 201, 202, "episode", "pending", p(0), tm(old(93)), "season_number=1,episode_number=4,tmdb_id='201'", nil},
		{301, 2, 0, 0, "movie", "pending", p(100), tm(old(300)), "repair_requested_at=$1", []any{now}},
		{302, 1, 0, 0, "movie", "pending", p(-20), tm(fresh(20)), "tmdb_id='302'", nil},
		{303, 1, 0, 0, "movie", "pending", p(90), tm(fresh(21)), "metadata_locked=true", nil},
		{304, 1, 0, 0, "movie", "pending", p(90), tm(fresh(22)), "merged_into_id=301", nil},
		{305, 2, 0, 0, "movie", "pending", p(80), tm(fresh(23)), "deleted_at=$1", []any{now}},
		{306, 1, 0, 0, "movie", "pending", p(70), tm(fresh(24)), "tmdb_id='306',manual_unbound=true", nil},
		{307, 1, 0, 0, "movie", "pending", p(70), tm(fresh(25)), "manual_unbound=true", nil},
		{308, 1, 0, 0, "series", "done", p(0), tm(old(200)), "tmdb_id='308'", nil},
		{309, 1, 308, 308, "season", "pending", p(60), tm(fresh(26)), "season_number=1,tmdb_id='308'", nil},
		{310, 1, 308, 309, "episode", "pending", p(60), tm(fresh(27)), "season_number=1,episode_number=1,tmdb_id='308'", nil},
		{311, 1, 308, 309, "episode", "pending", p(60), tm(fresh(28)), "season_number=1,episode_number=2,tmdb_id='308'", nil},
		{401, 1, 0, 0, "movie", "pending", p(65), tm(fresh(29)), "enrich_next_retry_at=$1", []any{now.Add(2 * time.Hour)}},
		{402, 1, 0, 0, "movie", "pending", p(64), tm(fresh(30)), "enrich_next_retry_at=$1", []any{now.Add(-time.Hour)}},
		{501, 1, 0, 0, "series", "done", p(0), tm(old(200)), "tmdb_id='501'", nil},
		{502, 1, 501, 501, "season", "done", p(0), tm(old(200)), "season_number=1,tmdb_id='501'", nil},
		{503, 1, 501, 502, "episode", "pending", p(0), tm(old(80)), "season_number=1,episode_number=1,tmdb_id='501'", nil},
		{504, 1, 501, 502, "episode", "pending", p(50), tm(old(81)), "season_number=1,episode_number=2,tmdb_id='501',enrich_next_retry_at=$1", []any{now.Add(-time.Hour)}},
		{505, 1, 501, 502, "episode", "pending", p(90), tm(old(82)), "season_number=1,episode_number=3,tmdb_id='501',enrich_next_retry_at=$1", []any{now.Add(2 * time.Hour)}},
		{601, 1, 0, 0, "movie", "pending", p(95), tm(fresh(31)), "is_announced=true", nil},
		{602, 2, 0, 0, "episode", "pending", p(40), tm(fresh(32)), `external_ids='{"douban": "123"}'`, nil},
		{603, 1, 0, 0, "movie", "pending", p(41), tm(fresh(33)), `external_ids='{"tmdb": ""}'`, nil},
		{604, 1, 0, 0, "movie", "pending", p(42), tm(fresh(34)), "imdb_id='tt1'", nil},
		{605, 1, 0, 0, "movie", "pending", nil, tm(fresh(35)), "", nil},
		{606, 2, 0, 0, "movie", "pending", p(5), nil, "", nil},
	}
	for _, r := range rows {
		var series, parent any
		if r.series != 0 {
			series = r.series
		}
		if r.parent != 0 {
			parent = r.parent
		}
		q := `INSERT INTO emby_items (id, library_id, series_id, parent_id, item_type,
			enrich_status, enrich_priority, date_added, name)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$5)`
		args := []any{r.id, r.lib, series, parent, r.typ, r.status, r.prio, r.added}
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("seed %d: %v", r.id, err)
		}
		if r.extra != "" {
			if _, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE emby_items SET %s WHERE id=%d`, r.extra, r.id), r.args...); err != nil {
				t.Fatalf("seed extra %d: %v", r.id, err)
			}
		}
	}
}

// oracleGroups 用旧 GROUP BY 口径算某变体在 due 时刻的组聚合。
// dueAt=epoch → 只有 always-due 行；dueAt=远未来 → 全部行。
func oracleGroups(t *testing.T, pool *pgxpool.Pool, queue string, skipEp, ban bool, dueAt time.Time) map[string]oracleGroup {
	t.Helper()
	conds := []string{
		"enrich_status='pending'",
		"(enrich_next_retry_at IS NULL OR enrich_next_retry_at<=$1 OR repair_requested_at IS NOT NULL)",
		"metadata_locked IS NOT TRUE",
		"is_announced IS NOT TRUE",
		"merged_into_id IS NULL",
		parentReadySQL,
	}
	if queue != QueueFill {
		conds = append(conds, "manual_unbound IS NOT TRUE")
	}
	if skipEp {
		conds = append(conds, "item_type<>'episode'")
	}
	if ban {
		conds = append(conds, "enrich_priority<>-20")
	}
	switch queue {
	case QueueIdentify:
		conds = append(conds, identifyFilterSQL())
	case QueueFill:
		conds = append(conds, "NOT "+identifyFilterSQL())
	}
	q := fmt.Sprintf(`
		SELECT COALESCE(series_id,id), COALESCE(library_id,0), COUNT(*),
		       MAX(enrich_priority), MAX(date_added),
		       MAX(CASE WHEN item_type IN ('series','season') THEN 1 ELSE 0 END)
		FROM emby_items WHERE %s
		GROUP BY COALESCE(series_id,id), COALESCE(library_id,0)`,
		strings.Join(conds, " AND "))
	rows, err := pool.Query(context.Background(), q, dueAt)
	if err != nil {
		t.Fatalf("oracle query: %v", err)
	}
	defer rows.Close()
	out := map[string]oracleGroup{}
	for rows.Next() {
		var g oracleGroup
		var gate int
		if err := rows.Scan(&g.gid, &g.lib, &g.count, &g.maxPrio, &g.maxDate, &gate); err != nil {
			t.Fatalf("oracle scan: %v", err)
		}
		g.gate = gate == 1
		out[fmt.Sprintf("%d/%d", g.gid, g.lib)] = g
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("oracle rows: %v", err)
	}
	return out
}

type oracleGroup struct {
	gid, lib, count int64
	maxPrio         *int64
	maxDate         *time.Time
	gate            bool
}

// assertVariantTable 逐变体核对组表与 oracle（A 集与 A∪T 集）。
func assertVariantTable(t *testing.T, pool *pgxpool.Pool, stage string) {
	t.Helper()
	ctx := context.Background()
	epoch := time.Unix(0, 0)
	future := time.Now().Add(100 * 365 * 24 * time.Hour)
	for _, queue := range []string{"", QueueIdentify, QueueFill} {
		for _, skipEp := range []bool{false, true} {
			for _, ban := range []bool{false, true} {
				wantA := oracleGroups(t, pool, queue, skipEp, ban, epoch)
				wantB := oracleGroups(t, pool, queue, skipEp, ban, future)
				rows, err := pool.Query(ctx, `
					SELECT gid, library_id, a_count, a_max_priority, a_max_date_added, a_gate,
					       t_count, t_max_priority, t_max_date_added, t_gate,
					       min_next_retry_at, max_next_retry_at
					FROM enrich_claim_groups
					WHERE queue=$1 AND skip_episode=$2 AND ban_hold=$3`, queue, skipEp, ban)
				if err != nil {
					t.Fatalf("%s: read variant table: %v", stage, err)
				}
				got := map[string]bool{}
				for rows.Next() {
					var gid, lib, aCount, tCount int64
					var aPrio, tPrio *int64
					var aDate, tDate, minRetry, maxRetry *time.Time
					var aGate, tGate bool
					if err := rows.Scan(&gid, &lib, &aCount, &aPrio, &aDate, &aGate,
						&tCount, &tPrio, &tDate, &tGate, &minRetry, &maxRetry); err != nil {
						t.Fatalf("%s: scan variant: %v", stage, err)
					}
					key := fmt.Sprintf("%d/%d", gid, lib)
					got[key] = true
					wa, inA := wantA[key]
					wb, inB := wantB[key]
					if !inB {
						t.Errorf("%s variant q=%q skip=%v ban=%v: table has extra group %s", stage, queue, skipEp, ban, key)
						continue
					}
					if aCount+tCount != wb.count {
						t.Errorf("%s variant q=%q skip=%v ban=%v group %s: count a+t=%d want %d", stage, queue, skipEp, ban, key, aCount+tCount, wb.count)
					}
					if inA {
						if aCount != wa.count || !eqI64p(aPrio, wa.maxPrio) || !eqTimep(aDate, wa.maxDate) || aGate != wa.gate {
							t.Errorf("%s variant q=%q skip=%v ban=%v group %s: A=(%d,%v,%v,%v) want (%d,%v,%v,%v)",
								stage, queue, skipEp, ban, key, aCount, ip(aPrio), tp(aDate), aGate, wa.count, ip(wa.maxPrio), tp(wa.maxDate), wa.gate)
						}
					} else if aCount != 0 {
						t.Errorf("%s variant q=%q skip=%v ban=%v group %s: a_count=%d want 0", stage, queue, skipEp, ban, key, aCount)
					}
					// B 聚合 = combine(A,T)
					cPrio := maxI64p(aPrio, tPrio)
					cDate := maxTimep(aDate, tDate)
					if !eqI64p(cPrio, wb.maxPrio) || !eqTimep(cDate, wb.maxDate) || (aGate || tGate) != wb.gate {
						t.Errorf("%s variant q=%q skip=%v ban=%v group %s: B=(%v,%v,%v) want (%v,%v,%v)",
							stage, queue, skipEp, ban, key, ip(cPrio), tp(cDate), aGate || tGate, ip(wb.maxPrio), tp(wb.maxDate), wb.gate)
					}
					if tCount == 0 && (minRetry != nil || maxRetry != nil) {
						t.Errorf("%s variant q=%q skip=%v ban=%v group %s: t_count=0 but retry bounds set", stage, queue, skipEp, ban, key)
					}
					if tCount > 0 && (minRetry == nil || maxRetry == nil) {
						t.Errorf("%s variant q=%q skip=%v ban=%v group %s: t_count>0 but retry bounds nil", stage, queue, skipEp, ban, key)
					}
				}
				rows.Close()
				for key := range wantB {
					if !got[key] {
						t.Errorf("%s variant q=%q skip=%v ban=%v: table missing group %s", stage, queue, skipEp, ban, key)
					}
				}
			}
		}
	}
}

func eqI64p(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
func eqTimep(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}
func maxI64p(a, b *int64) *int64 {
	if a == nil {
		return b
	}
	if b == nil || *a >= *b {
		return a
	}
	return b
}
func maxTimep(a, b *time.Time) *time.Time {
	if a == nil {
		return b
	}
	if b == nil || !a.Before(*b) {
		return a
	}
	return b
}
func ip(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}
func tp(v *time.Time) any {
	if v == nil {
		return nil
	}
	return v.Format(time.RFC3339)
}

// claimIDs 跑一轮 ClaimBatch 并把认领行打回 pending（供对拍重跑）。
func claimIDs(t *testing.T, pool *pgxpool.Pool, limit int, queue string) []int64 {
	t.Helper()
	ctx := context.Background()
	env := claimTestEnv(pool)
	items, err := env.ClaimBatch(ctx, limit, queue)
	if err != nil {
		t.Fatalf("ClaimBatch(limit=%d,queue=%q): %v", limit, queue, err)
	}
	ids := make([]int64, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID())
	}
	if len(ids) > 0 {
		if _, err := pool.Exec(ctx, `
			UPDATE emby_items SET enrich_status='pending',
			       enrich_claimed_at=NULL, enrich_claim_token=NULL
			WHERE id=ANY($1)`, ids); err != nil {
			t.Fatalf("reset claimed: %v", err)
		}
	}
	return ids
}

func TestClaimGroupsParity(t *testing.T) {
	pool := claimGroupsTestPool(t)
	seedClaimFixture(t, pool)
	t.Setenv("ENRICH_CLAIM_GROUPS_TTL_SEC", "0")

	// 新路径先跑（触发 ensure+回填），再关表走旧路径对拍。
	t.Setenv("ENRICH_CLAIM_GROUPS_TABLE", "1")
	type run struct {
		limit int
		queue string
	}
	runs := []run{{5, ""}, {100, ""}, {5, QueueIdentify}, {100, QueueIdentify}, {5, QueueFill}, {100, QueueFill}}
	newIDs := map[run][]int64{}
	for _, r := range runs {
		newIDs[r] = claimIDs(t, pool, r.limit, r.queue)
	}
	assertVariantTable(t, pool, "after-backfill")

	t.Setenv("ENRICH_CLAIM_GROUPS_TABLE", "0")
	for _, r := range runs {
		oldIDs := claimIDs(t, pool, r.limit, r.queue)
		if fmt.Sprint(oldIDs) != fmt.Sprint(newIDs[r]) {
			t.Errorf("parity limit=%d queue=%q:\n new=%v\n old=%v", r.limit, r.queue, newIDs[r], oldIDs)
		}
	}
	// 软删行照常认领是现行口径（谓词无 deleted_at），钉住不漂移。
	found305 := false
	for _, id := range newIDs[run{100, ""}] {
		if id == 305 {
			found305 = true
		}
	}
	if !found305 {
		t.Errorf("soft-deleted pending 305 should be claimed under current predicates, got %v", newIDs[run{100, ""}])
	}
}

func TestClaimGroupsTransitions(t *testing.T) {
	pool := claimGroupsTestPool(t)
	seedClaimFixture(t, pool)
	t.Setenv("ENRICH_CLAIM_GROUPS_TTL_SEC", "0")
	t.Setenv("ENRICH_CLAIM_GROUPS_TABLE", "1")
	ctx := context.Background()
	// 先认领一轮触发 ensure+回填。
	_ = claimIDs(t, pool, 1, "")
	assertVariantTable(t, pool, "initial")

	now := time.Now()
	steps := []struct {
		name string
		sql  string
		args []any
	}{
		{"insert-pending", `INSERT INTO emby_items (id,library_id,item_type,enrich_status,enrich_priority,date_added,name)
			VALUES (701,1,'movie','pending',33,$1,'movie')`, []any{now}},
		{"claim-to-enriching", `UPDATE emby_items SET enrich_status='enriching' WHERE id=701`, nil},
		{"enriching-to-done", `UPDATE emby_items SET enrich_status='done' WHERE id=701`, nil},
		{"done-to-pending-retry-future", `UPDATE emby_items SET enrich_status='pending',enrich_next_retry_at=$1 WHERE id=701`, []any{now.Add(time.Hour)}},
		{"retry-to-repair", `UPDATE emby_items SET repair_requested_at=$1 WHERE id=701`, []any{now}},
		{"lock-on", `UPDATE emby_items SET metadata_locked=true WHERE id=701`, nil},
		{"lock-off", `UPDATE emby_items SET metadata_locked=false WHERE id=701`, nil},
		{"soft-delete", `UPDATE emby_items SET deleted_at=$1 WHERE id=701`, []any{now}},
		{"merged-set", `UPDATE emby_items SET merged_into_id=301 WHERE id=701`, nil},
		{"merged-clear", `UPDATE emby_items SET merged_into_id=NULL,deleted_at=NULL WHERE id=701`, nil},
		{"priority-77", `UPDATE emby_items SET enrich_priority=77 WHERE id=701`, nil},
		{"priority-neg20", `UPDATE emby_items SET enrich_priority=-20 WHERE id=701`, nil},
		{"queue-flip-fill", `UPDATE emby_items SET tmdb_id='701' WHERE id=701`, nil},
		{"queue-flip-identify", `UPDATE emby_items SET tmdb_id=NULL,external_ids='{"douban": "9"}' WHERE id=701`, nil},
		{"manual-unbound-on", `UPDATE emby_items SET manual_unbound=true WHERE id=701`, nil},
		{"manual-unbound-off", `UPDATE emby_items SET manual_unbound=false WHERE id=701`, nil},
		{"library-move", `UPDATE emby_items SET library_id=2 WHERE id=701`, nil},
		{"library-null", `UPDATE emby_items SET library_id=NULL WHERE id=701`, nil},
		{"library-back", `UPDATE emby_items SET library_id=1 WHERE id=701`, nil},
		{"announced-on", `UPDATE emby_items SET is_announced=true WHERE id=701`, nil},
		{"announced-off", `UPDATE emby_items SET is_announced=false WHERE id=701`, nil},
		{"series-done-unblock", `UPDATE emby_items SET enrich_status='done' WHERE id=101`, nil},
		{"season-done-unblock", `UPDATE emby_items SET enrich_status='done' WHERE id=102`, nil},
		{"episode-move-series", `UPDATE emby_items SET series_id=201,parent_id=202 WHERE id=103`, nil},
		{"hard-delete", `DELETE FROM emby_items WHERE id=701`, nil},
		// 跨组父级：season 无 series_id（自成一组），episode 挂它为 parent。
		{"cross-group-season", `INSERT INTO emby_items (id,library_id,item_type,enrich_status,enrich_priority,date_added,name,tmdb_id,season_number)
			VALUES (801,1,'season','pending',44,$1,'season','801',1)`, []any{now}},
		{"cross-group-episode", `INSERT INTO emby_items (id,library_id,series_id,parent_id,item_type,enrich_status,enrich_priority,date_added,name,tmdb_id,season_number,episode_number)
			VALUES (802,1,201,801,'episode','pending',44,$1,'episode','201',1,9)`, []any{now}},
		{"cross-group-season-done", `UPDATE emby_items SET enrich_status='done' WHERE id=801`, nil},
	}
	for _, s := range steps {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("step %s: %v", s.name, err)
		}
		assertVariantTable(t, pool, s.name)
	}

	// 批量单语句更新：2000 行 pending→enriching，触发器整句重算。
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id,library_id,item_type,enrich_status,enrich_priority,date_added,name)
		SELECT 10000+g, 1, 'movie', 'pending', 1, $1, 'movie' FROM generate_series(1,2000) g`, now); err != nil {
		t.Fatalf("bulk insert: %v", err)
	}
	assertVariantTable(t, pool, "bulk-insert")
	if _, err := pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='enriching' WHERE id>=10000`); err != nil {
		t.Fatalf("bulk update: %v", err)
	}
	assertVariantTable(t, pool, "bulk-update")
}

func TestClaimGroupsPerfSmoke(t *testing.T) {
	pool := claimGroupsTestPool(t)
	t.Setenv("ENRICH_CLAIM_GROUPS_TTL_SEC", "0")
	ctx := context.Background()
	now := time.Now()
	// 3 万待刮电影 + 200 部剧×50 集，模拟大积压。
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id,library_id,item_type,enrich_status,enrich_priority,date_added,name)
		SELECT g, 1+(g%2), 'movie', 'pending', 0, $1::timestamptz - (g||' seconds')::interval, 'movie'
		FROM generate_series(1,30000) g`, now); err != nil {
		t.Fatalf("seed movies: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id,library_id,item_type,enrich_status,enrich_priority,date_added,name,tmdb_id)
		SELECT 100000+g, 1, 'series', 'done', 0, $1, 'series', 'x' FROM generate_series(1,200) g`, now); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id,library_id,series_id,item_type,enrich_status,enrich_priority,date_added,name,tmdb_id,season_number,episode_number)
		SELECT 200000+s*100+e, 1, 100000+s, 'episode', 'pending', 0, $1::timestamptz-(e||' minutes')::interval, 'episode', 'x', 1, e
		FROM generate_series(1,200) s, generate_series(1,50) e`, now); err != nil {
		t.Fatalf("seed episodes: %v", err)
	}

	// 生产 Env 长驻、ensure 只跑一次：perf 复用同一 Env。
	perfEnv := claimTestEnv(pool)
	claimPerf := func(limit int) []int64 {
		items, err := perfEnv.ClaimBatch(ctx, limit, QueueIdentify)
		if err != nil {
			t.Fatalf("perf ClaimBatch: %v", err)
		}
		ids := make([]int64, 0, len(items))
		for _, it := range items {
			ids = append(ids, it.ID())
		}
		if len(ids) > 0 {
			if _, err := pool.Exec(ctx, `
				UPDATE emby_items SET enrich_status='pending',
				       enrich_claimed_at=NULL, enrich_claim_token=NULL
				WHERE id=ANY($1)`, ids); err != nil {
				t.Fatalf("perf reset: %v", err)
			}
		}
		return ids
	}
	_ = claimPerf(10) // 预热：ensure/计划缓存
	measure := func(table string) time.Duration {
		t.Setenv("ENRICH_CLAIM_GROUPS_TABLE", table)
		start := time.Now()
		ids := claimPerf(10)
		d := time.Since(start)
		if len(ids) != 10 {
			t.Fatalf("table=%s claimed %d want 10", table, len(ids))
		}
		return d
	}
	// 新路径首轮含 ensure+回填，单独记；第二轮才是稳态取组。
	t.Setenv("ENRICH_CLAIM_GROUPS_TABLE", "1")
	start := time.Now()
	_ = claimIDs(t, pool, 10, QueueIdentify)
	t.Logf("new path first claim (ensure+backfill): %v", time.Since(start))
	// 稳态口径：生产有 autovacuum 维护 VM/统计，本地手动补齐。
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE enrich_claim_groups`); err != nil {
		t.Fatalf("vacuum analyze: %v", err)
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE emby_items`); err != nil {
		t.Fatalf("vacuum analyze items: %v", err)
	}
	newD := measure("1")
	oldD := measure("0")
	t.Logf("claim limit=10 over 40k pending: new=%v old=%v", newD, oldD)
	if newD >= oldD {
		t.Errorf("new path %v not faster than old %v", newD, oldD)
	}
	// 整批认领（含触发器在认领 UPDATE 上的重算成本）。
	measure200 := func(table string) time.Duration {
		t.Setenv("ENRICH_CLAIM_GROUPS_TABLE", table)
		start := time.Now()
		ids := claimPerf(200)
		d := time.Since(start)
		if len(ids) != 200 {
			t.Fatalf("table=%s claimed %d want 200", table, len(ids))
		}
		return d
	}
	t.Logf("claim limit=200 over 40k pending: new=%v old=%v", measure200("1"), measure200("0"))
	// 单行更新（enrich apply 形态）触发器成本。
	start = time.Now()
	for i := 0; i < 100; i++ {
		if _, err := pool.Exec(ctx, `UPDATE emby_items SET enrich_status='enriching' WHERE id=$1`, 500+i); err != nil {
			t.Fatalf("single update: %v", err)
		}
	}
	t.Logf("100 single-row updates with trigger: %v", time.Since(start))
	// 触发器稳态写成本：单语句批量插入 5000 行。
	start = time.Now()
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id,library_id,item_type,enrich_status,enrich_priority,date_added,name)
		SELECT 400000+g, 1, 'movie', 'pending', 0, $1, 'movie' FROM generate_series(1,5000) g`, now); err != nil {
		t.Fatalf("bulk insert with trigger: %v", err)
	}
	t.Logf("bulk insert 5000 rows with trigger: %v", time.Since(start))
	// 组表行数 sanity：变体行数应远小于 pending 行数×变体数上限。
	var groupRows, pending int64
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM enrich_claim_groups`).Scan(&groupRows); err != nil {
		t.Fatalf("count groups: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM emby_items WHERE enrich_status='pending'`).Scan(&pending); err != nil {
		t.Fatalf("count pending: %v", err)
	}
	t.Logf("variant rows=%d pending=%d", groupRows, pending)
	_ = sort.Ints
}
