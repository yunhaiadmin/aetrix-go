package readapi

import (
	"context"
	"sort"

	"github.com/yunhaiadmin/aetrix-go/internal/libsettings"
)

// 本文件是「媒体库设置」在 Views 供数面的应用（设置口径与
// 排序的共享实现在 internal/libsettings，biz 设置端点共用
// 同一份；本文件不另造第二套设置读取）。
//
// 口径（全 Views 出口只有这一处排序/过滤逻辑）：
//   - 默认序（canonical）＝ sort_order→id（sort_order 为零
//     者殿后、全零时保持快照序），即原库设序冻结值，由
//     libsettings.SortCanonical 一处实现；
//   - 生效排序 ＝ 用户存序在前：用户在 user_library_settings
//     里给某库存了 sort，该库按存的 sort 升序排到前面
//     （同值按默认序）；没存 sort 的库按默认序跟在后面；
//     用户完全没存过 → 整表默认序。该排序对全部 Views 出口
//     统一生效（首页片库行、片库索引页、第三方 Emby 客户端
//     同一出口同序）。
//   - 隐藏过滤（2026-12-15 用户拍板扩到第三方）：用户隐藏
//     （visible=false）的片库在全部 Views 出口过滤，第三方
//     客户端不再显示；管理员（is_staff）豁免、恒全显，
//     避免管理员把自己藏到找不到库。隐藏≠禁用：只滤库
//     列表呈现，播放直达与搜索口径不动（货架严、搜索宽、
//     直达放行）。
//
// 任一步失败（设置读取）只记日志并回落默认序/未过滤状态——
// Views 是首页主供数，绝不因设置陪葬。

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

// userLibOrder 是用户口径的预取结果：各库的用户存序（只有
// 存了 pref 的库进 sorts）与隐藏集。
type userLibOrder struct {
	sorts  map[int64]int64
	hidden map[int64]bool
}

// loadUserLibOrder 预取用户设置。设置不存在（Found=false）时
// 返回空口径（排序/过滤不生效）；读取失败返回 nil，调用方
// 一律回落默认序未过滤。
func (s *Server) loadUserLibOrder(ctx context.Context, user *User) *userLibOrder {
	st, err := libsettings.Load(ctx, s.store.pool, user.ID)
	if err != nil {
		s.log.Error("views library settings load failed", "error", err)
		return nil
	}
	uo := &userLibOrder{sorts: map[int64]int64{}, hidden: map[int64]bool{}}
	if !st.Found {
		return uo
	}
	for _, p := range st.Prefs {
		id, ok := libsettings.ParseLibraryKey(p.Key)
		if !ok {
			continue
		}
		uo.sorts[id] = p.Sort
		if !p.Visible {
			uo.hidden[id] = true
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

// filterHiddenViewLibs 滤掉用户隐藏的片库（全 Views 出口，
// 含第三方客户端）。管理员豁免由调用方判断（is_staff 时
// 不调用本函数）。无隐藏集时原样返回。
func filterHiddenViewLibs(visible []viewLib, uo *userLibOrder) []viewLib {
	if uo == nil || len(uo.hidden) == 0 {
		return visible
	}
	out := make([]viewLib, 0, len(visible))
	for _, vl := range visible {
		if uo.hidden[vl.lib.ID] {
			continue
		}
		out = append(out, vl)
	}
	return out
}
