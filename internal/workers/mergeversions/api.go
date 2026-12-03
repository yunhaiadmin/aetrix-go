// api.go 是给 biz 管理面端点的导出包装（普查补迁 2026-12-03）：
// Python api/admin.py 的 versions 四端点直接调 merge_versions_worker
// 的 get_alternate_versions / unmerge_version / unmerge_all 与
// episode_versions.merge_episode_versions，Go 侧对应实现都在本包内
// 但原为工人内部口径，这里只做薄封装，不改工人语义。

package mergeversions

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// VersionRow 是 get_alternate_versions 返回一行的导出形态。
type VersionRow struct {
	ID           int64
	GUID         string
	Name         string
	FilePath     *string
	Height       int
	Size         int64
	MergedIntoID *int64
}

// AlternateVersions 对应 get_alternate_versions(db, primary_id,
// apply_display_switches=False)：主行（已软删回空）＋沿 merged_into_id
// 的 BFS 传递闭包（子行须未软删、深度上限 32、visited 防环），
// 结果按 id 排序由调用方处理（Python 返回 [primary] + BFS 序，
// 端点再按 id 排序输出）。
func AlternateVersions(ctx context.Context, pool *pgxpool.Pool, primaryID int64) ([]*VersionRow, error) {
	primary, err := loadItemByID(ctx, pool, primaryID)
	if err != nil {
		return nil, err
	}
	if primary == nil || primary.DeletedAt != nil {
		return []*VersionRow{}, nil
	}
	toRow := func(it *item) *VersionRow {
		height := 0
		if it.Height != nil {
			height = *it.Height
		}
		return &VersionRow{
			ID: it.ID, GUID: it.GUID, Name: strVal(it.Name),
			FilePath: it.FilePath, Height: height, Size: sizeOr0(it),
			MergedIntoID: it.MergedIntoID,
		}
	}
	out := []*VersionRow{toRow(primary)}
	seen := map[int64]bool{primaryID: true}
	frontier := []int64{primaryID}
	for depth := 0; len(frontier) > 0 && depth < 32; depth++ {
		next := []int64{}
		for _, fid := range frontier {
			rows, err := queryItems(ctx, pool, `
				SELECT `+itemCols+` FROM emby_items
				 WHERE merged_into_id = $1 AND deleted_at IS NULL
				 ORDER BY id`, fid)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				if seen[row.ID] {
					continue
				}
				seen[row.ID] = true
				out = append(out, toRow(row))
				next = append(next, row.ID)
			}
		}
		frontier = next
	}
	return out, nil
}

// UnmergeVersion 对应 unmerge_version：条目（未软删）存在且
// merged_into_id 非空时解除合并（含 restore 复位），返回是否解除。
// 写在调用方事务语义外时以 pool 直接执行（端点侧随后同请求内提交
// 审计与版本 bump，Python 为同一会话顺序提交，此处多语句非原子
// 与 Python 的单会话提交差异仅在故障窗口可见）。
func UnmergeVersion(ctx context.Context, pool *pgxpool.Pool, itemID int64) (bool, error) {
	it, err := loadItemByID(ctx, pool, itemID)
	if err != nil {
		return false, err
	}
	if it == nil || it.DeletedAt != nil || it.MergedIntoID == nil {
		return false, nil
	}
	if err := clearMergedRestore(ctx, pool, it); err != nil {
		return false, err
	}
	return true, nil
}

// UnmergeAll 对应 unmerge_all：解除 merged_into_id == primary_id 的
// 全部未软删分身，返回解除数量。
func UnmergeAll(ctx context.Context, pool *pgxpool.Pool, primaryID int64) (int, error) {
	rows, err := queryItems(ctx, pool, `
		SELECT `+itemCols+` FROM emby_items
		 WHERE merged_into_id = $1 AND deleted_at IS NULL
		 ORDER BY id`, primaryID)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, it := range rows {
		if err := clearMergedRestore(ctx, pool, it); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// EpisodeStats 是 merge_episode_versions 返回统计的导出形态。
type EpisodeStats struct {
	Groups           int
	Merged           int
	Promoted         int
	UnmergedOrphans  int
	RepointedOrphans int
	SkippedNoTMDB    int
}

// EpisodeVersionsEnabled 对应 EPISODE_VERSIONS_ENABLED 开关口径。
func EpisodeVersionsEnabled(getenv func(string) string) bool {
	r := New(nil, nil, nil, Config{Getenv: getenv}, nil)
	return r.episodeVersionsEnabled()
}

// MergeEpisodeVersionsOnce 对应 merge_episode_versions(db, library_id)：
// libraryID 为 nil 时合并全部库。开关关闭时返回全零统计（端点侧
// 先用 EpisodeVersionsEnabled 拦截 400，此为兜底）。
func MergeEpisodeVersionsOnce(ctx context.Context, pool *pgxpool.Pool,
	getenv func(string) string, libraryID *int64) (*EpisodeStats, error) {
	r := New(pool, nil, nil, Config{Getenv: getenv}, nil)
	var libID int64
	if libraryID != nil {
		libID = *libraryID
	}
	st, err := r.mergeEpisodeVersions(ctx, pool, libID)
	if err != nil {
		return nil, err
	}
	return &EpisodeStats{
		Groups: st.Groups, Merged: st.Merged, Promoted: st.Promoted,
		UnmergedOrphans:  st.UnmergedOrphans,
		RepointedOrphans: st.RepointedOrphans,
		SkippedNoTMDB:    st.SkippedNoTMDB,
	}, nil
}
