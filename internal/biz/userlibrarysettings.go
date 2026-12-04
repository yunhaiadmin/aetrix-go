package biz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 本文件是「媒体库设置」新功能（2026-12-04 立项）：
// GET/PUT /api/user/media-library/settings。
// 用户可 (1) 选默认主题（两套首页分区预设：影视 / 动漫）；
// (2) 对当前主题下的分区（首页分区，即 emby_home_sections 的
// enabled 行）逐个显隐、排序。设置按用户存 user_library_settings，
// GET /api/user/media-library/home/sections 按设置呈现。
// 鉴权与本组其余 /api/user/media-library/* 一致（requirePortalUser）。

// ---- 主题与分区映射 ----

// libraryTheme 是主题注册表（契约固定两套，顺序即出参顺序）。
type libraryTheme struct {
	Key   string
	Title string
}

var libraryThemes = []libraryTheme{
	{Key: "film", Title: "影视"},
	{Key: "anime", Title: "动漫"},
}

const defaultLibraryTheme = "film"

func validLibraryTheme(key string) bool {
	for _, t := range libraryThemes {
		if t.Key == key {
			return true
		}
	}
	return false
}

// genericSectionKeys 是与来源库无关的通用分区：继续观看的供数是
// 用户本人的 resume、最近更新的供数跨全部 enabled 库，两者都
// 不绑定某个来源库，故两套主题都包含。
// 映射口径（分区表 emby_home_sections 只有 key/title/provider/
// position/enabled，没有来源库字段，推导只能到这一层）：
//   - 通用分区 → 两套主题；
//   - 其余分区 → 只归「影视」（主题定义即影视＝其余集合）。
//
// 现有分区全集只有上面两个通用分区，故当前两套主题的分区全集
// 相同；将来若新增绑定来源库的分区，在 sectionInTheme 一处扩展。
var genericSectionKeys = map[string]bool{
	"continue_watching": true,
	"recently_updated":  true,
}

// sectionInTheme 判断分区是否属于某主题。
func sectionInTheme(sec *homeSectionRow, theme string) bool {
	if genericSectionKeys[sec.Key] {
		return true
	}
	return theme == defaultLibraryTheme
}

// themeSections 取某主题下的分区（保持 canonical 顺序）。
func themeSections(canonical []*homeSectionRow, theme string) []*homeSectionRow {
	out := []*homeSectionRow{}
	for _, sec := range canonical {
		if sectionInTheme(sec, theme) {
			out = append(out, sec)
		}
	}
	return out
}

// ---- 存储 ----

// librarySectionPref 是用户对单个分区的显隐/排序设置。
type librarySectionPref struct {
	Key     string `json:"key"`
	Visible bool   `json:"visible"`
	Sort    int64  `json:"sort"`
}

// librarySettings 是 user_library_settings 一行的读出形态。
// Doc 是 {"<theme>": [pref, ...]}，只存用户保存过的主题。
type librarySettings struct {
	DefaultTheme string
	Doc          map[string][]librarySectionPref
	Found        bool
}

// librarySettingsDDL 建表口径：每个 NOT NULL 列都有 DB 默认值兜底，
// 写入方（saveLibrarySettings）同时显式写 default_theme/sections/
// created_at/updated_at，不留无写方的 NOT NULL 列。
const librarySettingsDDL = `CREATE TABLE IF NOT EXISTS user_library_settings (
	user_id bigint PRIMARY KEY,
	default_theme text NOT NULL DEFAULT 'film',
	sections jsonb NOT NULL DEFAULT '{}'::jsonb,
	created_at timestamp NOT NULL DEFAULT now(),
	updated_at timestamp NOT NULL DEFAULT now()
)`

// ensureLibrarySettingsTable 幂等建表（与 ensureSections 的
// 运行时补齐同口径：仓内无迁移运行器，新表靠此自愈，部署侧
// 另有 deploy/migrations 下的同名 DDL 存档）。
func (s *Server) ensureLibrarySettingsTable(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, librarySettingsDDL)
	return err
}

func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// loadLibrarySettings 读用户设置。无行、或表尚不存在（部署未建表
// 时 home/sections 必须照常工作）→ Found=false 且不报错。
func (s *Server) loadLibrarySettings(ctx context.Context, userID int64) (*librarySettings, error) {
	st := &librarySettings{DefaultTheme: defaultLibraryTheme, Doc: map[string][]librarySectionPref{}}
	var raw []byte
	err := s.pool.QueryRow(ctx,
		`SELECT default_theme, sections FROM user_library_settings
		 WHERE user_id = $1`, userID).Scan(&st.DefaultTheme, &raw)
	if err == pgx.ErrNoRows || isUndefinedTable(err) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.Found = true
	if !validLibraryTheme(st.DefaultTheme) {
		st.DefaultTheme = defaultLibraryTheme
	}
	if len(raw) > 0 {
		doc := map[string][]librarySectionPref{}
		if jerr := json.Unmarshal(raw, &doc); jerr == nil && doc != nil {
			st.Doc = doc
		}
	}
	return st, nil
}

// saveLibrarySettings 整行 upsert（created_at 只在插入时写）。
func (s *Server) saveLibrarySettings(ctx context.Context, userID int64, st *librarySettings) error {
	raw, err := json.Marshal(st.Doc)
	if err != nil {
		return err
	}
	now := nowNaive()
	_, err = s.pool.Exec(ctx,
		`INSERT INTO user_library_settings
			(user_id, default_theme, sections, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $4)
		 ON CONFLICT (user_id) DO UPDATE SET
			default_theme = EXCLUDED.default_theme,
			sections = EXCLUDED.sections,
			updated_at = EXCLUDED.updated_at`,
		userID, st.DefaultTheme, raw, now)
	return err
}

// ---- 合并（canonical × 用户设置 → 有效清单） ----

// effectivePref 取分区在某主题下的有效显隐/排序：有用户设置用
// 用户的，没有则默认全显、sort = 主题内 canonical 序号。
func effectivePref(prefs []librarySectionPref, key string, defaultSort int64) (bool, int64) {
	for _, p := range prefs {
		if p.Key == key {
			return p.Visible, p.Sort
		}
	}
	return true, defaultSort
}

type librarySectionView struct {
	Key     string
	Title   string
	Visible bool
	Sort    int64
	idx     int // canonical 主题内序号（排序稳定键）
}

// themeSectionViews 合并出某主题的设置页清单（含隐藏项），
// 按 (sort, canonical 序号) 升序。
func themeSectionViews(canonical []*homeSectionRow, theme string, prefs []librarySectionPref) []librarySectionView {
	secs := themeSections(canonical, theme)
	views := make([]librarySectionView, 0, len(secs))
	for i, sec := range secs {
		vis, srt := effectivePref(prefs, sec.Key, int64(i))
		views = append(views, librarySectionView{
			Key: sec.Key, Title: sec.Title, Visible: vis, Sort: srt, idx: i,
		})
	}
	sort.SliceStable(views, func(a, b int) bool {
		if views[a].Sort != views[b].Sort {
			return views[a].Sort < views[b].Sort
		}
		return views[a].idx < views[b].idx
	})
	return views
}

// applyUserSections 把用户设置应用到 home/sections 的呈现：
// 只留当前主题分区、滤掉 visible=false、按有效 sort 升序，
// 并把 Position 改写为有效 sort（无设置的用户不走这里，
// 与现状逐字一致）。
func applyUserSections(canonical []*homeSectionRow, st *librarySettings) []*homeSectionRow {
	secs := themeSections(canonical, st.DefaultTheme)
	prefs := st.Doc[st.DefaultTheme]
	type entry struct {
		sec  *homeSectionRow
		sort int64
		idx  int
	}
	entries := []entry{}
	for i, sec := range secs {
		vis, srt := effectivePref(prefs, sec.Key, int64(i))
		if !vis {
			continue
		}
		entries = append(entries, entry{sec: sec, sort: srt, idx: i})
	}
	sort.SliceStable(entries, func(a, b int) bool {
		if entries[a].sort != entries[b].sort {
			return entries[a].sort < entries[b].sort
		}
		return entries[a].idx < entries[b].idx
	})
	out := make([]*homeSectionRow, 0, len(entries))
	for _, e := range entries {
		cp := *e.sec
		cp.Position = e.sort
		out = append(out, &cp)
	}
	return out
}

// ---- handler ----

// librarySettingsResponse 组装 GET/PUT 的同形状出参。
func librarySettingsResponse(canonical []*homeSectionRow, st *librarySettings) *PyObj {
	out := newPyObj()
	out.Set("default_theme", st.DefaultTheme)
	themes := []any{}
	for _, t := range libraryThemes {
		to := newPyObj()
		to.Set("key", t.Key)
		to.Set("title", t.Title)
		themes = append(themes, to)
	}
	out.Set("themes", themes)
	list := []any{}
	for _, v := range themeSectionViews(canonical, st.DefaultTheme, st.Doc[st.DefaultTheme]) {
		so := newPyObj()
		so.Set("key", v.Key)
		so.Set("title", v.Title)
		so.Set("visible", v.Visible)
		so.Set("sort", v.Sort)
		list = append(list, so)
	}
	out.Set("sections", list)
	return out
}

// hLibrarySettingsGet 对齐 GET /api/user/media-library/settings。
func (s *Server) hLibrarySettingsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	canonical, st, ok := s.librarySettingsState(w, ctx, user.ID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, librarySettingsResponse(canonical, st))
}

// librarySettingsState 取 canonical 分区与用户设置（失败已写响应）。
func (s *Server) librarySettingsState(w http.ResponseWriter, ctx context.Context, userID int64) ([]*homeSectionRow, *librarySettings, bool) {
	if err := s.ensureLibrarySettingsTable(ctx); err != nil {
		s.log.Error("library settings ensure table failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return nil, nil, false
	}
	canonical, err := s.ensureSections(ctx)
	if err != nil {
		s.log.Error("library settings ensure sections failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return nil, nil, false
	}
	st, err := s.loadLibrarySettings(ctx, userID)
	if err != nil {
		s.log.Error("library settings load failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return nil, nil, false
	}
	return canonical, st, true
}

const maxLibrarySettingsBytes = 16 * 1024

type librarySettingsPutBody struct {
	DefaultTheme  string  `json:"default_theme"`
	SectionsTheme *string `json:"sections_theme"`
	Sections      *[]struct {
		Key     string `json:"key"`
		Visible *bool  `json:"visible"`
		Sort    *int64 `json:"sort"`
	} `json:"sections"`
}

// hLibrarySettingsPut 对齐 PUT /api/user/media-library/settings。
// sections_theme（可选）：标明本批 sections 属于哪个主题——前端
// 切主题时 PUT 同时带新 default_theme 与「切换前主题」的 sections，
// sections 按 sections_theme 保存、default_theme 更新为新值；
// 缺省 sections_theme 时 sections 按 default_theme 保存。
// 非法口径（一律 400，测试钉死）：default_theme 缺失或不在注册表、
// sections_theme 不在注册表、sections 含未知 key、含不属于其
// 所属主题的 key、key 重复、字段类型不符、body 不是合法 JSON
// 对象。sections 字段缺失时只改主题。
// 保存后返回与 GET 同形状的最新结果（主题 = 新 default_theme）。
func (s *Server) hLibrarySettingsPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	canonical, st, ok := s.librarySettingsState(w, ctx, user.ID)
	if !ok {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxLibrarySettingsBytes+1))
	if err != nil || len(raw) > maxLibrarySettingsBytes {
		writeDetail(w, http.StatusBadRequest, "设置内容过大或读取失败")
		return
	}
	var body librarySettingsPutBody
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&body); err != nil {
		writeDetail(w, http.StatusBadRequest, "设置不是合法 JSON")
		return
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		writeDetail(w, http.StatusBadRequest, "设置不是合法 JSON")
		return
	}
	if !validLibraryTheme(body.DefaultTheme) {
		writeDetail(w, http.StatusBadRequest, "default_theme 不合法")
		return
	}
	theme := body.DefaultTheme
	// sections 的所属主题：sections_theme 优先，缺省 = default_theme。
	sectionsTheme := theme
	if body.SectionsTheme != nil {
		if !validLibraryTheme(*body.SectionsTheme) {
			writeDetail(w, http.StatusBadRequest, "sections_theme 不合法")
			return
		}
		sectionsTheme = *body.SectionsTheme
	}
	if body.Sections != nil {
		secs := themeSections(canonical, sectionsTheme)
		themeIdx := map[string]int64{}
		for i, sec := range secs {
			themeIdx[sec.Key] = int64(i)
		}
		seen := map[string]bool{}
		prefs := make([]librarySectionPref, 0, len(*body.Sections))
		for _, e := range *body.Sections {
			idx, inTheme := themeIdx[e.Key]
			if !inTheme {
				writeDetail(w, http.StatusBadRequest, "sections 含未知或不属于该主题的 key："+e.Key)
				return
			}
			if seen[e.Key] {
				writeDetail(w, http.StatusBadRequest, "sections key 重复："+e.Key)
				return
			}
			seen[e.Key] = true
			pref := librarySectionPref{Key: e.Key, Visible: true, Sort: idx}
			if e.Visible != nil {
				pref.Visible = *e.Visible
			}
			if e.Sort != nil {
				pref.Sort = *e.Sort
			}
			prefs = append(prefs, pref)
		}
		// 补齐未提交的分区为默认（全显、主题内序号），落库即完整清单。
		for i, sec := range secs {
			if !seen[sec.Key] {
				prefs = append(prefs, librarySectionPref{
					Key: sec.Key, Visible: true, Sort: int64(i),
				})
			}
		}
		if st.Doc == nil {
			st.Doc = map[string][]librarySectionPref{}
		}
		st.Doc[sectionsTheme] = prefs
	}
	st.DefaultTheme = theme
	st.Found = true
	if err := s.saveLibrarySettings(ctx, user.ID, st); err != nil {
		s.log.Error("library settings save failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	writeJSON(w, http.StatusOK, librarySettingsResponse(canonical, st))
}
