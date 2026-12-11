package drivechanges

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"
)

// parentCache 是单盘单轮的 files.get 元数据缓存（对应模块级
// _parent_cache：只缓存成功结果，失败不缓存、下次重试；Python 在每
// 盘处理完 finally 清空，Go 侧每盘新建一个实例，效果相同）。
type parentCache struct {
	mu    sync.Mutex
	m     map[string]*fileMeta
	fetch func(ctx context.Context, fileID string) (*fileMeta, error)
}

func newParentCache(fetch func(ctx context.Context, fileID string) (*fileMeta, error)) *parentCache {
	return &parentCache{m: map[string]*fileMeta{}, fetch: fetch}
}

func (c *parentCache) meta(ctx context.Context, fileID string) (*fileMeta, error) {
	c.mu.Lock()
	v, ok := c.m[fileID]
	c.mu.Unlock()
	if ok {
		return v, nil
	}
	meta, err := c.fetch(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if meta != nil {
		c.mu.Lock()
		c.m[fileID] = meta
		c.mu.Unlock()
	}
	return meta, nil
}

// fileMetaFetcher 建 _file_meta 等价物：files.get 取 name/parents，
// 任何 API 异常回 nil（不缓存）；ctx 取消才回 error 中断本轮。
func (r *Runner) fileMetaFetcher(ctx context.Context, token string) func(context.Context, string) (*fileMeta, error) {
	return func(ctx context.Context, fileID string) (*fileMeta, error) {
		body, _, err := r.drive.APIGet(ctx, token, r.cfg.filesGetURL(fileID), map[string]string{
			"fields":            "id,name,parents,mimeType",
			"supportsAllDrives": "true",
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, nil
		}
		return parseFileMeta(body), nil
	}
}

// drivePathOf 复刻 drive_path_of：从变化自带 name/parents 出发，沿
// parents[0] 上溯祖先名拼全路径；任一祖先元数据取不到回 ok=false
// （该条跳过）；深度上限 32，遇 drive_id / "root" / 已见过的 id 停。
func drivePathOf(ctx context.Context, cache *parentCache, fileID, name string, parents []string, driveID string) (string, bool, error) {
	parts := []string{name}
	seen := map[string]bool{fileID: true}
	cur := parents
	for depth := 0; len(cur) > 0 && depth < 32; depth++ {
		pid := cur[0]
		if seen[pid] || pid == driveID || pid == "root" {
			break
		}
		seen[pid] = true
		meta, err := cache.meta(ctx, pid)
		if err != nil {
			return "", false, err
		}
		if meta == nil {
			return "", false, nil
		}
		parts = append(parts, meta.Name)
		cur = meta.Parents
	}
	rev := make([]string, 0, len(parts))
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "" {
			rev = append(rev, parts[i])
		}
	}
	return "/" + strings.Join(rev, "/"), true, nil
}

// mapChanges 复刻 map_changes_to_libraries：把本盘 changes 映射成
// {library_id: {库文件路径前缀}}。无候选库直接回空（不取凭据）；
// 拿不到凭据且 changes 非空回 error（调用方不推进 token）。
//
// 强化（§6）：非删除变化的 drive 路径解析并发执行（errgroup +
// SetLimit，共享 parentCache），Python 是串行；产出为集合，与串行
// 全等。
func (r *Runner) mapChanges(ctx context.Context, drives []driveauth.DriveRemote, driveID string, changes []change) (map[int64]map[string]struct{}, error) {
	affected := map[int64]map[string]struct{}{}
	prefixes := r.store.LibraryDrivePrefixes(ctx, drives)
	if len(prefixes) == 0 {
		return affected, nil
	}
	type candidate struct {
		libID int64
		sub   string
	}
	var candidates []candidate
	for _, p := range prefixes {
		if p.DriveID == driveID {
			candidates = append(candidates, candidate{p.LibraryID, p.Sub})
		}
	}
	if len(candidates) == 0 {
		return affected, nil
	}
	fsMap := r.store.LibraryFSPrefixes(ctx)
	token, err := r.drive.TokenForDrive(ctx, driveID, false)
	if err != nil {
		return nil, err
	}
	if token == "" && len(changes) > 0 {
		return nil, errors.New("Drive Changes: 拿不到 Drive 凭据，无法映射 changes")
	}
	cache := newParentCache(r.fileMetaFetcher(ctx, token))

	// 并发解析每条非删除变化的所在目录。
	changedDirs := make([]string, len(changes))
	resolvable := make([]bool, len(changes))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(r.cfg.parentConcurrency())
	for i, ch := range changes {
		i, ch := i, ch
		if ch.Removed || (ch.File != nil && ch.File.Trashed) || ch.File == nil {
			continue
		}
		isDir := ch.File.MimeType == FolderMimeType
		if !isDir && !IsVideoName(ch.File.Name) {
			continue
		}
		g.Go(func() error {
			dpath, ok, err := drivePathOf(gctx, cache, ch.FileID, ch.File.Name, ch.File.Parents, driveID)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			dir := dpath
			if !isDir {
				dir = parentDir(dpath)
				if dir == "" {
					dir = "/"
				}
			}
			changedDirs[i] = dir
			resolvable[i] = true
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	add := func(libID int64, prefix string) {
		set, ok := affected[libID]
		if !ok {
			set = map[string]struct{}{}
			affected[libID] = set
		}
		set[prefix] = struct{}{}
	}
	for i := range changes {
		if !resolvable[i] {
			continue
		}
		changedDir := changedDirs[i]
		for _, cand := range candidates {
			if changedDir == cand.sub || strings.HasPrefix(changedDir, strings.TrimRight(cand.sub, "/")+"/") {
				fsPrefix, ok := fsMap[LibSub{LibraryID: cand.libID, Sub: cand.sub}]
				if !ok || fsPrefix == "" {
					continue
				}
				rel := strings.Trim(changedDir[len(cand.sub):], "/")
				full := strings.TrimRight(fsPrefix, "/")
				if rel != "" {
					full += "/" + rel
				}
				add(cand.libID, full)
			}
		}
	}
	// 删除事件：按 fileId 查可见条目，命中条目的父目录计入 affected。
	removedIDs := removedFileIDs(changes)
	if len(removedIDs) > 0 {
		libIDs := make([]int64, 0, len(candidates))
		for _, cand := range candidates {
			libIDs = append(libIDs, cand.libID)
		}
		items, err := r.store.VisibleItems(ctx, removedIDs, libIDs)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if parent := parentDir(item.FilePath); parent != "" {
				add(item.LibraryID, parent)
			}
		}
	}
	return affected, nil
}

// parentDir 复刻 Python 的 s.rsplit("/", 1)[0]：无 "/" 回原串，
// "/a" 回 ""。
func parentDir(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return p
}

// softDeleteRemovedItems 复刻 soft_delete_removed_items：仅本盘映射
// 到的库内、可见条目中 movie/episode 行标 deleted_at。
func (r *Runner) softDeleteRemovedItems(ctx context.Context, drives []driveauth.DriveRemote, driveID string, changes []change) (int, error) {
	prefixes := r.store.LibraryDrivePrefixes(ctx, drives)
	var libIDs []int64
	seen := map[int64]bool{}
	for _, p := range prefixes {
		if p.DriveID == driveID && !seen[p.LibraryID] {
			seen[p.LibraryID] = true
			libIDs = append(libIDs, p.LibraryID)
		}
	}
	if len(libIDs) == 0 {
		return 0, nil
	}
	removedIDs := removedFileIDs(changes)
	if len(removedIDs) == 0 {
		return 0, nil
	}
	items, err := r.store.VisibleItems(ctx, removedIDs, libIDs)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for _, item := range items {
		if item.ItemType == "movie" || item.ItemType == "episode" {
			ids = append(ids, item.ID)
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	marked, err := r.store.MarkItemsDeleted(ctx, ids, r.now().UTC())
	if err != nil {
		return 0, err
	}
	if marked > 0 {
		r.log.Info("Drive Changes: 删除事件软删标记", "count", marked, "drive", driveID)
	}
	return marked, nil
}

// triggerScan 复刻 _trigger_scan：库不存在 / 前缀为空算无事可做回
// true；入队失败回 false（调用方不推进 page token，下轮重放）。
// 库存在性查询的 DB 错误以 error 上抛（Python 里该查询在 try 外、
// 异常穿透到映射段的统一收口，效果相同）。
func (r *Runner) triggerScan(ctx context.Context, libID int64, prefixes map[string]struct{}) (bool, error) {
	exists, err := r.store.LibraryExists(ctx, libID)
	if err != nil {
		return false, err
	}
	if !exists {
		return true, nil
	}
	if len(prefixes) == 0 {
		return true, nil
	}
	sorted := sortKeys(prefixes)
	r.log.Info("Drive Changes: 库定向扫描入队",
		"library_id", libID, "dirs", len(sorted))
	if r.enq == nil {
		r.log.Warn("Drive Changes: 入队失败（Redis 桥未配置）", "library_id", libID)
		return false, nil
	}
	created, err := r.enq.PushScanRequest(ctx, libID, "drive-changes", sorted)
	if err != nil {
		r.log.Warn("Drive Changes: 入队失败", "library_id", libID, "error", err)
		return false, nil
	}
	if created {
		r.counters.Inc("enqueued")
	} else {
		// dedup 命中：该库已有待扫请求在桥上，消费者会整库扫到这批
		// 变化（D-S1-2），按触发成功计。
		r.counters.Inc("enqueue_deduped")
	}
	return true, nil
}
