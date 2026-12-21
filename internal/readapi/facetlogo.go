package readapi

import (
	"context"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// 厂牌 logo（2026-12-09 播出平台 PR-3）。
//
// 来源：TMDB 详情的 logo_path（production_companies[] /
// networks[]），随详情取数只填空落 studios_logos /
// networks_logos 列（与 studios/networks 名单位置一一对应、
// 空位保留），无 fanart.tv、无 fallback。
//
// 读侧形态与派生封面同口径：
//   - /Studios 的命名项有 logo 时发 ImageTags["Logo"]（tag 为
//     "lg-" + md5 前 12 位，派生输入 kind:name|logo_path，
//     与派生封面的 vb- tag 同口径——客户端凭 tag 向图片端点
//     取图，服务端按 guid 解析、不认 tag 值本身）；
//   - 图片端点 /Items/{guid}/Images/Logo 按 guid 反查 logo
//     映射，经 proxyRemoteImage 代理 TMDB 原图（与条目图远程
//     分支同口径）；无 logo 时 404，不回落借图封面、不伪造占位。
//   - logo 映射进程内缓存新鲜期 60 秒（与 facetCovers 同
//     TTL）+ SWR 陈旧供数（2026-12-17 /Studios 尖峰治本）：
//     过期先供陈旧映射、后台单飞刷新，回填写回的新 logo
//     在下一次刷新落地后见效；冷重建是 emby_items 全表扫
//     （生产实测单 kind 约 230ms），不许同步压在用户请求上。

const tmdbLogoImageBaseDefault = "https://image.tmdb.org/t/p"

// tmdbLogoSize 是 logo 取图尺寸：与海报同取 w500（logo 图
// 本身多为横向小图，w500 足够卡片行使用，不另开尺寸档）。
const tmdbLogoSize = "w500"

// facetLogoKindOf 把命名项 kind（Studio/Network）映射到
// logo 列的 facet kind；其余 kind 无 logo。
func facetLogoKindOf(kind string) (string, bool) {
	switch kind {
	case "Studio":
		return "studio", true
	case "Network":
		return "network", true
	default:
		return "", false
	}
}

// facetLogoMap 取 kind 的名→logo_path 映射（进程内缓存
// SWR）：新鲜直供；陈旧窗口内先供陈旧映射、后台单飞
// 刷新；从未算过或陈旧超界才同步加载（singleflight
// 合并并发冷加载与启动预热）。
func (s *Server) facetLogoMap(ctx context.Context, kind string) map[string]string {
	if m, fresh, present := s.facetLogos.peekStale(kind, facetStaleBound); present {
		if !fresh {
			s.refreshFacetLogosAsync(kind)
		}
		if m == nil {
			return map[string]string{}
		}
		return m
	}
	return s.loadFacetLogos(ctx, kind)
}

// loadFacetLogos 同步加载并回填 logo 映射（singleflight
// 合并同 kind 并发加载）。查询失败不写缓存、回空映射
// （下个请求重试；绝不拿空映射覆盖陈旧好值）。
func (s *Server) loadFacetLogos(ctx context.Context, kind string) map[string]string {
	v, _, _ := s.facetCoverBatch.Do("facet-logos:"+kind, func() (any, error) {
		if m, ok := s.facetLogos.peek(kind); ok {
			return m, nil
		}
		m, ok := s.resolveFacetLogos(ctx, kind)
		if ok {
			s.facetLogos.set(kind, m)
		}
		return m, nil
	})
	if m, ok := v.(map[string]string); ok && m != nil {
		return m
	}
	return map[string]string{}
}

// refreshFacetLogosAsync 后台刷新 logo 映射（SWR）：单飞
// + 退避闸门，脱钩 ctx 60 秒上限；失败保留陈旧映射。
func (s *Server) refreshFacetLogosAsync(kind string) {
	if s.store == nil || s.store.pool == nil {
		return
	}
	key := "logos:" + kind
	if !s.facetRefresh.tryStart(key) {
		return
	}
	safego.Go(s.log, "readapi-facet-logo-refresh", func() {
		defer s.facetRefresh.done(key)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		s.loadFacetLogos(ctx, kind)
	})
}

// PrewarmFacetLogos 同步预热 studio/network 两 kind 的
// logo 映射（启动预热用，调用方放后台 goroutine）。
func (s *Server) PrewarmFacetLogos(ctx context.Context) {
	for _, kind := range []string{"studio", "network"} {
		s.loadFacetLogos(ctx, kind)
	}
}

// resolveFacetLogos 全表扫 logo 列建映射。只读有 logo 的行：
// 名单列与 logo 列按位 zip（与写入侧 FillStudiosLogos /
// FillNetworksLogos 的位置对齐口径一致），同名先到的非空
// logo 胜出（同一厂牌在不同条目上的 TMDB logo_path 相同，
// 先到即准）。软删行排除（与派生封面同口径）；合并副本不
// 排除——logo 值不依赖哪一行携带，副本与原条同值。
// 第二返回值报告查询是否成功：失败时调用方不写缓存、
// 不覆盖陈旧好值（旧实现失败回空映射并缓存 60 秒，
// SWR 后会把陈旧好值冲掉，故改）。
func (s *Server) resolveFacetLogos(ctx context.Context, kind string) (map[string]string, bool) {
	out := map[string]string{}
	var nameCol, logoCol string
	switch kind {
	case "studio":
		nameCol, logoCol = "studios", "studios_logos"
	case "network":
		nameCol, logoCol = "networks", "networks_logos"
	default:
		return out, true
	}
	if s.store == nil || s.store.pool == nil {
		return out, false
	}
	where := logoCol + " IS NOT NULL AND " + logoCol + " <> ''"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT `+nameCol+`, `+logoCol+` FROM emby_items WHERE `+where)
	if err != nil {
		return out, false
	}
	defer rows.Close()
	for rows.Next() {
		var names, logos string
		if err := rows.Scan(&names, &logos); err != nil {
			continue
		}
		// 与 menuNames 同口径：split(",") 后只滤空串，不 strip
		// （键须与 /Studios 的名逐字一致，否则查不到）。
		ns := strings.Split(names, ",")
		ls := strings.Split(logos, ",")
		for i, n := range ns {
			if n == "" || i >= len(ls) {
				continue
			}
			if p := strings.TrimSpace(ls[i]); p != "" {
				if _, ok := out[n]; !ok {
					out[n] = p
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return map[string]string{}, false
	}
	return out, true
}

// FacetLogoTag 返回合成 facet 项（Studio/Network）的厂牌 logo
// ImageTag；无 logo 时 ok=false，命名项维持无 Logo tag。
func (s *Server) FacetLogoTag(ctx context.Context, kind, name string) (string, bool) {
	fk, ok := facetLogoKindOf(kind)
	if !ok {
		return "", false
	}
	path := strings.TrimSpace(s.facetLogoMap(ctx, fk)[name])
	if path == "" {
		return "", false
	}
	return "lg-" + md5hex(kind + ":" + name + "|" + path)[:12], true
}

// facetLogoURL 把合成 facet guid 解析成厂牌 logo 的 TMDB 全
// 地址；无 logo 或 guid 非 Studio/Network 项时返回 ""。
// syntheticMap 没有 Network 桶（只有 Genre/Studio/Year），
// 这里直接对两类 logo 映射反查 guid（md5("Studio:name") /
// md5("Network:name")），不动共享的 syntheticMap。
func (s *Server) facetLogoURL(ctx context.Context, guid string) string {
	for _, kind := range []string{"studio", "network"} {
		dtoKind := "Studio"
		if kind == "network" {
			dtoKind = "Network"
		}
		for name, path := range s.facetLogoMap(ctx, kind) {
			if md5hex(dtoKind+":"+name) != guid {
				continue
			}
			path = strings.TrimSpace(path)
			if path == "" {
				return ""
			}
			if !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			return s.tmdbLogoBase(ctx) + "/" + tmdbLogoSize + path
		}
	}
	return ""
}

// tmdbLogoBase 解析 TMDB 图片根地址：env TMDB_IMAGE_BASE >
// system_configs tmdb_image_base > 官方缺省（与 tmdb 客户端
// loadSettings 同优先级；logo 只用读侧，不走 enrich 的客户端）。
func (s *Server) tmdbLogoBase(ctx context.Context) string {
	if v := strings.TrimSpace(s.cfg.Get("TMDB_IMAGE_BASE", "")); v != "" {
		return normalizeTMDBBase(v)
	}
	if v, found := s.store.GetValueCtx(ctx, "tmdb_image_base"); found && strings.TrimSpace(v) != "" {
		return normalizeTMDBBase(v)
	}
	return tmdbLogoImageBaseDefault
}

// normalizeTMDBBase 与 tmdb 客户端的 normalizeBase 同口径：
// 空走缺省、缺 scheme 补 https、去尾斜杠（读侧自备一份纯函数，
// 不跨包引 enrich 的客户端）。
func normalizeTMDBBase(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return tmdbLogoImageBaseDefault
	}
	if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
		v = "https://" + v
	}
	return strings.TrimRight(v, "/")
}
