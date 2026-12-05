package readapi

import (
	"context"
	"sort"

	"github.com/yunhaiadmin/aetrix-go/internal/libsettings"
)

// 本文件是「媒体库设置」在 Views 供数面的应用（设置口径与
// 分类/排序的共享实现在 internal/libsettings，biz 设置端点
// 共用同一份；本文件不另造第二套设置读取）。
//
// 排序合并后口径（全 Views 出口只有这一处排序逻辑）：
//   - 默认序（canonical）＝ sort_order→id（sort_order 为零
//     者殿后、全零时保持快照序），即原库设序冻结值，由
//     libsettings.SortCanonical 一处实现；
//   - 生效排序 ＝ 用户存序在前：用户在 user_library_settings
//     里给某库存了 sort（存于该库所属主题的清单），该库按
//     存的 sort 升序排到前面（同值按默认序）；没存 sort 的
//     库按默认序跟在后面；用户完全没存过 → 整表默认序。
//     该排序对全部 Views 出口统一生效（首页片库行、片库
//     索引页、第三方 Emby 客户端同一出口同序）。
//   - 主题过滤与隐藏仍只在请求带 ApplyLibrarySettings=true
//     （首页片库行专用 opt-in）时应用：只保留用户默认主题
//     的片库、滤掉 visible=false，段内排序与全局生效排序
//     同口径。隐藏≠禁用：只滤本请求的库行，不改库可用性。
//
// 任一步失败（设置读取/分类）只记日志并回落默认序/未应用
// 状态——Views 是首页主供数，绝不因设置陪葬。

// canonicalLibraryOrder 把启用库清单整理成默认序（入参
// 顺序不作假设；SortCanonical 全零不排时保持入参序，与
// 合并前的库设序行为逐字一致）。
func canonicalLibraryOrder(libs []*Library) []*Library {
	refs := make([]libsettings.LibraryRef, len(libs))
	for i, lib := range libs {
		refs[i] = libsettings.LibraryRef{ID: lib.ID, SortOrder: lib.SortOrder}
	}
	libsettings.SortCanonical(refs)
	byID := make(map[int64]*Library, len(libs))
	for _, lib := range libs {
		byID[lib.ID] = lib
	}
	out := make([]*Library, 0, len(libs))
	for _, ref := range refs {
		out = append(out, byID[ref.ID])
	}
	return out
}

// userLibOrder 是用户口径的预取结果：设置本体、各库主题
// 分类、各库的用户存序（只有存了 pref 的库进 sorts）。
type userLibOrder struct {
	st      *libsettings.Settings
	classOf map[int64]string
	sorts   map[int64]int64
}

// loadUserLibOrder 预取用户设置与片库分类。设置不存在
// （Found=false）时返回 sorts 为空的口径（排序不生效、
// opt-in 不应用）；读取或分类失败返回 nil，调用方一律
// 回落默认序。
func (s *Server) loadUserLibOrder(ctx context.Context, user *User, libs []*Library) *userLibOrder {
	st, err := libsettings.Load(ctx, s.store.pool, user.ID)
	if err != nil {
		s.log.Error("views library settings load failed", "error", err)
		return nil
	}
	uo := &userLibOrder{st: st, sorts: map[int64]int64{}}
	if !st.Found {
		return uo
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
		return nil
	}
	uo.classOf = classOf
	for _, lib := range libs {
		prefs, ok := st.Doc[classOf[lib.ID]]
		if !ok {
			continue
		}
		key := libsettings.LibraryKey(lib.ID)
		for _, p := range prefs {
			if p.Key == key {
				uo.sorts[lib.ID] = p.Sort
				break
			}
		}
	}
	return uo
}

// orderViewLibsByUser 就地应用生效排序：visible 须已按默认
// 序排好（稳定排序以默认序作同值/未存序的相对序）。用户
// 没有任何存序时原样返回。
func orderViewLibsByUser(visible []viewLib, uo *userLibOrder) []viewLib {
	if uo == nil || len(uo.sorts) == 0 {
		return visible
	}
	sort.SliceStable(visible, func(i, j int) bool {
		si, iok := uo.sorts[visible[i].lib.ID]
		sj, jok := uo.sorts[visible[j].lib.ID]
		if iok != jok {
			return iok // 存了 sort 的库在前
		}
		if iok && si != sj {
			return si < sj
		}
		return false // 同组：保持默认序
	})
	return visible
}

// applyUserLibrarySettings 是 ApplyLibrarySettings opt-in
// 路径的应用：只保留用户默认主题的片库、滤掉
// visible=false，再按与全局相同的生效排序定序。用户无
// 设置（或口径预取失败）时原样返回。
func applyUserLibrarySettings(visible []viewLib, uo *userLibOrder) []viewLib {
	if uo == nil || !uo.st.Found {
		return visible
	}
	theme := uo.st.DefaultTheme
	prefs := uo.st.Doc[theme]
	out := make([]viewLib, 0, len(visible))
	for _, vl := range visible {
		if uo.classOf[vl.lib.ID] != theme {
			continue
		}
		vis, _ := libsettings.EffectivePref(prefs,
			libsettings.LibraryKey(vl.lib.ID), 0)
		if !vis {
			continue
		}
		out = append(out, vl)
	}
	return orderViewLibsByUser(out, uo)
}
