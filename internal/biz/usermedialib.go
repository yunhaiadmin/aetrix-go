package biz

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

// 本文件是 api/media_library.py 的移植：用户端媒体库口
// （库内游标分页 / 库封面 / 首页分区 / 继续观看藏起 /
// 下一集藏起 / 热搜）＋ cover_mirror 的 /cdn/covers 出图口。
// 鉴权与 portal 不同：本组用 get_current_user（仅门户 JWT）。

// envIntPy 对齐 emby_server/env_util.env_int：空/非法回默认，
// 给出上下界时钳制。
func envIntPy(name string, def, lo, hi int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if lo != 0 || hi != 0 {
		if n < lo {
			n = lo
		}
		if n > hi {
			n = hi
		}
	}
	return n
}

// 模块常量（Python import 期读 env；Go 包 init 同口径）。
var (
	homeSectionsEnabled           = envIntPy("HOME_SECTIONS_PROJECTION_ENABLED", 0, 0, 1)
	itemCursorPaginationEnabled   = envIntPy("ITEM_CURSOR_PAGINATION_ENABLED", 0, 0, 1)
	coverMirrorEnabled            = envIntPy("COVER_MIRROR_ENABLED", 0, 0, 1)
	coverMirrorBorrowEnabled      = envIntPy("COVER_MIRROR_BORROW_ENABLED", 0, 0, 1)
	libraryCoverBorrowEnabled     = envIntPy("LIBRARY_COVER_BORROW_ENABLED", 0, 0, 1)
	itemSortProjectionMaxStaleSec = envIntPy("ITEM_SORT_PROJECTION_MAX_STALE_SEC", 900, 60, 86400)
)

// requirePortalUser 对齐 get_current_user 依赖（仅 JWT）。
func (s *Server) requirePortalUser(w http.ResponseWriter, r *http.Request) *webUser {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return nil
	}
	return user
}

// portalPosterURL 对齐 media_library.portal_poster_url：只对
// 顶层条目用（无父级回退）。
func (s *Server) portalPosterURL(ctx context.Context, item *mlItem) *string {
	if itemArtworkOverrideEnabled {
		if ov, err := s.artworkOverrideURL(ctx, item.ID, "Primary"); err == nil && ov != "" {
			u := imagesURL(item.GUID, "Primary")
			return &u
		}
	}
	if strPtrVal(item.PosterPath) != "" || strPtrVal(item.PrimaryImageURL) != "" {
		u := imagesURL(item.GUID, "Primary")
		return &u
	}
	return nil
}

// serializeCursorItem 对齐 _serialize_cursor_item。
func (s *Server) serializeCursorItem(ctx context.Context, item *mlItem) *PyObj {
	out := newPyObj()
	out.Set("id", item.ID)
	out.Set("guid", item.GUID)
	out.Set("name", item.Name)
	out.Set("item_type", item.ItemType)
	out.Set("production_year", item.ProductionYear)
	/* P4 元信息（2026-12-08 移动端全量 pass）：类型 + 评分 + 总时长，
	   前端「最近更新」行画「年份 · 类型 · 评分 · 时长」（电影才用时长） */
	out.Set("genres", listAnyOf(splitCommaRaw(item.Genres)))
	if item.CommunityRating != nil && *item.CommunityRating != 0 {
		out.Set("community_rating", floatField(*item.CommunityRating))
	} else {
		out.Set("community_rating", nil)
	}
	/* 总时长 ticks：DurationTicks 优先、MetadataRuntimeTicks 兜底
	   （与 mlDtoCtx.runTimeTicks 同口径；游标行只有 movie/series，
	   不走 episode 的 series 回退） */
	var durationTicks any
	if item.DurationTicks != nil && *item.DurationTicks != 0 {
		durationTicks = *item.DurationTicks
	} else if item.MetadataRuntimeTicks != nil && *item.MetadataRuntimeTicks != 0 {
		durationTicks = *item.MetadataRuntimeTicks
	}
	out.Set("duration_ticks", durationTicks)
	out.Set("poster_url", s.portalPosterURL(ctx, item))
	var blur any
	if item.PosterBlurHash != nil && *item.PosterBlurHash != "" {
		blur = *item.PosterBlurHash
	}
	out.Set("poster_blur_hash", blur)
	out.Set("date_added", pyISOPtr(item.DateAdded))
	return out
}

// ---- 游标编解码（item_sort_projection） ----

// cursorReprStr 复刻 Python repr(str)：单引号为主，含单引号
// 且不含双引号时用双引号；转义反斜杠/引号/控制字符。
// （admingov.go 的 pyReprStr 是简化版，游标报错按本版走。）
func cursorReprStr(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// pyReprAny 复刻游标报错里 {value!r} 的常见形态。
func pyReprAny(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return cursorReprStr(t)
	case bool:
		if t {
			return "True"
		}
		return "False"
	case PyNum:
		return t.Raw
	default:
		return fmt.Sprintf("%v", v)
	}
}

type decodedCursor struct {
	sort string
	key  any // title: string；year: *int64（nil = NULL 年）
	id   int64
}

// encodeCursor 对齐 encode_cursor：{"s","k","i"} 紧凑 JSON 的
// base64url（带 padding）。
func encodeCursor(sortName string, key any, itemID int64) string {
	obj := newPyObj()
	obj.Set("s", sortName)
	obj.Set("k", key)
	obj.Set("i", itemID)
	raw, _ := marshalJSONValue(obj)
	return base64.URLEncoding.EncodeToString(raw)
}

// decodeCursor 对齐 decode_cursor：非法 → error 文案即
// Python ValueError 的 str（调用方转 400 detail）。
func decodeCursor(raw string) (*decodedCursor, error) {
	fail := func() (*decodedCursor, error) {
		return nil, fmt.Errorf("非法游标：%s", cursorReprStr(raw))
	}
	decoded, err := base64.URLEncoding.DecodeString(raw)
	if err != nil {
		return fail()
	}
	v, jerr := ParsePyJSON(decoded)
	if jerr != nil {
		return fail()
	}
	obj, ok := v.(*PyObj)
	if !ok {
		return fail()
	}
	sortVal, okS := obj.Get("s")
	keyVal, okK := obj.Get("k")
	idVal, okI := obj.Get("i")
	if !okS || !okK || !okI {
		return fail()
	}
	id, ok := pyIntLoose(idVal)
	if !ok {
		return fail()
	}
	sortName, _ := sortVal.(string)
	if sortName != "title" && sortName != "year" {
		return nil, fmt.Errorf("非法游标排序：%s", pyReprAny(sortVal))
	}
	out := &decodedCursor{sort: sortName, id: id}
	if sortName == "title" {
		ks, ok := keyVal.(string)
		if !ok {
			return nil, fmt.Errorf("title 游标的 key 必须是字符串")
		}
		out.key = ks
	} else {
		switch kv := keyVal.(type) {
		case nil:
			out.key = nil
		case PyNum:
			n, ok := pyIntLoose(kv)
			if !ok {
				return nil, fmt.Errorf("year 游标的 key 必须是整数或 null")
			}
			out.key = &n
		case bool:
			n := int64(0)
			if kv {
				n = 1
			}
			out.key = &n
		default:
			return nil, fmt.Errorf("year 游标的 key 必须是整数或 null")
		}
	}
	return out, nil
}

// ---- 库内游标分页 ----

type cursorPageRow struct {
	item     *mlItem
	titleKey string
	yearKey  *int64
}

// liveItemsForCursor 对齐 _live_items_query（软删钩子口径含
// deleted_at IS NULL）。
func (s *Server) liveItemsForCursor(ctx context.Context, libraryID int64) ([]*mlItem, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+mlItemCols+` FROM emby_items
		 WHERE library_id = $1 AND item_type IN ('movie', 'series')
		   AND merged_into_id IS NULL AND is_hidden = false
		   AND deleted_at IS NULL`, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*mlItem
	for rows.Next() {
		item, err := scanMlItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// projectionPage 对齐 _projection_page：不可用回 nil（调用方
// 回落现算）。
func (s *Server) projectionPage(ctx context.Context, libraryID int64, sortName string, cur *decodedCursor, limit int64) ([]*cursorPageRow, bool, bool) {
	var liveCount, projCount int64
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_items
		 WHERE library_id = $1 AND item_type IN ('movie', 'series')
		   AND merged_into_id IS NULL AND is_hidden = false
		   AND deleted_at IS NULL`, libraryID).Scan(&liveCount)
	if err != nil {
		s.log.Warn("条目排序投影计数读失败，回落现算", "error", err)
		return nil, false, false
	}
	err = s.pool.QueryRow(ctx,
		`SELECT count(item_id) FROM emby_item_sort_projection
		 WHERE library_id = $1`, libraryID).Scan(&projCount)
	if err != nil {
		s.log.Warn("条目排序投影计数读失败，回落现算", "error", err)
		return nil, false, false
	}
	if liveCount != projCount {
		s.log.Warn("条目排序投影覆盖不全，回落现算",
			"library_id", libraryID, "live", liveCount, "projected", projCount)
		return nil, false, false
	}
	args := []any{libraryID}
	cond := ""
	if sortName == "title" {
		if cur != nil {
			args = append(args, cur.key.(string), cur.id)
			cond = fmt.Sprintf(` AND (p.title_key > $%d OR (p.title_key = $%d AND p.item_id > $%d))`,
				len(args)-1, len(args)-1, len(args))
		}
	} else {
		if cur != nil && cur.key == nil {
			args = append(args, cur.id)
			cond = fmt.Sprintf(` AND p.year_key IS NULL AND p.item_id > $%d`, len(args))
		} else if cur != nil {
			yk := *(cur.key.(*int64))
			args = append(args, yk, cur.id)
			cond = fmt.Sprintf(` AND (p.year_key < $%d OR (p.year_key = $%d AND p.item_id > $%d) OR p.year_key IS NULL)`,
				len(args)-1, len(args)-1, len(args))
		}
	}
	orderBy := "p.title_key ASC, p.item_id ASC"
	if sortName == "year" {
		orderBy = "p.year_key DESC NULLS LAST, p.item_id ASC"
	}
	args = append(args, limit+1)
	rows, err := s.pool.Query(ctx,
		`SELECT p.title_key, p.year_key, p.computed_at, `+
			prefixedCols("mi", "mi_", mlItemCols)+`
		 FROM emby_item_sort_projection p
		 JOIN emby_items mi ON mi.id = p.item_id
		 WHERE p.library_id = $1 AND mi.item_type IN ('movie', 'series')
		   AND mi.merged_into_id IS NULL AND mi.deleted_at IS NULL`+
			cond+` ORDER BY `+orderBy+fmt.Sprintf(` LIMIT $%d`, len(args)), args...)
	if err != nil {
		s.log.Warn("条目排序投影分页读失败，回落现算", "error", err)
		return nil, false, false
	}
	defer rows.Close()
	var page []*cursorPageRow
	var computeds []*time.Time
	for rows.Next() {
		var titleKey string
		var yearKey *int64
		var computedAt *time.Time
		item, err := scanProjItemRow(rows, &titleKey, &yearKey, &computedAt)
		if err != nil {
			s.log.Warn("条目排序投影分页读失败，回落现算", "error", err)
			return nil, false, false
		}
		page = append(page, &cursorPageRow{item: item, titleKey: titleKey, yearKey: yearKey})
		computeds = append(computeds, computedAt)
	}
	if err := rows.Err(); err != nil {
		s.log.Warn("条目排序投影分页读失败，回落现算", "error", err)
		return nil, false, false
	}
	hasMore := int64(len(page)) > limit
	if int64(len(page)) > limit {
		page = page[:limit]
		computeds = computeds[:limit]
	}
	now := nowNaive()
	for i, computed := range computeds {
		if computed == nil {
			s.log.Warn("条目排序投影行无 computed_at，回落现算", "item_id", page[i].item.ID)
			return nil, false, false
		}
		if now.Sub(*computed).Seconds() > float64(itemSortProjectionMaxStaleSec) {
			s.log.Warn("条目排序投影行已过期，回落现算", "item_id", page[i].item.ID)
			return nil, false, false
		}
	}
	return page, hasMore, true
}

// scanProjItemRow 扫描投影页一行（投影三列 + 条目全列带前缀）。
func scanProjItemRow(rows interface{ Scan(...any) error }, titleKey *string, yearKey **int64, computedAt **time.Time) (*mlItem, error) {
	item := &mlItem{}
	temps := &mlItemTemps{}
	dests := []any{titleKey, yearKey, computedAt}
	dests = append(dests, mlItemDests(item, temps)...)
	if err := rows.Scan(dests...); err != nil {
		return nil, err
	}
	temps.apply(item)
	return item, nil
}

// livePage 对齐 live_page：全量现算键、内存排序、游标切片。
func (s *Server) livePage(ctx context.Context, libraryID int64, sortName string, cur *decodedCursor, limit int64) ([]*cursorPageRow, string, error) {
	items, err := s.liveItemsForCursor(ctx, libraryID)
	if err != nil {
		return nil, "", err
	}
	keyed := make([]*cursorPageRow, 0, len(items))
	for _, item := range items {
		keyed = append(keyed, &cursorPageRow{
			item: item, titleKey: pinyin.Full(strPtrVal(item.Name)), yearKey: item.ProductionYear,
		})
	}
	var nextCursor string
	if sortName == "title" {
		sort.SliceStable(keyed, func(i, j int) bool {
			if keyed[i].titleKey != keyed[j].titleKey {
				return keyed[i].titleKey < keyed[j].titleKey
			}
			return keyed[i].item.ID < keyed[j].item.ID
		})
		if cur != nil {
			ck := cur.key.(string)
			filtered := keyed[:0]
			for _, t := range keyed {
				if t.titleKey > ck || (t.titleKey == ck && t.item.ID > cur.id) {
					filtered = append(filtered, t)
				}
			}
			keyed = filtered
		}
		page := keyed
		hasMore := int64(len(keyed)) > limit
		if hasMore {
			page = keyed[:limit]
		}
		if hasMore && len(page) > 0 {
			last := page[len(page)-1]
			nextCursor = encodeCursor("title", last.titleKey, last.item.ID)
		}
		return page, nextCursor, nil
	}
	sort.SliceStable(keyed, func(i, j int) bool { return yearRowLess(keyed[i], keyed[j]) })
	if cur != nil && cur.key == nil {
		filtered := keyed[:0]
		for _, t := range keyed {
			if t.yearKey == nil && t.item.ID > cur.id {
				filtered = append(filtered, t)
			}
		}
		keyed = filtered
	} else if cur != nil {
		yk := *(cur.key.(*int64))
		cursorRow := &cursorPageRow{yearKey: &yk, item: &mlItem{ID: cur.id}}
		filtered := keyed[:0]
		for _, t := range keyed {
			if yearRowLess(cursorRow, t) {
				filtered = append(filtered, t)
			}
		}
		keyed = filtered
	}
	page := keyed
	hasMore := int64(len(keyed)) > limit
	if hasMore {
		page = keyed[:limit]
	}
	if hasMore && len(page) > 0 {
		last := page[len(page)-1]
		var key any
		if last.yearKey != nil {
			key = *last.yearKey
		}
		nextCursor = encodeCursor("year", key, last.item.ID)
	}
	return page, nextCursor, nil
}

// yearRowLess 对齐 live_page 的 _year_order 元组比较：
// (year is None, -(year or 0), id) 升序（None 排最后）。
func yearRowLess(a, b *cursorPageRow) bool {
	aNull := a.yearKey == nil
	bNull := b.yearKey == nil
	if aNull != bNull {
		return bNull
	}
	var ay, by int64
	if a.yearKey != nil {
		ay = -*a.yearKey
	}
	if b.yearKey != nil {
		by = -*b.yearKey
	}
	if ay != by {
		return ay < by
	}
	return a.item.ID < b.item.ID
}

// loadCursorPage 对齐 item_sort_projection.load_page：投影优先、
// 回落现算；返回页与 next_cursor（空串 = 无下一页 → null）。
func (s *Server) loadCursorPage(ctx context.Context, libraryID int64, sortName string, cur *decodedCursor, limit int64) ([]*cursorPageRow, string, error) {
	if page, hasMore, ok := s.projectionPage(ctx, libraryID, sortName, cur, limit); ok {
		if !hasMore || len(page) == 0 {
			return page, "", nil
		}
		last := page[len(page)-1]
		var key any
		if sortName == "title" {
			key = last.titleKey
		} else if last.yearKey != nil {
			key = *last.yearKey
		}
		return page, encodeCursor(sortName, key, last.item.ID), nil
	}
	return s.livePage(ctx, libraryID, sortName, cur, limit)
}

// hMediaLibraryItems 对齐 GET
// /api/user/media-library/libraries/{library_id}/items。
func (s *Server) hMediaLibraryItems(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	libraryID, ok := pathInt64(params["library_id"])
	if !ok {
		writeFieldErrors(w, []fieldError{{
			typ: "int_parsing", loc: []any{"path", "library_id"},
			msg:   "Input should be a valid integer, unable to parse string as an integer",
			input: params["library_id"],
		}})
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 50, 1, 100)
	if !ok {
		return
	}
	if s.requirePortalUser(w, r) == nil {
		return
	}
	if itemCursorPaginationEnabled != 1 {
		writeDetail(w, http.StatusNotFound, "游标分页未开启")
		return
	}
	var libEnabled *bool
	err := s.pool.QueryRow(ctx,
		`SELECT is_enabled FROM emby_libraries WHERE id = $1`, libraryID).Scan(&libEnabled)
	if err != nil || libEnabled == nil || !*libEnabled {
		writeDetail(w, http.StatusNotFound, "媒体库不存在或未启用")
		return
	}
	sortName := r.URL.Query().Get("sort")
	if sortName == "" {
		sortName = "title"
	}
	if sortName != "title" && sortName != "year" {
		writeDetail(w, http.StatusBadRequest, "sort 只接受 title / year")
		return
	}
	var cur *decodedCursor
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		decoded, derr := decodeCursor(raw)
		if derr != nil {
			writeDetail(w, http.StatusBadRequest, derr.Error())
			return
		}
		if decoded.sort != sortName {
			writeDetail(w, http.StatusBadRequest, "游标与 sort 不匹配")
			return
		}
		cur = decoded
	}
	page, nextCursor, err := s.loadCursorPage(ctx, libraryID, sortName, cur, limit)
	if err != nil {
		s.log.Error("library items page failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	items := []any{}
	for _, row := range page {
		items = append(items, s.serializeCursorItem(ctx, row.item))
	}
	out := newPyObj()
	out.Set("items", items)
	if nextCursor == "" {
		out.Set("next_cursor", nil)
	} else {
		out.Set("next_cursor", nextCursor)
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- 库封面（library_covers） ----

type libraryCoverRow struct {
	ID            int64
	GUID          string
	CoverPath     *string
	CoverTemplate *string
}

func (s *Server) libraryCoverByID(ctx context.Context, libraryID int64) (*libraryCoverRow, error) {
	lib := &libraryCoverRow{}
	var guid *string
	err := s.pool.QueryRow(ctx,
		`SELECT id, guid, cover_path, cover_template FROM emby_libraries
		 WHERE id = $1`, libraryID).
		Scan(&lib.ID, &guid, &lib.CoverPath, &lib.CoverTemplate)
	if err != nil {
		return nil, err
	}
	lib.GUID = strPtrVal(guid)
	return lib, nil
}

// ownBoundSQL 对齐 identity_gate._own_bound（代表条目判据，
// alias 为条目表别名）。
func ownBoundSQL(alias string) string {
	p := alias + "."
	var parts []string
	for _, key := range []string{"tmdb", "imdb", "douban", "bangumi", "anilist", "tvmaze", "tvdb"} {
		parts = append(parts, fmt.Sprintf(
			`((%sexternal_ids LIKE '%%"%s": "%%' OR %sexternal_ids LIKE '%%"%s":"%%')`+
				` AND NOT (%sexternal_ids LIKE '%%"%s": ""%%' OR %sexternal_ids LIKE '%%"%s":""%%'))`,
			p, key, p, key, p, key, p, key))
	}
	return fmt.Sprintf(`((%stmdb_id IS NOT NULL AND trim(%stmdb_id) <> '') OR (%simdb_id IS NOT NULL AND trim(%simdb_id) <> '') OR (%s))`,
		p, p, p, p, strings.Join(parts, " OR "))
}

// libraryRepresentative 对齐 resolve_library_representative：
// 同身份键（tmdb 优先、次 imdb）只留最低 id；代表中按 id 降序
// 取首个有海报的。
func (s *Server) libraryRepresentative(ctx context.Context, libraryID int64) (*mlItem, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+mlItemCols+` FROM emby_items
		 WHERE library_id = $1 AND item_type IN ('movie', 'series')
		   AND `+ownBoundSQL("")+`
		 ORDER BY id ASC`, libraryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reps := map[string]*mlItem{}
	var repList []*mlItem
	for rows.Next() {
		item, err := scanMlItem(rows)
		if err != nil {
			return nil, err
		}
		key := ""
		if t := strings.TrimSpace(strPtrVal(item.TmdbID)); t != "" {
			key = "tmdb:" + t
		} else if t := strings.TrimSpace(strPtrVal(item.ImdbID)); t != "" {
			key = "imdb:" + t
		}
		if key == "" {
			continue
		}
		if _, ok := reps[key]; !ok {
			reps[key] = item
			repList = append(repList, item)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(repList, func(i, j int) bool { return repList[i].ID > repList[j].ID })
	for _, item := range repList {
		if strings.TrimSpace(strPtrVal(item.PosterPath)) != "" ||
			strings.TrimSpace(strPtrVal(item.PrimaryImageURL)) != "" {
			return item, nil
		}
	}
	return nil, nil
}

// itemPosterURLForCover 对齐 library_covers._item_poster_url。
func itemPosterURLForCover(item *mlItem) string {
	posterPath := strings.TrimSpace(strPtrVal(item.PosterPath))
	remote := strings.TrimSpace(strPtrVal(item.PrimaryImageURL))
	if posterPath != "" && isCachedPathBiz(posterPath) {
		if _, err := os.Stat(posterPath); err == nil {
			return imagesURL(item.GUID, "Primary")
		}
	}
	return remote
}

type coverResult struct {
	url    *string
	source string
}

// resolveLibraryCover 对齐 library_covers.resolve_library_cover。
func (s *Server) resolveLibraryCover(ctx context.Context, lib *libraryCoverRow, kind string) coverResult {
	if kind == "logo" {
		return coverResult{nil, "none"}
	}
	legacy := func() coverResult {
		if strPtrVal(lib.CoverPath) != "" {
			source := "uploaded"
			if strPtrVal(lib.CoverTemplate) != "" {
				source = "render"
			}
			u := imagesURL(lib.GUID, "Primary")
			return coverResult{&u, source}
		}
		return coverResult{nil, "none"}
	}
	if libraryCoverBorrowEnabled != 1 {
		return legacy()
	}
	for _, step := range s.coverEffectiveOrder(ctx) {
		switch step {
		case "borrow":
			rep, err := s.libraryRepresentative(ctx, lib.ID)
			if err == nil && rep != nil {
				if u := itemPosterURLForCover(rep); u != "" {
					return coverResult{&u, "borrow"}
				}
			}
		case "render":
			if strPtrVal(lib.CoverTemplate) != "" && strPtrVal(lib.CoverPath) != "" {
				u := imagesURL(lib.GUID, "Primary")
				return coverResult{&u, "render"}
			}
		case "uploaded":
			if strPtrVal(lib.CoverPath) != "" && strPtrVal(lib.CoverTemplate) == "" {
				u := imagesURL(lib.GUID, "Primary")
				return coverResult{&u, "uploaded"}
			}
		case "svg":
			u := fmt.Sprintf("/api/user/media-library/libraries/%d/cover-placeholder.svg", lib.ID)
			return coverResult{&u, "svg"}
		}
	}
	return coverResult{nil, "none"}
}

// ---- 封面镜像（cover_mirror） ----

var coverHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
var coverMirrorRelRe = regexp.MustCompile(`^[0-9a-f]{64}\.[a-z0-9]+$`)

func coverMirrorBackend() string {
	if v := strings.TrimSpace(os.Getenv("COVER_MIRROR_BACKEND")); v != "" {
		return v
	}
	return "local"
}

func coverMirrorBaseURL() string {
	return strings.TrimSpace(os.Getenv("COVER_MIRROR_BASE_URL"))
}

func coverMirrorURL(hash string) string {
	base := strings.TrimSuffix(coverMirrorBaseURL(), "/")
	return base + "/cdn/covers/" + hash
}

// coverMirrorFilePath 对齐 cover_mirror.mirror_file_path。
func coverMirrorFilePath(mirrorRel *string) string {
	rel := strPtrVal(mirrorRel)
	if rel == "" || !coverMirrorRelRe.MatchString(rel) {
		return ""
	}
	base, err := filepath.Abs(mirrorDirPath())
	if err != nil {
		return ""
	}
	path := filepath.Join(base, rel)
	if !strings.HasPrefix(path, base+string(os.PathSeparator)) {
		return ""
	}
	return path
}

// localPathForLibraryCover 对齐
// cover_mirror.local_path_for_library_cover。
func localPathForLibraryCover(lib *libraryCoverRow, result coverResult) string {
	if result.source != "render" && result.source != "uploaded" {
		return ""
	}
	rel := strPtrVal(lib.CoverPath)
	if rel == "" {
		return ""
	}
	abs := rel
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(imageDirBiz(), rel)
	}
	abs, err := filepath.Abs(abs)
	if err != nil {
		return ""
	}
	if _, err := os.Stat(abs); err != nil {
		return ""
	}
	return abs
}

// coverSourceFingerprint 对齐 source_fingerprint。
func coverSourceFingerprint(url string, localPath string) string {
	if localPath != "" {
		if st, err := os.Stat(localPath); err == nil {
			return fmt.Sprintf("local:%d:%d", st.Size(), st.ModTime().UnixNano())
		}
	}
	return "url:" + url
}

func coverSourceHash(url string, localPath string) string {
	sum := sha256.Sum256([]byte(coverSourceFingerprint(url, localPath)))
	return hex.EncodeToString(sum[:])
}

// isCoverMirrorable 对齐 is_mirrorable。
func isCoverMirrorable(source string, url *string) bool {
	if url == nil || *url == "" {
		return false
	}
	switch source {
	case "render", "uploaded", "collage":
		return true
	case "borrow":
		if coverMirrorBorrowEnabled == 1 {
			lowered := strings.ToLower(*url)
			return strings.HasPrefix(lowered, "https://") || strings.HasPrefix(lowered, "http://")
		}
	}
	return false
}

func coverMirrorDirSize() int64 {
	var total int64
	_ = filepath.Walk(mirrorDirPath(), func(_ string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// applyCoverMirror 对齐 cover_mirror.apply_mirror。
func (s *Server) applyCoverMirror(ctx context.Context, lib *libraryCoverRow, result coverResult) coverResult {
	localPath := localPathForLibraryCover(lib, result)
	if coverMirrorEnabled != 1 || result.url == nil {
		return result
	}
	if !isCoverMirrorable(result.source, result.url) {
		return result
	}
	h := coverSourceHash(*result.url, localPath)
	var status, backend *string
	var mirrorRel *string
	err := s.pool.QueryRow(ctx,
		`SELECT status, backend, mirror_rel FROM emby_cover_mirrors
		 WHERE source_hash = $1`, h).Scan(&status, &backend, &mirrorRel)
	if err == nil {
		if strPtrVal(status) == "success" && strPtrVal(backend) == "local" {
			if path := coverMirrorFilePath(mirrorRel); path != "" {
				if _, err := os.Stat(path); err == nil {
					u := coverMirrorURL(h)
					return coverResult{&u, result.source}
				}
			}
		}
		return result
	}
	// 无行 → 入队（classify_enqueue 的 enqueue 分支）。
	if coverMirrorBackend() != "local" {
		return result
	}
	if coverMirrorDirSize() >= 1<<30 {
		return result
	}
	var hint any
	if localPath != "" {
		hint = localPath
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO emby_cover_mirrors
			(source_hash, source_url, source, backend, status, local_path_hint, attempts, created_at)
		 VALUES ($1, $2, $3, 'local', 'pending', $4, 0, NOW())
		 ON CONFLICT (source_hash) DO NOTHING`,
		h, *result.url, result.source, hint); err != nil {
		s.log.Warn("cover mirror enqueue failed", "error", err)
	}
	return result
}

// hMediaLibraryCover 对齐 GET
// /api/user/media-library/libraries/{library_id}/cover/{kind}。
func (s *Server) hMediaLibraryCover(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	libraryID, ok := pathInt64(params["library_id"])
	if !ok {
		writeFieldErrors(w, []fieldError{{
			typ: "int_parsing", loc: []any{"path", "library_id"},
			msg:   "Input should be a valid integer, unable to parse string as an integer",
			input: params["library_id"],
		}})
		return
	}
	if s.requirePortalUser(w, r) == nil {
		return
	}
	kind := params["kind"]
	switch kind {
	case "poster", "banner", "backdrop", "thumb", "logo":
	default:
		writeDetail(w, http.StatusBadRequest, "kind 只接受 poster / banner / backdrop / thumb / logo")
		return
	}
	lib, err := s.libraryCoverByID(ctx, libraryID)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "媒体库不存在")
		return
	}
	result := s.resolveLibraryCover(ctx, lib, kind)
	result = s.applyCoverMirror(ctx, lib, result)
	out := newPyObj()
	out.Set("url", result.url)
	out.Set("source", result.source)
	writeJSON(w, http.StatusOK, out)
}

// svgPlaceholderBytes 对齐 library_covers.SVG_PLACEHOLDER_BYTES
// （与 media_library 的占位路由同一份字节）。
const svgPlaceholderBytes = `<svg xmlns="http://www.w3.org/2000/svg" width="800" height="450" viewBox="0 0 800 450"><rect width="800" height="450" fill="#e8e4dc"/><g fill="none" stroke="#9a948a" stroke-width="6"><rect x="310" y="150" width="180" height="150" rx="12"/><circle cx="400" cy="225" r="42"/></g><text x="400" y="350" font-family="sans-serif" font-size="28" fill="#8a847a" text-anchor="middle">暂无封面</text></svg>`

// hMediaLibraryCoverPlaceholder 对齐 GET
// /libraries/{library_id}/cover-placeholder.svg。
func (s *Server) hMediaLibraryCoverPlaceholder(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	libraryID, ok := pathInt64(params["library_id"])
	if !ok {
		writeFieldErrors(w, []fieldError{{
			typ: "int_parsing", loc: []any{"path", "library_id"},
			msg:   "Input should be a valid integer, unable to parse string as an integer",
			input: params["library_id"],
		}})
		return
	}
	if s.requirePortalUser(w, r) == nil {
		return
	}
	if _, err := s.libraryCoverByID(ctx, libraryID); err != nil {
		writeDetail(w, http.StatusNotFound, "媒体库不存在")
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(svgPlaceholderBytes))
}

// hCoverMirrorServe 对齐 mirror_router 的 GET /cdn/covers/{source_hash}
// （无鉴权）。
func (s *Server) hCoverMirrorServe(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	hash := params["source_hash"]
	if !coverHashRe.MatchString(hash) {
		writeDetail(w, http.StatusNotFound, "镜像不存在")
		return
	}
	var status *string
	var mirrorRel, contentType *string
	err := s.pool.QueryRow(ctx,
		`SELECT status, mirror_rel, content_type FROM emby_cover_mirrors
		 WHERE source_hash = $1`, hash).Scan(&status, &mirrorRel, &contentType)
	if err != nil || strPtrVal(status) != "success" {
		writeDetail(w, http.StatusNotFound, "镜像不存在")
		return
	}
	path := coverMirrorFilePath(mirrorRel)
	if path == "" {
		writeDetail(w, http.StatusNotFound, "镜像不存在")
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "镜像不存在")
		return
	}
	ct := strPtrVal(contentType)
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// ---- 首页分区（home sections） ----

type homeSectionRow struct {
	ID       int64
	Key      string
	Title    string
	Provider string
	Position int64
}

// ensureSections 对齐 media_library.ensure_sections：只补缺行，
// 返回 enabled 行（position、id 升序）。
func (s *Server) ensureSections(ctx context.Context) ([]*homeSectionRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT key FROM emby_home_sections`)
	if err != nil {
		return nil, err
	}
	existing := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return nil, err
		}
		existing[k] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	seeds := []struct {
		key, title, provider string
		position             int64
	}{
		{"continue_watching", "继续观看", "resume", 0},
		{"recently_updated", "最近更新", "recently_added", 1},
	}
	for _, seed := range seeds {
		if existing[seed.key] {
			continue
		}
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO emby_home_sections (key, title, provider, position, enabled)
			 VALUES ($1, $2, $3, $4, true)
			 ON CONFLICT (key) DO NOTHING`,
			seed.key, seed.title, seed.provider, seed.position); err != nil {
			return nil, err
		}
	}
	rows2, err := s.pool.Query(ctx,
		`SELECT id, key, title, provider, position FROM emby_home_sections
		 WHERE enabled IS TRUE ORDER BY position ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows2.Close()
	var out []*homeSectionRow
	for rows2.Next() {
		sec := &homeSectionRow{}
		var provider *string
		if err := rows2.Scan(&sec.ID, &sec.Key, &sec.Title, &provider, &sec.Position); err != nil {
			return nil, err
		}
		sec.Provider = strPtrVal(provider)
		out = append(out, sec)
	}
	return out, rows2.Err()
}

// recentlyUpdatedItems 对齐 _recently_updated_items。
func (s *Server) recentlyUpdatedItems(ctx context.Context, limit int) ([]any, error) {
	cond := ""
	if identityShelfGate {
		cond = " AND " + identityClauseSQL("mi")
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+prefixedCols("mi", "mi_", mlItemCols)+`
		 FROM emby_items mi
		 JOIN emby_libraries lib ON lib.id = mi.library_id
		 WHERE lib.is_enabled IS TRUE
		   AND mi.item_type IN ('movie', 'series')
		   AND mi.merged_into_id IS NULL AND mi.is_hidden = false
		   AND mi.deleted_at IS NULL`+cond+`
		 ORDER BY mi.date_added DESC NULLS LAST, mi.id DESC
		 LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		item, err := scanPrefixedMlItem(rows, "mi_")
		if err != nil {
			return nil, err
		}
		out = append(out, s.serializeCursorItem(ctx, item))
	}
	return out, rows.Err()
}

// scanPrefixedMlItem 扫描带前缀别名的条目全列。
func scanPrefixedMlItem(rows interface{ Scan(...any) error }, prefix string) (*mlItem, error) {
	_ = prefix
	return scanMlItem(rows)
}

// hMediaLibraryHomeSections 对齐 GET
// /api/user/media-library/home/sections。
func (s *Server) hMediaLibraryHomeSections(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	if homeSectionsEnabled != 1 {
		writeDetail(w, http.StatusNotFound, "首页分区未开启")
		return
	}
	sections, err := s.ensureSections(ctx)
	if err != nil {
		s.logReqError(r, "home sections ensure failed", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	// 媒体库设置（userlibrarysettings.go）：有保存记录的用户按其
	// 默认主题＋显隐/排序呈现；无记录的用户不走此路、与现状逐字
	// 一致。设置读取失败只记日志回退默认呈现，不让首页陪葬。
	if st, lerr := s.loadLibrarySettings(ctx, user.ID); lerr != nil {
		s.logReqError(r, "home sections load library settings failed", lerr)
	} else if st.Found {
		sections = applyUserSections(sections, st)
	}
	out := newPyObj()
	list := []any{}
	for _, sec := range sections {
		items := []any{}
		switch sec.Key {
		case "continue_watching":
			resume, err := s.resumeItems(ctx, user, 12)
			if err != nil {
				s.logReqError(r, "home sections resume failed", err)
				writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
				return
			}
			items = resume
		case "recently_updated":
			recent, err := s.recentlyUpdatedItems(ctx, 20)
			if err != nil {
				s.logReqError(r, "home sections recent failed", err)
				writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
				return
			}
			items = recent
		}
		so := newPyObj()
		so.Set("key", sec.Key)
		so.Set("title", sec.Title)
		so.Set("position", sec.Position)
		so.Set("items", items)
		list = append(list, so)
	}
	out.Set("sections", list)
	writeJSON(w, http.StatusOK, out)
}

// ---- 继续观看藏起（resume hide） ----

// hMediaLibraryResumeHide / Unhide 对齐 POST
// /resume/{item_guid}/hide|unhide。
func (s *Server) hMediaLibraryResumeHide(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.resumeHideToggle(w, r, params, true)
}

func (s *Server) hMediaLibraryResumeUnhide(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.resumeHideToggle(w, r, params, false)
}

func (s *Server) resumeHideToggle(w http.ResponseWriter, r *http.Request, params map[string]string, hidden bool) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	guid := params["item_guid"]
	item, err := s.mlItemByGUID(ctx, guid)
	if err != nil {
		s.log.Error("resume hide lookup failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if item == nil {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return
	}
	umd, err := s.umdByUserItem(ctx, user.ID, item.ID)
	if err != nil {
		s.log.Error("resume hide umd lookup failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if umd == nil {
		writeDetail(w, http.StatusNotFound, "没有这条观看记录")
		return
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE emby_user_media_data SET hide_from_resume = $1, updated_at = $2
		 WHERE user_id = $3 AND item_id = $4`,
		hidden, nowNaive(), user.ID, item.ID); err != nil {
		s.log.Error("resume hide update failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("item_guid", guid)
	out.Set("hidden", hidden)
	writeJSON(w, http.StatusOK, out)
}

// hMediaLibraryResumeHidden 对齐 GET /resume/hidden。
func (s *Server) hMediaLibraryResumeHidden(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+prefixedCols("umd", "umd_", umdCols)+`, `+
			prefixedCols("mi", "mi_", mlItemCols)+`
		 FROM emby_user_media_data umd
		 JOIN emby_items mi ON mi.id = umd.item_id
		 WHERE umd.user_id = $1 AND umd.hide_from_resume IS TRUE
		   AND mi.merged_into_id IS NULL AND mi.deleted_at IS NULL
		 ORDER BY umd.last_played_at DESC NULLS LAST
		 LIMIT 100`, user.ID)
	if err != nil {
		s.log.Error("resume hidden query failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	type pair struct {
		umd  *umdRow
		item *mlItem
	}
	var pairs []pair
	seriesIDs := map[int64]bool{}
	for rows.Next() {
		umd, item, err := scanUMDItemRow(rows)
		if err != nil {
			s.log.Error("resume hidden scan failed", "error", err)
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		pairs = append(pairs, pair{umd, item})
		if item.SeriesID != nil {
			seriesIDs[*item.SeriesID] = true
		}
	}
	if err := rows.Err(); err != nil {
		s.log.Error("resume hidden rows failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	seriesMap := map[int64]*mlItem{}
	if len(seriesIDs) > 0 {
		ids := make([]int64, 0, len(seriesIDs))
		for id := range seriesIDs {
			ids = append(ids, id)
		}
		found, err := s.mlItemsByIDs(ctx, ids, true)
		if err != nil {
			s.log.Error("resume hidden series lookup failed", "error", err)
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		for _, it := range found {
			seriesMap[it.ID] = it
		}
	}
	items := []any{}
	for _, p := range pairs {
		var series *mlItem
		if p.item.SeriesID != nil {
			series = seriesMap[*p.item.SeriesID]
		}
		display := p.item
		if p.item.ItemType == "episode" && series != nil {
			display = series
		}
		o := newPyObj()
		o.Set("item_guid", p.item.GUID)
		o.Set("display_name", display.Name)
		o.Set("display_type", display.ItemType)
		if series != nil {
			o.Set("series_name", series.Name)
		} else {
			o.Set("series_name", nil)
		}
		o.Set("season_number", p.item.SeasonNumber)
		o.Set("episode_number", p.item.EpisodeNumber)
		o.Set("poster_url", s.portalPosterURL(ctx, display))
		var blur any
		if display.PosterBlurHash != nil && *display.PosterBlurHash != "" {
			blur = *display.PosterBlurHash
		}
		o.Set("poster_blur_hash", blur)
		o.Set("last_played_at", pyISOPtr(p.umd.LastPlayedAt))
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

// ---- 下一集藏起（next-up dismissals） ----

func (s *Server) resolveNextUpEpisode(w http.ResponseWriter, r *http.Request, guid string) *mlItem {
	ctx := r.Context()
	item, err := s.mlItemByGUID(ctx, guid)
	if err != nil {
		s.log.Error("next-up lookup failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return nil
	}
	if item == nil {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return nil
	}
	if item.ItemType != "episode" || item.SeriesID == nil {
		writeDetail(w, http.StatusBadRequest, "只能隐藏剧集的下一集")
		return nil
	}
	return item
}

func (s *Server) hMediaLibraryNextUpHide(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	item := s.resolveNextUpEpisode(w, r, params["episode_guid"])
	if item == nil {
		return
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO user_nextup_dismissals (user_id, series_id, dismissed_episode_guid, created_at)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (user_id, series_id)
		 DO UPDATE SET dismissed_episode_guid = EXCLUDED.dismissed_episode_guid,
		               created_at = EXCLUDED.created_at`,
		user.ID, *item.SeriesID, item.GUID, nowNaive()); err != nil {
		s.log.Error("next-up dismiss failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.writeNextUpResult(w, r, item, true)
}

func (s *Server) hMediaLibraryNextUpUnhide(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	item := s.resolveNextUpEpisode(w, r, params["episode_guid"])
	if item == nil {
		return
	}
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM user_nextup_dismissals WHERE user_id = $1 AND series_id = $2`,
		user.ID, *item.SeriesID); err != nil {
		s.log.Error("next-up undismiss failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.writeNextUpResult(w, r, item, false)
}

func (s *Server) writeNextUpResult(w http.ResponseWriter, r *http.Request, item *mlItem, hidden bool) {
	ctx := r.Context()
	series, _ := s.mlItemByID(ctx, *item.SeriesID, true)
	out := newPyObj()
	out.Set("ok", true)
	out.Set("episode_guid", item.GUID)
	if series != nil {
		out.Set("series_guid", series.GUID)
	} else {
		out.Set("series_guid", nil)
	}
	out.Set("hidden", hidden)
	writeJSON(w, http.StatusOK, out)
}

// nextUpFirstUnwatched 对齐 api._next_up_first_unwatched。
func (s *Server) nextUpFirstUnwatched(ctx context.Context, userID int64, seriesIDs []int64) (map[int64]*mlItem, error) {
	out := map[int64]*mlItem{}
	if len(seriesIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT mi.id FROM emby_items mi
		 WHERE mi.id IN (
			SELECT eid FROM (
				SELECT mi2.id AS eid,
				       row_number() OVER (
				           PARTITION BY mi2.series_id
				           ORDER BY mi2.season_number ASC NULLS LAST,
				                    mi2.episode_number ASC NULLS LAST,
				                    mi2.id ASC) AS rn
				FROM emby_items mi2
				WHERE mi2.item_type = 'episode'
				  AND mi2.series_id = ANY($1)
				  AND mi2.is_hidden = false
				  AND mi2.merged_into_id IS NULL
				  AND mi2.deleted_at IS NULL
				  AND mi2.is_announced IS NOT TRUE
				  AND NOT EXISTS (
				      SELECT 1 FROM emby_user_media_data umd
				      WHERE umd.item_id = mi2.id AND umd.user_id = $2
				        AND (umd.played IS TRUE
				             OR umd.playback_position_ticks > 0
				             OR umd.play_count > 0))
			) ranked WHERE rn = 1)
		   AND mi.deleted_at IS NULL`, seriesIDs, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	items, err := s.mlItemsByIDs(ctx, ids, true)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.SeriesID != nil {
			out[*item.SeriesID] = item
		}
	}
	return out, nil
}

// hMediaLibraryNextUpHidden 对齐 GET /next-up/hidden。
func (s *Server) hMediaLibraryNextUpHidden(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT series_id, dismissed_episode_guid, created_at
		 FROM user_nextup_dismissals WHERE user_id = $1
		 ORDER BY created_at DESC NULLS LAST LIMIT 100`, user.ID)
	if err != nil {
		s.log.Error("next-up hidden query failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	type dismissal struct {
		seriesID  int64
		epGUID    string
		createdAt *time.Time
	}
	var list []dismissal
	var seriesIDs []int64
	for rows.Next() {
		var d dismissal
		if err := rows.Scan(&d.seriesID, &d.epGUID, &d.createdAt); err != nil {
			s.log.Error("next-up hidden scan failed", "error", err)
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		list = append(list, d)
		seriesIDs = append(seriesIDs, d.seriesID)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("next-up hidden rows failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	items := []any{}
	if len(list) > 0 {
		current, err := s.nextUpFirstUnwatched(ctx, user.ID, seriesIDs)
		if err != nil {
			s.log.Error("next-up current lookup failed", "error", err)
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		seriesMap := map[int64]*mlItem{}
		found, err := s.mlItemsByIDs(ctx, seriesIDs, true)
		if err != nil {
			s.log.Error("next-up series lookup failed", "error", err)
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		for _, it := range found {
			seriesMap[it.ID] = it
		}
		for _, d := range list {
			cur := current[d.seriesID]
			if cur == nil || cur.GUID != d.epGUID {
				continue
			}
			series := seriesMap[d.seriesID]
			if series == nil {
				continue
			}
			o := newPyObj()
			o.Set("series_guid", series.GUID)
			o.Set("series_name", series.Name)
			o.Set("episode_guid", cur.GUID)
			o.Set("episode_name", cur.Name)
			o.Set("season_number", cur.SeasonNumber)
			o.Set("episode_number", cur.EpisodeNumber)
			o.Set("poster_url", s.portalPosterURL(ctx, series))
			var blur any
			if series.PosterBlurHash != nil && *series.PosterBlurHash != "" {
				blur = *series.PosterBlurHash
			}
			o.Set("poster_blur_hash", blur)
			o.Set("dismissed_at", pyISOPtr(d.createdAt))
			items = append(items, o)
		}
	}
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

// ---- 热搜（search_stats.hot_search_terms） ----

// hMediaLibrarySearchHot 对齐 GET /search/hot。
func (s *Server) hMediaLibrarySearchHot(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	limit, ok := queryIntBounded(w, r, "limit", 10, 1, 20)
	if !ok {
		return
	}
	if s.requirePortalUser(w, r) == nil {
		return
	}
	agg, err := s.aggregateTerms(ctx, 7)
	if err != nil {
		s.log.Error("hot search aggregate failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	overrides, err := s.listOverrides(ctx)
	if err != nil {
		s.log.Error("hot search overrides failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	blocked := map[string]bool{}
	var pins []*searchOverrideRow
	for _, row := range overrides {
		if row.Mode == "block" {
			blocked[row.TermKey] = true
		} else if row.Mode == "pin" {
			pins = append(pins, row)
		}
	}
	aggMap := map[string]searchAggRow{}
	for _, a := range agg {
		aggMap[a.TermKey] = a
	}
	items := []any{}
	emit := func(term string, count int64) {
		o := newPyObj()
		o.Set("term", term)
		o.Set("count", count)
		items = append(items, o)
	}
	pinnedKeys := map[string]bool{}
	for _, row := range pins {
		if blocked[row.TermKey] {
			continue
		}
		pinnedKeys[row.TermKey] = true
		if hit, ok := aggMap[row.TermKey]; ok {
			emit(hit.Term, hit.Count)
		} else {
			emit(row.DisplayTerm, 0)
		}
	}
	for _, a := range agg {
		if blocked[a.TermKey] || pinnedKeys[a.TermKey] {
			continue
		}
		emit(a.Term, a.Count)
	}
	if int64(len(items)) > limit {
		items = items[:limit]
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}
