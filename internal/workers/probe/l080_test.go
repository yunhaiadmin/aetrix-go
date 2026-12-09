package probe

// L-080 回归：真 Postgres 复现探测 'skipped' 终态死胡同。
//
// 生产取证（2026-12-09 簇 2 轮巡，goal-45 台账 L-080）：
// max(last_probed_at)=2026-12-08 03:43:48 UTC，之后约 28 小时零探测；
// Triage 三连 UPDATE 只碰 probe_status IS NULL OR 'pending' 的行，
// ClaimRows 只取 pending，扫描链接文件时不翻状态——带文件、无探测
// 数据、probe_status='skipped' 的活行（未合并、未删除）永不被重访。
// 本测试按生产形态复现：目标行 Triage 后应回 pending 且能被
// ClaimRows 认领；三类反例不动。
// 无本地真库时 Skip（CI 无本地 PG，不阻塞全量；口径同 L-053）。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// l080pgPool 连本地真 Postgres；连不上就 Skip。
func l080pgPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("L080_PG_DSN")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@127.0.0.1:5432/aetrix_l080?sslmode=disable"
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Skipf("建 PG 连接池失败（无本地真库）: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("无本地真 Postgres（L080_PG_DSN=%s）: %v", dsn, err)
	}
	return pool
}

// l080resetSchema 重建 Triage/ClaimRows 触及的最小表。
func l080resetSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_user_media_data;
		DROP TABLE IF EXISTS emby_media_streams;
		DROP TABLE IF EXISTS emby_items;
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY,
			library_id bigint,
			item_type varchar(20) NOT NULL,
			name text,
			file_path text,
			guid varchar(32),
			size bigint,
			container varchar(20),
			duration_ticks bigint,
			video_codec varchar(30),
			audio_codec varchar(30),
			width integer,
			height integer,
			bitrate bigint,
			moov_position varchar(20),
			file_mtime double precision,
			chapters_json text,
			probe_status varchar(20),
			probe_attempts integer,
			probe_priority integer,
			probe_next_retry_at timestamptz,
			probe_claimed_at timestamptz,
			probe_last_error text,
			last_probed_at timestamptz,
			deleted_at timestamptz,
			merged_into_id bigint
		);
		CREATE TABLE emby_media_streams (
			id bigint PRIMARY KEY,
			item_id bigint NOT NULL,
			is_external boolean
		);
		CREATE TABLE emby_user_media_data (
			item_id bigint PRIMARY KEY,
			last_played_at timestamptz
		);`)
	if err != nil {
		t.Fatalf("建最小表失败: %v", err)
	}
}

func l080status(t *testing.T, pool *pgxpool.Pool, id int64) string {
	t.Helper()
	var st *string
	if err := pool.QueryRow(context.Background(),
		`SELECT probe_status FROM emby_items WHERE id = $1`, id).Scan(&st); err != nil {
		t.Fatalf("读 id=%d 状态失败: %v", id, err)
	}
	if st == nil {
		return "<NULL>"
	}
	return *st
}

func l080priority(t *testing.T, pool *pgxpool.Pool, id int64) int {
	t.Helper()
	var p *int
	if err := pool.QueryRow(context.Background(),
		`SELECT probe_priority FROM emby_items WHERE id = $1`, id).Scan(&p); err != nil {
		t.Fatalf("读 id=%d 优先级失败: %v", id, err)
	}
	if p == nil {
		return -1
	}
	return *p
}

func TestL080TriageRequeuesSkippedMissing(t *testing.T) {
	pool := l080pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	l080resetSchema(t, pool)

	// id 1：目标行——带文件、无探测数据、skipped（生产 42 条活行形态，
	// 如纸牌屋 S01E01，date_added 2026-11-21，先建无路径行、后链接文件）。
	// id 2：反例 A——skipped 但探测数据完整（shape 成立、missing 不成立）。
	// id 3：反例 B——skipped 但无路径（shape 不成立）。
	// id 4：反例 C——已是 pending（shape+missing），Triage 不应动它。
	// id 5：对照——NULL 状态、shape+missing，现有入队路径应照常工作。
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, library_id, item_type, name, file_path, probe_status, video_codec, duration_ticks, last_probed_at) VALUES
			(1, 1, 'episode', '第 1 集', 'mount://1/MoviePilot/剧集/纸牌屋 (2013)/Season 1/纸牌屋 - S01E01.mkv', 'skipped', NULL, 0, NULL),
			(2, 1, 'episode', '第 2 集', 'mount://1/MoviePilot/剧集/纸牌屋 (2013)/Season 1/纸牌屋 - S01E02.mkv', 'skipped', 'h264', 2520000000, now() - interval '2 days'),
			(3, 1, 'episode', '第 3 集', NULL, 'skipped', NULL, 0, NULL),
			(4, 1, 'episode', '第 4 集', 'mount://1/MoviePilot/剧集/纸牌屋 (2013)/Season 1/纸牌屋 - S01E04.mkv', 'pending', NULL, 0, NULL),
			(5, 1, 'episode', '第 5 集', 'mount://1/MoviePilot/剧集/纸牌屋 (2013)/Season 1/纸牌屋 - S01E05.mkv', NULL, NULL, 0, NULL)`)
	if err != nil {
		t.Fatalf("seed 失败: %v", err)
	}

	st := NewPgStore(pool, Config{ItemTypesSorted: []string{"episode", "movie"}}, nil)
	stats, err := st.Triage(ctx, 5000, 0)
	if err != nil {
		t.Fatalf("Triage 失败: %v", err)
	}
	// 修复后入队 2 行（目标 id 1 ＋ NULL 对照 id 5）；修复前只有 id 5 入队。
	if stats.Queued != 2 {
		t.Fatalf("Triage Queued = %d，want 2（skipped 目标行 + NULL 对照行）", stats.Queued)
	}
	if got := l080status(t, pool, 1); got != "pending" {
		t.Errorf("目标行 id=1 Triage 后 probe_status = %q，want pending（skipped 死胡同未打通）", got)
	}
	if got := l080priority(t, pool, 1); got != PreprobePriority {
		t.Errorf("目标行 id=1 probe_priority = %d，want %d（与 NULL 入队同口径）", got, PreprobePriority)
	}
	if got := l080status(t, pool, 2); got != "skipped" {
		t.Errorf("反例 A id=2（数据完整）Triage 后 probe_status = %q，want skipped（不动）", got)
	}
	if got := l080status(t, pool, 3); got != "skipped" {
		t.Errorf("反例 B id=3（无路径）Triage 后 probe_status = %q，want skipped（不动）", got)
	}
	if got := l080status(t, pool, 4); got != "pending" {
		t.Errorf("反例 C id=4（已 pending）Triage 后 probe_status = %q，want pending（不受影响）", got)
	}
	if got := l080status(t, pool, 5); got != "pending" {
		t.Errorf("对照 id=5（NULL 入队）Triage 后 probe_status = %q，want pending", got)
	}

	// 目标行回 pending 后必须能被 ClaimRows 认领；反例行不得被认领。
	claimed, err := st.ClaimRows(ctx, 10, nil, time.Now())
	if err != nil {
		t.Fatalf("ClaimRows 失败: %v", err)
	}
	got := map[int64]bool{}
	for _, c := range claimed {
		got[c.ID] = true
	}
	for _, want := range []int64{1, 4, 5} {
		if !got[want] {
			t.Errorf("ClaimRows 未认领 id=%d（应认领：pending + shape + missing），实得 %v", want, claimed)
		}
	}
	for _, notWant := range []int64{2, 3} {
		if got[notWant] {
			t.Errorf("ClaimRows 认领了反例 id=%d（不应认领），实得 %v", notWant, claimed)
		}
	}
	if got := l080status(t, pool, 1); got != "probing" {
		t.Errorf("目标行 id=1 认领后 probe_status = %q，want probing", got)
	}
}
