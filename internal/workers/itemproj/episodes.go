package itemproj

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

// 本文件是剧集排序投影（emby_episode_sort_projection）的纯逻辑：
// 把 readapi 普通分支对 episode 的去重口径（dedupKeepIDs 的
// episode 分组＋memberLess 选主）前移到工人侧物化，readapi 只按
// (sort_name, item_id) 分页取主记录 id。键与胜负口径与 readapi
// 侧逐字对齐，等价性由 readapi 的投影/live 等价测试钉死；此处
// 的 normalizeName 是 readapi textutil 同名函数的同口径副本
// （dedup.normalize_name），工人包不反向依赖 readapi。

var trailingYearRe = regexp.MustCompile(`[(（\[【［]\s*(19|20)\d{2}\s*$`)

// normalizeName 对齐 dedup.normalize_name：NFKC、小写、剥行尾
// 未闭合年份后缀、去全部非字母数字字符。
func normalizeName(name string) string {
	if name == "" {
		return ""
	}
	s := norm.NFKC.String(name)
	s = strings.ToLower(s)
	s = trailingYearRe.ReplaceAllString(s, "")
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// seriesRow 是算剧去重键所需的 series 窄行（取法对齐 readapi 的
// seriesKeyMap：按 id 直查 emby_items，不带软删/隐藏过滤）。
type seriesRow struct {
	ID             int64
	LibraryID      *int64
	TmdbID         *string
	Name           *string
	ProductionYear *int64
}

// seriesDedupKey 对齐 dedupKeyFor(library_id, "series", ...) 加
// seriesKeyMap/dedupKeepIDs 的回落：tmdb 优先，其次归一剧名＋
// 年份；剧行缺失或两键皆空回 "__raw__|<series_id>"。
func seriesDedupKey(info *seriesRow, seriesID int64) string {
	if info != nil {
		lib := int64(0)
		if info.LibraryID != nil {
			lib = *info.LibraryID
		}
		if tmdb := strings.TrimSpace(strPtrVal(info.TmdbID)); tmdb != "" {
			return "lib" + strconv.FormatInt(lib, 10) + "|series|tmdb|" + tmdb
		}
		if normName := normalizeName(strPtrVal(info.Name)); normName != "" {
			year := int64(0)
			if info.ProductionYear != nil {
				year = *info.ProductionYear
			}
			return "lib" + strconv.FormatInt(lib, 10) + "|series|name|" +
				normName + "|" + strconv.FormatInt(year, 10)
		}
	}
	return "__raw__|" + strconv.FormatInt(seriesID, 10)
}

// episodeCand 是一条候选 episode 窄行（已过未合并/未隐藏/未软删
// 过滤；货架门过滤由调用方按 HasIdentity 再做）。三个优选标记的
// 取法与 readapi candRow 逐字一致：海报 = poster_path 或
// primary_image_url 非空（不去空白）、tmdb = tmdb_id 去空白后
// 非空、简介 = SQL 侧 (overview ~ '\S') 存在性。
type episodeCand struct {
	ID            int64
	LibraryID     int64
	SeriesID      *int64
	SeasonNumber  *int64
	EpisodeNumber *int64
	SortName      *string
	HasPoster     bool
	HasTmdb       bool
	HasOverview   bool
	HasIdentity   bool
}

// episodeGroupKey 对齐 dedupKeepIDs 的 episode 分组键：
// "episode|<剧去重键>|<季号>|<集号>"（季/集号空按 0、无剧按
// "__raw__|0"）。
func episodeGroupKey(c episodeCand, seriesKeys map[int64]string) string {
	skey := "__raw__|0"
	if c.SeriesID != nil {
		if v, ok := seriesKeys[*c.SeriesID]; ok {
			skey = v
		} else {
			skey = "__raw__|" + strconv.FormatInt(*c.SeriesID, 10)
		}
	}
	return "episode|" + skey + "|" +
		strconv.FormatInt(int64Val(c.SeasonNumber), 10) + "|" +
		strconv.FormatInt(int64Val(c.EpisodeNumber), 10)
}

// episodeCandBetter 对齐 memberLess：海报 > tmdb > 简介 > id 小者。
func episodeCandBetter(a, b episodeCand) bool {
	if a.HasPoster != b.HasPoster {
		return a.HasPoster
	}
	if a.HasTmdb != b.HasTmdb {
		return a.HasTmdb
	}
	if a.HasOverview != b.HasOverview {
		return a.HasOverview
	}
	return a.ID < b.ID
}

// episodeProjRow 是一行剧集投影（主记录）。SeriesKey 是本行参与
// 去重的分组键（剧改名/换 tmdb 会令其变化、触发行刷新），
// SeriesTitleKey 是所属剧名的 title_key（pinyin 全拼，与
// emby_item_sort_projection 的 title_key 同口径）。
type episodeProjRow struct {
	ItemID         int64
	LibraryID      int64
	SeriesID       *int64
	SeriesKey      string
	SeriesTitleKey string
	SeasonNumber   *int64
	EpisodeNumber  *int64
	SortName       *string
}

// computeEpisodeRows 按 live 去重口径从一个库的候选集算主记录
// 行：mergeSame 开时按分组键选主（一组一行），关时全员保留
// （对齐 dedupPrimaryIDs 的 N4-3 关库门控）。输出按 item_id
// 升序（仅为写库确定性，最终展示序由读侧 ORDER BY 决定）。
func computeEpisodeRows(cands []episodeCand, seriesKeys, seriesTitleKeys map[int64]string, mergeSame bool) []episodeProjRow {
	var winners []episodeCand
	if mergeSame {
		groups := map[string]episodeCand{}
		for _, c := range cands {
			k := episodeGroupKey(c, seriesKeys)
			cur, ok := groups[k]
			if !ok || episodeCandBetter(c, cur) {
				groups[k] = c
			}
		}
		winners = make([]episodeCand, 0, len(groups))
		for _, c := range groups {
			winners = append(winners, c)
		}
	} else {
		winners = append(winners, cands...)
	}
	rows := make([]episodeProjRow, 0, len(winners))
	for _, c := range winners {
		row := episodeProjRow{
			ItemID:        c.ID,
			LibraryID:     c.LibraryID,
			SeriesID:      c.SeriesID,
			SeriesKey:     episodeGroupKey(c, seriesKeys),
			SeasonNumber:  c.SeasonNumber,
			EpisodeNumber: c.EpisodeNumber,
			SortName:      c.SortName,
		}
		if c.SeriesID != nil {
			row.SeriesTitleKey = seriesTitleKeys[*c.SeriesID]
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ItemID < rows[j].ItemID })
	return rows
}

// seriesTitleKey 算剧名的 title_key（无剧/无名回空串）。
func seriesTitleKey(info *seriesRow) string {
	if info == nil {
		return ""
	}
	return pinyin.Full(strPtrVal(info.Name))
}

func strPtrVal(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func int64Val(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// equalEpisodeRow 比较两行投影的全部物化字段（脏检查）。
func equalEpisodeRow(a, b episodeProjRow) bool {
	return a.LibraryID == b.LibraryID &&
		int64PtrEqual(a.SeriesID, b.SeriesID) &&
		a.SeriesKey == b.SeriesKey &&
		a.SeriesTitleKey == b.SeriesTitleKey &&
		int64PtrEqual(a.SeasonNumber, b.SeasonNumber) &&
		int64PtrEqual(a.EpisodeNumber, b.EpisodeNumber) &&
		strPtrEqual(a.SortName, b.SortName)
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func strPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
