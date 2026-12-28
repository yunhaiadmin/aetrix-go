package readapi

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// 本文件对齐 backend/emby_server/facets.py 中只读面用到的部分：
// ready、kind_values / kind_values_visible、candidate_condition、
// match_values、count_virtual_items。ensure_ready 的回填写是写
// 副作用，Go 不做（未就绪时调用方走文本列回退，结果等价）。

// readapiFacetMetaTTL 是 facetsReady / syntheticMap 的短 TTL（审计
// M-6）：这两个元信息只随扫描/回填变化，旧实现每次列表查询都重复
// SELECT MAX(id) 与全表 DISTINCT，大库下每请求多打数次全表扫。
// 30 秒陈旧上界与库列表快照 / 库计数缓存同口径。
const readapiFacetMetaTTL = 30 * time.Second

// facetMetaCache 是按 store 实例归属的两项元信息缓存，存放在
// store.facetMeta 字段上随实例回收；同一实例的 syntheticMap /
// facetsReady 复用同一份缓存。
type facetMetaCache struct {
	synthetic   *ttlValue[map[string][2]string]
	facetsReady *ttlValue[bool]
}

func (s *Server) facetMetaCache() *facetMetaCache {
	if s.store == nil {
		return nil
	}
	s.store.facetMetaOnce.Do(func() {
		s.store.facetMeta = &facetMetaCache{
			synthetic:   newTTLValue[map[string][2]string](readapiFacetMetaTTL),
			facetsReady: newTTLValue[bool](readapiFacetMetaTTL),
		}
	})
	return s.store.facetMeta
}

// facetsReady 对齐 facets.ready：水位（缺失/非法按 0）≥ MAX(id)
// （空表按 0）。结果短 TTL 缓存（并发安全、单个加载者回源）。
func (s *Server) facetsReady(ctx context.Context) bool {
	if c := s.facetMetaCache(); c != nil {
		// 回源失败不进缓存（ttlValue 失败不更新快照）：DB 抖动后
		// 立即重试，不把 false 钉住 30s 一直走文本列回退。
		v, err := c.facetsReady.get(func() (bool, error) {
			return s.loadFacetsReady(ctx)
		})
		if err == nil {
			return v
		}
		return false
	}
	v, _ := s.loadFacetsReady(ctx)
	return v
}

func (s *Server) loadFacetsReady(ctx context.Context) (bool, error) {
	var wm int64
	raw, found, err := s.store.GetValueCtxErr(ctx, "item_facets_backfill_max_id")
	if err != nil {
		return false, err
	}
	if found {
		if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
			wm = n
		}
	}
	var maxID *int64
	if err := s.store.pool.QueryRow(ctx, `SELECT MAX(id) FROM emby_items`).Scan(&maxID); err != nil {
		return false, err
	}
	var maxv int64
	if maxID != nil {
		maxv = *maxID
	}
	return wm >= maxv, nil
}

// kindValues 对齐 facets.kind_values / distinct_values：distinct 值
// （DB 返回序、只滤空串）。调用方按需排序。
func (s *Server) kindValues(ctx context.Context, kind string) []string {
	out, _ := s.kindValuesErr(ctx, kind)
	return out
}

// kindValuesErr 同 kindValues，但把 DB 错误透出：syntheticMap 回源
// 必须区分「无值」与「查询失败」，失败不许把空桶缓存 30s。
func (s *Server) kindValuesErr(ctx context.Context, kind string) ([]string, error) {
	rows, err := s.store.pool.Query(ctx,
		`SELECT DISTINCT value FROM emby_item_facets WHERE kind = $1`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		if v != "" {
			out = append(out, v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// kindValuesVisible 对齐 facets.kind_values_visible：身份门关＝
// kind_values；开＝join 条目套 identity_clause + 显式排除软删的值。
func (s *Server) kindValuesVisible(ctx context.Context, kind string) []string {
	if !s.gateShelf {
		return s.kindValues(ctx, kind)
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT DISTINCT f.value FROM emby_item_facets f
		 JOIN emby_items i ON i.id = f.item_id
		 WHERE f.kind = $1 AND i.deleted_at IS NULL AND `+identityClauseSQL, kind)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil
		}
		if v != "" {
			out = append(out, v)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

// argBuilder 是 SQL 参数累加器：ph 生成下一个 $n 占位并登记参数。
type argBuilder struct {
	args []any
}

func (b *argBuilder) ph(v any) string {
	b.args = append(b.args, v)
	return "$" + strconv.Itoa(len(b.args))
}

// facetCondition 对齐 facets.candidate_condition + match_values。
// 返回片段与 present（false = 不加条件）；names 全空 → 不加条件；
// 有名字但无命中 → 恒假片段（空结果口径）。
func (s *Server) facetCondition(ctx context.Context, kind string, names []string, alias string, b *argBuilder) (string, bool) {
	var wanted []string
	for _, n := range names {
		if t := strings.TrimSpace(n); t != "" {
			wanted = append(wanted, t)
		}
	}
	if len(wanted) == 0 {
		return "", false
	}
	var hits []string
	for _, v := range s.kindValues(ctx, kind) {
		lv := strings.ToLower(v)
		for _, w := range wanted {
			lw := strings.ToLower(w)
			if lv == lw || strings.Contains(lv, lw) {
				hits = append(hits, v)
				break
			}
		}
	}
	if len(hits) == 0 {
		return "FALSE", true
	}
	// 列名必须带限定：EXISTS 子查询的内层表 emby_item_facets 自带
	// id 列，未限定的 id 会被 PG 按最内层优先绑到 f.id，条件退化为
	// f.item_id = f.id（与外层行无关的恒假/恒真）。alias 为空的两个
	// 调用点外层都是无别名的 emby_items，故默认用表名限定。
	col := "emby_items.id"
	if alias != "" {
		col = alias + ".id"
	}
	frag := "EXISTS (SELECT 1 FROM emby_item_facets f WHERE f.item_id = " + col +
		" AND f.kind = " + b.ph(kind) + " AND f.value = ANY(" + b.ph(hits) + "))"
	return frag, true
}

// countVirtualItems 对齐 facets.count_virtual_items。
func (s *Server) countVirtualItems(ctx context.Context, lib *Library) int64 {
	platform := strings.TrimSpace(strVal(lib.Platform))
	if platform == "" {
		return 0
	}
	b := &argBuilder{}
	where := "is_hidden = false AND item_type IN ('movie','series')"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	if s.gateShelf {
		where += " AND " + identityClauseSQL
	}
	if s.facetsReady(ctx) {
		frag, present := s.facetCondition(ctx, "platform", []string{platform}, "", b)
		if !present {
			return 0
		}
		where += " AND " + frag
	} else {
		where += " AND platforms ILIKE " + b.ph("%"+platform+"%")
	}
	n, err := s.store.count(ctx, "SELECT COUNT(*) FROM emby_items WHERE "+where, b.args...)
	if err != nil {
		return 0
	}
	return n
}
