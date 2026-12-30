package readapi

// P2-4 复核回归钉：多键 DatePlayed,SortName 降序投影页的已播段语义。
//
// 审计怀疑「played 段只联结投影赢家，用户播过同组非赢家重复行时该组会
// 掉进未播段、与 live 不一致」。实测 live 原分支（dedupPrimaryIDs）是
// 「按行自身排序位置输出赢家 id」：非赢家重复行播过不提升该组，赢家
// 未播该组仍落未播段（单键 head 路径注释与 items_projection_dateplayed_test
// 的「非主副本播过不提升该组」同一语义）。多键投影 played 段只联结赢家
// 自身的 last_played_at 与 live 同义——本用例在真库上钉死逐页/总数等价，
// 防止将来误把语义改成「按组内最大 last_played_at 提升」而破坏与 live 的
// 逐字一致。
//
// 覆盖形态（真库 MB_TEST_DATABASE_URL 门控，fixture 复用 projFixture/
// dpPlayedFixture/dpAllTypesExtraFixture/dpOrphanSeriesFixture）：
//   - 用户 70：只播过剧集组（2001/2002/2003，赢家 2001）的非赢家 2002；
//   - 用户 71：赢家 2001（较老 12-03 08:00）＋非赢家 2002（较新 10:30）都播过；
//   - 用户 72：只播过电影组（4001/4002，赢家 4001）的非赢家 4002；
//   - 用户 73：赢家 4001（较老 08:00）＋非赢家 4002（较新 10:30）都播过；
//   - 用户 50：只播过孤儿系列组（700/701，赢家 701）的非赢家 700；
//   - 用户 1：既有池（含赢家+更晚非赢家 4001/4002、仅非赢家 4004）。

import (
	"context"
	"fmt"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/itemproj"
)

func TestDatePlayedSortNameMultiKeyNonWinnerEquivalence(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	dpOrphanSeriesFixture(t, pool)
	ctx := context.Background()
	for _, r := range []struct {
		id, user, item int64
		at             string
	}{
		{70, 70, 2002, "2026-12-03 10:00:00+00"},
		{71, 71, 2001, "2026-12-03 08:00:00+00"},
		{72, 71, 2002, "2026-12-03 10:30:00+00"},
		{73, 72, 4002, "2026-12-03 10:00:00+00"},
		{74, 73, 4001, "2026-12-03 08:00:00+00"},
		{75, 73, 4002, "2026-12-03 10:30:00+00"},
	} {
		if _, err := pool.Exec(ctx, fmt.Sprintf(`
			INSERT INTO emby_user_media_data
			(id, user_id, item_id, playback_position_ticks, max_position_ticks,
			 play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
			VALUES ($1, $2, $3, 0, NULL, 1, true, false, false, '%s', now())`, r.at),
			r.id, r.user, r.item); err != nil {
			t.Fatalf("umd %d: %v", r.id, err)
		}
	}
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild gate-on: %v", err)
	}
	proj := projServer(t, pool, "2,3", "")
	live := projServer(t, pool, "", "")

	// wantTotal=true：整序列与总数逐字一致；并钉死「非赢家播放行不提升
	// 该组、赢家+非赢家都播时赢家按自身 last_played_at 定位」。
	headWants := map[int64]string{
		70: "g2012", // 只播非赢家 2002 → 已播段空，赢家 g2001 落未播段
		71: "g2001", // 赢家 2001 播于 08:00、非赢家 2002 更晚播 → 已播段按赢家自身时刻
		72: "g2012", // 只播电影非赢家 4002 → 已播段空
		73: "g4001", // 赢家 4001 播于 08:00、非赢家 4002 更晚播 → 已播段按赢家自身时刻
		50: "g2012", // 只播孤儿组非赢家 700 → 已播段空，赢家 g701 落未播段
	}
	for _, uid := range []int64{1, 50, 70, 71, 72, 73} {
		for _, types := range []string{"Movie,Episode", "Episode", "Movie"} {
			var lSeq, pSeq []string
			var lTot, pTot int64
			for start := 0; ; start += 4 {
				page, tot, _ := dpMultiQuery(t, live, uid, types, start, 4, true)
				if start == 0 {
					lTot = tot
				}
				lSeq = append(lSeq, page...)
				if len(page) < 4 {
					break
				}
			}
			for start := 0; ; start += 4 {
				page, tot, _ := dpMultiQuery(t, proj, uid, types, start, 4, true)
				if start == 0 {
					pTot = tot
				}
				pSeq = append(pSeq, page...)
				if len(page) < 4 {
					break
				}
			}
			if pTot != lTot || !equalStrs(pSeq, lSeq) {
				t.Fatalf("u%d %s wantTotal: proj %v tot %d != live %v tot %d", uid, types, pSeq, pTot, lSeq, lTot)
			}
			if types == "Movie,Episode" {
				if want, ok := headWants[uid]; ok && (len(pSeq) == 0 || pSeq[0] != want) {
					t.Fatalf("u%d head = %v, want %s", uid, pSeq, want)
				}
			}
			// wantTotal=false：逐页切片与 HasMore 与 live 一致。
			for _, lim := range []int{1, 2, 3, 5} {
				for start := 0; start <= len(lSeq)+2; start += lim {
					pp, _, pHM := dpMultiQuery(t, proj, uid, types, start, lim, false)
					lp, _, lHM := dpMultiQuery(t, live, uid, types, start, lim, false)
					if !equalStrs(pp, lp) || pHM != lHM {
						t.Fatalf("u%d %s start=%d lim=%d: proj %v/%v live %v/%v",
							uid, types, start, lim, pp, pHM, lp, lHM)
					}
				}
			}
		}
	}
}
