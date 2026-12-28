package scan

// removal.go —— 缺失清理（scanner.py 的 _remove_missing_items /
// _no_removals_possible / _removal_budget / _credibility_guarded_dirs /
// _purge_items 移植）。
//
// 口径：先快速路径判定，再删除预算守卫（预计删除数超阈值整轮跳过），
// 再可信度守卫（某目录大比例消失视为来源不可用、该目录不清理），
// 游标分批：upstream 托管行全跳过、见到的清 missing_count、缺失先
// 宽限（missing_count+1 < 宽限轮数）后判删；season/series 无子行才删。
// 软删开 → mark_soft_deleted（带孤儿守卫）+ purge_expired；关 → 硬删。

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
)

// CleanupResult 是一轮清理的结果（_CLEANUP_LAST 的等价物）。
type CleanupResult struct {
	FastPath         bool
	Walked           int64
	Removed          int64
	Graced           int64
	Skipped          string // 非空 = 删除保护拦下本轮清理的原因
	CredibilityGuard bool
	ElapsedMs        int64
}

// removalBudget _removal_budget。
func removalBudget(ctx context.Context, st *Store, pool *pgxpool.Pool, libID int64, seenCount int) (bool, string, int64, error) {
	total, _, err := st.RemovalCounts(ctx, pool, libID)
	if err != nil {
		return false, "", 0, err
	}
	if total <= 0 {
		return true, "", 0, nil
	}
	if seenCount < removalMinSeen {
		return false, "本轮一个文件都没看到，但库里有文件类条目——判定来源整体不可用，本轮禁止清理", total, nil
	}
	limit := int64(removalMaxAbsolute())
	if byRatio := int64(float64(total) * removalMaxRatio()); byRatio > limit {
		limit = byRatio
	}
	if total-int64(seenCount) >= limit {
		return false, "本轮看到的文件数与库内条数差距超过删除阈值——判定来源整体不可用，本轮禁止清理", total, nil
	}
	return true, "", total, nil
}

const removalMinSeen = 1

func removalMaxAbsolute() int {
	return envx.Int(os.Getenv("SCAN_REMOVAL_MAX_ABSOLUTE"), 20, 1, 1000000)
}

func removalMaxRatio() float64 {
	return envx.Float(os.Getenv("SCAN_REMOVAL_MAX_RATIO"), 0.5)
}

func credibilityGuardEnabled() bool {
	return envx.Int(os.Getenv("SCAN_CREDIBILITY_GUARD_ENABLED"), 1, 0, 1) == 1
}

func credibilityMaxRatio() float64 {
	return envx.Float(os.Getenv("SCAN_CREDIBILITY_MAX_RATIO"), 0.5)
}

func credibilityMinDirEntries() int64 {
	return int64(envx.Int(os.Getenv("SCAN_CREDIBILITY_MIN_DIR_ENTRIES"), 10, 1, 1000000))
}

// existsChecker 是 RemoveMissingItems 一轮内的 media_exists
// 判定器：与 MediaExists 同口径（本机 stat 逐个查、挂载列父
// 目录对名、拿不准回 true），但远程目录列举按（挂载, 目录）
// 在本轮内只打一次——旧实现对每条未见行都新打一次 ListDir，
// 清理段上万条未见行 × 秒级列举＝数十小时无界磨（2026-12-02
// run 1604 卡死主因之一）。同轮同目录只列一次：成功按成员名
// 答；失败按「拿不准回 true」答该目录全部行且不再重试（与
// 逐次调用在目录持续不可达时答案全等；目录中途恢复的差异属
// media_exists 本有的竞态口径）。守卫语义（预算/宽限/比例）
// 不经本类型，一律原样。
type existsChecker struct {
	providers map[int64]Provider
	dirs      map[string]map[string]bool // key: mountID\x00dir → 成员名集合；值为 nil = 列举失败（保守 true）
}

func newExistsChecker(providers map[int64]Provider) *existsChecker {
	return &existsChecker{providers: providers, dirs: map[string]map[string]bool{}}
}

// exists 与 MediaExists 同口径的存在判定（目录列举走本轮缓存）。
func (c *existsChecker) exists(ctx context.Context, storedPath string) bool {
	if storedPath == "" {
		return false
	}
	mid, rel, ok := ParseMountPath(storedPath)
	if !ok {
		// 非挂载路径（byos:// 与本机路径）与 MediaExists 同路。
		return MediaExists(ctx, storedPath, c.providers)
	}
	prov := c.providers[mid]
	if prov == nil {
		return true
	}
	if lp, isLocal := prov.(*LocalProvider); isLocal {
		_, err := os.Stat(filepath.Join(lp.Root, filepath.FromSlash(strings.TrimPrefix(rel, "/"))))
		return err == nil
	}
	trimmed := strings.Trim(rel, "/")
	dir := path.Dir(trimmed)
	if dir == "." {
		dir = ""
	}
	key := fmt.Sprintf("%d\x00%s", mid, dir)
	names, seen := c.dirs[key]
	if !seen {
		entries, err := prov.ListDir(ctx, dir)
		if err != nil {
			c.dirs[key] = nil
			return true
		}
		names = make(map[string]bool, len(entries))
		for _, e := range entries {
			names[e.Name] = true
		}
		c.dirs[key] = names
	}
	if names == nil {
		return true
	}
	return names[path.Base(trimmed)]
}

// credibilityGuardedDirs _credibility_guarded_dirs：统计每个目录的
// 总条目与未见条目，消失比例过高的目录整目录守卫。
// existsCache 回填 media_exists 结果供主循环复用。
// onProgress 可空：每批行处理完报一次查行数（看门狗产出心跳）。
func credibilityGuardedDirs(ctx context.Context, st *Store, pool *pgxpool.Pool, lib *Library, seen map[string]bool, chk *existsChecker, onProgress func(int64)) (map[string]bool, map[string]bool, error) {
	guarded := map[string]bool{}
	existsCache := map[string]bool{}
	totals := map[string]int64{}
	gones := map[string]int64{}
	var afterID int64
	for {
		rows, err := st.WalkRemovalRows(ctx, pool, lib.ID, afterID, 5000)
		if err != nil {
			return nil, nil, err
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			afterID = r.ID
			if r.ItemType != "movie" && r.ItemType != "episode" {
				continue
			}
			fp := strOr(r.FilePath)
			dir := path.Dir(fp)
			if dir == "" || dir == "." {
				continue
			}
			totals[dir]++
			if !seen[r.GUID] {
				exists := chk.exists(ctx, fp)
				existsCache[fp] = exists
				if !exists {
					gones[dir]++
				}
			}
		}
		if onProgress != nil {
			onProgress(int64(len(rows)))
		}
		if len(rows) < 5000 {
			break
		}
	}
	minEntries := credibilityMinDirEntries()
	maxRatio := credibilityMaxRatio()
	for dir, total := range totals {
		if total >= minEntries && float64(gones[dir])/float64(total) > maxRatio {
			guarded[dir] = true
		}
	}
	return guarded, existsCache, nil
}

// RemoveMissingItems _remove_missing_items 的移植。
// onProgress 可空：每批行处理完报一次查行数（看门狗产出心跳）。
func RemoveMissingItems(ctx context.Context, st *Store, pool *pgxpool.Pool, lib *Library, snap *Snapshot, seen map[string]bool, cfg Config, onProgress func(int64)) (*CleanupResult, error) {
	start := time.Now()
	res := &CleanupResult{}
	defer func() { res.ElapsedMs = time.Since(start).Milliseconds() }()
	// 快速路径（_no_removals_possible）。
	fileBacked, pendingGrace, parents, err := st.FastPathCounts(ctx, pool, lib.ID)
	if err != nil {
		return res, err
	}
	fast := false
	if fileBacked == int64(len(seen)) && pendingGrace == 0 {
		if fileBacked == 0 {
			fast = true
		} else if parents == 0 {
			fast = true
		} else {
			seriesRefs, seasonRefs, err := st.DistinctRefs(ctx, pool, lib.ID)
			if err == nil && parents == seriesRefs+seasonRefs {
				fast = true
			}
		}
	}
	if fast {
		res.FastPath = true
		return res, nil
	}
	// 删除预算守卫。
	ok, why, _, err := removalBudget(ctx, st, pool, lib.ID, len(seen))
	if err != nil {
		return res, err
	}
	if !ok {
		res.Skipped = why
		return res, nil
	}
	// 提供者表（media_exists 用）。
	mounts, _ := st.LoadAllMounts(ctx, pool)
	providers := map[int64]Provider{}
	for id, m := range mounts {
		if prov, err := buildProvider(m); err == nil {
			providers[id] = prov
		}
	}
	chk := newExistsChecker(providers)
	// 可信度守卫。
	var guardedDirs map[string]bool
	var existsCache map[string]bool
	if credibilityGuardEnabled() {
		guardedDirs, existsCache, err = credibilityGuardedDirs(ctx, st, pool, lib, seen, chk, onProgress)
		if err != nil {
			return res, err
		}
		if len(guardedDirs) > 0 {
			res.CredibilityGuard = true
		}
	}
	grace := cfg.MissingGrace
	batch := cfg.CleanupBatch
	var afterID int64
	for {
		rows, err := st.WalkRemovalRows(ctx, pool, lib.ID, afterID, batch)
		if err != nil {
			return res, err
		}
		if len(rows) == 0 {
			break
		}
		var resetIDs, graceIDs, doomed []int64
		for _, r := range rows {
			afterID = r.ID
			res.Walked++
			if r.UpstreamSourceID != nil {
				continue
			}
			if seen[r.GUID] {
				if r.MissingCount > 0 {
					resetIDs = append(resetIDs, r.ID)
				}
				continue
			}
			switch r.ItemType {
			case "movie", "episode":
				fp := strOr(r.FilePath)
				if guardedDirs != nil && fp != "" {
					if dir := path.Dir(fp); guardedDirs[dir] {
						continue
					}
				}
				alive := false
				if fp != "" {
					if v, ok := existsCache[fp]; ok {
						alive = v
					} else {
						alive = chk.exists(ctx, fp)
					}
				}
				if alive {
					if r.MissingCount > 0 {
						resetIDs = append(resetIDs, r.ID)
					}
					continue
				}
				if r.MissingCount+1 >= grace {
					doomed = append(doomed, r.ID)
				} else {
					graceIDs = append(graceIDs, r.ID)
				}
			case "season":
				has, err := st.HasChildrenByParent(ctx, pool, r.ID)
				if err == nil && !has {
					doomed = append(doomed, r.ID)
				}
			case "series":
				has, err := st.HasChildrenBySeries(ctx, pool, r.ID)
				if err == nil && !has {
					doomed = append(doomed, r.ID)
				}
			}
		}
		changed := false
		if len(resetIDs) > 0 {
			if err := st.ApplyMissingResets(ctx, pool, resetIDs); err != nil {
				return res, err
			}
			changed = true
		}
		if len(graceIDs) > 0 {
			if err := st.ApplyMissingGrace(ctx, pool, graceIDs); err != nil {
				return res, err
			}
			res.Graced += int64(len(graceIDs))
			changed = true
		}
		if len(doomed) > 0 {
			if cfg.SoftDelete {
				n, err := st.MarkSoftDeleted(ctx, pool, doomed)
				if err != nil {
					return res, err
				}
				res.Removed += int64(n)
			} else {
				if err := PurgeItemsWithMediainfo(ctx, st, pool, doomed); err != nil {
					return res, err
				}
				res.Removed += int64(len(doomed))
			}
			changed = true
		}
		_ = changed
		if onProgress != nil {
			onProgress(int64(len(rows)))
		}
		if len(rows) < batch {
			break
		}
	}
	// 软删模式收尾：过期回收（purge_expired）。
	if cfg.SoftDelete && cfg.SoftDeleteDays > 0 {
		ids, err := st.PurgeExpiredIDs(ctx, pool, lib.ID, cfg.SoftDeleteDays, 5000)
		if err == nil && len(ids) > 0 {
			if err := PurgeItemsWithMediainfo(ctx, st, pool, ids); err != nil {
				slog.Default().Warn("purge expired items failed", "count", len(ids), "error", err)
			}
		}
	}
	_ = snap
	_ = strings.TrimSpace
	return res, nil
}

// PurgeItemsWithMediainfo _purge_items：先解 merged 指向（store 内）、
// 删 mediainfo JSON、删子表与本体（store.PurgeItems 承接后两步）。
func PurgeItemsWithMediainfo(ctx context.Context, st *Store, pool *pgxpool.Pool, ids []int64) error {
	// mediainfo JSON 删除（mediainfo_persist.delete_json）：按 guid 命名，
	// 失败吞掉不阻断（Python 口径）。
	items, err := st.LoadItemsByIDs(ctx, pool, ids)
	if err == nil {
		for _, it := range items {
			DeleteMediainfoJSON(it.GUID)
		}
	}
	return st.PurgeItems(ctx, pool, ids)
}

// IsTransferDirRel _is_transfer_dir_rel：rel 首段 == 转存目录名
// （TRANSFER_VARIANT_DIR，默认 aetrix-transfer）。
func IsTransferDirRel(rel string) bool {
	name := strings.Trim(strings.TrimSpace(os.Getenv("TRANSFER_VARIANT_DIR")), "/")
	if name == "" {
		name = "aetrix-transfer"
	}
	rel = strings.TrimPrefix(rel, "/")
	first := strings.SplitN(rel, "/", 2)[0]
	return first == name
}

// DeleteMediainfoJSON mediainfo_persist.delete_json：删条目 mediainfo
// 落盘 JSON（<MEDIAINFO_JSON_DIR>/<guid 前两位分片>/<guid>-mediainfo.json，
// guid 只留字母数字）；失败静默（Python 口径）。
func DeleteMediainfoJSON(guid string) {
	guid = strings.TrimSpace(guid)
	if guid == "" {
		return
	}
	var safe []rune
	for _, r := range guid {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			safe = append(safe, r)
		}
	}
	name := string(safe)
	if name == "" {
		name = "noguid"
	}
	shard := "00"
	if len(name) >= 2 {
		shard = name[:2]
	}
	dir := os.Getenv("MEDIAINFO_JSON_DIR")
	if dir == "" {
		dir = "/data/mediainfo"
	}
	_ = os.Remove(filepath.Join(dir, shard, name+"-mediainfo.json"))
}
