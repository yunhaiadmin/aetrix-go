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
// 后扩到片库）：GET/PUT /api/user/media-library/settings。
// 用户对集合逐个显隐、排序。集合分两类（出参 kind 字段）：
// section＝首页分区（emby_home_sections 的 enabled 行），
// library＝片库（emby_libraries 的 enabled 行，key 为
// "library:<id>"、title 为库名）。设置按用户存
// user_library_settings 一份扁平清单；设置读取与 canonical
// 排序口径都在 internal/libsettings 一处实现，readapi/proto
// 的 Views 供数共用同一份，不另造第二套。
//
// 2026-12-15 用户拍板两项：①删「默认主题」（影视/动漫），
// 首页恒全库呈现；②片库隐藏扩到第三方客户端——Views 全出口
// 过滤 visible=false 的片库（管理员豁免，见 readapi
// library_settings.go）。分区显隐仍只管首页呈现（经
// home/sections）。隐藏≠禁用：不改任何库的可用性，播放直达
// 与搜索口径不动（货架严、搜索宽、直达放行）。
// 鉴权与本组其余 /api/user/media-library/* 一致
// （requirePortalUser）。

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

// librarySettingsDDL 建表口径：每个 NOT NULL 列都有 DB 默认值兜底。
// default_theme 列是默认主题时期的存量列，现行代码只在读旧形态
// 文档合并时用它定优先级（libsettings.Load），不再写入；新表
// 保留该列使新旧部署读口径一致。
const librarySettingsDDL = `CREATE TABLE IF NOT EXISTS user_library_settings (
	user_id bigint PRIMARY KEY,
	default_theme text NOT NULL DEFAULT 'film',
	sections jsonb NOT NULL DEFAULT '[]'::jsonb,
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

// saveLibrarySettings 整行 upsert（created_at 只在插入时写；
// sections 写扁平数组，default_theme 列不再写、靠 DB 默认值）。
func (s *Server) saveLibrarySettings(ctx context.Context, userID int64, st *librarySettings) error {
	prefs := st.Prefs
	if prefs == nil {
		prefs = []librarySectionPref{}
	}
	raw, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	now := nowNaive()
	_, err = s.pool.Exec(ctx,
		`INSERT INTO user_library_settings
			(user_id, sections, created_at, updated_at)
		 VALUES ($1, $2, $3, $3)
		 ON CONFLICT (user_id) DO UPDATE SET
			sections = EXCLUDED.sections,
			updated_at = EXCLUDED.updated_at`,
		userID, raw, now)
	return err
}

// ---- 合并（canonical × 用户设置 → 有效清单） ----

// effectivePref 取集合的有效显隐/排序（实现在
// libsettings.EffectivePref）。
func effectivePref(prefs []librarySectionPref, key string, defaultSort int64) (bool, int64) {
	return libsettings.EffectivePref(prefs, key, defaultSort)
}

// libraryEntryView 是设置页清单的一条：分区与片库混排后的
// 有效视图。默认排序口径：分区在前、片库在后（各自 canonical
// 序），默认 sort = 合并序号。
type libraryEntryView struct {
	Key     string
	Kind    string // "section" | "library"
	Title   string
	Visible bool
	Sort    int64
	idx     int // 合并 canonical 序号（排序稳定键）
}

// settingEntries 合并出完整清单（全部分区＋全部片库），
// 按 (sort, 合并序号) 升序。
func settingEntries(canonical []*homeSectionRow, libs []libsettings.LibraryRef,
	prefs []librarySectionPref) []libraryEntryView {
	views := []libraryEntryView{}
	idx := 0
	for _, sec := range canonical {
		vis, srt := effectivePref(prefs, sec.Key, int64(idx))
		views = append(views, libraryEntryView{
			Key: sec.Key, Kind: "section", Title: sec.Title,
			Visible: vis, Sort: srt, idx: idx,
		})
		idx++
	}
	for _, lib := range libs {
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
// 滤掉 visible=false、按有效 sort 升序，并把 Position 改写为
// 有效 sort（无设置的用户不走这里，与现状逐字一致）。
// 片库不在此端点管辖内（走 Views）。
func applyUserSections(canonical []*homeSectionRow, st *librarySettings) []*homeSectionRow {
	type entry struct {
		sec  *homeSectionRow
		sort int64
		idx  int
	}
	entries := []entry{}
	for i, sec := range canonical {
		vis, srt := effectivePref(st.Prefs, sec.Key, int64(i))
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
// sections 是完整合并清单（分区＋片库，带 kind）。
func librarySettingsResponse(canonical []*homeSectionRow, libs []libsettings.LibraryRef,
	st *librarySettings) *PyObj {
	out := newPyObj()
	list := []any{}
	for _, v := range settingEntries(canonical, libs, st.Prefs) {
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
	canonical, libs, st, ok := s.librarySettingsState(w, ctx, user.ID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, librarySettingsResponse(canonical, libs, st))
}

// librarySettingsState 取 canonical 分区、片库与用户设置
// （失败已写响应）。
func (s *Server) librarySettingsState(w http.ResponseWriter, ctx context.Context, userID int64) (
	[]*homeSectionRow, []libsettings.LibraryRef, *librarySettings, bool) {
	if err := s.ensureLibrarySettingsTable(ctx); err != nil {
		s.log.Error("library settings ensure table failed", "error", err)
		writeInternalError(w, "library_settings_ensure_table_failed")
		return nil, nil, nil, false
	}
	canonical, err := s.ensureSections(ctx)
	if err != nil {
		s.log.Error("library settings ensure sections failed", "error", err)
		writeInternalError(w, "library_settings_ensure_sections_failed")
		return nil, nil, nil, false
	}
	libs, err := s.canonicalLibraries(ctx)
	if err != nil {
		s.log.Error("library settings load libraries failed", "error", err)
		writeInternalError(w, "library_settings_load_libraries_failed")
		return nil, nil, nil, false
	}
	st, err := s.loadLibrarySettings(ctx, userID)
	if err != nil {
		s.log.Error("library settings load failed", "error", err)
		writeInternalError(w, "library_settings_load_failed")
		return nil, nil, nil, false
	}
	return canonical, libs, st, true
}

const maxLibrarySettingsBytes = 16 * 1024

type librarySettingsPutBody struct {
	Sections *[]struct {
		Key     string `json:"key"`
		Visible *bool  `json:"visible"`
		Sort    *int64 `json:"sort"`
	} `json:"sections"`
}

// hLibrarySettingsPut 对齐 PUT /api/user/media-library/settings。
// 非法口径（一律 400，测试钉死）：sections 含未知 key、key
// 重复、字段类型不符、body 不是合法 JSON 对象。sections 字段
// 缺失时不改动、直接回当前清单。旧客户端带的 default_theme /
// sections_theme 字段忽略（默认主题已删）。
// 保存后返回与 GET 同形状的最新结果。
func (s *Server) hLibrarySettingsPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := s.requirePortalUser(w, r)
	if user == nil {
		return
	}
	canonical, libs, st, ok := s.librarySettingsState(w, ctx, user.ID)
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
	if body.Sections != nil {
		// 合法 key 集 = 完整合并清单（分区＋片库），
		// 默认 sort = 合并序号。
		entries := settingEntries(canonical, libs, nil)
		idxOf := map[string]int64{}
		for _, e := range entries {
			idxOf[e.Key] = int64(e.idx)
		}
		seen := map[string]bool{}
		prefs := make([]librarySectionPref, 0, len(*body.Sections))
		for _, e := range *body.Sections {
			idx, known := idxOf[e.Key]
			if !known {
				writeDetail(w, http.StatusBadRequest, "sections 含未知 key："+e.Key)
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
		st.Prefs = prefs
	}
	st.Found = true
	if err := s.saveLibrarySettings(ctx, user.ID, st); err != nil {
		s.log.Error("library settings save failed", "error", err)
		writeInternalError(w, "library_settings_save_failed")
		return
	}
	writeJSON(w, http.StatusOK, librarySettingsResponse(canonical, libs, st))
}
