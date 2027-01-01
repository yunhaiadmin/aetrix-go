package mergeversions

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

// season_fold.py 的按季折叠通道（逐字移植）：计划（纯判定）与
// 执行（逐组事务）分离，与 Python 的 find_season_fold_plan +
// fold_season_groups 同构。

var cnDigits = map[rune]int{
	'零': 0, '一': 1, '二': 2, '三': 3, '四': 4,
	'五': 5, '六': 6, '七': 7, '八': 8, '九': 9, '十': 10, '百': 100,
}

// cnNumber 对应 _cn_number（≤99 中文数字；解析不了返回 nil）。
func cnNumber(text string) *int {
	if text == "" {
		return nil
	}
	runes := []rune(text)
	allDigit := true
	val := 0
	for _, r := range runes {
		switch {
		case r >= '0' && r <= '9':
			val = val*10 + int(r-'0')
		case r >= '０' && r <= '９':
			val = val*10 + int(r-'０')
		default:
			allDigit = false
		}
	}
	if allDigit {
		return &val
	}
	if len(runes) == 1 {
		if v, ok := cnDigits[runes[0]]; ok {
			return &v
		}
		return nil
	}
	if idx := strings.Index(text, "十"); idx >= 0 {
		left := text[:idx]
		right := text[idx+len("十"):]
		tens := 1
		if left != "" {
			if v, ok := cnDigits[firstRune(left)]; ok && len([]rune(left)) == 1 {
				tens = v
			}
		}
		ones := 0
		if right != "" {
			if v, ok := cnDigits[firstRune(right)]; ok && len([]rune(right)) == 1 {
				ones = v
			}
		}
		v := tens*10 + ones
		return &v
	}
	return nil
}

func firstRune(s string) rune {
	for _, r := range s {
		return r
	}
	return 0
}

var (
	seasonCNSuffixRe = regexp.MustCompile(`第\s*([0-9一二三四五六七八九十百]+)\s*[季部]$`)
	seasonENSuffixRe = regexp.MustCompile(`[Ss]eason\s*([0-9]+)$`)
	seasonSXXSuffixRe = regexp.MustCompile(`[^A-Za-z0-9]S([0-9]{1,2})$`)
	trailingNumberRe = regexp.MustCompile(`([0-9]{1,2})$`)
)

// stripAllSpace 复刻 Python re.sub(r"\s+", "", s)（Unicode 空白）。
func stripAllSpace(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var animSuffixes = []string{"动画版", "动画"}

// seasonSuffixParts 对应 season_suffix_parts。返回 (底名, 季号,
// 标记)，季号/标记以指针表达 Python 的 None。注意 SXX 正则的
// 负向后顾在 Go regexp 不可用：Python 要求 S 前一字符非字母数字
// （或位于串首——后顾在串首成立）。此处手动校验匹配位置。
func seasonSuffixParts(name string) (string, *int, string) {
	text := stripAllSpace(name)
	if text == "" {
		return "", nil, ""
	}
	var season *int
	marker := ""
	for {
		if m := seasonCNSuffixRe.FindStringSubmatchIndex(text); m != nil {
			num := cnNumber(text[m[2]:m[3]])
			if num == nil {
				break
			}
			if season == nil {
				season, marker = num, "explicit"
			}
			text = text[:m[0]]
			continue
		}
		matched := false
		if m := seasonENSuffixRe.FindStringSubmatchIndex(text); m != nil {
			if season == nil {
				n := atoiSafe(text[m[2]:m[3]])
				season, marker = &n, "explicit"
			}
			text = text[:m[0]]
			matched = true
		} else if m := findSXXSuffix(text); m != nil {
			if season == nil {
				n := atoiSafe(text[m[2]:m[3]])
				season, marker = &n, "explicit"
			}
			text = text[:m[0]]
			matched = true
		}
		if matched {
			continue
		}
		stripped := false
		for _, suf := range animSuffixes {
			if strings.HasSuffix(text, suf) && len([]rune(text)) > len([]rune(suf)) {
				text = text[:len(text)-len(suf)]
				stripped = true
				break
			}
		}
		if !stripped {
			break
		}
	}
	if text == "" {
		return stripAllSpace(name), nil, ""
	}
	if season == nil {
		if m := trailingNumberRe.FindStringSubmatchIndex(text); m != nil &&
			len([]rune(text)) > len([]rune(text[m[2]:m[3]])) {
			n := atoiSafe(text[m[2]:m[3]])
			return text, &n, "digit"
		}
		return text, nil, ""
	}
	return text, season, marker
}

// findSXXSuffix 复刻 (?<![A-Za-z0-9])S([0-9]{1,2})$：找以 S+1~2
// 位数字结尾、且 S 前非字母数字（含串首）的位置。
func findSXXSuffix(text string) []int {
	runes := []rune(text)
	for start := len(runes) - 1; start >= 0; start-- {
		if runes[start] != 'S' {
			continue
		}
		rest := runes[start+1:]
		if len(rest) < 1 || len(rest) > 2 {
			continue
		}
		digits := true
		for _, r := range rest {
			if r < '0' || r > '9' {
				digits = false
			}
		}
		if !digits {
			continue
		}
		if start > 0 {
			prev := runes[start-1]
			if unicode.IsLetter(prev) || unicode.IsDigit(prev) {
				continue
			}
		}
		// 换算回字节下标（与 FindStringSubmatchIndex 同形态）。
		full := string(runes)
		byteStart := len(string(runes[:start]))
		return []int{byteStart, len(full), byteStart + 1, len(full)}
	}
	return nil
}

func atoiSafe(s string) int {
	n := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			n = n*10 + int(r-'0')
		}
	}
	return n
}

// foldStats 对应 fold_season_groups 的 stats 字典。
type foldStats struct {
	Groups            int
	Folded            int
	EpisodesMoved     int
	EpisodesCopied    int
	CopiesRebased     int
	SeasonsCreated    int
	SeasonsMerged     int
	ChildrenRepointed int
	TMDBFilled        int
	GroupsSeen        int
	GroupsNoPrimary   int
	SkipTMDBConflict  int
	SkipYearConflict  int
	SkipMixedSeasons  int
	SkipSameSeasonYear int
	Libraries         []int64
}

type foldPlan struct {
	PrimaryID int64
	Folds     []foldEntry
	GroupIDs  []int64
}

type foldEntry struct {
	RowID     int64
	SeasonNo  int
}

type foldMember struct {
	row      lightRow
	seasonNo *int
	marker   string
}

// findSeasonFoldPlan 对应 find_season_fold_plan（只读判定）。
func (r *Runner) findSeasonFoldPlan(ctx context.Context, cfg *mergeConfig, limit int, stats *foldStats) ([]foldPlan, error) {
	if !cfg.Enabled || !cfg.SeasonFoldEnabled {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT id, library_id, COALESCE(name,''), COALESCE(tmdb_id,''),
		       production_year
		  FROM emby_items
		 WHERE item_type = 'series'
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		 ORDER BY id
		 LIMIT $1`, cfg.BatchLimit*candidateMultiplier)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lights []lightRow
	for rows.Next() {
		var lr lightRow
		if err := rows.Scan(&lr.ID, &lr.LibraryID, &lr.Name, &lr.TMDBID,
			&lr.ProductionYear); err != nil {
			return nil, err
		}
		lights = append(lights, lr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]int64, len(lights))
	for i, lr := range lights {
		ids[i] = lr.ID
	}
	epCounts, err := r.episodeCounts(ctx, ids)
	if err != nil {
		return nil, err
	}
	type gkey struct {
		lib  int64
		name string
	}
	groups := map[gkey][]foldMember{}
	var order []gkey
	for _, lr := range lights {
		base, seasonNo, marker := seasonSuffixParts(lr.Name)
		keyName := NormalizeName(base)
		if keyName == "" {
			continue
		}
		gk := gkey{lr.LibraryID, keyName}
		if _, ok := groups[gk]; !ok {
			order = append(order, gk)
		}
		groups[gk] = append(groups[gk], foldMember{lr, seasonNo, marker})
	}
	var plans []foldPlan
	for _, gk := range order {
		if len(plans) >= limit {
			break
		}
		members := groups[gk]
		if len(members) < 2 {
			continue
		}
		hasExplicit := false
		for _, m := range members {
			if m.marker == "explicit" {
				hasExplicit = true
			}
		}
		if !hasExplicit {
			continue
		}
		stats.GroupsSeen++
		primary := electPrimary(members, epCounts)
		if primary == nil {
			stats.GroupsNoPrimary++
			continue
		}
		vetoed := map[int]bool{}
		seasonYears := map[int]map[int]bool{}
		seasonRowsCount := map[int]int{}
		for _, m := range members {
			if m.marker != "explicit" || m.row.ID == primary.ID {
				continue
			}
			sn := *m.seasonNo
			if seasonYears[sn] == nil {
				seasonYears[sn] = map[int]bool{}
			}
			if m.row.ProductionYear != nil {
				seasonYears[sn][*m.row.ProductionYear] = true
			}
			seasonRowsCount[sn]++
		}
		for sn, years := range seasonYears {
			if len(years) >= 2 {
				mn, mx := 0, 0
				first := true
				for y := range years {
					if first || y < mn {
						mn = y
					}
					if first || y > mx {
						mx = y
					}
					first = false
				}
				if mx-mn >= 2 {
					vetoed[sn] = true
					stats.SkipSameSeasonYear += seasonRowsCount[sn]
				}
			}
		}
		var folds []foldEntry
		for _, m := range members {
			if m.marker != "explicit" || m.row.ID == primary.ID {
				continue
			}
			sn := *m.seasonNo
			if vetoed[sn] {
				continue
			}
			foldable, err := r.rowFoldable(ctx, &m.row, primary, sn, stats)
			if err != nil {
				return nil, err
			}
			if foldable {
				folds = append(folds, foldEntry{m.row.ID, sn})
			}
		}
		if len(folds) > 0 {
			groupIDs := make([]int64, len(members))
			for i, m := range members {
				groupIDs[i] = m.row.ID
			}
			plans = append(plans, foldPlan{PrimaryID: primary.ID,
				Folds: folds, GroupIDs: groupIDs})
		}
	}
	return plans, nil
}

func (r *Runner) episodeCounts(ctx context.Context, seriesIDs []int64) (map[int64]int, error) {
	out := map[int64]int{}
	if len(seriesIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT series_id, COUNT(*) FROM emby_items
		 WHERE item_type = 'episode' AND series_id = ANY($1)
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		   AND is_announced IS NOT TRUE
		 GROUP BY series_id`, seriesIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid *int64
		var n int
		if err := rows.Scan(&sid, &n); err != nil {
			return nil, err
		}
		if sid != nil {
			out[*sid] = n
		}
	}
	return out, rows.Err()
}

// electPrimary 对应 _elect_primary。
func electPrimary(members []foldMember, epCounts map[int64]int) *lightRow {
	var pool []foldMember
	for _, m := range members {
		if m.seasonNo == nil {
			pool = append(pool, m)
		}
	}
	if len(pool) == 0 {
		for _, m := range members {
			if m.marker == "explicit" {
				pool = append(pool, m)
			}
		}
	}
	if len(pool) == 0 {
		return nil
	}
	if len(pool) == 1 {
		return &pool[0].row
	}
	counts := map[string]int{}
	for _, m := range members {
		if t := strings.TrimSpace(m.row.TMDBID); t != "" {
			counts[t]++
		}
	}
	modal := ""
	best := 0
	unique := true
	for t, c := range counts {
		if c > best {
			best, modal, unique = c, t, true
		} else if c == best {
			unique = false
		}
	}
	if !unique {
		modal = ""
	}
	type ranked struct {
		row  *lightRow
		rank [2]int
	}
	var winners []ranked
	var bestRank [2]int
	for i, m := range pool {
		rk := [2]int{0, epCounts[m.row.ID]}
		if modal != "" && strings.TrimSpace(m.row.TMDBID) == modal {
			rk[0] = 1
		}
		if i == 0 || rk[0] > bestRank[0] || (rk[0] == bestRank[0] && rk[1] > bestRank[1]) {
			bestRank = rk
			winners = []ranked{{&pool[i].row, rk}}
		} else if rk == bestRank {
			winners = append(winners, ranked{&pool[i].row, rk})
		}
	}
	if len(winners) != 1 {
		return nil
	}
	return winners[0].row
}

// rowFoldable 对应 _row_foldable（skip 计数直接写 stats）。
func (r *Runner) rowFoldable(ctx context.Context, row *lightRow, primary *lightRow, seasonNo int, stats *foldStats) (bool, error) {
	rowTMDB := strings.TrimSpace(row.TMDBID)
	priTMDB := strings.TrimSpace(primary.TMDBID)
	if rowTMDB != "" && priTMDB != "" && rowTMDB != priTMDB {
		stats.SkipTMDBConflict++
		return false, nil
	}
	if row.ProductionYear != nil && primary.ProductionYear != nil {
		d := *row.ProductionYear - *primary.ProductionYear
		if d < 0 {
			d = -d
		}
		if d >= 2 {
			stats.SkipYearConflict++
			return false, nil
		}
	}
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT season_number FROM emby_items
		 WHERE item_type = 'episode' AND series_id = $1
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		   AND is_announced IS NOT TRUE`, row.ID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	seasons := map[string]bool{}
	for rows.Next() {
		var sn *int
		if err := rows.Scan(&sn); err != nil {
			return false, err
		}
		if sn == nil {
			seasons["nil"] = true
		} else {
			seasons[fmt.Sprint(*sn)] = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	subset := true
	for k := range seasons {
		if k != "1" && k != "nil" {
			subset = false
		}
	}
	if subset {
		return true, nil
	}
	if len(seasons) == 1 && seasons[fmt.Sprint(seasonNo)] {
		return true, nil
	}
	stats.SkipMixedSeasons++
	return false, nil
}

// foldSeasonGroups 对应 fold_season_groups：逐组事务执行。
func (r *Runner) foldSeasonGroups(ctx context.Context, cfg *mergeConfig) (*foldStats, error) {
	stats := &foldStats{}
	plans, err := r.findSeasonFoldPlan(ctx, cfg, cfg.BatchLimit, stats)
	if err != nil {
		return stats, err
	}
	touched := map[int64]bool{}
	for _, plan := range plans {
		if err := r.executeFoldPlan(ctx, plan, stats, touched); err != nil {
			r.log.Warn("按季折叠单组失败，已回滚", "primary_id", plan.PrimaryID, "error", err)
		}
	}
	stats.Libraries = sortedIDs(touched)
	return stats, nil
}

func sortedIDs(set map[int64]bool) []int64 {
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (r *Runner) executeFoldPlan(ctx context.Context, plan foldPlan, stats *foldStats, touched map[int64]bool) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	primary, err := loadItemByID(ctx, tx, plan.PrimaryID)
	if err != nil {
		return err
	}
	if primary == nil || primary.MergedIntoID != nil {
		return tx.Commit(ctx)
	}
	epIndex := map[string]int64{}
	{
		rows, err := tx.Query(ctx, `
			SELECT id, season_number, episode_number FROM emby_items
			 WHERE item_type = 'episode' AND series_id = $1
			   AND deleted_at IS NULL AND merged_into_id IS NULL
			   AND is_announced IS NOT TRUE
			   AND episode_number IS NOT NULL
			 ORDER BY id`, primary.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var sn, en *int
			if err := rows.Scan(&id, &sn, &en); err != nil {
				return err
			}
			epIndex[epKeyStr(sn, en)] = id
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
	}
	foldedHere := 0
	for _, fold := range plan.Folds {
		row, err := loadItemByID(ctx, tx, fold.RowID)
		if err != nil {
			return err
		}
		if row == nil || row.MergedIntoID != nil {
			continue
		}
		ok, err := r.foldRow(ctx, tx, row, primary, fold.SeasonNo, epIndex, stats)
		if err != nil {
			return err
		}
		if ok {
			foldedHere++
		}
	}
	if foldedHere > 0 {
		if err := r.maybeFillTMDB(ctx, tx, primary, plan.GroupIDs, stats); err != nil {
			return err
		}
		touched[primary.LibraryID] = true
		stats.Groups++
	}
	return tx.Commit(ctx)
}

func epKeyStr(season, episode *int) string {
	sv, ev := "nil", "nil"
	if season != nil {
		sv = fmt.Sprint(*season)
	}
	if episode != nil {
		ev = fmt.Sprint(*episode)
	}
	return sv + "/" + ev
}

// foldRow 对应 _fold_row。
func (r *Runner) foldRow(ctx context.Context, q dbtx, row, primary *item, seasonNo int, epIndex map[string]int64, stats *foldStats) (bool, error) {
	seasonRows, err := queryItems(ctx, q, `
		SELECT `+itemCols+` FROM emby_items
		 WHERE item_type = 'season' AND series_id = $1
		   AND deleted_at IS NULL
		 ORDER BY id`, row.ID)
	if err != nil {
		return false, err
	}
	visibleEps, err := queryItems(ctx, q, `
		SELECT `+itemCols+` FROM emby_items
		 WHERE item_type = 'episode' AND series_id = $1
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		   AND is_announced IS NOT TRUE
		 ORDER BY id`, row.ID)
	if err != nil {
		return false, err
	}
	var target *item
	if len(seasonRows) > 0 || len(visibleEps) > 0 {
		target, err = r.ensureTargetSeason(ctx, q, primary, seasonNo, stats)
		if err != nil {
			return false, err
		}
		if target == nil {
			return false, nil
		}
	}
	moved := map[int64]int64{}
	if target != nil {
		for _, srow := range seasonRows {
			if srow.MergedIntoID == nil {
				if err := setMergedSettle(ctx, q, srow, target.ID); err != nil {
					return false, err
				}
				stats.SeasonsMerged++
			} else {
				tgt, err := loadItemByID(ctx, q, *srow.MergedIntoID)
				if err != nil {
					return false, err
				}
				if tgt == nil || (tgt.SeriesID != nil && *tgt.SeriesID == row.ID) {
					if err := setMergedSettle(ctx, q, srow, target.ID); err != nil {
						return false, err
					}
					stats.SeasonsMerged++
				}
			}
		}
		for _, ep := range visibleEps {
			copied := false
			if ep.EpisodeNumber != nil {
				if winner, ok := epIndex[epKeyStr(&seasonNo, ep.EpisodeNumber)]; ok && winner != ep.ID {
					if _, err := q.Exec(ctx, `
						UPDATE emby_items
						   SET parent_id = $1, series_id = $2,
						       season_number = $3, merged_into_id = $4
						 WHERE id = $5`,
						target.ID, primary.ID, seasonNo, winner, ep.ID); err != nil {
						return false, err
					}
					ep.ParentID = &target.ID
					ep.SeriesID = &primary.ID
					ep.SeasonNumber = &seasonNo
					if err := settleMergedRow(ctx, q, ep); err != nil {
						return false, err
					}
					ep.MergedIntoID = &winner
					moved[ep.ID] = winner
					stats.EpisodesCopied++
					copied = true
				}
			}
			if !copied {
				if _, err := q.Exec(ctx, `
					UPDATE emby_items
					   SET parent_id = $1, series_id = $2, season_number = $3
					 WHERE id = $4`,
					target.ID, primary.ID, seasonNo, ep.ID); err != nil {
					return false, err
				}
				ep.ParentID = &target.ID
				ep.SeriesID = &primary.ID
				ep.SeasonNumber = &seasonNo
				if ep.EpisodeNumber != nil {
					epIndex[epKeyStr(&seasonNo, ep.EpisodeNumber)] = ep.ID
				}
				moved[ep.ID] = ep.ID
				stats.EpisodesMoved++
			}
		}
		copies, err := queryItems(ctx, q, `
			SELECT `+itemCols+` FROM emby_items
			 WHERE item_type = 'episode' AND series_id = $1
			   AND deleted_at IS NULL AND merged_into_id IS NOT NULL
			 ORDER BY id`, row.ID)
		if err != nil {
			return false, err
		}
		for _, cp := range copies {
			if cp.MergedIntoID == nil {
				continue
			}
			newTarget, ok := moved[*cp.MergedIntoID]
			if !ok {
				continue
			}
			if _, err := q.Exec(ctx, `
				UPDATE emby_items
				   SET parent_id = $1, series_id = $2,
				       season_number = $3, merged_into_id = $4
				 WHERE id = $5`,
				target.ID, primary.ID, seasonNo, newTarget, cp.ID); err != nil {
				return false, err
			}
			if err := settleMergedRow(ctx, q, cp); err != nil {
				return false, err
			}
			stats.CopiesRebased++
		}
		children, err := queryItems(ctx, q, `
			SELECT `+itemCols+` FROM emby_items
			 WHERE merged_into_id = $1 AND deleted_at IS NULL
			   AND item_type IN ('series','season')
			 ORDER BY id`, row.ID)
		if err != nil {
			return false, err
		}
		for _, child := range children {
			if err := setMergedSettle(ctx, q, child, primary.ID); err != nil {
				return false, err
			}
			stats.ChildrenRepointed++
		}
	}
	if err := setMergedDone(ctx, q, row, primary.ID); err != nil {
		return false, err
	}
	stats.Folded++
	return true, nil
}

// newSeasonIdentityFlags 新建季行的身份物化两列（identity_gate 的
// flush 钩子口径，Python 侧 _ensure_target_season 走 ORM 同样被钩子
// 覆盖）：季行自身无任何编号 → identity_bound=false；has_identity
// 按 _resolved_verdict 的 season 口径 = 自身 false OR 所属 series
// 有效判据（已绑定且未软删，_series_effective）。
func newSeasonIdentityFlags(primary *item) (bound, has bool) {
	return false, isBoundRow(primary) && primary.DeletedAt == nil
}

// ensureTargetSeason 对应 _ensure_target_season。
func (r *Runner) ensureTargetSeason(ctx context.Context, q dbtx, primary *item, seasonNo int, stats *foldStats) (*item, error) {
	existing, err := queryItems(ctx, q, `
		SELECT `+itemCols+` FROM emby_items
		 WHERE item_type = 'season' AND series_id = $1
		   AND season_number = $2
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		 ORDER BY id
		 LIMIT 1`, primary.ID, seasonNo)
	if err != nil {
		return nil, err
	}
	if len(existing) > 0 {
		return existing[0], nil
	}
	var material string
	if primary.UpstreamSourceID != nil {
		material = fmt.Sprintf("upstream:%d:season:%d:%d",
			*primary.UpstreamSourceID, primary.ID, seasonNo)
	} else {
		material = fmt.Sprintf("seasonfold:%d:%d", primary.ID, seasonNo)
	}
	sum := md5.Sum([]byte(material))
	guid := hex.EncodeToString(sum[:])
	byGUID, err := queryItems(ctx, q,
		`SELECT `+itemCols+` FROM emby_items WHERE guid = $1`, guid)
	if err != nil {
		return nil, err
	}
	if len(byGUID) > 0 {
		row := byGUID[0]
		consistent := row.SeriesID != nil && *row.SeriesID == primary.ID &&
			row.SeasonNumber != nil && *row.SeasonNumber == seasonNo &&
			row.DeletedAt == nil && row.MergedIntoID == nil
		if consistent {
			return row, nil
		}
		r.log.Warn("按季折叠目标季行 guid 冲突，跳过",
			"guid", guid, "primary_id", primary.ID, "season_no", seasonNo)
		return nil, nil
	}
	name := fmt.Sprintf("第 %d 季", seasonNo)
	_, seasonHasIdentity := newSeasonIdentityFlags(primary)
	var newID int64
	err = q.QueryRow(ctx, `
		INSERT INTO emby_items
			(guid, library_id, item_type, name, parent_id, series_id,
			 season_number, upstream_source_id, probe_status, date_added,
			 enrich_status, is_hidden, metadata_locked, enrich_attempts,
			 enrich_priority, enrich_failed_reschedules,
			 enrich_none_reschedules, enrich_field_refill_done,
			 pinyin_full, pinyin_initials, pinyin_initials_variants, date_modified,
			 identity_bound, has_identity)
		VALUES ($1, $2, 'season', $3, $4, $5, $6, $7, 'done', $8,
			 'pending', false, false, 0, 0, 0, 0, false, $9, $10, $11, $8,
			 false, $12)
		RETURNING id`,
		guid, primary.LibraryID, name, primary.ID, primary.ID, seasonNo,
		primary.UpstreamSourceID, time.Now(),
		pinyin.Full(name), pinyin.Initials(name),
		pinyin.InitialsVariants(name), seasonHasIdentity).Scan(&newID)
	if err != nil {
		return nil, err
	}
	stats.SeasonsCreated++
	return loadItemByID(ctx, q, newID)
}

// maybeFillTMDB 对应 _maybe_fill_tmdb。
func (r *Runner) maybeFillTMDB(ctx context.Context, q dbtx, primary *item, groupIDs []int64, stats *foldStats) error {
	if strStrip(primary.TMDBID) != "" {
		return nil
	}
	if primary.ManualUnbound != nil && *primary.ManualUnbound {
		return nil
	}
	rows, err := q.Query(ctx, `
		SELECT DISTINCT tmdb_id FROM emby_items
		 WHERE id = ANY($1) AND tmdb_id IS NOT NULL`, groupIDs)
	if err != nil {
		return err
	}
	defer rows.Close()
	vals := map[string]bool{}
	for rows.Next() {
		var v *string
		if err := rows.Scan(&v); err != nil {
			return err
		}
		if s := strStrip(v); s != "" {
			vals[s] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(vals) != 1 {
		return nil
	}
	var winner string
	for v := range vals {
		winner = v
	}
	if _, err := q.Exec(ctx,
		`UPDATE emby_items SET tmdb_id = $1 WHERE id = $2`,
		winner, primary.ID); err != nil {
		return err
	}
	primary.TMDBID = &winner
	stats.TMDBFilled++
	return nil
}
