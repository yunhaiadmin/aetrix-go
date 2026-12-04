package readapi

import (
	"context"
	"sort"

	"github.com/yunhaiadmin/aetrix-go/internal/libsettings"
)

// 本文件是「媒体库设置」在 Views 供数面的应用（设置口径与
// 分类/排序的唯一实现在 internal/libsettings，biz 设置端点
// 共用同一份；本文件不另造第二套设置读取）。
//
// 生效条件：请求带 ApplyLibrarySettings=true（首页片库行专用
// 的显式 opt-in，前端 embyProtocol.getViews 在首页腿传此参）。
// 不带参的请求——片库索引页、库内页、第三方 Emby 客户端——
// 与现状逐字一致。隐藏≠禁用：本应用只滤本请求的库行并按
// 用户 sort 排序，不改任何库的可用性。
//
// 应用口径（与 biz 设置页合并清单同构）：只保留用户默认主题
// 的片库（主题分类见 libsettings.Classifier）、滤掉
// visible=false、按有效 sort 升序；有效 sort 缺省 = 主题内
// 分区数 + 主题内片库 canonical 序号（与设置页「分区在前、
// 片库在后」的默认合并序一致）。分区行走 home/sections 另一
// 条路径，两段各自段内生效（首页模板固定前后两段）。
// 任一步失败（设置读取/分类/分区计数）只记日志并原样返回
// 未应用的清单——Views 是首页主供数，绝不因设置陪葬。

// applyUserLibrarySettings 把用户媒体库设置应用到 Views 的
// 可见库清单。libs 是 enabled 且已按 L4 库设序排好的 canonical
// 清单（visible 的来源全集）；visible 是其经过权限/开关过滤
// 后的子集，本函数保持 viewLib 的其余字段不变。
func (s *Server) applyUserLibrarySettings(ctx context.Context, user *User,
	libs []*Library, visible []viewLib) []viewLib {
	st, err := libsettings.Load(ctx, s.store.pool, user.ID)
	if err != nil {
		s.log.Error("views library settings load failed", "error", err)
		return visible
	}
	if !st.Found {
		return visible
	}
	refs := make([]libsettings.LibraryRef, 0, len(libs))
	for _, lib := range libs {
		refs = append(refs, libsettings.LibraryRef{
			ID: lib.ID, Name: lib.Name, Kind: lib.Kind,
			IsVirtual: lib.IsVirtual, SortOrder: lib.SortOrder,
		})
	}
	classOf, err := s.libClass.Themes(ctx, s.store.pool, refs)
	if err != nil {
		s.log.Error("views library settings classify failed", "error", err)
		return visible
	}
	sectionCount, err := s.themeSectionCount(ctx, st.DefaultTheme)
	if err != nil {
		s.log.Error("views library settings section count failed", "error", err)
		return visible
	}
	// 主题内片库的有效（显隐, sort）：序号按 canonical 序。
	type libPref struct {
		vis  bool
		sort int64
		idx  int
	}
	prefs := st.Doc[st.DefaultTheme]
	byID := map[int64]libPref{}
	themeIdx := 0
	for _, lib := range libs {
		if classOf[lib.ID] != st.DefaultTheme {
			continue
		}
		vis, srt := libsettings.EffectivePref(prefs,
			libsettings.LibraryKey(lib.ID), int64(sectionCount+themeIdx))
		byID[lib.ID] = libPref{vis: vis, sort: srt, idx: themeIdx}
		themeIdx++
	}
	type entry struct {
		vl   viewLib
		sort int64
		idx  int
	}
	entries := []entry{}
	for _, vl := range visible {
		p, ok := byID[vl.lib.ID]
		if !ok || !p.vis {
			continue
		}
		entries = append(entries, entry{vl: vl, sort: p.sort, idx: p.idx})
	}
	sort.SliceStable(entries, func(a, b int) bool {
		if entries[a].sort != entries[b].sort {
			return entries[a].sort < entries[b].sort
		}
		return entries[a].idx < entries[b].idx
	})
	out := make([]viewLib, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.vl)
	}
	return out
}

// themeSectionCount 数某主题下的 enabled 分区数（默认合并序
// 里片库排在分区之后，偏移即此数）。只读查询，不做 biz
// ensureSections 的种子补齐（readapi/proto 是只读服务）。
func (s *Server) themeSectionCount(ctx context.Context, theme string) (int, error) {
	rows, err := s.store.pool.Query(ctx,
		`SELECT key FROM emby_home_sections WHERE enabled IS TRUE`)
	if err != nil {
		if libsettings.IsUndefinedTable(err) {
			return 0, nil
		}
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return 0, err
		}
		if libsettings.SectionInTheme(key, theme) {
			n++
		}
	}
	return n, rows.Err()
}
