package scan

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// 本文件复刻 soft_delete.py 的合并链孤儿守卫与 dedup.pick_primary：
//   - MergeDepth（_merge_depth）
//   - VisibleMergeTarget（_visible_merge_target）
//   - FindAlternateFamilyRoot（_find_alternate_family_root）
//   - PickPrimary（dedup.pick_primary，含 identity_gate 三期口径）
//   - RehomeMergedChildren（rehome_merged_children）
//   - settle / restore（merge_enrich_sync 的两个行级结算）

const mergeChainDepth = 8

// LoadItemVisible 查可见行（deleted_at IS NULL），对应 ORM 全局软删过滤。
func (s *Store) LoadItemVisible(ctx context.Context, q pgxQuerier, id int64) (*Item, error) {
	row := q.QueryRow(ctx, `SELECT `+itemSelectCols()+` FROM emby_items WHERE id=$1 AND deleted_at IS NULL`, id)
	it, err := scanOneItem(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// MergeDepth 对应 _merge_depth：沿 merged_into 链（可见行）的深度。
func (s *Store) MergeDepth(ctx context.Context, q pgxQuerier, item *Item) (int, error) {
	depth := 0
	seen := map[int64]bool{item.ID: true}
	nxt := item.MergedIntoID
	for i := 0; i < mergeChainDepth; i++ {
		if nxt == nil || seen[*nxt] {
			break
		}
		seen[*nxt] = true
		depth++
		parent, err := s.LoadItemVisible(ctx, q, *nxt)
		if err != nil {
			return 0, err
		}
		if parent == nil {
			break
		}
		nxt = parent.MergedIntoID
	}
	return depth, nil
}

// VisibleMergeTarget 对应 _visible_merge_target：链上最后一个可见祖先。
func (s *Store) VisibleMergeTarget(ctx context.Context, q pgxQuerier, item *Item, skip map[int64]bool) (*Item, error) {
	if item.MergedIntoID == nil {
		return nil, nil
	}
	seen := map[int64]bool{item.ID: true}
	var top *Item
	nxt := item.MergedIntoID
	for i := 0; i < mergeChainDepth; i++ {
		if nxt == nil || seen[*nxt] || skip[*nxt] {
			break
		}
		seen[*nxt] = true
		parent, err := s.LoadItemVisible(ctx, q, *nxt)
		if err != nil {
			return nil, err
		}
		if parent == nil {
			break
		}
		top = parent
		nxt = parent.MergedIntoID
	}
	return top, nil
}

var externalIDKeys = []string{"tmdb", "imdb", "douban", "bangumi", "anilist", "tvmaze", "tvdb"}

// IsBoundRow 对应 identity_gate.is_bound_row。
func IsBoundRow(it *Item) bool {
	if strings.TrimSpace(strp(it.TmdbID)) != "" || strings.TrimSpace(strp(it.ImdbID)) != "" {
		return true
	}
	if it.ExternalIDs == nil || strings.TrimSpace(*it.ExternalIDs) == "" {
		return false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(*it.ExternalIDs), &m); err != nil {
		return false
	}
	for _, k := range externalIDKeys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if strings.TrimSpace(t) != "" {
				return true
			}
		case float64:
			if t != 0 {
				return true
			}
		case bool:
			if t {
				return true
			}
		}
	}
	return false
}

func phase3Enabled() bool {
	gate, _ := strconv.Atoi(os.Getenv("IDENTITY_SHELF_GATE"))
	if os.Getenv("IDENTITY_SHELF_GATE") == "" {
		gate = 1
	}
	p3, _ := strconv.Atoi(os.Getenv("IDENTITY_SHELF_PHASE3_ENABLED"))
	if os.Getenv("IDENTITY_SHELF_PHASE3_ENABLED") == "" {
		p3 = 1
	}
	return gate > 0 && p3 > 0
}

// primaryScore 对应 dedup._primary_score（越小越优先）。
func primaryScore(it *Item) [5]int {
	hasPoster := strp(it.PosterPath) != "" || strp(it.PrimaryImageURL) != ""
	hasTmdb := strings.TrimSpace(strp(it.TmdbID)) != ""
	hasOverview := strings.TrimSpace(strp(it.Overview)) != ""
	b2i := func(b bool) int {
		if b {
			return 0
		}
		return 1
	}
	return [5]int{
		b2i(strp(it.FilePath) != ""),
		b2i(hasPoster),
		b2i(hasTmdb),
		b2i(hasOverview),
		int(it.ID),
	}
}

// PickPrimary 对应 dedup.pick_primary（三期开时先限已绑定成员）。
func PickPrimary(group []*Item) *Item {
	if len(group) == 0 {
		return nil
	}
	if len(group) > 1 && phase3Enabled() {
		var bound []*Item
		for _, g := range group {
			if IsBoundRow(g) {
				bound = append(bound, g)
			}
		}
		if len(bound) > 0 {
			group = bound
		}
	}
	best := group[0]
	bestScore := primaryScore(best)
	for _, g := range group[1:] {
		sc := primaryScore(g)
		less := false
		for i := 0; i < 5; i++ {
			if sc[i] != bestScore[i] {
				less = sc[i] < bestScore[i]
				break
			}
		}
		if less {
			best, bestScore = g, sc
		}
	}
	return best
}

// FindAlternateFamilyRoot 对应 _find_alternate_family_root。
func (s *Store) FindAlternateFamilyRoot(ctx context.Context, q pgxQuerier, item *Item, skip map[int64]bool) (*Item, error) {
	rows, err := q.Query(ctx, `SELECT `+itemSelectCols()+` FROM emby_items
		WHERE item_type=$1 AND library_id=$2 AND merged_into_id IS NULL AND id <> $3 AND deleted_at IS NULL`,
		item.ItemType, item.LibraryID, item.ID)
	if err != nil {
		return nil, err
	}
	cands, err := scanItemRows(ctx, rows)
	if err != nil {
		return nil, err
	}
	norm := tmdb.NormalizeNameDedup(item.Name)
	tmdbID := strings.TrimSpace(strp(item.TmdbID))
	var matched []*Item
	for _, c := range cands {
		if skip[c.ID] {
			continue
		}
		ct := strings.TrimSpace(strp(c.TmdbID))
		if (tmdbID != "" && ct == tmdbID) || (norm != "" && tmdb.NormalizeNameDedup(c.Name) == norm) {
			matched = append(matched, c)
		}
	}
	return PickPrimary(matched), nil
}

// settleMergedRow 对应 merge_enrich_sync.settle_merged_row。
func (s *Store) settleMergedRow(ctx context.Context, q pgxQuerier, child *Item) error {
	es := strp(child.EnrichStatus)
	if es == "pending" || es == "enriching" {
		child.EnrichStatus = strPtrKeep("done")
		_, err := q.Exec(ctx, `UPDATE emby_items SET enrich_status='done' WHERE id=$1`, child.ID)
		return err
	}
	return nil
}

func hasOwnMetadata(it *Item) bool {
	if it.LastScrapedAt != nil {
		return true
	}
	if strp(it.PosterPath) != "" || strp(it.PrimaryImageURL) != "" {
		return true
	}
	if strp(it.Overview) != "" {
		return true
	}
	src := strp(it.MetadataSource)
	return src != "" && src != "none"
}

// restoreUnmergedRow 对应 merge_enrich_sync.restore_unmerged_row。
func (s *Store) restoreUnmergedRow(ctx context.Context, q pgxQuerier, row *Item) error {
	if strp(row.EnrichStatus) != "done" {
		return nil
	}
	if boolVal(row.MetadataLocked) || boolVal(row.ManualUnbound) {
		return nil
	}
	if hasOwnMetadata(row) {
		return nil
	}
	row.EnrichStatus = strPtrKeep("pending")
	row.EnrichAttempts = intPtrV(0)
	row.EnrichNextRetryAt = nil
	_, err := q.Exec(ctx, `UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
		enrich_next_retry_at=NULL WHERE id=$1`, row.ID)
	return err
}

// RehomeMergedChildren 对应 rehome_merged_children：把指向 item 的分身
// 改指到其它可见行；失败返回 error（调用方 fail-closed 跳过本行）。
func (s *Store) RehomeMergedChildren(ctx context.Context, q pgxQuerier, item *Item, skip map[int64]bool) error {
	rows, err := q.Query(ctx, `SELECT `+itemSelectCols()+` FROM emby_items WHERE merged_into_id=$1`, item.ID)
	if err != nil {
		return err
	}
	children, err := scanItemRows(ctx, rows)
	if err != nil {
		return err
	}
	if len(children) == 0 {
		return nil
	}
	top, err := s.VisibleMergeTarget(ctx, q, item, skip)
	if err != nil {
		return err
	}
	var target *Item
	if top != nil {
		target = top
	} else if item.ItemType == "movie" || item.ItemType == "series" {
		alt, err := s.FindAlternateFamilyRoot(ctx, q, item, skip)
		if err != nil {
			return err
		}
		target = alt
	}
	repoint := func(child *Item, targetID int64) error {
		child.MergedIntoID = int64PtrV(targetID)
		if _, err := q.Exec(ctx, `UPDATE emby_items SET merged_into_id=$2 WHERE id=$1`, child.ID, targetID); err != nil {
			return err
		}
		return s.settleMergedRow(ctx, q, child)
	}
	if target != nil {
		for _, child := range children {
			if err := repoint(child, target.ID); err != nil {
				return err
			}
		}
		return nil
	}
	// 兜底：提升最合适的分身
	var candidates []*Item
	for _, c := range children {
		if !skip[c.ID] && c.DeletedAt == nil {
			candidates = append(candidates, c)
		}
	}
	if len(candidates) == 0 {
		for _, c := range children {
			if !skip[c.ID] {
				candidates = append(candidates, c)
			}
		}
	}
	if len(candidates) == 0 {
		candidates = children
	}
	best := PickPrimary(candidates)
	if best == nil {
		return nil
	}
	best.MergedIntoID = nil
	if _, err := q.Exec(ctx, `UPDATE emby_items SET merged_into_id=NULL WHERE id=$1`, best.ID); err != nil {
		return err
	}
	if err := s.restoreUnmergedRow(ctx, q, best); err != nil {
		return err
	}
	for _, child := range children {
		if child.ID == best.ID {
			continue
		}
		if err := repoint(child, best.ID); err != nil {
			return err
		}
	}
	return nil
}

// sortByDepth 对 guarded 行按合并深度升序（浅层先行）。
func (s *Store) sortByDepth(ctx context.Context, q pgxQuerier, items []*Item) error {
	depths := map[int64]int{}
	for _, it := range items {
		d, err := s.MergeDepth(ctx, q, it)
		if err != nil {
			return err
		}
		depths[it.ID] = d
	}
	sort.SliceStable(items, func(i, j int) bool { return depths[items[i].ID] < depths[items[j].ID] })
	return nil
}
