package itemproj

import (
	"sort"

	"github.com/yunhaiadmin/aetrix-go/internal/dedup"
)

// 本文件是 movie/series 全库 SortName 序投影
// （emby_movie_series_sort_projection，投影程序 C1 写侧影子）的
// 纯逻辑。覆盖形态（C0 实测口径）：纯 C（全库 movie/series、
// SortName 升序、无 ParentId、无过滤、不限范围）＋近 C 变体
// （同形态带 provider 过滤 / 带用户态过滤）。
//
// 与剧集投影只存赢家不同，本表存全部成员行：近 C 变体在 live
// 里是先过滤后去重（收藏/provider 只命中非赢家副本时，该副本
// 成为该组的代表；provider 等值过滤还关掉货架门、未绑定行也
// 进候选集），只存赢家无法逐字复现。成员行带齐复现所需的
// 全部窄字段：去重键、sort_name 原值、provider 三 id、选主
// 三标记、has_identity；读侧（C2）过滤后按去重键选主即可。
// is_winner 标纯 C 形态在本轮货架门模式下的赢家，供 C2 纯 C
// 快路径与总数（状态表 winner_count）使用；模式不一致时读侧
// 须按 has_identity 现场选主，不得用 is_winner。
//
// 候选口径与 live 普通分支逐字一致：movie/series、未隐藏、
// 未软删、非占位、未合并（merged_into_id IS NULL）；货架门
// 不在构建时过滤（has_identity 随行落库，读侧按模式过滤），
// 这样货架门开/关与 provider 关门三种口径同一张表都能复现。
// 去重键与选主单源在 internal/dedup，不许再复制副本。

// movieSeriesCand 是一条候选 movie/series 窄行。三个优选标记的
// 取法与 readapi candRow 逐字一致：海报 = poster_path 或
// primary_image_url 非空（不去空白）、tmdb = tmdb_id 去空白后
// 非空、简介 = SQL 侧 (overview ~ '\S') 存在性。
type movieSeriesCand struct {
	ID             int64
	LibraryID      int64
	ItemType       string
	Name           *string
	ProductionYear *int64
	TmdbID         *string
	ImdbID         *string
	TvdbID         *string
	SortName       *string
	HasPoster      bool
	HasTmdb        bool
	HasOverview    bool
	HasIdentity    bool
}

// movieSeriesRow 是一行成员投影。DedupKey 是本行参与去重的
// 分组键（改名/换 tmdb 会令其变化、触发行刷新；merge_same
// 关的库为 __raw__|<item_id>，全保留不归一）。
type movieSeriesRow struct {
	ItemID      int64
	LibraryID   int64
	DedupKey    string
	ItemType    string
	SortName    *string
	TmdbID      *string
	ImdbID      *string
	TvdbID      *string
	HasPoster   bool
	HasTmdb     bool
	HasOverview bool
	HasIdentity bool
	IsWinner    bool
}

// computeMovieSeriesRows 把一个库的候选集算成成员投影行：
// 全员保留；mergeSame 开时按去重键分组，关时键为 raw 不归一
// （对齐 dedupPrimaryIDs 的 N4-3 关库门控：已合并行已在候选
// SQL 侧剔除，未合并行全保留）。is_winner 在本轮货架门模式
// 的候选子集（门开时只算 has_identity 行）里按 MemberLess
// 选主，与纯 C live 的代表集逐字一致。输出按 item_id 升序
// （仅为写库确定性，展示序由读侧 ORDER BY 决定）。
func computeMovieSeriesRows(cands []movieSeriesCand, mergeSame, shelfGate bool) []movieSeriesRow {
	rows := make([]movieSeriesRow, 0, len(cands))
	winner := map[string]int64{} // dedup_key -> 赢家 item_id
	best := map[string]dedup.Member{}
	for _, c := range cands {
		key := dedup.RawKey(c.ID)
		if mergeSame {
			if k, ok := dedup.KeyFor(&c.LibraryID, c.ItemType, c.TmdbID, c.Name, c.ProductionYear); ok {
				key = k
			}
		}
		rows = append(rows, movieSeriesRow{
			ItemID:      c.ID,
			LibraryID:   c.LibraryID,
			DedupKey:    key,
			ItemType:    c.ItemType,
			SortName:    c.SortName,
			TmdbID:      c.TmdbID,
			ImdbID:      c.ImdbID,
			TvdbID:      c.TvdbID,
			HasPoster:   c.HasPoster,
			HasTmdb:     c.HasTmdb,
			HasOverview: c.HasOverview,
			HasIdentity: c.HasIdentity,
		})
		if shelfGate && !c.HasIdentity {
			continue
		}
		m := dedup.Member{ID: c.ID, Poster: c.HasPoster, Tmdb: c.HasTmdb, Overview: c.HasOverview}
		if cur, ok := best[key]; !ok || dedup.MemberLess(m, cur) {
			best[key] = m
			winner[key] = c.ID
		}
	}
	for i := range rows {
		rows[i].IsWinner = winner[rows[i].DedupKey] == rows[i].ItemID
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ItemID < rows[j].ItemID })
	return rows
}

// equalMovieSeriesRow 比较两行投影的全部物化字段（脏检查）：
// 改名/换键/换 provider/换 sort_name/身份变化/赢家翻转都
// 触发刷新。
func equalMovieSeriesRow(a, b movieSeriesRow) bool {
	return a.LibraryID == b.LibraryID &&
		a.DedupKey == b.DedupKey &&
		a.ItemType == b.ItemType &&
		strPtrEqual(a.SortName, b.SortName) &&
		strPtrEqual(a.TmdbID, b.TmdbID) &&
		strPtrEqual(a.ImdbID, b.ImdbID) &&
		strPtrEqual(a.TvdbID, b.TvdbID) &&
		a.HasPoster == b.HasPoster &&
		a.HasTmdb == b.HasTmdb &&
		a.HasOverview == b.HasOverview &&
		a.HasIdentity == b.HasIdentity &&
		a.IsWinner == b.IsWinner
}
