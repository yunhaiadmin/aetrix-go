package biz

// TMDB 绑定/预览/锁定（api/admin_scrape.py 的 items 段）。绑定写面
// 与第 4 步工人同源：apply 走 enrich Env 的 ApplyTmdbDetails /
// ApplyTmdbImages，落库走 enrich.SaveItem。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/douban"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/enrich"
	wtmdb "github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

func (s *Server) enrichEnv() *enrich.Env {
	sys := workers.NewSysConfig(s.pool)
	dc := douban.NewFromEnv(func(key, def string) string {
		if v := os.Getenv(key); v != "" {
			return v
		}
		return def
	}).WithSysConfig(sys)
	return enrich.NewEnv(s.pool, s.tmdb(), dc, s.msDeps(), sys, nil)
}

// bumpLibVersionTx 用 storeWriteDesc 落 bump（描述与 Python 一致）。
func (s *Server) bumpLibVersionTx(ctx context.Context, q webauth.Querier, libraryID int64) error {
	if libraryID == 0 {
		return nil
	}
	key := "items_dedup_version_lib_" + strconv.FormatInt(libraryID, 10)
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	_, err := s.storeWriteDesc(ctx, q,
		map[string]string{key: ts},
		map[string]string{key: "列表去重缓存数据版本号（写路径自动 bump，勿手改）"})
	return err
}

// ---- 条目行（绑定面前置读取） ----

type bindItem struct {
	ID             int64
	Name           string
	ItemType       string
	TmdbID         *string
	LibraryID      *int64
	MetadataLocked bool
	ManualUnbound  bool
}

func (s *Server) loadBindItem(ctx context.Context, itemID int64) (*bindItem, error) {
	var it bindItem
	var locked, unbound *bool
	err := s.pool.QueryRow(ctx, `
		SELECT id, name, item_type, tmdb_id, library_id,
		       metadata_locked, manual_unbound
		FROM emby_items WHERE id = $1`, itemID).Scan(
		&it.ID, &it.Name, &it.ItemType, &it.TmdbID, &it.LibraryID, &locked, &unbound)
	if err != nil {
		return nil, err
	}
	it.MetadataLocked = locked != nil && *locked
	it.ManualUnbound = unbound != nil && *unbound
	return &it, nil
}

var imdbIDRe = regexp.MustCompile(`^tt\d+$`)

func tmdbKindOf(itemType string) string {
	switch itemType {
	case "series", "season", "episode":
		return "series"
	}
	return "movie"
}

// pyIDText 把 TMDB id 值渲染成 str(int) 形态。
func pyIDText(v any) string {
	switch t := v.(type) {
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatInt(int64(t), 10)
	case int64:
		return strconv.FormatInt(t, 10)
	case string:
		return t
	}
	return ""
}

// pyIDValue 对齐 Python 候选 tmdb_id 的原始 JSON 数值形态：
// 数值型 id 输出数字字面量，字符串原样。
func pyIDValue(v any) any {
	txt := pyIDText(v)
	if txt != "" && pyIsDigit(txt) {
		return PyNum{Raw: txt}
	}
	return txt
}

func isTransientErr(err error) bool {
	var te *wtmdb.ErrTransient
	return errors.As(err, &te)
}

// tmdbDetailsOrErr 拉详情：瞬态 → 503 已写响应。
func (s *Server) tmdbDetails(w http.ResponseWriter, ctx context.Context,
	kind, tid string) (map[string]any, bool) {
	data, err := s.tmdb().Details(ctx, tid, kind)
	if err != nil {
		if isTransientErr(err) {
			writeDetail(w, http.StatusServiceUnavailable,
				"TMDB 暂时不可用（网络/限流），请稍后再试")
			return nil, false
		}
		s.acctSecDetail(w, err)
		return nil, false
	}
	return data, true
}

// ---- preview ----

func (s *Server) hTmdbPreview(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	itemID, ok := parseIntParam(w, params["item_id"], []any{"path", "item_id"})
	if !ok {
		return
	}
	tidRaw, present := r.URL.Query()["tmdb_id"]
	if !present || len(tidRaw) == 0 {
		writeFieldErrors(w, []fieldError{{typ: "missing",
			loc: []any{"query", "tmdb_id"}, msg: "Field required", input: nil}})
		return
	}
	ctx := r.Context()
	item, err := s.loadBindItem(ctx, itemID)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return
	}
	tid := strings.TrimSpace(tidRaw[0])
	if !pyIsDigit(tid) && !imdbIDRe.MatchString(tid) {
		writeDetail(w, http.StatusBadRequest, "TMDB ID 必须是数字，IMDb ID 以 tt 开头")
		return
	}
	cli := s.tmdb()
	if !cli.Configured(ctx) {
		writeDetail(w, http.StatusBadRequest, "未配置 TMDB Key，无法校验")
		return
	}
	kind := tmdbKindOf(item.ItemType)
	resolved, imdbID, herr := s.resolveExternalID2(ctx, tid, kind)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	tid = resolved
	data, ok := s.tmdbDetails(w, ctx, kind, tid)
	if !ok {
		return
	}
	if data == nil {
		writeDetail(w, http.StatusNotFound, "TMDB 上找不到 ID "+tid)
		return
	}
	title := mapStr(data, "name")
	if title == "" {
		title = mapStr(data, "title")
	}
	dateStr := mapStr(data, "first_air_date")
	if dateStr == "" {
		dateStr = mapStr(data, "release_date")
	}
	var year any
	if len(dateStr) >= 4 {
		year = dateStr[:4]
	}
	matches := title != "" && normName(title) == normName(item.Name)
	out := newPyObj().
		withKV("tmdb_id", tid).
		withKV("imdb_id", strOrNil(imdbID)).
		withKV("title", title).
		withKV("year", year).
		withKV("poster", strOrNil(strPtrEmpty(mapStr(data, "poster_path")))).
		withKV("current_name", item.Name).
		withKV("current_tmdb_id", strOrNil(item.TmdbID)).
		withKV("matches_current", matches)
	writeJSON(w, http.StatusOK, out)
}

func strPtrEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func mapStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

var normNameRe = regexp.MustCompile(`[\\\s:：·\-—_、,，!！?？~～'"“”‘’()（）]+`)

// normName 对齐 _norm_name。
func normName(s string) string {
	return normNameRe.ReplaceAllString(strings.ToLower(s), "")
}

// ---- bind ----

func (s *Server) hTmdbBind(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	itemID, ok := parseIntParam(w, params["item_id"], []any{"path", "item_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		defStrField("tmdb_id", "", 0, -1),
		boolField("verify", true),
		defStrField("mode", "missing", 0, -1),
	})
	if !ok {
		return
	}
	res, herr := s.bindTmdbCore(r.Context(), itemID,
		fields["tmdb_id"].(string), fields["verify"].(bool), fields["mode"].(string))
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// bindTmdbCore 是 bind_tmdb_id 的共享实现（identify-review 复用）。
// 返回响应对象或 httpError。
func (s *Server) bindTmdbCore(ctx context.Context, itemID int64,
	tmdbIDRaw string, verify bool, mode string) (*PyObj, *httpError) {
	fail := func(status int, detail string) (*PyObj, *httpError) {
		return nil, &httpError{Status: status, Detail: detail}
	}
	item, err := s.loadBindItem(ctx, itemID)
	if err != nil {
		return fail(http.StatusNotFound, "条目不存在")
	}
	switch item.ItemType {
	case "movie", "series", "season", "episode":
	default:
		return fail(http.StatusBadRequest, "不支持的条目类型："+item.ItemType)
	}
	mode = strings.TrimSpace(mode)
	if mode != "missing" && mode != "all" {
		return fail(http.StatusBadRequest, "mode 必须是 missing 或 all")
	}
	tid := strings.TrimSpace(tmdbIDRaw)
	env := s.enrichEnv()
	cli := s.tmdb()

	// ---- 解绑支 ----
	if tid == "" {
		before := "None"
		if item.TmdbID != nil {
			before = *item.TmdbID
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return nil, &httpError{Status: 500, Detail: err.Error()}
		}
		defer tx.Rollback(ctx)
		it, err := enrich.LoadItem(ctx, tx, itemID)
		if err != nil {
			return nil, &httpError{Status: 500, Detail: err.Error()}
		}
		it.Set("tmdb_id", nil)
		it.Set("last_scraped_at", nil)
		it.Set("metadata_source", nil)
		it.Set("enrich_status", "pending")
		it.Set("enrich_attempts", int64(0))
		it.Set("enrich_next_retry_at", nil)
		it.Set("metadata_locked", false)
		it.Set("manual_unbound", true)
		if err := enrich.SaveItem(ctx, tx, it); err != nil {
			return nil, &httpError{Status: 500, Detail: err.Error()}
		}
		if item.LibraryID != nil {
			if err := s.bumpLibVersionTx(ctx, tx, *item.LibraryID); err != nil {
				return nil, &httpError{Status: 500, Detail: err.Error()}
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, &httpError{Status: 500, Detail: err.Error()}
		}
		return newPyObj().
			withKV("success", true).
			withKV("unbound", true).
			withKV("item", newPyObj().
				withKV("id", item.ID).
				withKV("name", item.Name).
				withKV("item_type", item.ItemType)).
			withKV("notes", []any{"已解绑（原 TMDB " + before + "）并标记人工解绑：自动刮削不会再绑定，手动绑定可解除标记"}), nil
	}

	// ---- 绑定支 ----
	if !pyIsDigit(tid) && !imdbIDRe.MatchString(tid) {
		return fail(http.StatusBadRequest, "TMDB ID 必须是数字，IMDb ID 以 tt 开头")
	}
	kind := tmdbKindOf(item.ItemType)
	// resolve（IMDb → TMDB）：用独立的错误通道
	resolved, imdbID, rerr := s.resolveExternalID2(ctx, tid, kind)
	if rerr != nil {
		return nil, rerr
	}
	tid = resolved
	configured := cli.Configured(ctx)
	if mode == "all" && !configured {
		return fail(http.StatusBadRequest, "未配置 TMDB Key，全量刷新取不到数据")
	}
	notes := []any{}
	var data map[string]any
	if verify {
		if !configured {
			return fail(http.StatusBadRequest, "未配置 TMDB Key，无法校验")
		}
		d, derr := cli.Details(ctx, tid, kind)
		if derr != nil {
			if isTransientErr(derr) {
				return fail(http.StatusServiceUnavailable,
					"TMDB 暂时不可用（网络/限流），请稍后再试")
			}
			return nil, &httpError{Status: 500, Detail: derr.Error()}
		}
		data = d
		if data == nil {
			return fail(http.StatusNotFound, "TMDB 上找不到 ID "+tid+"，未绑定")
		}
		title := mapStr(data, "name")
		if title == "" {
			title = mapStr(data, "title")
		}
		notes = append(notes, "已校验："+title)
	}
	if imdbID != nil {
		notes = append(notes, "IMDb "+*imdbID+" → TMDB "+tid)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, &httpError{Status: 500, Detail: err.Error()}
	}
	defer tx.Rollback(ctx)
	it, err := enrich.LoadItem(ctx, tx, itemID)
	if err != nil {
		return nil, &httpError{Status: 500, Detail: err.Error()}
	}
	wasManualUnbound := it.Bool("manual_unbound")
	it.SetTmdbID(tid)
	it.Set("manual_unbound", false)
	now := nowNaive()
	it.Set("last_scraped_at", now)
	it.Set("metadata_source", "tmdb")
	if configured {
		if data == nil {
			d, derr := cli.Details(ctx, tid, kind)
			if derr == nil {
				data = d
			}
		}
		if data != nil {
			prewarmTmdbImages(ctx, cli, data)
			lib, _ := enrich.LoadLibrary(ctx, tx, it.Int("library_id"))
			textless := false
			if lib != nil {
				textless = lib.PosterTextlessFirst
			}
			if mode == "all" {
				for _, f := range []string{"overview", "community_rating",
					"genres", "aliases", "imdb_id", "primary_image_url",
					"backdrop_image_url", "poster_path", "backdrop_path"} {
					it.Set(f, nil)
				}
				env.ApplyTmdbDetails(ctx, it, data)
				notes = append(notes, "全量刷新：简介/评分/类型/别名已按 TMDB 重写")
				if env.ApplyTmdbImages(ctx, it, data, nil, textless) {
					notes = append(notes, "全量刷新：海报/背景图已按 TMDB 重写")
				}
			} else {
				if tmdbTextNeedsFill(it) {
					env.ApplyTmdbDetails(ctx, it, data)
					notes = append(notes, "补齐缺失的 TMDB 文字字段（IMDb/别名/简介/评分/类型/年份等）")
				}
				if it.PosterPath() == "" && it.PrimaryImageURL() == "" {
					if env.ApplyTmdbImages(ctx, it, data, nil, textless) {
						notes = append(notes, "补齐海报")
					}
				}
			}
		}
	}
	it.Set("enrich_status", "done")
	it.Set("enrich_attempts", int64(0))
	it.Set("enrich_next_retry_at", nil)
	it.Set("metadata_locked", true)
	notes = append(notes, "已锁定：自动刮削不再覆盖（解绑可解锁）")
	if wasManualUnbound {
		notes = append(notes, "已清除人工解绑标记（手动绑定生效）")
	}
	if err := enrich.SaveItem(ctx, tx, it); err != nil {
		return nil, &httpError{Status: 500, Detail: err.Error()}
	}
	if item.LibraryID != nil {
		if err := s.bumpLibVersionTx(ctx, tx, *item.LibraryID); err != nil {
			return nil, &httpError{Status: 500, Detail: err.Error()}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, &httpError{Status: 500, Detail: err.Error()}
	}
	return newPyObj().
		withKV("success", true).
		withKV("unbound", false).
		withKV("item", newPyObj().
			withKV("id", item.ID).
			withKV("name", item.Name).
			withKV("item_type", item.ItemType).
			withKV("tmdb_id", tid)).
		withKV("notes", notes), nil
}

// resolveExternalID2 是 resolveExternalID 的无 ResponseWriter 版。
func (s *Server) resolveExternalID2(ctx context.Context, tid, kind string) (string, *string, *httpError) {
	if !imdbIDRe.MatchString(tid) {
		return tid, nil, nil
	}
	payload, err := s.tmdb().FindByImdb(ctx, tid, "")
	if err != nil {
		return "", nil, &httpError{Status: 500, Detail: err.Error()}
	}
	primaryKey, secondaryKey := "movie_results", "tv_results"
	if kind == "series" {
		primaryKey, secondaryKey = "tv_results", "movie_results"
	}
	pick := func(key string) (string, bool) {
		if payload == nil {
			return "", false
		}
		arr, _ := payload[key].([]any)
		for _, row := range arr {
			if m, ok := row.(map[string]any); ok {
				if idv, has := m["id"]; has && idv != nil {
					return pyIDText(idv), true
				}
			}
		}
		return "", false
	}
	if id, ok := pick(primaryKey); ok {
		return id, &tid, nil
	}
	if id, ok := pick(secondaryKey); ok {
		return id, &tid, nil
	}
	return "", nil, &httpError{Status: http.StatusNotFound, Detail:
		"IMDb " + tid + " 在 TMDB 上找不到对应的条目"}
}

// tmdbTextNeedsFill 对齐 _tmdb_text_needs_fill。
func tmdbTextNeedsFill(it *enrich.Item) bool {
	if it.ImdbID() == "" {
		return true
	}
	if strings.TrimSpace(it.Str("aliases")) == "" {
		return true
	}
	if strings.TrimSpace(it.Overview()) == "" {
		return true
	}
	if it.Rating() == nil {
		return true
	}
	if strings.TrimSpace(it.Genres()) == "" {
		return true
	}
	if it.Year() == nil {
		return true
	}
	if it.TimePtr("premiere_date") == nil {
		return true
	}
	if it.Int("metadata_runtime_ticks") == 0 {
		return true
	}
	return false
}

// prewarmTmdbImages 对齐 prewarm_images(data)（开关关时零下载）。
func prewarmTmdbImages(ctx context.Context, cli *wtmdb.Client, data map[string]any) {
	if !enrich.PrewarmEnabled() {
		return
	}
	specs := wtmdb.ImageSpecs(cli.ImageBase(ctx), data)
	urls := make([]string, 0, len(specs))
	for _, sp := range specs {
		urls = append(urls, sp[1])
	}
	if len(urls) > 0 {
		enrich.Prewarm(ctx, urls)
	}
}

// ---- lock / unlock / get ----

func (s *Server) itemLockView(ctx context.Context, itemID int64) (*PyObj, *httpError) {
	item, err := s.loadBindItem(ctx, itemID)
	if err != nil {
		return nil, &httpError{Status: http.StatusNotFound, Detail: "条目不存在"}
	}
	return newPyObj().
		withKV("id", item.ID).
		withKV("name", item.Name).
		withKV("item_type", item.ItemType).
		withKV("tmdb_id", strOrNil(item.TmdbID)).
		withKV("metadata_locked", item.MetadataLocked).
		withKV("manual_unbound", item.ManualUnbound), nil
}

func (s *Server) hScrapeItemGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	itemID, ok := parseIntParam(w, params["item_id"], []any{"path", "item_id"})
	if !ok {
		return
	}
	view, herr := s.itemLockView(r.Context(), itemID)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("item", view))
}

func (s *Server) hScrapeItemLock(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.scrapeItemLockSet(w, r, params, true)
}

func (s *Server) hScrapeItemUnlock(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.scrapeItemLockSet(w, r, params, false)
}

func (s *Server) scrapeItemLockSet(w http.ResponseWriter, r *http.Request, params map[string]string, lock bool) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	itemID, ok := parseIntParam(w, params["item_id"], []any{"path", "item_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	if _, herr := s.itemLockView(ctx, itemID); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE emby_items SET metadata_locked = $2
		WHERE id = $1`, itemID, lock); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	view, herr := s.itemLockView(ctx, itemID)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("item", view))
}

// ---- tmdb/search ----

func (s *Server) hTmdbSearch(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	q := r.URL.Query().Get("q")
	if strings.TrimSpace(q) == "" {
		writeJSON(w, http.StatusOK, newPyObj().withKV("candidates", []any{}))
		return
	}
	kind := "series"
	if r.URL.Query().Get("kind") == "movie" {
		kind = "movie"
	}
	var year *int64
	if yv := r.URL.Query().Get("year"); yv != "" {
		if n, err := strconv.ParseInt(yv, 10, 64); err == nil {
			year = &n
		} else {
			writeFieldErrors(w, []fieldError{{typ: "int_parsing",
				loc:   []any{"query", "year"},
				msg:   "Input should be a valid integer, unable to parse string as an integer",
				input: yv}})
			return
		}
	}
	ctx := r.Context()
	hits := s.tmdb().SearchCandidates(ctx, q, kind, 10)
	candidates := []any{}
	for _, hit := range hits {
		title := mapStr(hit, "name")
		if title == "" {
			title = mapStr(hit, "title")
		}
		dateStr := mapStr(hit, "first_air_date")
		if dateStr == "" {
			dateStr = mapStr(hit, "release_date")
		}
		var yearOut any
		if len(dateStr) >= 4 && pyIsDigit(dateStr[:4]) {
			yearOut = dateStr[:4]
		}
		if year != nil {
			want := strconv.FormatInt(*year, 10)
			if yearOut != want {
				continue
			}
		}
		mediaType := mapStr(hit, "media_type")
		if mediaType == "" {
			if kind == "series" {
				mediaType = "tv"
			} else {
				mediaType = "movie"
			}
		}
		overview := mapStr(hit, "overview")
		candidates = append(candidates, newPyObj().
			withKV("tmdb_id", pyIDValue(hit["id"])).
			withKV("title", title).
			withKV("year", yearOut).
			withKV("overview", truncateRunesBiz(overview, 200)).
			withKV("poster_path", strOrNil(strPtrEmpty(mapStr(hit, "poster_path")))).
			withKV("media_type", mediaType))
	}
	writeJSON(w, http.StatusOK, newPyObj().withKV("candidates", candidates))
}
