package readapi

// 下一集“看完才出下一集”回归（用户 2026-12-10 亲令，真库，
// MB_TEST_DATABASE_URL 门控）：
//   - E1 看一半（有进度、未 played）→ 该剧本轮无下一集项；
//   - E1 看完（played）→ 出 E2；
//   - E1 看完＋E2 看一半 → 本轮无项（不顺延到 E3）；
//   - E1 看完＋E2 未动 → 出 E2（与第二行同态，单列一行钉住）；
//   - SeriesId 单剧分支：E1 看一半 → 返回接着看的 E1。
// 搭法照 announced_test.go：staff 用户＋X-Emby-Token、
// handleNextUp HTTP 层断言；phase2 身份门显式关掉，只钉 NextUp 语义。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

const nextUpGateDDL = `
DROP TABLE IF EXISTS web_users, emby_api_tokens, emby_libraries, emby_items,
	emby_user_media_data, emby_people, user_nextup_dismissals CASCADE;
CREATE TABLE web_users (id bigint PRIMARY KEY, username text,
	is_active boolean, is_staff boolean, parent_user_id bigint, admin_role text);
CREATE TABLE emby_api_tokens (id bigserial PRIMARY KEY, user_id bigint,
	token text, is_revoked boolean, expires_at timestamp);
CREATE TABLE emby_libraries (id bigint PRIMARY KEY, guid text, name text, is_enabled boolean);
CREATE TABLE emby_user_media_data (id bigint PRIMARY KEY, user_id bigint, item_id bigint,
	playback_position_ticks bigint, max_position_ticks bigint, play_count bigint,
	played boolean, is_favorite boolean, hide_from_resume boolean,
	last_played_at timestamptz, updated_at timestamptz);
CREATE TABLE emby_people (id bigint PRIMARY KEY, item_id bigint, name text, role text,
	image text, sort_order bigint, person_tmdb_id text);
CREATE TABLE user_nextup_dismissals (id bigserial PRIMARY KEY, user_id bigint,
	series_id bigint, dismissed_episode_guid text, created_at timestamptz);
` + latestTestItemsDDL + `;
ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS is_announced boolean NOT NULL DEFAULT false;
INSERT INTO web_users (id, username, is_active, is_staff) VALUES (1, 'u1', true, true);
INSERT INTO emby_libraries (id, guid, name, is_enabled) VALUES (10, 'lib-10', '剧', true);
INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, series_id, season_number, episode_number, file_path, has_identity, is_announced, premiere_date, tmdb_id)
VALUES
	(100, 'g-series-a', 10, 'series', '甲剧', '甲剧', NULL, NULL, NULL, NULL, true, false, NULL, '100'),
	(101, 'g-a-e1', 10, 'episode', '第1集', '甲剧', 100, 1, 1, '/mnt/x/a-s1e1.mkv', true, false, NULL, NULL),
	(102, 'g-a-e2', 10, 'episode', '第2集', '甲剧', 100, 1, 2, '/mnt/x/a-s1e2.mkv', true, false, NULL, NULL),
	(103, 'g-a-e3', 10, 'episode', '第3集', '甲剧', 100, 1, 3, '/mnt/x/a-s1e3.mkv', true, false, NULL, NULL),
	(200, 'g-series-b', 10, 'series', '乙剧', '乙剧', NULL, NULL, NULL, NULL, true, false, NULL, '200'),
	(201, 'g-b-e1', 10, 'episode', '第1集', '乙剧', 200, 1, 1, '/mnt/x/b-s1e1.mkv', true, false, NULL, NULL),
	(202, 'g-b-e2', 10, 'episode', '第2集', '乙剧', 200, 1, 2, '/mnt/x/b-s1e2.mkv', true, false, NULL, NULL),
	(203, 'g-b-e3', 10, 'episode', '第3集', '乙剧', 200, 1, 3, '/mnt/x/b-s1e3.mkv', true, false, NULL, NULL);
`

func nextUpGateSetup(t *testing.T) (*Server, *pgxpool.Pool, string) {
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
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, nextUpGateDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	raw := "nextup-token-1"
	sum := sha256.Sum256([]byte(raw))
	if _, err := pool.Exec(ctx, `INSERT INTO emby_api_tokens (user_id, token, is_revoked) VALUES (1, $1, false)`, hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("seed token: %v", err)
	}
	// phase2 身份门显式关掉，只钉 NextUp 语义。
	t.Setenv("IDENTITY_SHELF_GATE", "0")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(pool, cfg), pool, raw
}

func nextUpSeedUMD(t *testing.T, pool *pgxpool.Pool, id, itemID, position, playCount int64, played bool) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO emby_user_media_data (id, user_id, item_id, playback_position_ticks, play_count, played, last_played_at)
		 VALUES ($1, 1, $2, $3, $4, $5, now())`,
		id, itemID, position, playCount, played); err != nil {
		t.Fatalf("seed umd %d: %v", itemID, err)
	}
}

type nextUpResp struct {
	Items []struct {
		Id string `json:"Id"`
	} `json:"Items"`
	TotalRecordCount int64 `json:"TotalRecordCount"`
}

func nextUpCall(t *testing.T, s *Server, token, seriesID string) nextUpResp {
	t.Helper()
	url := "/emby/Shows/NextUp"
	if seriesID != "" {
		url = fmt.Sprintf("/emby/Shows/NextUp?SeriesId=%s", seriesID)
	}
	req := httptest.NewRequest("GET", url, nil)
	req.Header.Set("X-Emby-Token", token)
	rec := httptest.NewRecorder()
	s.handleNextUp(rec, req, nil)
	if rec.Code != 200 {
		t.Fatalf("NextUp = %d %s", rec.Code, rec.Body.String())
	}
	var out nextUpResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	return out
}

func nextUpIDs(r nextUpResp) []string {
	ids := make([]string, 0, len(r.Items))
	for _, it := range r.Items {
		ids = append(ids, it.Id)
	}
	return ids
}

// E1 看一半（有进度、未看完）→ 该剧本轮无下一集项。
// 旧逻辑把“有进度”算成已看过，会错出 E2。
func TestNextUpHalfWatchedEpisodeHidden(t *testing.T) {
	s, pool, token := nextUpGateSetup(t)
	nextUpSeedUMD(t, pool, 1, 101, 200000000, 0, false)
	out := nextUpCall(t, s, token, "")
	if out.TotalRecordCount != 0 || len(out.Items) != 0 {
		t.Fatalf("E1 看一半：want 空，got total=%d ids=%v", out.TotalRecordCount, nextUpIDs(out))
	}
}

// E1 看完（played）→ 出 E2。
func TestNextUpPlayedEpisodeShowsNext(t *testing.T) {
	s, pool, token := nextUpGateSetup(t)
	nextUpSeedUMD(t, pool, 1, 101, 0, 1, true)
	out := nextUpCall(t, s, token, "")
	if out.TotalRecordCount != 1 || !equalStrs(nextUpIDs(out), []string{"g-a-e2"}) {
		t.Fatalf("E1 看完：want [g-a-e2]，got total=%d ids=%v", out.TotalRecordCount, nextUpIDs(out))
	}
}

// E1 看完＋E2 看一半 → 本轮无项，不顺延到 E3。
// 旧逻辑把 E2 也算成已看过，会错出 E3。
func TestNextUpPlayedThenHalfHidden(t *testing.T) {
	s, pool, token := nextUpGateSetup(t)
	nextUpSeedUMD(t, pool, 1, 101, 0, 1, true)
	nextUpSeedUMD(t, pool, 2, 102, 100000000, 0, false)
	out := nextUpCall(t, s, token, "")
	if out.TotalRecordCount != 0 || len(out.Items) != 0 {
		t.Fatalf("E1 看完＋E2 看一半：want 空，got total=%d ids=%v", out.TotalRecordCount, nextUpIDs(out))
	}
}

// E1 看完＋E2 未动 → 出 E2。
// 注：与 TestNextUpPlayedEpisodeShowsNext 同态（E2 未动即无 UMD 行），
// 单列一行钉住“E2 未动”这一状态不断言遗漏。
func TestNextUpPlayedThenUntouchedShowsNext(t *testing.T) {
	s, pool, token := nextUpGateSetup(t)
	nextUpSeedUMD(t, pool, 1, 101, 0, 1, true)
	out := nextUpCall(t, s, token, "")
	if out.TotalRecordCount != 1 || !equalStrs(nextUpIDs(out), []string{"g-a-e2"}) {
		t.Fatalf("E1 看完＋E2 未动：want [g-a-e2]，got total=%d ids=%v", out.TotalRecordCount, nextUpIDs(out))
	}
}

// SeriesId 单剧分支：E1 看一半 → 返回接着看的 E1（不跳到 E2）。
func TestNextUpSeriesIdReturnsCurrentEpisode(t *testing.T) {
	s, pool, token := nextUpGateSetup(t)
	nextUpSeedUMD(t, pool, 1, 101, 200000000, 0, false)
	out := nextUpCall(t, s, token, "g-series-a")
	if out.TotalRecordCount != 1 || !equalStrs(nextUpIDs(out), []string{"g-a-e1"}) {
		t.Fatalf("SeriesId E1 看一半：want [g-a-e1]，got total=%d ids=%v", out.TotalRecordCount, nextUpIDs(out))
	}
}
