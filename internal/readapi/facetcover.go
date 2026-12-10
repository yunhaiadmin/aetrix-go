package readapi

import (
	"context"
	"os"
	"strconv"
	"strings"
)

// 合成 facet 项（Genre/Studio）的派生封面。
//
// 背景：/Genres、/Studios 的命名项在 Python 与 Go 两侧都恒发空
// ImageTags——facet 项自己没有图。首页类客户端（如 Rex 的工作室
// 聚光区）拿不到服务端图时只能拿分区条目自行拼贴，而 studio
// 分区池极薄（2026-12-02 生产实证：全站条目最多的 Paramount 也
// 只有 4 条去重代表、首条无横图），固定槽位拼出来大半是灰色空
// 瓦片。这里按虚拟库派生封面的同一思路给 facet 项派生封面：
//
//   - 只从「有可用图」的成员条目借图，无图成员跳过，绝不占位；
//   - Primary 借海报、Backdrop 借横图，两者独立挑选（首条有海报
//     无横图时 Backdrop 自动顺延到下一条有横图的成员）；
//   - 合并副本不作代表（原条在集内时），与 Items 去出口径一致；
//   - 一个可用成员都没有 → 无封面：命名项不发 ImageTags、图片
//     端点维持 404，客户端走自身回退，不伪造占位图。

// facetCoverRow 是派生封面挑选的最小行形。
type facetCoverRow struct {
	coverRow
	mergedIntoID     *int64
	backdropPath     *string
	backdropImageURL *string
}

func (r *facetCoverRow) hasBackdrop() bool {
	return strings.TrimSpace(strVal(r.backdropPath)) != "" ||
		strings.TrimSpace(strVal(r.backdropImageURL)) != ""
}

// facetCover 是挑选结果：primary/backdrop 各自的借图条目 id
// （0 = 无），tag 是 Primary 的 ImageTag（primaryID > 0 时非空），
// backdropTag 是 Backdrop 的 ImageTag（backdropID > 0 时非空，
// 由 backdrop 借图条目自身的横图资产派生，与图片端点对
// Backdrop 的挑选（facetCoverItem 按 backdropID 出图）对齐——
// 此前命名项从不宣告 BackdropImageTags，宽卡客户端拿不到
// 服务端宽图只能自行拼贴，2026-12-02 的派生封面在宽卡路径
// 上从未生效，2026-12-07 治本补齐）。
type facetCover struct {
	primaryID   int64
	backdropID  int64
	tag         string
	backdropTag string
}

// pickFacetCoverRows 从成员行（已按分区口径排序）挑派生封面。
// 纯函数：合并副本（merged_into_id 指向同集内条目）不作代表；
// 副本的原条不在集内时副本自己可以作代表。
func pickFacetCoverRows(rows []*facetCoverRow, tagOf, backdropTagOf func(*facetCoverRow) string) facetCover {
	inSet := make(map[int64]bool, len(rows))
	for _, r := range rows {
		inSet[r.id] = true
	}
	var out facetCover
	for _, r := range rows {
		if r.mergedIntoID != nil && inSet[*r.mergedIntoID] {
			continue
		}
		if out.primaryID == 0 && r.hasPoster() {
			out.primaryID = r.id
			out.tag = tagOf(r)
		}
		if out.backdropID == 0 && r.hasBackdrop() {
			out.backdropID = r.id
			out.backdropTag = backdropTagOf(r)
		}
		if out.primaryID != 0 && out.backdropID != 0 {
			break
		}
	}
	return out
}

// backdropKey 对齐 posterKey 的横图版：本地落盘横图按文件
// mtime、否则远程 URL，作为 facetBackdropTag 的派生输入。
func (s *Server) backdropKey(r *facetCoverRow) string {
	backdropPath := strings.TrimSpace(strVal(r.backdropPath))
	remote := strings.TrimSpace(strVal(r.backdropImageURL))
	if backdropPath != "" && s.isCachedPath(backdropPath) {
		if st, err := os.Stat(backdropPath); err == nil && st.Mode().IsRegular() {
			return "file:" + strconv.FormatInt(st.ModTime().Unix(), 10)
		}
	}
	return "url:" + remote
}

// facetBackdropTag 是 Backdrop 的 ImageTag：与 Primary 的
// virtualCoverTag("borrow", …) 同形态（vb- 前缀 + md5 前 12
// 位），派生输入换成借图条目的横图资产（guid|backdropKey）。
func (s *Server) facetBackdropTag(r *facetCoverRow) string {
	return "vb-" + md5hex(r.guid+"|"+s.backdropKey(r))[:12]
}

// facetCoverFor 解析并缓存 facet 项的派生封面（TTL 与库派生
// 封面同口径）。kind 为关联表 kind（genre/studio）。
func (s *Server) facetCoverFor(ctx context.Context, kind, name string) facetCover {
	cover, _ := s.facetCovers.get(kind+":"+name, func() (facetCover, error) {
		return s.resolveFacetCover(ctx, kind, name), nil
	})
	return cover
}

// FacetCoversHot 报告 namedItems 一段的冷/热（批 1 观测先行，
// 供 /Studios 分段计时）：全部名字的派生封面与 logo 映射都在
// 进程内 60 秒缓存里才算 hot；任一缺失即 cold（该段会回源逐名
// LIMIT 200 查询或 logo 全表扫，耗时秒级；热段为毫秒级）。
// 规则按 kind 分：Studio 看派生封面（逐名）＋logo 映射（整
// kind）；Network 无派生封面（facetKindOf 不认 Network），只看
// logo 映射；Genre 无 logo 映射，只看派生封面。空名单为 hot
// （无回源工作）。只读 peek，不触 DB、不刷新缓存。
func (s *Server) FacetCoversHot(kind string, names []string) bool {
	if fk, ok := facetLogoKindOf(kind); ok {
		if _, ok := s.facetLogos.peek(fk); !ok {
			return false
		}
	}
	if fk, ok := facetKindOf(kind); ok {
		for _, name := range names {
			if _, ok := s.facetCovers.peek(fk + ":" + name); !ok {
				return false
			}
		}
	}
	return true
}

// resolveFacetCover 查成员并挑选。成员口径与分区查询一致：
// facet 条件走 candidate_condition 的包含匹配（facets 未就绪时
// 退文本列 ILIKE），排序与 StudioIds/GenreIds 分区相同
// （DateLastContentAdded 倒序链），只取前 200 条——派生封面
// 只需要排在最前的有图代表，池再深也够用。
func (s *Server) resolveFacetCover(ctx context.Context, kind, name string) facetCover {
	b := &argBuilder{}
	where := "is_hidden = false AND item_type IN ('movie','series')"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	if s.facetsReady(ctx) {
		frag, present := s.facetCondition(ctx, kind, []string{name}, "", b)
		if !present {
			return facetCover{}
		}
		where += " AND " + frag
	} else {
		col := "genres"
		if kind == "studio" {
			col = "studios"
		}
		where += " AND " + col + " ILIKE " + b.ph("%"+name+"%")
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT id, guid, merged_into_id, poster_path, primary_image_url,
			backdrop_path, backdrop_image_url
		 FROM emby_items WHERE `+where+`
		 ORDER BY COALESCE(last_content_added_at, date_added) DESC,
			date_added DESC, sort_name DESC, id ASC
		 LIMIT 200`, b.args...)
	if err != nil {
		return facetCover{}
	}
	defer rows.Close()
	var list []*facetCoverRow
	for rows.Next() {
		r := &facetCoverRow{}
		if err := rows.Scan(&r.id, &r.guid, &r.mergedIntoID, &r.posterPath,
			&r.primaryImageURL, &r.backdropPath, &r.backdropImageURL); err != nil {
			return facetCover{}
		}
		list = append(list, r)
	}
	if rows.Err() != nil {
		return facetCover{}
	}
	return pickFacetCoverRows(list, func(r *facetCoverRow) string {
		return s.virtualCoverTag("borrow", &r.coverRow)
	}, func(r *facetCoverRow) string {
		return s.facetBackdropTag(r)
	})
}

// facetCoverItem 把合成 facet guid 解析成派生封面的借图条目
// （图片端点用）：不是 facet guid、或该 facet 对该图型没有可用
// 成员时返回 nil，调用方维持 404 口径。
func (s *Server) facetCoverItem(ctx context.Context, guid, imageType string) *Item {
	lookup, err := s.syntheticMap(ctx)
	if err != nil {
		return nil
	}
	hit, ok := lookup[guid]
	if !ok {
		return nil
	}
	var kind string
	switch hit[0] {
	case "Genre":
		kind = "genre"
	case "Studio":
		kind = "studio"
	default:
		return nil
	}
	cover := s.facetCoverFor(ctx, kind, hit[1])
	pick := cover.primaryID
	if imageType == "Backdrop" {
		pick = cover.backdropID
	}
	if pick == 0 {
		return nil
	}
	item, _ := s.store.itemByID(ctx, pick)
	return item
}
