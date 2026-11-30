package janitor

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// isCachedPath 复刻 image_store.is_cached_path：非 http 开头且
// 规范化后落在图床目录内。
func isCachedPath(p, imageDir string) bool {
	if p == "" || strings.HasPrefix(p, "http") {
		return false
	}
	root, err := filepath.Abs(imageDir)
	if err != nil {
		return false
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	return strings.HasPrefix(abs, root+string(os.PathSeparator))
}

var imageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true,
}

// urlDigestExt 复刻 image_store._url_digest_ext：sha1(url) 前 24
// 位＋URL 后缀（不在图片后缀集内回落 .jpg）。返回值拼起来即
// local_path 的 basename（原图名与 .webp 兄弟名）。
func urlDigestExt(url string) (digest, ext string) {
	sum := sha1.Sum([]byte(url))
	digest = hex.EncodeToString(sum[:])[:24]
	u := strings.SplitN(url, "?", 2)[0]
	ext = strings.ToLower(path.Ext(u))
	if !imageExts[ext] {
		ext = ".jpg"
	}
	return digest, ext
}

// pruneSubtitleCache 复刻 maintenance.prune_subtitle_cache：递归
// 扫缓存区，先按天数删过期，再按数量上限删最旧（(mtime, path)
// 升序）。目录不存在返回 0。
func pruneSubtitleCache(dir string, maxFiles int, maxDays float64, now time.Time) int {
	if dir == "" {
		return 0
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return 0
	}
	cutoff := float64(now.UnixNano())/1e9 - maxDays*86400
	type ent struct {
		mtime float64
		path  string
	}
	var entries []ent
	removed := 0
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		mtime := float64(info.ModTime().UnixNano()) / 1e9
		if mtime < cutoff {
			if os.Remove(p) == nil {
				removed++
			}
			return nil
		}
		entries = append(entries, ent{mtime: mtime, path: p})
		return nil
	})
	if len(entries) > maxFiles {
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].mtime != entries[j].mtime {
				return entries[i].mtime < entries[j].mtime
			}
			return entries[i].path < entries[j].path
		})
		for _, e := range entries[:len(entries)-maxFiles] {
			if os.Remove(e.path) == nil {
				removed++
			}
		}
	}
	return removed
}

// pruneTmdbCache 复刻 tmdb_cache.prune(force=True)：非 .json 的
// 残留临时文件超 1 小时删（不计数）；.json 超 maxTTL 删（计
// expired）；其余按总量超 cap 时淘汰最旧到 cap 的 80%（计
// evicted）。未启用/目录不存在返回 0,0。
func pruneTmdbCache(dir string, enabled bool, capBytes int64, maxTTLSeconds int, now time.Time) (expired, evicted int) {
	if !enabled || dir == "" {
		return 0, 0
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return 0, 0
	}
	nowF := float64(now.UnixNano()) / 1e9
	type keptF struct {
		path  string
		size  int64
		mtime float64
	}
	var kept []keptF
	var total int64
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		mtime := float64(info.ModTime().UnixNano()) / 1e9
		age := nowF - mtime
		if !strings.HasSuffix(d.Name(), ".json") {
			if age > 3600 {
				_ = os.Remove(p)
			}
			return nil
		}
		if age > float64(maxTTLSeconds) {
			if os.Remove(p) == nil {
				expired++
			}
			return nil
		}
		kept = append(kept, keptF{path: p, size: info.Size(), mtime: mtime})
		total += info.Size()
		return nil
	})
	if capBytes > 0 && total > capBytes {
		target := int64(float64(capBytes) * 0.8)
		sort.SliceStable(kept, func(i, j int) bool { return kept[i].mtime < kept[j].mtime })
		for _, f := range kept {
			if total <= target {
				break
			}
			if os.Remove(f.path) != nil {
				continue
			}
			total -= f.size
			evicted++
		}
	}
	return expired, evicted
}

var (
	thumbNameRe = regexp.MustCompile(`^[0-9a-f]{8,}(_[wh][0-9]+)+$`)
	shardDirRe  = regexp.MustCompile(`^[0-9a-f]{2}$`)
)

// thumbDigest 复刻 image_store._thumb_digest：文件名首个点之前
// 的部分命中缩略图命名式时返回原图 digest，否则空。
func thumbDigest(name string) string {
	idx := strings.Index(name, ".")
	if idx < 0 {
		return ""
	}
	base := name[:idx]
	if !thumbNameRe.MatchString(base) {
		return ""
	}
	return strings.SplitN(base, "_", 2)[0]
}

// stripExtLast 复刻 Python name.rsplit(".", 1)[0]。
func stripExtLast(name string) string {
	idx := strings.LastIndex(name, ".")
	if idx < 0 {
		return name
	}
	return name[:idx]
}

type imgFile struct {
	name  string
	path  string
	size  int64
	mtime time.Time
}

// iterCacheFiles 复刻 image_store._iter_cache_files：根目录文件
// ＋2 位十六进制分片子目录内文件（一层），其余子目录不进。
func iterCacheFiles(root string) []imgFile {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []imgFile
	for _, e := range entries {
		if e.Type().IsRegular() {
			out = append(out, imgFile{name: e.Name(), path: filepath.Join(root, e.Name())})
			continue
		}
		if e.IsDir() && shardDirRe.MatchString(e.Name()) {
			subs, err := os.ReadDir(filepath.Join(root, e.Name()))
			if err != nil {
				continue
			}
			for _, s := range subs {
				if s.Type().IsRegular() {
					out = append(out, imgFile{name: s.Name(), path: filepath.Join(root, e.Name(), s.Name())})
				}
			}
		}
	}
	return out
}

// referencedState 取（或按需重建/增量合并）引用集快照，口径同
// image_store._referenced_state（C-05）：TTL 内只增量合并水位
// 之后的新行（built_at 保持快照原时刻，它是 prune 的删除安全
// 界）；TTL 到期或 ttl<=0 全量重建。
func (r *Runner) referencedState(ctx context.Context) (map[string]bool, time.Time, error) {
	r.refMu.Lock()
	defer r.refMu.Unlock()
	now := time.Now()
	ttl := time.Duration(r.cfg.ImageRefTTLSeconds) * time.Second
	if st := r.refState; st != nil && ttl > 0 && now.Sub(st.builtAt) < ttl {
		itemCap, peopleCap, err := r.store.MaxIDs(ctx)
		if err != nil {
			return nil, time.Time{}, err
		}
		if err := r.store.MergeReferenced(ctx, st.itemWM, itemCap,
			st.peopleWM, peopleCap, st.names); err != nil {
			return nil, time.Time{}, err
		}
		st.itemWM, st.peopleWM = itemCap, peopleCap
		return st.names, st.builtAt, nil
	}
	itemCap, peopleCap, err := r.store.MaxIDs(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	names := map[string]bool{}
	if err := r.store.ScanReferenced(ctx, itemCap, peopleCap, names); err != nil {
		return nil, time.Time{}, err
	}
	r.refState = &refState{builtAt: now, names: names, itemWM: itemCap, peopleWM: peopleCap}
	return names, now, nil
}

// pruneImages 复刻 image_store.prune：引用中的原图一张不删；
// 孤儿（未引用原图/孤儿缩略图）按快照安全界＋保护期清理；总量
// 超上限时两遍淘汰（先未保护者、再可再生缩略图）。返回
// (removed, freedBytes)。thumb_mem_drop 是 Python 进程内缓存
// 维护，Go 工人无此缓存，不适用（规格偏差 D-4）。
func (r *Runner) pruneImages(ctx context.Context) (int, int64, error) {
	if !r.cfg.LocalizeImages {
		return 0, 0, nil
	}
	root := r.cfg.ImageDir
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return 0, 0, nil
	}
	referenced, refBuiltAt, err := r.referencedState(ctx)
	if err != nil {
		return 0, 0, err
	}
	cacheFiles := iterCacheFiles(root)
	pathOf := map[string]string{}
	for _, f := range cacheFiles {
		pathOf[f.name] = f.path
	}
	referencedDigests := map[string]bool{}
	for name := range referenced {
		referencedDigests[stripExtLast(name)] = true
	}
	thumbsOf := map[string][]string{}
	for _, f := range cacheFiles {
		if d := thumbDigest(f.name); d != "" {
			thumbsOf[d] = append(thumbsOf[d], f.name)
		}
	}
	grace := time.Duration(r.cfg.ImageGraceSeconds) * time.Second
	now := time.Now()
	protected := map[string]bool{}
	for name := range referenced {
		protected[name] = true
	}
	cfgTags := make([]string, 0, len(r.cfg.ThumbWidths))
	for _, w := range r.cfg.ThumbWidths {
		cfgTags = append(cfgTags, "_w"+strconv.Itoa(w))
	}
	removed := 0
	var freed int64
	removeCascade := func(name string) {
		digest := stripExtLast(name)
		candidates := []string{name}
		for _, n := range thumbsOf[digest] {
			if n != name {
				candidates = append(candidates, n)
			}
		}
		for _, cname := range candidates {
			cpath, ok := pathOf[cname]
			if !ok {
				continue
			}
			st, err := os.Stat(cpath)
			if err != nil {
				continue
			}
			if cname != name && !st.ModTime().Before(refBuiltAt) {
				continue
			}
			if os.Remove(cpath) != nil {
				continue
			}
			freed += st.Size()
			removed++
		}
	}
	var kept []imgFile
	for _, f := range cacheFiles {
		st, err := os.Stat(f.path)
		if err != nil {
			continue
		}
		f.size, f.mtime = st.Size(), st.ModTime()
		digest := thumbDigest(f.name)
		if referenced[f.name] || (digest != "" && referencedDigests[digest]) {
			if digest != "" && referencedDigests[digest] && !referenced[f.name] {
				base := stripExtLast(f.name)
				for _, tag := range cfgTags {
					if strings.Contains(base, tag) {
						protected[f.name] = true
						break
					}
				}
			}
			kept = append(kept, f)
			continue
		}
		if digest != "" && !referencedDigests[digest] {
			// 孤儿缩略图：不占保护期，但守快照安全界。
			if !f.mtime.Before(refBuiltAt) {
				kept = append(kept, f)
				continue
			}
			if os.Remove(f.path) == nil {
				removed++
				freed += f.size
			}
			continue
		}
		if !f.mtime.Before(refBuiltAt) {
			kept = append(kept, f)
			continue
		}
		if grace > 0 && now.Sub(f.mtime) < grace {
			kept = append(kept, f)
			continue
		}
		before := freed
		removeCascade(f.name)
		if freed == before {
			kept = append(kept, f)
		}
	}
	var total int64
	for _, f := range kept {
		total += f.size
	}
	capBytes := int64(r.cfg.ImageCacheMB) * 1024 * 1024
	if capBytes > 0 && total > capBytes {
		sortedKept := append([]imgFile(nil), kept...)
		sort.SliceStable(sortedKept, func(i, j int) bool {
			return sortedKept[i].mtime.Before(sortedKept[j].mtime)
		})
		attempted := map[string]bool{}
		for _, f := range sortedKept {
			if total <= capBytes {
				break
			}
			if protected[f.name] || !f.mtime.Before(refBuiltAt) || attempted[f.name] {
				continue
			}
			attempted[f.name] = true
			if os.Remove(pathOf[f.name]) != nil {
				continue
			}
			total -= f.size
			removed++
			freed += f.size
		}
		if total > capBytes {
			for _, f := range sortedKept {
				if total <= capBytes {
					break
				}
				if attempted[f.name] || !f.mtime.Before(refBuiltAt) {
					continue
				}
				if thumbDigest(f.name) == "" {
					continue
				}
				attempted[f.name] = true
				if os.Remove(pathOf[f.name]) != nil {
					continue
				}
				total -= f.size
				removed++
				freed += f.size
			}
		}
	}
	return removed, freed, nil
}
