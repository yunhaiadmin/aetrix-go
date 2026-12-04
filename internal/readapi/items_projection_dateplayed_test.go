package readapi

// 剧集投影读法·DatePlayed（后端长期优化第三步）回归钉：
//   - 投影页与 live 两段式在同一 fixture 下的 B 形态（普通库
//     ParentId＋Recursive＋IncludeItemTypes=Episode＋SortBy=
//     DatePlayed＋SortOrder=Descending）逐页 item id 序列与
//     TotalRecordCount 逐字相等，含已播多条跨段分页、未播段、
//     同一剧多集去重后已播/未播混合、非主副本播过不提升该组、
//     全库无已播（库 3／另一用户）、升序不接管；
//   - EnableTotalRecordCount 关时总数 = 本页条数、HasMore 口径一致；
//   - 投影过期 → 回落 live 且结果不变；
//   - splitPlayedRange 的拼合分页边界纯单测。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// items_projection_test 同口径；fixture 与建表复用该文件的
// projTestPool/projFixture/projServer。

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/itemproj"
)

func TestSplitPlayedRange(t *testing.T) {
	cases := []struct {
		played, start, limit int
		pOff, pN, uOff, uN   int
	}{
		// 页全在已播段内。
		{5, 0, 3, 0, 3, 0, 0},
		// 页跨段：已播段尾 2 条＋未播段头 2 条。
		{5, 3, 4, 3, 2, 0, 2},
		// StartIndex 恰为已播段长度：整页落未播段。
		{5, 5, 3, 0, 0, 0, 3},
		// StartIndex 落在未播段内。
		{5, 7, 3, 0, 0, 2, 3},
		// 无已播：整页落未播段。
		{0, 2, 3, 0, 0, 2, 3},
		// 页恰好贴满已播段：未播段取 0 条。
		{5, 0, 5, 0, 5, 0, 0},
		// StartIndex 超出已播＋未播（调用方 SQL OFFSET 越界回空页）。
		{5, 9, 3, 0, 0, 4, 3},
	}
	for _, c := range cases {
		pOff, pN, uOff, uN := splitPlayedRange(c.played, c.start, c.limit)
		if pOff != c.pOff || pN != c.pN || uOff != c.uOff || uN != c.uN {
			t.Fatalf("splitPlayedRange(%d,%d,%d) = (%d,%d,%d,%d), want (%d,%d,%d,%d)",
				c.played, c.start, c.limit, pOff, pN, uOff, uN, c.pOff, c.pN, c.uOff, c.uN)
		}
	}
}

// dpQuery 跑一页 B 形态查询，返回 guid 序、TotalRecordCount 与 HasMore
//（无 HasMore 字段时为 false）。
func dpQuery(t *testing.T, s *Server, libGUID string, userID int64, sortOrder string, start, limit int, wantTotal bool) ([]string, int64, bool) {
	t.Helper()
	url := fmt.Sprintf("/Items?ParentId=%s&Recursive=true&IncludeItemTypes=Episode&SortBy=DatePlayed&SortOrder=%s&Limit=%d&StartIndex=%d",
		libGUID, sortOrder, limit, start)
	if !wantTotal {
		url += "&EnableTotalRecordCount=false"
	}
	req := httptest.NewRequest("GET", url, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: userID, IsStaff: true})
	if herr != nil {
		t.Fatalf("queryItems: %v", herr)
	}
	items, _ := res["Items"].([]any)
	guids := make([]string, 0, len(items))
	for _, it := range items {
		dto, _ := it.(M)
		g, _ := dto["Id"].(string)
		guids = append(guids, g)
	}
	total, _ := res["TotalRecordCount"].(int64)
	hasMore, _ := res["HasMore"].(bool)
	return guids, total, hasMore
}

func dpSequence(t *testing.T, s *Server, libGUID string, userID int64, sortOrder string, limit int) ([]string, int64) {
	t.Helper()
	var all []string
	var total int64
	for start := 0; ; start += limit {
		page, tot, _ := dpQuery(t, s, libGUID, userID, sortOrder, start, limit, true)
		if start == 0 {
			total = tot
		}
		all = append(all, page...)
		if len(page) < limit {
			break
		}
	}
	return all, total
}

// dpPlayedFixture 给用户 1/2 灌播放行（last_played_at 均为固定时刻）：
//   - 2003（S1E1 非主副本）播过最新时刻：主记录 2001 未播，该组
//     必须仍落未播段；
//   - 2004（S1E2 主记录）最老、2009 次之、2011 最新；
//   - 2012（用户 1）只有收藏行、last_played_at NULL：仍算未播；
//   - 2012（用户 2）播过：用户 2 的已播段只有它。
func dpPlayedFixture(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	rows := []struct {
		id, user, item int64
		playedAt       *string
		fav            bool
	}{
		{1, 1, 2003, sp("2026-12-03 10:00:00+00"), false},
		{2, 1, 2004, sp("2026-12-01 10:00:00+00"), false},
		{3, 1, 2009, sp("2026-12-02 10:00:00+00"), false},
		{4, 1, 2011, sp("2026-12-03 09:00:00+00"), false},
		{5, 1, 2012, nil, true},
		{6, 2, 2012, sp("2026-12-04 10:00:00+00"), false},
	}
	for _, r := range rows {
		playedAt := "NULL"
		if r.playedAt != nil {
			playedAt = "'" + *r.playedAt + "'"
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf(`
			INSERT INTO emby_user_media_data
			(id, user_id, item_id, playback_position_ticks, max_position_ticks,
			 play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
			VALUES ($1, $2, $3, 0, NULL, 1, true, $4, false, %s, now())`, playedAt),
			r.id, r.user, r.item, r.fav); err != nil {
			t.Fatalf("umd %d: %v", r.id, err)
		}
	}
}

func TestProjectionDatePlayedEquivalence(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	ctx := context.Background()

	// 工人按货架门开构建投影。
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild gate-on: %v", err)
	}

	proj := projServer(t, pool, "2,3", "")
	live := projServer(t, pool, "", "")

	// 用户 1 库 2：已播 [2011, 2009, 2004]（last_played_at 降序），
	// 未播 [2001, 2012]（item_id 升序；2003 播过不提升 S1E1 组）。
	wantU1Lib2 := []string{"g2011", "g2009", "g2004", "g2001", "g2012"}
	gotProj, totProj := dpSequence(t, proj, "lib2-guid", 1, "Descending", 2)
	gotLive, totLive := dpSequence(t, live, "lib2-guid", 1, "Descending", 2)
	if !equalStrs(gotProj, gotLive) || !equalStrs(gotProj, wantU1Lib2) {
		t.Fatalf("u1 lib2 proj %v live %v want %v", gotProj, gotLive, wantU1Lib2)
	}
	if totProj != totLive || totProj != int64(len(wantU1Lib2)) {
		t.Fatalf("u1 lib2 totals: proj %d live %d want %d", totProj, totLive, len(wantU1Lib2))
	}

	// 用户 2 库 2（另一用户视角）：已播只有 2012，其余全未播。
	wantU2Lib2 := []string{"g2012", "g2001", "g2004", "g2009", "g2011"}
	gotProj2, totProj2 := dpSequence(t, proj, "lib2-guid", 2, "Descending", 2)
	gotLive2, totLive2 := dpSequence(t, live, "lib2-guid", 2, "Descending", 2)
	if !equalStrs(gotProj2, gotLive2) || !equalStrs(gotProj2, wantU2Lib2) {
		t.Fatalf("u2 lib2 proj %v live %v want %v", gotProj2, gotLive2, wantU2Lib2)
	}
	if totProj2 != totLive2 || totProj2 != int64(len(wantU2Lib2)) {
		t.Fatalf("u2 lib2 totals: proj %d live %d want %d", totProj2, totLive2, len(wantU2Lib2))
	}

	// 库 3 全库无已播：三主记录全落未播段、按 item_id 升序。
	wantLib3 := []string{"g3001", "g3002", "g3003"}
	gotProj3, totProj3 := dpSequence(t, proj, "lib3-guid", 1, "Descending", 2)
	gotLive3, totLive3 := dpSequence(t, live, "lib3-guid", 1, "Descending", 2)
	if !equalStrs(gotProj3, gotLive3) || !equalStrs(gotProj3, wantLib3) {
		t.Fatalf("lib3 proj %v live %v want %v", gotProj3, gotLive3, wantLib3)
	}
	if totProj3 != totLive3 || totProj3 != int64(len(wantLib3)) {
		t.Fatalf("lib3 totals: proj %d live %d want %d", totProj3, totLive3, len(wantLib3))
	}

	// EnableTotalRecordCount=false：总数 = 本页条数、HasMore 口径一致。
	page, tot, hm := dpQuery(t, proj, "lib2-guid", 1, "Descending", 0, 2, false)
	if !equalStrs(page, wantU1Lib2[:2]) || tot != 2 || !hm {
		t.Fatalf("no-total head: page %v total %d hasMore %v", page, tot, hm)
	}
	page, tot, hm = dpQuery(t, proj, "lib2-guid", 1, "Descending", 4, 2, false)
	if !equalStrs(page, wantU1Lib2[4:]) || tot != 1 || hm {
		t.Fatalf("no-total tail: page %v total %d hasMore %v", page, tot, hm)
	}
	pageLive, totLive, hmLive := dpQuery(t, live, "lib2-guid", 1, "Descending", 4, 2, false)
	if !equalStrs(page, pageLive) || tot != totLive || hm != hmLive {
		t.Fatalf("no-total tail live mismatch: proj %v/%d/%v live %v/%d/%v",
			page, tot, hm, pageLive, totLive, hmLive)
	}

	// 升序不接管：投影服务与 live 走同一原分支、结果逐字相等
	//（已播最老在前、未播段仍按 item_id 升序）。
	wantAsc := []string{"g2004", "g2009", "g2011", "g2001", "g2012"}
	gotAsc, _ := dpSequence(t, proj, "lib2-guid", 1, "Ascending", 2)
	gotAscLive, _ := dpSequence(t, live, "lib2-guid", 1, "Ascending", 2)
	if !equalStrs(gotAsc, gotAscLive) || !equalStrs(gotAsc, wantAsc) {
		t.Fatalf("asc proj %v live %v want %v", gotAsc, gotAscLive, wantAsc)
	}

	// 投影过期 → 回落 live、结果不变。
	if _, err := pool.Exec(ctx,
		`UPDATE emby_episode_projection_state
		 SET computed_at = computed_at - interval '2 hours'`); err != nil {
		t.Fatalf("age state: %v", err)
	}
	gotStale, _ := dpSequence(t, proj, "lib2-guid", 1, "Descending", 2)
	if !equalStrs(gotStale, wantU1Lib2) {
		t.Fatalf("stale fallback: %v != %v", gotStale, wantU1Lib2)
	}
}
