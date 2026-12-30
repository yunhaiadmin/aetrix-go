package readapi

// DatePlayed 头部快路径回归（生产 step178 实查）：
//
//  1. 剧集系列行缺失：live dedupGroups 与 itemproj 工人（episodes.go
//     episodeGroupKey）都把系列行缺失的剧集按 __raw__|<series_id> 成键
//     （同 series_id、同季同集为一组），而旧快路径把 skm 缺失当
//     fail-closed 回落——生产 CapyPlayer 1.2.2 零已播用户 59 的
//     Limit=1 轮询 6/6 全部回落原分支（每次 2.6–3.1s、327k 候选）。
//     本测试在最小 id 处放一组“系列行不存在”的剧集（非主副本 700 无
//     海报、主记录 701 有海报，另一集 702 有海报），钉：
//     - 零已播 Movie,Episode Limit=1 真正接管快路径（hits +1、misses 0），
//       且头跳过非主副本 700 输出主记录 701；
//     - 已播非主副本（用户 50）不提升该组、整序列仍以 701 开头；
//     - 已播主记录（用户 51）走已播段头，结果与 live 逐字一致；
//     - 全序列/逐页（Limit=1/2/3/5、升序降序）与 live 逐字一致。
//
//  2. EnableTotalRecordCount=true：总数来自投影状态表（剧集投影
//     row_count 之和＋movie/series 投影电影 is_winner 计数），与 live
//     全序列总数及分页逐字一致；投影过期/白名单不全时安全回落。

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/itemproj"
)

// dpOrphanSeriesFixture 在最小 id 处灌一组系列行缺失的剧集（series_id
// 99999 在 emby_items 里不存在）：700 无海报（非主副本）、701 有海报
// （组主记录）、702 另一集有海报。并给用户 50/51 灌播放行。
func dpOrphanSeriesFixture(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	tr := true
	tmdbMissing := int64(99999)
	for _, r := range []struct {
		id         int64
		name       string
		season, ep int64
		poster     *string
	}{
		{700, "孤儿第1集", 1, 1, nil},
		{701, "孤儿第1集", 1, 1, sp("/orphan1.jpg")},
		{702, "孤儿第2集", 1, 2, sp("/orphan2.jpg")},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO emby_items
			(id, guid, library_id, item_type, name, sort_name, production_year,
			 overview, poster_path, series_id, parent_id, season_number,
			 episode_number, tmdb_id, is_hidden, has_identity, merged_into_id,
			 deleted_at)
			VALUES ($1, $2, 2, 'episode', $3, $4, NULL,
			 NULL, $5, $6, NULL, $7,
			 $8, NULL, false, $9, NULL, NULL)`,
			r.id, fmt.Sprintf("g%d", r.id), r.name, fmt.Sprintf("gue%d", r.id),
			r.poster, &tmdbMissing, r.season, r.ep, &tr); err != nil {
			t.Fatalf("insert orphan %d: %v", r.id, err)
		}
	}
	for _, r := range []struct {
		id, user, item int64
		playedAt       string
	}{
		// 用户 50：播过非主副本 700（无海报）——主记录 701 未播，该组
		// 仍落未播段，已播段为空。
		{40, 50, 700, "2026-12-04 10:00:00+00"},
		// 用户 51：播过主记录 702（孤儿组第二集）——已播段头。
		{41, 51, 702, "2026-12-04 11:00:00+00"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO emby_user_media_data
			(id, user_id, item_id, playback_position_ticks, max_position_ticks,
			 play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
			VALUES ($1, $2, $3, 0, NULL, 1, true, false, false, $4, now())`,
			r.id, r.user, r.item, r.playedAt); err != nil {
			t.Fatalf("umd %d: %v", r.id, err)
		}
	}
}

func TestDatePlayedHeadMissingSeriesRawKey(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	dpOrphanSeriesFixture(t, pool)
	s := projServer(t, pool, "", "")
	resetPlayedHeadHitsForTests()

	// 全序列与逐页等价（live 参照走 wantTotal=true，白名单为空恒原分支）。
	for _, uid := range []int64{50, 51, 99} {
		for _, order := range []string{"Descending", "Ascending"} {
			dpAssertMatrix(t, s, uid, true, order, "Movie,Episode", "")
		}
	}
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits == 0 {
		t.Fatalf("fast path never took over (hits=%d misses=%d)", hits, misses)
	}

	// 生产 CapyPlayer 精确 URL 形态：必须接管且头为主记录 701。
	resetPlayedHeadHitsForTests()
	for _, uid := range []int64{50, 51, 99} {
		url := fmt.Sprintf("/emby/Users/%d/Items?SortBy=DatePlayed&SortOrder=Descending&Recursive=true"+
			"&IncludeItemTypes=Movie%%2CEpisode&Fields=UserDataLastPlayedDate&EnableImages=false"+
			"&EnableTotalRecordCount=false&Limit=1", uid)
		req := httptest.NewRequest("GET", url, nil)
		res, herr := s.queryItems(context.Background(), req, &User{ID: uid, IsStaff: true})
		if herr != nil {
			t.Fatalf("uid %d: %v", uid, herr)
		}
		items, _ := res["Items"].([]any)
		if len(items) != 1 {
			t.Fatalf("uid %d: items len %d", uid, len(items))
		}
		dto, _ := items[0].(M)
		got, _ := dto["Id"].(string)
		want := "g701"
		if uid == 51 {
			want = "g702"
		}
		if got != want {
			t.Fatalf("uid %d: head %q want %q", uid, got, want)
		}
	}
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != 3 || misses != 0 {
		t.Fatalf("CapyPlayer 形态应全部接管快路径: hits=%d misses=%d", hits, misses)
	}
}

func TestDatePlayedHeadWantTotalMovieEpisode(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	dpOrphanSeriesFixture(t, pool)
	ctx := context.Background()
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	proj := projServer(t, pool, "2,3", "")
	live := projServer(t, pool, "", "")
	resetPlayedHeadHitsForTests()

	type caseT struct {
		uid   int64
		types string
	}
	var cases []caseT
	for _, uid := range []int64{1, 2, 50, 51, 99} {
		cases = append(cases, caseT{uid, "Movie,Episode"})
	}
	for _, uid := range []int64{1, 99} {
		cases = append(cases, caseT{uid, "Movie"})
	}
	for _, tc := range cases {
		uid, types := tc.uid, tc.types
		// live 参照（wantTotal=true，白名单为空恒原分支）。
		liveSeq, liveTotal := dpMatrixLive(t, live, uid, true, "Descending", types, "")
		// 投影 total 路径：EnableTotalRecordCount 缺省 true。
		page, tot, hm := dpMatrixQuery(t, proj, uid, true, "Descending", types, "", 0, 1, true)
		if tot != liveTotal || tot != int64(len(liveSeq)) {
			t.Fatalf("uid %d %s: total %d live %d len %d", uid, types, tot, liveTotal, len(liveSeq))
		}
		var want []string
		if len(liveSeq) > 0 {
			want = liveSeq[:1]
		}
		if !equalStrs(page, want) {
			t.Fatalf("uid %d %s: head %v want %v", uid, types, page, want)
		}
		if hm {
			t.Fatalf("uid %d %s: wantTotal=true 不应带 HasMore", uid, types)
		}
		// 第 2 页（跨段/未播段）。
		page2, tot2, _ := dpMatrixQuery(t, proj, uid, true, "Descending", types, "", 1, 2, true)
		var want2 []string
		if len(liveSeq) > 1 {
			end := 3
			if end > len(liveSeq) {
				end = len(liveSeq)
			}
			want2 = liveSeq[1:end]
		}
		if !equalStrs(page2, want2) || tot2 != liveTotal {
			t.Fatalf("uid %d %s page2: %v tot %d want %v tot %d", uid, types, page2, tot2, want2, liveTotal)
		}
	}
	// 7 形态 × 2 次请求 = 14：13 次投影 total 路径接管；唯一 miss 是
	// 既有已知回落——用户 1 的 Movie 单类型页恰贴满已播段（union 含
	// 未播组主 4003，EXISTS 保守判无段外候选，见
	// TestPlayedDatePlayedHeadExplicitTypes 第 7 步），结果仍由原分支给对。
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != 13 || misses != 1 {
		t.Fatalf("投影 total 路径接管计数: hits=%d misses=%d，want 13/1", hits, misses)
	}

	// 投影过期 → 安全回落原分支，结果仍正确（total 与 live 一致）。
	beforeHits := playedHeadHitsForTests()
	if _, err := pool.Exec(ctx,
		`UPDATE emby_movie_series_projection_state
		 SET computed_at = computed_at - interval '2 hours'`); err != nil {
		t.Fatalf("age ms state: %v", err)
	}
	liveSeq, liveTotal := dpMatrixLive(t, live, 99, true, "Descending", "Movie,Episode", "")
	page, tot, _ := dpMatrixQuery(t, proj, 99, true, "Descending", "Movie,Episode", "", 0, 1, true)
	if tot != liveTotal || !equalStrs(page, liveSeq[:1]) {
		t.Fatalf("stale ms state: page %v tot %d want %v tot %d", page, tot, liveSeq[:1], liveTotal)
	}
	if playedHeadHitsForTests() != beforeHits {
		t.Fatalf("过期投影不应接管 fast path: hits %d->%d", beforeHits, playedHeadHitsForTests())
	}
}

// dpMultiQuery 跑 SortBy=DatePlayed,SortName 降序（多键）一页。
func dpMultiQuery(t *testing.T, s *Server, userID int64, types string, start, limit int, wantTotal bool) ([]string, int64, bool) {
	t.Helper()
	url := fmt.Sprintf("/Items?Recursive=true&SortBy=DatePlayed,SortName&SortOrder=Descending&IncludeItemTypes=%s&Limit=%d&StartIndex=%d",
		types, limit, start)
	if !wantTotal {
		url += "&EnableTotalRecordCount=false"
	}
	req := httptest.NewRequest("GET", url, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: userID, IsStaff: true})
	if herr != nil {
		t.Fatalf("queryItems %s: %v", url, herr)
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

// TestDatePlayedSortNameMultiKeyProjection 钉 DatePlayed,SortName 降序多键
// （生产 Noctra/iOS 形态，EnableTotalRecordCount=true）投影快路径与 live
// 逐字等价：序列/总数/分页/HasMore、已播段与未播段的 sort_name 次序
// （含 NULL）、系列行缺失的原样组、Movie 单类型，以及投影过期回落。
func TestDatePlayedSortNameMultiKeyProjection(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	dpOrphanSeriesFixture(t, pool)
	ctx := context.Background()
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	proj := projServer(t, pool, "2,3", "")
	live := projServer(t, pool, "", "")
	resetPlayedHeadHitsForTests()

	for _, tc := range []struct {
		uid   int64
		types string
	}{
		{1, "Movie,Episode"},
		{2, "Movie,Episode"},
		{50, "Movie,Episode"},
		{51, "Movie,Episode"},
		{99, "Movie,Episode"},
		{1, "Movie"},
		{99, "Movie"},
	} {
		// live 全序列（白名单为空恒走原分支）。
		var liveSeq []string
		var liveTotal int64
		for start := 0; ; start += 4 {
			page, tot, _ := dpMultiQuery(t, live, tc.uid, tc.types, start, 4, true)
			if start == 0 {
				liveTotal = tot
			}
			liveSeq = append(liveSeq, page...)
			if len(page) < 4 {
				break
			}
		}
		if liveTotal != int64(len(liveSeq)) || liveTotal == 0 {
			t.Fatalf("u%d %s live total %d len %d", tc.uid, tc.types, liveTotal, len(liveSeq))
		}
		hitsBefore := playedHeadHitsForTests()
		// wantTotal：逐页取全序列与总数。
		var gotSeq []string
		for start := 0; ; start += 4 {
			page, tot, hm := dpMultiQuery(t, proj, tc.uid, tc.types, start, 4, true)
			if tot != liveTotal {
				t.Fatalf("u%d %s start %d total %d want %d", tc.uid, tc.types, start, tot, liveTotal)
			}
			if hm {
				t.Fatalf("u%d %s wantTotal should not carry HasMore", tc.uid, tc.types)
			}
			gotSeq = append(gotSeq, page...)
			if len(page) < 4 {
				break
			}
		}
		if !equalStrs(gotSeq, liveSeq) {
			t.Fatalf("u%d %s seq proj %v live %v", tc.uid, tc.types, gotSeq, liveSeq)
		}
		if playedHeadHitsForTests()-hitsBefore == 0 {
			t.Fatalf("u%d %s multi-key did not take fast path", tc.uid, tc.types)
		}
		// wantTotal=false：逐页切片与 HasMore。
		for _, lim := range []int{1, 2, 3, 5} {
			for start := 0; start <= len(liveSeq)+2; start += lim {
				if start > 16 && lim != 1 {
					break
				}
				page, tot, hm := dpMultiQuery(t, proj, tc.uid, tc.types, start, lim, false)
				var want []string
				if start < len(liveSeq) {
					end := start + lim
					if end > len(liveSeq) {
						end = len(liveSeq)
					}
					want = liveSeq[start:end]
				}
				wantHM := len(liveSeq) > start+lim
				if !equalStrs(page, want) || tot != int64(len(want)) || hm != wantHM {
					t.Fatalf("u%d %s start=%d lim=%d: got %v tot=%d hm=%v want %v tot=%d hm=%v",
						tc.uid, tc.types, start, lim, page, tot, hm, want, len(want), wantHM)
				}
			}
		}
	}
	if misses := playedHeadMissesForTests(); misses != 0 {
		t.Fatalf("unexpected misses: %d", misses)
	}

	// 投影过期 → 回落原分支，结果仍与 live 一致。
	if _, err := pool.Exec(ctx,
		`UPDATE emby_episode_projection_state
		 SET computed_at = computed_at - interval '2 hours'`); err != nil {
		t.Fatalf("age ep state: %v", err)
	}
	livePage, liveTot, _ := dpMultiQuery(t, live, 99, "Movie,Episode", 0, 5, true)
	page, tot, _ := dpMultiQuery(t, proj, 99, "Movie,Episode", 0, 5, true)
	if tot != liveTot || !equalStrs(page, livePage) {
		t.Fatalf("stale fallback: page %v tot %d want %v tot %d", page, tot, livePage, liveTot)
	}
}
