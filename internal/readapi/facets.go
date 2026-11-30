package readapi

import (
	"context"
	"strconv"
	"strings"
)

// 本文件对齐 backend/emby_server/facets.py 中只读面用到的部分：
// ready、kind_values / kind_values_visible、candidate_condition、
// match_values、count_virtual_items。ensure_ready 的回填写是写
// 副作用，Go 不做（未就绪时调用方走文本列回退，结果等价）。

// facetsReady 对齐 facets.ready：水位（缺失/非法按 0）≥ MAX(id)
// （空表按 0）。
func (s *Server) facetsReady(ctx context.Context) bool {
	var wm int64
	if raw, found := s.store.GetValueCtx(ctx, "item_facets_backfill_max_id"); found {
		if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
			wm = n
		}
	}
	var maxID *int64
	err := s.store.pool.QueryRow(ctx, `SELECT MAX(id) FROM emby_items`).Scan(&maxID)
	if err != nil {
		return false
	}
	var maxv int64
	if maxID != nil {
		maxv = *maxID
	}
	return wm >= maxv
}

// kindValues 对齐 facets.kind_values / distinct_values：distinct 值
// （DB 返回序、只滤空串）。调用方按需排序。
func (s *Server) kindValues(ctx context.Context, kind string) []string {
	rows, err := s.store.pool.Query(ctx,
		`SELECT DISTINCT value FROM emby_item_facets WHERE kind = $1`, kind)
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
