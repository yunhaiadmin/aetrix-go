package biz

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"

	"github.com/yunhaiadmin/aetrix-go/internal/libsettings"
)

// 本文件是「媒体库设置」功能（2026-12-04 立项，#111 分区版，
// 本批扩到片库）：GET/PUT /api/user/media-library/settings。
// 用户可 (1) 选默认主题（两套首页集合预设：影视 / 动漫）；
// (2) 对当前主题下的集合逐个显隐、排序。集合分两类（出参
// kind 字段）：section＝首页分区（emby_home_sections 的 enabled
// 行），library＝片库（emby_libraries 的 enabled 行，key 为
// "library:<id>"、title 为库名）。设置按用户存
// user_library_settings；主题注册表、设置读取、片库主题分类与
// canonical 排序口径都在 internal/libsettings 一处实现，
// readapi/proto 的 Views 供数共用同一份，不另造第二套。
//
// 生效面：分区与片库的主题/显隐只在首页呈现生效（分区经
// home/sections、片库经 Emby 协议 Views 在请求带
// ApplyLibrarySettings 时应用，见 readapi）；片库排序已
// 合并为全 Views 出口统一生效（用户存序在前、其余默认
// 序，见 readapi library_settings.go）。隐藏≠禁用：隐藏
// 只影响首页呈现，不改任何库的可用性。
// 鉴权与本组其余 /api/user/media-library/* 一致
// （requirePortalUser）。

// ---- 主题与映射（口径在 libsettings，本文件只留分区侧薄封装） ----

// libraryTheme / libraryThemes / validLibraryTheme 是
// libsettings 主题注册表的别名（#111 以来的本包引用面）。
type libraryTheme = libsettings.Theme

var libraryThemes = libsettings.Themes

const defaultLibraryTheme = libsettings.DefaultTheme

func validLibraryTheme(key string) bool { return libsettings.ValidTheme(key) }

// sectionInTheme 判断分区是否属于某主题（口径见
// libsettings.SectionInTheme）。
func sectionInTheme(sec *homeSectionRow, theme string) bool {
	return libsettings.SectionInTheme(sec.Key, theme)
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

// canonicalLibraries 取 enabled 片库的 canonical 清单：DB 序
// （id 升序）之上叠 libsettings.SortCanonical（默认序），
// 保证设置页默认序与 Views 默认呈现序一致。
func (s *Server) canonicalLibraries(ctx context.Context) ([]libsettings.LibraryRef, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, name, COALESCE(kind, ''), COALESCE(is_virtual, false),
			COALESCE(sort_order, 0)
		 FROM emby_libraries WHERE is_enabled IS TRUE ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []libsettings.LibraryRef{}
	for rows.Next() {
		var lib libsettings.LibraryRef
		if err := rows.Scan(&lib.ID, &lib.Name, &lib.Kind, &lib.IsVirtual, &lib.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, lib)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	libsettings.SortCanonical(out)
	return out, nil
}

// ---- 存储 ----

// librarySectionPref / librarySettings 是 libsettings 侧
// Pref / Settings 的别名（落库 JSON 与读出形态只有一份定义）。
type librarySectionPref = libsettings.Pref
type librarySettings = libsettings.Settings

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

func isUndefinedTable(err error) bool { return libsettings.IsUndefinedTable(err) }

// loadLibrarySettings 读用户设置（实现在 libsettings.Load，
// biz 与 readapi/proto 共用同一份读取口径）。
func (s *Server) loadLibrarySettings(ctx context.Context, userID int64) (*librarySettings, error) {
	return libsettings.Load(ctx, s.pool, userID)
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

// effectivePref 取集合在某主题下的有效显隐/排序（实现在
// libsettings.EffectivePref）。
func effectivePref(prefs []librarySectionPref, key string, defaultSort int64) (bool, int64) {
	return libsettings.EffectivePref(prefs, key, defaultSort)
}

// libraryEntryView 是设置页清单的一条：分区与片库混排后的
// 有效视图。默认排序口径：分区在前、片库在后（各自 canonical
// 序），默认 sort = 合并序号——老设置里没有片库条目时，片库
// 因此默认全显、按默认序排在分区之后。
type libraryEntryView struct {
	Key     string
	Kind    string // "section" | "library"
	Title   string
	Visible bool
	Sort    int64
	idx     int // 合并 canonical 序号（排序稳定键）
}

// themeEntries 合并出某主题的完整清单（分区＋归属该主题的
// 片库），按 (sort, 合并序号) 升序。
func themeEntries(canonical []*homeSectionRow, libs []libsettings.LibraryRef,
	classOf map[int64]string, theme string, prefs []librarySectionPref) []libraryEntryView {
	views := []libraryEntryView{}
	idx := 0
	for _, sec := range themeSections(canonical, theme) {
		vis, srt := effectivePref(prefs, sec.Key, int64(idx))
		views = append(views, libraryEntryView{
			Key: sec.Key, Kind: "section", Title: sec.Title,
			Visible: vis, Sort: srt, idx: idx,
		})
		idx++
	}
	for _, lib := range libs {
		if !libsettings.LibraryInTheme(classOf, lib, theme) {
			continue
		}
		key := libsettings.LibraryKey(lib.ID)
		vis, srt := effectivePref(prefs, key, int64(idx))
		views = append(views, libraryEntryView{
			Key: key, Kind: "library", Title: lib.Name,
			Visible: vis, Sort: srt, idx: idx,
		})
		idx++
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
// 与现状逐字一致）。片库不在此端点管辖内（走 Views）。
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

// librarySettingsResponse 组装 GET/PUT 的同形状出参：
// sections 是当前主题的合并清单（分区＋片库，带 kind）。
func librarySettingsResponse(canonical []*homeSectionRow, libs []libsettings.LibraryRef,
	classOf map[int64]string, st *librarySettings) *PyObj {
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
	for _, v := range themeEntries(canonical, libs, classOf, st.DefaultTheme, st.Doc[st.DefaultTheme]) {
		so := newPyObj()
		so.Set("key", v.Key)
		so.Set("kind", v.Kind)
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
	canonical, libs, classOf, st, ok := s.librarySettingsState(w, ctx, user.ID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, librarySettingsResponse(canonical, libs, classOf, st))
}

// librarySettingsState 取 canonical 分区、片库、片库分类与
// 用户设置（失败已写响应）。
func (s *Server) librarySettingsState(w http.ResponseWriter, ctx context.Context, userID int64) (
	[]*homeSectionRow, []libsettings.LibraryRef, map[int64]string, *librarySettings, bool) {
	if err := s.ensureLibrarySettingsTable(ctx); err != nil {
		s.log.Error("library settings ensure table failed", "error", err)
		writeInternalError(w, "library_settings_ensure_table_failed")
		return nil, nil, nil, nil, false
	}
	canonical, err := s.ensureSections(ctx)
	if err != nil {
		s.log.Error("library settings ensure sections failed", "error", err)
		writeInternalError(w, "library_settings_ensure_sections_failed")
		return nil, nil, nil, nil, false
	}
	libs, err := s.canonicalLibraries(ctx)
	if err != nil {
		s.log.Error("library settings load libraries failed", "error", err)
		writeInternalError(w, "library_settings_load_libraries_failed")
		return nil, nil, nil, nil, false
	}
	classOf, err := s.libClass.Themes(ctx, s.pool, libs)
	if err != nil {
		s.log.Error("library settings classify libraries failed", "error", err)
		writeInternalError(w, "library_settings_classify_libraries_failed")
		return nil, nil, nil, nil, false
	}
	st, err := s.loadLibrarySettings(ctx, userID)
	if err != nil {
		s.log.Error("library settings load failed", "error", err)
		writeInternalError(w, "library_settings_load_failed")
		return nil, nil, nil, nil, false
	}
	return canonical, libs, classOf, st, true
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
// 所属主题的 key（含片库 key）、key 重复、字段类型不符、body
// 不是合法 JSON 对象。sections 字段缺失时只改主题。
// 保存后返回与 GET 同形状的最新结果（主题 = 新 default_theme）。
func (s *Server) hLibrarySettingsPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	canonical, libs, classOf, st, ok := s.librarySettingsState(w, ctx, user.ID)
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
		// 合法 key 集 = sectionsTheme 的合并清单（分区＋片库），
		// 默认 sort = 合并序号。
		entries := themeEntries(canonical, libs, classOf, sectionsTheme, nil)
		themeIdx := map[string]int64{}
		for _, e := range entries {
			themeIdx[e.Key] = int64(e.idx)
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
		// 补齐未提交的集合为默认（全显、合并序号），落库即完整清单。
		for _, e := range entries {
			if !seen[e.Key] {
				prefs = append(prefs, librarySectionPref{
					Key: e.Key, Visible: true, Sort: int64(e.idx),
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
		writeInternalError(w, "library_settings_save_failed")
		return
	}
	writeJSON(w, http.StatusOK, librarySettingsResponse(canonical, libs, classOf, st))
}
