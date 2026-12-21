package readapi

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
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
	return "vb-" + md5hex(r.guid + "|" + s.backdropKey(r))[:12]
}

// facetCoverFor 解析并缓存 facet 项的派生封面（新鲜期与库
// 派生封面同口径 + SWR 陈旧供数）。kind 为关联表 kind
// （genre/studio）。逐名调用方（namedItems 对 16k 名逐个
// 取 tag、图片端点）同样走陈旧供数：否则 FacetCoversFor
// 的陈旧供数会被逐名同步回源逐个打穿，退化成 16k 次单名
// 查询。从未算过或陈旧超界才同步 resolve 并回填。
func (s *Server) facetCoverFor(ctx context.Context, kind, name string) facetCover {
	if cover, fresh, present := s.facetCovers.peekStale(kind+":"+name, facetStaleBound); present {
		if !fresh {
			s.refreshFacetCoversAsync(kind, []string{name})
		}
		return cover
	}
	cover, ok := s.resolveFacetCover(ctx, kind, name)
	if ok {
		s.facetCovers.set(kind+":"+name, cover)
	}
	return cover
}

// FacetCoversFor 批量取回一批 facet 名的派生封面（批 2
// /Studios 100 倍）。kind 为命名项 kind（Genre/Studio，
// 与 FacetCoverTag 同口径）。
//
// 供数三档（2026-12-17 /Studios 尖峰治本，SWR）：新鲜期
// （60 秒）内直供；过期但在陈旧窗口（facetStaleBound）内
// 先供陈旧封面、后台单飞刷新——端点稀有导致每次调用必冷
// 时，冷重建不再同步压在用户请求上（实测尖峰 2.9 秒）；
// 从未算过或陈旧超界才同步冷重建。同步冷重建只跑两条
// SQL（一次 DISTINCT 取 kind 全值、一次窗口查询取缺失名
// 的 top-200 成员），并发冷请求由 singleflight 合并；
// 算出的封面回填逐名缓存，图片端点等单名调用方同样
// 受益。facets 未就绪时退回逐名 facetCoverFor（文本列
// ILIKE 口径）；批量查询出错时同样逐名回退，绝不因批量
// 失败而丢封面。返回 map 对每个请求名都有条目（无封面
// 为零值）。
func (s *Server) FacetCoversFor(ctx context.Context, kind string, names []string) map[string]facetCover {
	fk, ok := facetKindOf(kind)
	out := make(map[string]facetCover, len(names))
	if !ok {
		return out
	}
	var misses, staleNames []string
	for _, name := range names {
		cover, fresh, present := s.facetCovers.peekStale(fk+":"+name, facetStaleBound)
		switch {
		case present && fresh:
			out[name] = cover
		case present:
			out[name] = cover
			staleNames = append(staleNames, name)
		default:
			misses = append(misses, name)
		}
	}
	if len(staleNames) > 0 {
		s.refreshFacetCoversAsync(fk, staleNames)
	}
	if len(misses) == 0 {
		return out
	}
	if s.store == nil || s.store.pool == nil {
		for _, name := range misses {
			out[name] = facetCover{}
		}
		return out
	}
	if !s.facetsReady(ctx) {
		for _, name := range misses {
			out[name] = s.facetCoverFor(ctx, fk, name)
		}
		return out
	}
	computed := s.batchCoversSync(ctx, fk, misses)
	for _, name := range misses {
		if cover, ok := s.facetCovers.peek(fk + ":" + name); ok {
			out[name] = cover
			continue
		}
		if cover, ok := computed[name]; ok {
			out[name] = cover
			continue
		}
		// 批量未算到的名（批量失败或请求名不在关联表值
		// 集合）逐名回退，口径与单名调用一致。
		out[name] = s.facetCoverFor(ctx, fk, name)
	}
	return out
}

// batchCoversSync 同步批量算一批名的封面（singleflight
// 合并并发冷重建）。批量只算请求缺失集（子集口径与全量
// 逐名等价，见 batchFacetCovers）；若撞上另一份子集批量
// 在飞、其结果不覆盖本批缺失名，飞行结束后补跑一轮
// 剩余集——绝不退化为逐名查询风暴。批量出错返回空
// map，调用方逐名回退。
func (s *Server) batchCoversSync(ctx context.Context, fk string, misses []string) map[string]facetCover {
	computed := map[string]facetCover{}
	remaining := misses
	for round := 0; round < 2 && len(remaining) > 0; round++ {
		want := remaining
		v, err, _ := s.facetCoverBatch.Do("facet-covers:"+fk, func() (any, error) {
			// 在飞行内复核缓存：先 peek 未命中、后进入 Do 的
			// 调用方可能撞上已完成的上一轮批量——此时直接
			// 复用缓存，不许再跑一次批量。
			stillMiss := false
			for _, name := range want {
				if _, ok := s.facetCovers.peek(fk + ":" + name); !ok {
					stillMiss = true
					break
				}
			}
			if !stillMiss {
				return nil, nil
			}
			return s.batchFacetCovers(ctx, fk, want)
		})
		if err != nil {
			return computed
		}
		if m, ok := v.(map[string]facetCover); ok {
			for name, cover := range m {
				computed[name] = cover
			}
		}
		remaining = remaining[:0]
		for _, name := range want {
			if _, ok := s.facetCovers.peek(fk + ":" + name); ok {
				continue
			}
			if _, ok := computed[name]; ok {
				continue
			}
			remaining = append(remaining, name)
		}
	}
	return computed
}

// refreshFacetCoversAsync 后台刷新一批陈旧封面（SWR）：
// 单飞 + 退避闸门防风暴，脱钩 ctx 60 秒上限；失败保留
// 陈旧值，下个陈旧命中在退避后重试。facets 未就绪时
// 逐名 facetCoverFor 回源（其 get 口径对过期条目同步
// 重算，跑在后台 goroutine 里不压用户请求）。
func (s *Server) refreshFacetCoversAsync(fk string, names []string) {
	if s.store == nil || s.store.pool == nil {
		return
	}
	key := "covers:" + fk
	if !s.facetRefresh.tryStart(key) {
		return
	}
	safego.Go(s.log, "readapi-facet-cover-refresh", func() {
		defer s.facetRefresh.done(key)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if !s.facetsReady(ctx) {
			// 未就绪无批量口径：逐名直算回填（不能走
			// facetCoverFor——它对陈旧条目只供数+触发刷新，
			// 而刷新闸门正被本 goroutine 持有，会空转）。
			for _, name := range names {
				if cover, ok := s.resolveFacetCover(ctx, fk, name); ok {
					s.facetCovers.set(fk+":"+name, cover)
				}
			}
			return
		}
		s.batchCoversSync(ctx, fk, names)
	})
}

// facetCoverNameHits 按 facetCondition 的匹配规则（小写相等
// 或包含）把 wanted 名映射到关联表值；空名跳过（facetCondition
// 同口径）。返回的 value 保持原大小写（EXISTS 按原值匹配）。
// 映射内每个 wanted 的 value 列表保持 values 原序；wanted 里
// 的重复名（含仅大小写不同的重复）与旧实现同口径各得一份。
//
// 算法（批 2 补修）：旧实现对每对 (wanted, value) 都算一次
// strings.ToLower + Contains，n=16,064 时 2.58 亿对比较、本机
// 实测 31–45 秒。改为子串枚举：每个 value 只算一次小写，枚举
// 其全部字节子串、在 wanted 小写表里查命中。UTF-8 自同步：
// 有效 UTF-8 串的首字节恒为起始字节，字节子串里切半个 rune 的
// 无效片段不可能等于任一 wanted 小写串，故枚举与 Contains 逐字
// 等价；同一 value 的重复子串只记一次（与逐对比较"每对只追加
// 一次"同口径）。复杂度 O(全部子串数)，每名数百次查表、
// 16,064 名实测 <1 秒。等价性由 TestFacetCoverNameHitsEquivalence
// （朴素实现随机对拍）钉住。
func facetCoverNameHits(wanted, values []string) map[string][]string {
	out := make(map[string][]string, len(wanted))
	// lowerWanted：小写名 → 互不相同的 wanted 原串（首现序）；
	// counts：原串在 wanted 里的出现次数——旧实现对重复原串
	// 是"整份命中列表连拼 N 次"，此处先按去重算、最后同口径复写。
	lowerWanted := make(map[string][]string, len(wanted))
	counts := make(map[string]int, len(wanted))
	for _, w := range wanted {
		t := strings.TrimSpace(w)
		if t == "" {
			continue
		}
		counts[w]++
		lw := strings.ToLower(t)
		found := false
		for _, x := range lowerWanted[lw] {
			if x == w {
				found = true
				break
			}
		}
		if !found {
			lowerWanted[lw] = append(lowerWanted[lw], w)
		}
	}
	if len(lowerWanted) == 0 {
		return out
	}
	for _, v := range values {
		lv := strings.ToLower(v)
		if lv == "" {
			continue
		}
		var seen map[string]struct{}
		for i := 0; i < len(lv); i++ {
			for j := i + 1; j <= len(lv); j++ {
				sub := lv[i:j]
				ws, ok := lowerWanted[sub]
				if !ok {
					continue
				}
				if seen == nil {
					seen = make(map[string]struct{})
				}
				if _, dup := seen[sub]; dup {
					continue
				}
				seen[sub] = struct{}{}
				for _, w := range ws {
					out[w] = append(out[w], v)
				}
			}
		}
	}
	for w, n := range counts {
		if n > 1 {
			if lst := out[w]; len(lst) > 0 {
				rep := make([]string, 0, len(lst)*n)
				for i := 0; i < n; i++ {
					rep = append(rep, lst...)
				}
				out[w] = rep
			}
		}
	}
	return out
}

// batchFacetCovers 一次算出 wanted 一批名的派生封面（只在
// facets 就绪时调用；调用方 FacetCoversFor 已 gate）。
// 两条 SQL：一次 DISTINCT 取 kind 全值（与 kindValues 同查询，
// 此处自带错误返回以便调用方回退），一次窗口查询取每个
// wanted 名 top-200 成员（与逐名 resolveFacetCover 同
// WHERE/ORDER 口径，再按名归并）。成员行按 (name, rn) 有序
// 返回，归并后直接跑 pickFacetCoverRows——与逐名路径逐字
// 等价的证明见 facetcover_batch_test.go 的对拍用例。
//
// 子集口径（2026-12-17）：旧实现恒算 kind 全部值（studio
// 16,092 名），哪怕请求只缺几个名——窗口查询成员行与
// 回填缓存全额付出。封面按名独立挑选，子集与全量对同一
// 名结果逐字相同，故只算 wanted；未请求的过期名保持
// 陈旧、被请求时经 SWR 后台刷新，不再被顺带全量重算。
func (s *Server) batchFacetCovers(ctx context.Context, kind string, wanted []string) (map[string]facetCover, error) {
	s.facetCoverBatchRuns.Add(1)
	rows, err := s.store.pool.Query(ctx,
		`SELECT DISTINCT value FROM emby_item_facets WHERE kind = $1`, kind)
	if err != nil {
		return nil, err
	}
	var values []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return nil, err
		}
		if v != "" {
			values = append(values, v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	out := make(map[string]facetCover, len(wanted))
	if len(values) == 0 {
		return out, nil
	}
	hits := facetCoverNameHits(wanted, values)
	var nameArr, valueArr []string
	for _, name := range wanted {
		for _, v := range hits[name] {
			nameArr = append(nameArr, name)
			valueArr = append(valueArr, v)
		}
	}
	where := "is_hidden = false AND item_type IN ('movie','series')"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	mrows, err := s.store.pool.Query(ctx, `
		WITH members AS (
			SELECT DISTINCT ON (m.name, i.id)
				m.name, i.id, i.guid, i.merged_into_id, i.poster_path, i.primary_image_url,
				i.backdrop_path, i.backdrop_image_url,
				i.last_content_added_at, i.date_added, i.sort_name
			FROM unnest($1::text[], $2::text[]) AS m(name, value)
			JOIN emby_item_facets f ON f.kind = $3 AND f.value = m.value
			JOIN emby_items i ON i.id = f.item_id
			WHERE `+where+`
			ORDER BY m.name, i.id, COALESCE(i.last_content_added_at, i.date_added) DESC, i.date_added DESC, i.sort_name DESC
		),
		ranked AS (
			SELECT *, ROW_NUMBER() OVER (
				PARTITION BY name
				ORDER BY COALESCE(last_content_added_at, date_added) DESC, date_added DESC, sort_name DESC, id ASC
			) AS rn
			FROM members
		)
		SELECT name, id, guid, merged_into_id, poster_path, primary_image_url, backdrop_path, backdrop_image_url
		FROM ranked WHERE rn <= 200 ORDER BY name, rn`,
		nameArr, valueArr, kind)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()
	byName := make(map[string][]*facetCoverRow)
	for mrows.Next() {
		var name string
		r := &facetCoverRow{}
		if err := mrows.Scan(&name, &r.id, &r.guid, &r.mergedIntoID, &r.posterPath,
			&r.primaryImageURL, &r.backdropPath, &r.backdropImageURL); err != nil {
			return nil, err
		}
		byName[name] = append(byName[name], r)
	}
	if err := mrows.Err(); err != nil {
		return nil, err
	}
	for _, name := range wanted {
		cover := pickFacetCoverRows(byName[name], func(r *facetCoverRow) string {
			return s.virtualCoverTag("borrow", &r.coverRow)
		}, func(r *facetCoverRow) string {
			return s.facetBackdropTag(r)
		})
		s.facetCovers.set(kind+":"+name, cover)
		out[name] = cover
	}
	return out, nil
}

// FacetCoversState 报告 namedItems 一段的缓存状态（批 1
// 观测先行，供 /Studios 分段计时；2026-12-17 SWR 后三态）：
// hot＝全部名字的派生封面与 logo 映射都在新鲜期内；
// stale＝有过期项但全部在陈旧窗口内可供（本段毫秒级，
// 后台刷新）；cold＝有项从未算过或陈旧超界（本段同步
// 冷重建，秒级）。规则按 kind 分：Studio 看派生封面
// （逐名）＋logo 映射（整 kind）；Network 无派生封面
// （facetKindOf 不认 Network），只看 logo 映射；Genre
// 无 logo 映射，只看派生封面。空名单为 hot（无回源
// 工作）。只读 peek，不触 DB、不刷新缓存。须在逐名解析
// 前调用（解析后恒为 hot/stale）。
func (s *Server) FacetCoversState(kind string, names []string) string {
	state := "hot"
	mark := func(fresh, present bool) {
		if !present {
			state = "cold"
		} else if !fresh && state == "hot" {
			state = "stale"
		}
	}
	if fk, ok := facetLogoKindOf(kind); ok {
		_, fresh, present := s.facetLogos.peekStale(fk, facetStaleBound)
		mark(fresh, present)
	}
	if fk, ok := facetKindOf(kind); ok {
		for _, name := range names {
			_, fresh, present := s.facetCovers.peekStale(fk+":"+name, facetStaleBound)
			mark(fresh, present)
			if state == "cold" {
				return state
			}
		}
	}
	return state
}

// FacetCoversHot 是 FacetCoversState 的布尔旧口径（全新鲜
// 才 hot），保留给既有调用方/测试。
func (s *Server) FacetCoversHot(kind string, names []string) bool {
	return s.FacetCoversState(kind, names) == "hot"
}

// resolveFacetCover 查成员并挑选。成员口径与分区查询一致：
// facet 条件走 candidate_condition 的包含匹配（facets 未就绪时
// 退文本列 ILIKE），排序与 StudioIds/GenreIds 分区相同
// （DateLastContentAdded 倒序链），只取前 200 条——派生封面
// 只需要排在最前的有图代表，池再深也够用。第二返回值报告
// 查询是否成功：失败时调用方不写缓存（SWR 陈旧窗口下零
// 封面毒化会被放大 24 小时）；无命中/无可用成员是合法零
// 封面，ok=true。
func (s *Server) resolveFacetCover(ctx context.Context, kind, name string) (facetCover, bool) {
	if s.store == nil || s.store.pool == nil {
		return facetCover{}, false
	}
	b := &argBuilder{}
	where := "is_hidden = false AND item_type IN ('movie','series')"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	if s.facetsReady(ctx) {
		frag, present := s.facetCondition(ctx, kind, []string{name}, "", b)
		if !present {
			return facetCover{}, true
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
		return facetCover{}, false
	}
	defer rows.Close()
	var list []*facetCoverRow
	for rows.Next() {
		r := &facetCoverRow{}
		if err := rows.Scan(&r.id, &r.guid, &r.mergedIntoID, &r.posterPath,
			&r.primaryImageURL, &r.backdropPath, &r.backdropImageURL); err != nil {
			return facetCover{}, false
		}
		list = append(list, r)
	}
	if rows.Err() != nil {
		return facetCover{}, false
	}
	return pickFacetCoverRows(list, func(r *facetCoverRow) string {
		return s.virtualCoverTag("borrow", &r.coverRow)
	}, func(r *facetCoverRow) string {
		return s.facetBackdropTag(r)
	}), true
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
