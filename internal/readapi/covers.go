package readapi

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// 本文件对齐 image_store.py 的只读路径口径与 library_covers.py 的
// 派生封面口径（Views 与图片端点共用）。

// imageDir 对齐 image_store.image_dir。
func (s *Server) imageDir() string {
	if root := strings.TrimSpace(os.Getenv("EMBY_IMAGE_DIR")); root != "" {
		return root
	}
	base := os.Getenv("EMBY_CACHE_DIR")
	if base == "" {
		base = "/tmp/aetrix_cache"
	}
	return filepath.Join(base, "images")
}

// isCachedPath 对齐 image_store.is_cached_path。
func (s *Server) isCachedPath(path string) bool {
	if path == "" || strings.HasPrefix(path, "http") {
		return false
	}
	root, err := filepath.Abs(s.imageDir())
	if err != nil {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	return strings.HasPrefix(abs, root+string(os.PathSeparator))
}

var imageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true}

// urlDigestExt 对齐 image_store._url_digest_ext。
func urlDigestExt(rawurl string) (string, string) {
	sum := sha1.Sum([]byte(rawurl))
	digest := hex.EncodeToString(sum[:])[:24]
	noq := strings.SplitN(rawurl, "?", 2)[0]
	ext := strings.ToLower(filepath.Ext(noq))
	if !imageExts[ext] {
		ext = ".jpg"
	}
	return digest, ext
}

// localPathFor 对齐 image_store.local_path（分片布局）。
func (s *Server) localPathFor(rawurl string) string {
	digest, ext := urlDigestExt(rawurl)
	return filepath.Join(s.imageDir(), digest[:2], digest+ext)
}

// webpSibling 对齐 image_store._webp_sibling。
func webpSibling(path string) string {
	ext := filepath.Ext(path)
	return strings.TrimSuffix(path, ext) + ".webp"
}

// existingLocalPath 对齐 image_store.existing_local_path。
func (s *Server) existingLocalPath(rawurl string) string {
	local := s.localPathFor(rawurl)
	digest, ext := urlDigestExt(rawurl)
	legacy := filepath.Join(s.imageDir(), digest+ext)
	for _, cand := range []string{local, webpSibling(local), legacy, webpSibling(legacy)} {
		if st, err := os.Stat(cand); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			return cand
		}
	}
	return ""
}

// landedPath 对齐 image_store.landed_path（只读命中）。
func (s *Server) landedPath(rawurl *string) string {
	u := strVal(rawurl)
	if u == "" || !strings.HasPrefix(u, "http") {
		return ""
	}
	return s.existingLocalPath(u)
}

// svgPlaceholderBytes 对齐 library_covers.SVG_PLACEHOLDER_BYTES。
var svgPlaceholderBytes = []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="800" height="450" viewBox="0 0 800 450"><rect width="800" height="450" fill="#e8e4dc"/><g fill="none" stroke="#9a948a" stroke-width="6"><rect x="310" y="150" width="180" height="150" rx="12"/><circle cx="400" cy="225" r="42"/></g><text x="400" y="350" font-family="sans-serif" font-size="28" fill="#8a847a" text-anchor="middle">暂无封面</text></svg>`)

// coverRow 是 _VIRTUAL_COLS 的列元组等价物。
type coverRow struct {
	id              int64
	guid            string
	tmdb, imdb      *string
	posterPath      *string
	primaryImageURL *string
}

func (r *coverRow) hasPoster() bool {
	return strings.TrimSpace(strVal(r.posterPath)) != "" ||
		strings.TrimSpace(strVal(r.primaryImageURL)) != ""
}

// posterKey 对齐 library_covers._poster_key。
func (s *Server) posterKey(r *coverRow) string {
	posterPath := strings.TrimSpace(strVal(r.posterPath))
	remote := strings.TrimSpace(strVal(r.primaryImageURL))
	if posterPath != "" && s.isCachedPath(posterPath) {
		if st, err := os.Stat(posterPath); err == nil && st.Mode().IsRegular() {
			return "file:" + strconv.FormatInt(st.ModTime().Unix(), 10)
		}
	}
	return "url:" + remote
}

// derivedCover 是 resolve_*_library_cover 的返回等价物。
type derivedCover struct {
	source   string // borrow / fallback / svg / none
	tag      string
	itemID   *int64
	itemGUID string
}

func svgCover() derivedCover {
	return derivedCover{source: "svg", tag: "vs-" + md5hex(string(svgPlaceholderBytes))[:8]}
}

// virtualCoverTag 对齐 _virtual_cover_tag。
func (s *Server) virtualCoverTag(source string, r *coverRow) string {
	if source == "svg" {
		return svgCover().tag
	}
	prefix := "vf-"
	if source == "borrow" {
		prefix = "vb-"
	}
	return prefix + md5hex(r.guid + "|" + s.posterKey(r))[:12]
}

// virtualMemberRows 对齐 _virtual_member_rows。
func (s *Server) virtualMemberRows(ctx context.Context, lib *Library) ([]*coverRow, error) {
	platform := strings.TrimSpace(strVal(lib.Platform))
	if platform == "" {
		return nil, nil
	}
	b := &argBuilder{}
	where := "is_hidden = false AND item_type IN ('movie','series')"
	if softDeleteEnabled {
		where += " AND deleted_at IS NULL"
	}
	if s.facetsReady(ctx) {
		frag, present := s.facetCondition(ctx, "platform", []string{platform}, "", b)
		if !present {
			return nil, nil
		}
		where += " AND " + frag
	} else {
		where += " AND platforms ILIKE " + b.ph("%"+platform+"%")
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT id, guid, tmdb_id, imdb_id, poster_path, primary_image_url FROM emby_items WHERE `+
			where+` ORDER BY id ASC`, b.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*coverRow
	for rows.Next() {
		r := &coverRow{}
		if err := rows.Scan(&r.id, &r.guid, &r.tmdb, &r.imdb, &r.posterPath, &r.primaryImageURL); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// pickVirtualRepresentative 对齐 _pick_virtual_representative。
func pickVirtualRepresentative(rows []*coverRow) *coverRow {
	reps := map[string]*coverRow{}
	for _, r := range rows {
		if strings.TrimSpace(strVal(r.tmdb)) == "" && strings.TrimSpace(strVal(r.imdb)) == "" {
			continue
		}
		key := identityKeyOf(r.tmdb, r.imdb)
		if key == "" {
			continue
		}
		if _, ok := reps[key]; !ok {
			reps[key] = r
		}
	}
	var best *coverRow
	for _, r := range reps {
		if !r.hasPoster() {
			continue
		}
		if best == nil || r.id > best.id {
			best = r
		}
	}
	return best
}

// identityKeyOf 对齐 _identity_key_of。
func identityKeyOf(tmdb, imdb *string) string {
	if t := strings.TrimSpace(strVal(tmdb)); t != "" {
		return "tmdb:" + t
	}
	if i := strings.TrimSpace(strVal(imdb)); i != "" {
		return "imdb:" + i
	}
	return ""
}

// derivedLibraryCover 是动态/虚拟库派生封面的缓存入口（规格
// §20.2）：Views 的 tag 与图片端的借图走同一份 TTL 快照，保证
// 两处在同一窗口内看到同一派生结果。dynamic 参数选择解析分支
// （false=虚拟、true=动态，与各调用点原分支逐字一致），缓存键
// 带分支位，两分支互不串味。仅对无 cover_path 的派生形态调用
// （有 cover_path 时不派生）。
func (s *Server) derivedLibraryCover(ctx context.Context, lib *Library, dynamic bool) derivedCover {
	key := lib.ID * 2
	if dynamic {
		key++
	}
	derived, _ := s.libCovers.get(key, func() (derivedCover, error) {
		if dynamic {
			return s.resolveDynamicLibraryCover(ctx, lib), nil
		}
		return s.resolveVirtualLibraryCover(ctx, lib), nil
	})
	return derived
}

// resolveVirtualLibraryCover 对齐 resolve_virtual_library_cover。
func (s *Server) resolveVirtualLibraryCover(ctx context.Context, lib *Library) derivedCover {
	rows, err := s.virtualMemberRows(ctx, lib)
	if err != nil {
		return svgCover()
	}
	if rep := pickVirtualRepresentative(rows); rep != nil {
		id := rep.id
		return derivedCover{source: "borrow", tag: s.virtualCoverTag("borrow", rep),
			itemID: &id, itemGUID: rep.guid}
	}
	for _, r := range rows {
		if r.hasPoster() {
			id := r.id
			return derivedCover{source: "fallback", tag: s.virtualCoverTag("fallback", r),
				itemID: &id, itemGUID: r.guid}
		}
	}
	return svgCover()
}

// resolveDynamicLibraryCover 对齐 resolve_dynamic_library_cover。
func (s *Server) resolveDynamicLibraryCover(ctx context.Context, lib *Library) derivedCover {
	gen, err := s.currentGeneration(ctx, lib.ID)
	if err != nil || gen == 0 {
		return svgCover()
	}
	sql := `SELECT i.id, i.guid, i.tmdb_id, i.imdb_id, i.poster_path, i.primary_image_url
		FROM emby_dynamic_library_items d
		JOIN emby_items i ON i.id = d.item_id
		WHERE d.library_id = $1 AND d.generation = $2`
	if softDeleteEnabled {
		sql += ` AND i.deleted_at IS NULL`
	}
	sql += ` ORDER BY d.rank ASC`
	rows, err := s.store.pool.Query(ctx, sql, lib.ID, gen)
	if err != nil {
		return svgCover()
	}
	defer rows.Close()
	for rows.Next() {
		r := &coverRow{}
		if err := rows.Scan(&r.id, &r.guid, &r.tmdb, &r.imdb, &r.posterPath, &r.primaryImageURL); err != nil {
			return svgCover()
		}
		if r.hasPoster() {
			id := r.id
			return derivedCover{source: "borrow",
				tag:    "vd-" + md5hex("dyn" + strconv.FormatInt(gen, 10) + "|" + r.guid + "|" + s.posterKey(r))[:12],
				itemID: &id, itemGUID: r.guid}
		}
	}
	return svgCover()
}

// libraryCoverTag 对齐 _library_cover_tag（文件 mtime 秒、无文件回 "1"）。
func (s *Server) libraryCoverTag(coverPath *string) string {
	abs := s.libraryCoverAbs(coverPath)
	if abs == "" {
		return "1"
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "1"
	}
	return strconv.FormatInt(st.ModTime().Unix(), 10)
}

// libraryCoverAbs 对齐 _library_cover_abs。
func (s *Server) libraryCoverAbs(coverPath *string) string {
	p := strVal(coverPath)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return p
	}
	abs, err := filepath.Abs(filepath.Join(s.imageDir(), p))
	if err != nil {
		return ""
	}
	return abs
}
