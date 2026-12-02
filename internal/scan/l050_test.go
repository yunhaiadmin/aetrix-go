package scan

// L-050 回归：Go 扫描入库不写 date_added、子行 has_identity 物化
// 列恒 NULL（Python 侧由 models 的 Column default 与 identity_gate
// 的 Session flush 钩子隐含维护，移植时漏掉）。
//
// 生产实证（2026-12-02 parent 亲查）：emby_items 中 episode 的
// date_added 最大值冻结在 2026-11-30 06:59 UTC（第 4 步 Go 扫描
// 接管当日），779 行 date_added 为 NULL；同批 775 集 has_identity
// 全 NULL（所属 21 部剧 has_identity 全 true）——TG 入库播报选片
// 硬条件 date_added 非空、货架 identity_clause 只读 has_identity，
// 两面同时中招。
//
// 本测试不用真库：l050Querier 记录 QueryRow 的 SQL 与参数，
// INSERT 返回假 id、按 id 查返回预置整行。

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

type l050Call struct {
	sql  string
	args []any
}

// l050Row 实现 pgx.Row：item 非空时按 scanOneItem 的 dest 顺序填整行。
type l050Row struct {
	id   int64
	item *Item
	err  error
}

func (r *l050Row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if r.item != nil {
		if len(dest) != 1+len(itemFieldIdx) {
			return fmt.Errorf("l050Row: 整行 Scan 预期 %d 个 dest，实得 %d", 1+len(itemFieldIdx), len(dest))
		}
		*dest[0].(*int64) = r.item.ID
		v := reflect.ValueOf(r.item).Elem()
		for i, fi := range itemFieldIdx {
			reflect.ValueOf(dest[1+i]).Elem().Set(v.Field(fi))
		}
		return nil
	}
	if len(dest) != 1 {
		return fmt.Errorf("l050Row: 预期 1 个 dest，实得 %d", len(dest))
	}
	*dest[0].(*int64) = r.id
	return nil
}

type l050Querier struct {
	byID  map[int64]*Item
	calls []l050Call
}

func (q *l050Querier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return nil, fmt.Errorf("l050Querier: 未预期 Query: %s", sql)
}

func (q *l050Querier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	q.calls = append(q.calls, l050Call{sql: sql, args: args})
	switch {
	case strings.HasPrefix(sql, "INSERT INTO emby_items"):
		return &l050Row{id: 4242}
	case strings.Contains(sql, "WHERE id=$1"):
		id, _ := args[0].(int64)
		if it, ok := q.byID[id]; ok {
			return &l050Row{item: it}
		}
		return &l050Row{err: pgx.ErrNoRows}
	default:
		return &l050Row{err: fmt.Errorf("l050Querier: 未预期的 SQL: %s", sql)}
	}
}

func (q *l050Querier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.calls = append(q.calls, l050Call{sql: sql, args: args})
	return pgconn.CommandTag{}, nil
}

func (q *l050Querier) insertCall(t *testing.T) l050Call {
	t.Helper()
	for _, c := range q.calls {
		if strings.HasPrefix(c.sql, "INSERT INTO emby_items") {
			return c
		}
	}
	t.Fatalf("未捕获到 INSERT INTO emby_items，calls=%v", q.calls)
	return l050Call{}
}

// insertCols 解析 INSERT 语句的列清单（第一个括号组）。
func insertCols(t *testing.T, sql string) []string {
	t.Helper()
	open := strings.Index(sql, "(")
	cls := strings.Index(sql, ")")
	if open < 0 || cls < 0 || cls < open {
		t.Fatalf("INSERT 语句无列清单: %s", sql)
	}
	parts := strings.Split(sql[open+1:cls], ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// claimValue 解析 ClaimGUID 这类「字面量与 $n 混排」的 INSERT：
// 按列名在 VALUES 令牌序列里定位，$n 取 args[n-1]、true/false
// 字面量取布尔、其余返回原始令牌。
func claimValue(t *testing.T, sql string, args []any, col string) any {
	t.Helper()
	cols := insertCols(t, sql)
	vi := strings.Index(sql, "VALUES")
	if vi < 0 {
		t.Fatalf("INSERT 无 VALUES: %s", sql)
	}
	rest := sql[vi+len("VALUES"):]
	open := strings.Index(rest, "(")
	cls := strings.Index(rest, ")")
	if open < 0 || cls < 0 {
		t.Fatalf("VALUES 无值清单: %s", sql)
	}
	toks := strings.Split(rest[open+1:cls], ",")
	for i := range toks {
		toks[i] = strings.TrimSpace(toks[i])
	}
	if len(toks) != len(cols) {
		t.Fatalf("列数 %d 与值数 %d 不一致: %s", len(cols), len(toks), sql)
	}
	for i, c := range cols {
		if c != col {
			continue
		}
		tok := toks[i]
		if strings.HasPrefix(tok, "$") {
			var n int
			if _, err := fmt.Sscanf(tok, "$%d", &n); err != nil || n < 1 || n > len(args) {
				t.Fatalf("列 %s 的参数 %s 越界", col, tok)
			}
			return args[n-1]
		}
		if tok == "true" {
			return true
		}
		if tok == "false" {
			return false
		}
		return tok
	}
	t.Fatalf("列清单 %v 里没有 %s", cols, col)
	return nil
}

func colArg(t *testing.T, cols []string, args []any, col string) any {
	t.Helper()
	for i, c := range cols {
		if c == col {
			if i >= len(args) {
				t.Fatalf("列 %s 在第 %d 位但只有 %d 个参数", col, i, len(args))
			}
			return args[i]
		}
	}
	t.Fatalf("列清单 %v 里没有 %s", cols, col)
	return nil
}

func asTime(t *testing.T, v any, col string) time.Time {
	t.Helper()
	switch tv := v.(type) {
	case time.Time:
		return tv
	case *time.Time:
		if tv == nil {
			t.Fatalf("列 %s 的参数是 nil *time.Time（L-050：落库即 NULL）", col)
		}
		return *tv
	default:
		t.Fatalf("列 %s 的参数类型 %T，不是时间", col, v)
		return time.Time{}
	}
}

func asBool(t *testing.T, v any, col string) bool {
	t.Helper()
	switch bv := v.(type) {
	case bool:
		return bv
	case *bool:
		if bv == nil {
			t.Fatalf("列 %s 的参数是 nil *bool（L-050：落库即 NULL）", col)
		}
		return *bv
	default:
		t.Fatalf("列 %s 的参数类型 %T，不是布尔", col, v)
		return false
	}
}

// TestL050ClaimGUIDStampsDefaults 占位插入必须带 date_added（当前
// 时间）与身份物化两列（裸占位行无编号无 series → 恒 false，
// 与 Python flush 钩子对同形态新行的计算结果一致）。
func TestL050ClaimGUIDStampsDefaults(t *testing.T) {
	s := &Store{}
	q := &l050Querier{}
	before := time.Now()
	id, won, err := s.ClaimGUID(context.Background(), q,
		"guid-l050", 2, "episode", "某剧 第 78 集", "mount://1/show/s01e78.mkv")
	after := time.Now()
	if err != nil || !won || id != 4242 {
		t.Fatalf("ClaimGUID 结果异常: id=%d won=%v err=%v", id, won, err)
	}
	call := q.insertCall(t)
	added := asTime(t, claimValue(t, call.sql, call.args, "date_added"), "date_added")
	if added.Before(before.Add(-2*time.Second)) || added.After(after.Add(2*time.Second)) {
		t.Fatalf("date_added=%v 不在插入时刻窗口 [%v, %v] 内", added, before, after)
	}
	if b := asBool(t, claimValue(t, call.sql, call.args, "identity_bound"), "identity_bound"); b {
		t.Fatal("裸占位行 identity_bound 应为 false")
	}
	if b := asBool(t, claimValue(t, call.sql, call.args, "has_identity"), "has_identity"); b {
		t.Fatal("裸占位行 has_identity 应为 false")
	}
	// MB-03/04/05/06 扩围：模型默认值列与拼音、date_modified 同批落值。
	modified := asTime(t, claimValue(t, call.sql, call.args, "date_modified"), "date_modified")
	if !modified.Equal(added) {
		t.Fatalf("date_modified=%v 应与 date_added 同为插入时刻 %v", modified, added)
	}
	for _, col := range []string{"is_hidden", "metadata_locked", "enrich_field_refill_done"} {
		if b := asBool(t, claimValue(t, call.sql, call.args, col), col); b {
			t.Fatalf("占位行 %s 应为 false", col)
		}
	}
	for _, col := range []string{"enrich_attempts", "enrich_priority",
		"enrich_failed_reschedules", "enrich_none_reschedules"} {
		if v := claimValue(t, call.sql, call.args, col); v != "0" {
			t.Fatalf("占位行 %s 应为字面量 0，实得 %v", col, v)
		}
	}
	if v := claimValue(t, call.sql, call.args, "pinyin_full"); v != pinyin.Full("某剧 第 78 集") {
		t.Fatalf("pinyin_full=%v，应为 %v", v, pinyin.Full("某剧 第 78 集"))
	}
	if v := claimValue(t, call.sql, call.args, "pinyin_initials"); v != pinyin.Initials("某剧 第 78 集") {
		t.Fatalf("pinyin_initials=%v，应为 %v", v, pinyin.Initials("某剧 第 78 集"))
	}
}

// TestL050InsertItemStampsDateAdded InsertItem 在 DateAdded 为空时
// 自动盖当前时间；调用方已显式给值时不许覆盖（series/season 骨架
// 行由 process 层显式赋值）。
func TestL050InsertItemStampsDateAdded(t *testing.T) {
	s := &Store{}
	q := &l050Querier{}
	it := &Item{GUID: "g-l050-movie", LibraryID: 2, ItemType: "movie", Name: "某片"}
	before := time.Now()
	if _, err := s.InsertItem(context.Background(), q, it); err != nil {
		t.Fatalf("InsertItem 失败: %v", err)
	}
	after := time.Now()
	if it.DateAdded == nil {
		t.Fatal("InsertItem 后 DateAdded 仍为 nil（L-050）")
	}
	if it.DateAdded.Before(before.Add(-2*time.Second)) || it.DateAdded.After(after.Add(2*time.Second)) {
		t.Fatalf("DateAdded=%v 不在插入时刻窗口内", it.DateAdded)
	}
	call := q.insertCall(t)
	added := asTime(t, colArg(t, insertCols(t, call.sql), call.args, "date_added"), "date_added")
	if !added.Equal(*it.DateAdded) {
		t.Fatalf("落库 date_added=%v 与结构体 %v 不一致", added, it.DateAdded)
	}

	preset := time.Date(2021, 5, 6, 7, 8, 9, 0, time.UTC)
	it2 := &Item{GUID: "g-l050-series", LibraryID: 2, ItemType: "series",
		Name: "某剧", DateAdded: &preset}
	if _, err := s.InsertItem(context.Background(), &l050Querier{}, it2); err != nil {
		t.Fatalf("InsertItem(preset) 失败: %v", err)
	}
	if it2.DateAdded == nil || !it2.DateAdded.Equal(preset) {
		t.Fatalf("显式 DateAdded 被覆盖: %v", it2.DateAdded)
	}
}

// TestL050InsertItemIdentityFlags InsertItem 落库前按 identity_gate
// 口径算好两列：movie 自身绑定即 true；裸 episode 恒 false；
// season 跟随所属 series（已绑定未软删 → true；已软删 → false）。
func TestL050InsertItemIdentityFlags(t *testing.T) {
	s := &Store{}
	ctx := context.Background()

	tmdb := "12345"
	movie := &Item{GUID: "g-l050-bm", LibraryID: 2, ItemType: "movie",
		Name: "某片", TmdbID: &tmdb}
	q := &l050Querier{}
	if _, err := s.InsertItem(ctx, q, movie); err != nil {
		t.Fatalf("InsertItem(movie) 失败: %v", err)
	}
	if movie.IdentityBound == nil || !*movie.IdentityBound {
		t.Fatalf("带 tmdb 的 movie identity_bound 应为 true，实得 %v", movie.IdentityBound)
	}
	if movie.HasIdentity == nil || !*movie.HasIdentity {
		t.Fatalf("带 tmdb 的 movie has_identity 应为 true，实得 %v", movie.HasIdentity)
	}
	call := q.insertCall(t)
	if !asBool(t, colArg(t, insertCols(t, call.sql), call.args, "has_identity"), "has_identity") {
		t.Fatal("落库参数 has_identity 应为 true")
	}

	ep := &Item{GUID: "g-l050-ep", LibraryID: 2, ItemType: "episode", Name: "第 1 集"}
	if _, err := s.InsertItem(ctx, &l050Querier{}, ep); err != nil {
		t.Fatalf("InsertItem(episode) 失败: %v", err)
	}
	if ep.IdentityBound == nil || *ep.IdentityBound || ep.HasIdentity == nil || *ep.HasIdentity {
		t.Fatalf("裸 episode 两列应为 false/false，实得 %v/%v", ep.IdentityBound, ep.HasIdentity)
	}

	seriesID := int64(777)
	boundSeries := &Item{ID: seriesID, ItemType: "series", Name: "某剧", TmdbID: &tmdb}
	season := &Item{GUID: "g-l050-season", LibraryID: 2, ItemType: "season",
		Name: "第 1 季", SeriesID: &seriesID}
	q2 := &l050Querier{byID: map[int64]*Item{seriesID: boundSeries}}
	if _, err := s.InsertItem(ctx, q2, season); err != nil {
		t.Fatalf("InsertItem(season) 失败: %v", err)
	}
	if season.HasIdentity == nil || !*season.HasIdentity {
		t.Fatalf("所属剧已绑定的 season has_identity 应为 true，实得 %v", season.HasIdentity)
	}

	deletedAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	deadSeries := &Item{ID: seriesID, ItemType: "series", Name: "某剧",
		TmdbID: &tmdb, DeletedAt: &deletedAt}
	season2 := &Item{GUID: "g-l050-season2", LibraryID: 2, ItemType: "season",
		Name: "第 1 季", SeriesID: &seriesID}
	q3 := &l050Querier{byID: map[int64]*Item{seriesID: deadSeries}}
	if _, err := s.InsertItem(ctx, q3, season2); err != nil {
		t.Fatalf("InsertItem(season2) 失败: %v", err)
	}
	if season2.HasIdentity == nil || *season2.HasIdentity {
		t.Fatalf("所属剧已软删的 season has_identity 应为 false，实得 %v", season2.HasIdentity)
	}
}

// TestL050InsertItemModelDefaults InsertItem 落库前把 Python 模型
// 默认值列（MB-04/05）、date_modified 插入默认（MB-03）与拼音派生
// 列（MB-06）一并填好，不许落 NULL。
func TestL050InsertItemModelDefaults(t *testing.T) {
	s := &Store{}
	it := &Item{GUID: "g-l050-def", LibraryID: 2, ItemType: "movie", Name: "庆余年"}
	before := time.Now()
	if _, err := s.InsertItem(context.Background(), &l050Querier{}, it); err != nil {
		t.Fatalf("InsertItem 失败: %v", err)
	}
	after := time.Now()
	if it.IsHidden == nil || *it.IsHidden {
		t.Fatalf("is_hidden 应为 false，实得 %v", it.IsHidden)
	}
	if it.MetadataLocked == nil || *it.MetadataLocked {
		t.Fatalf("metadata_locked 应为 false，实得 %v", it.MetadataLocked)
	}
	for name, p := range map[string]**int{
		"EnrichAttempts": &it.EnrichAttempts, "EnrichPriority": &it.EnrichPriority,
		"EnrichFailedReschedules": &it.EnrichFailedReschedules,
		"EnrichNoneReschedules":   &it.EnrichNoneReschedules,
	} {
		if *p == nil || **p != 0 {
			t.Fatalf("%s 应为 0，实得 %v", name, *p)
		}
	}
	if it.EnrichFieldRefillDone == nil || *it.EnrichFieldRefillDone {
		t.Fatalf("enrich_field_refill_done 应为 false，实得 %v", it.EnrichFieldRefillDone)
	}
	if it.DateModified == nil ||
		it.DateModified.Before(before.Add(-2*time.Second)) ||
		it.DateModified.After(after.Add(2*time.Second)) {
		t.Fatalf("date_modified 应为插入时刻，实得 %v", it.DateModified)
	}
	if it.PinyinFull == nil || *it.PinyinFull != pinyin.Full("庆余年") {
		t.Fatalf("pinyin_full 应为 %v，实得 %v", pinyin.Full("庆余年"), it.PinyinFull)
	}
	if it.PinyinInitials == nil || *it.PinyinInitials != pinyin.Initials("庆余年") {
		t.Fatalf("pinyin_initials 应为 %v，实得 %v", pinyin.Initials("庆余年"), it.PinyinInitials)
	}
}

// TestL050UpdateItemDiffOnupdate 写回路径的 onupdate / before_update
// 等价维护（MB-03/MB-06）：改名写回必须顺手刷新 date_modified 并
// 按新名重算拼音两列。
func TestL050UpdateItemDiffOnupdate(t *testing.T) {
	s := &Store{}
	oldModified := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	oldFull, oldInit := "jiu", "j"
	old := &Item{ID: 7, GUID: "g-l050-upd", LibraryID: 2, ItemType: "movie",
		Name: "旧名", DateModified: &oldModified,
		PinyinFull: &oldFull, PinyinInitials: &oldInit}
	nw := *old
	nw.Name = "庆余年第二季"
	q := &l050Querier{}
	if err := s.UpdateItemDiff(context.Background(), q, old, &nw); err != nil {
		t.Fatalf("UpdateItemDiff 失败: %v", err)
	}
	if len(q.calls) != 1 {
		t.Fatalf("应有 1 条 UPDATE，实得 %d", len(q.calls))
	}
	call := q.calls[0]
	setPart := call.sql[strings.Index(call.sql, "SET ")+4 : strings.Index(call.sql, " WHERE")]
	pos := map[string]int{}
	for i, p := range strings.Split(setPart, ",") {
		pos[strings.SplitN(strings.TrimSpace(p), "=", 2)[0]] = i
	}
	mi, ok := pos["date_modified"]
	if !ok {
		t.Fatalf("UPDATE 未带 date_modified: %s", call.sql)
	}
	mt, ok := call.args[mi].(*time.Time)
	if !ok || mt == nil || !mt.After(oldModified) {
		t.Fatalf("date_modified 应刷新到当前时刻，实得 %v", call.args[mi])
	}
	pi, ok := pos["pinyin_full"]
	if !ok || call.args[pi] == nil || *call.args[pi].(*string) != pinyin.Full("庆余年第二季") {
		t.Fatalf("pinyin_full 应按新名重算，实得 %v", call.args)
	}
	ii, ok := pos["pinyin_initials"]
	if !ok || call.args[ii] == nil || *call.args[ii].(*string) != pinyin.Initials("庆余年第二季") {
		t.Fatalf("pinyin_initials 应按新名重算，实得 %v", call.args)
	}
	if nw.DateModified == nil || !nw.DateModified.After(oldModified) {
		t.Fatalf("结构体 date_modified 未刷新: %v", nw.DateModified)
	}
}

// TestL050ApplyIdentityFlags 扫描写回点的判据重算（纯函数）：
// 集自身绑定、集跟随剧、剧已软删、非治理类型恒真四种形态。
func TestL050ApplyIdentityFlags(t *testing.T) {
	tmdb := "999"
	boundSeries := &Item{ItemType: "series", TmdbID: &tmdb}
	deletedAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	deadSeries := &Item{ItemType: "series", TmdbID: &tmdb, DeletedAt: &deletedAt}

	ep := &Item{ItemType: "episode"}
	applyIdentityFlags(ep, boundSeries)
	if ep.HasIdentity == nil || !*ep.HasIdentity || ep.IdentityBound == nil || *ep.IdentityBound {
		t.Fatalf("跟随已绑定剧的集应 bound=false/has=true，实得 %v/%v", ep.IdentityBound, ep.HasIdentity)
	}

	ep2 := &Item{ItemType: "episode"}
	applyIdentityFlags(ep2, deadSeries)
	if ep2.HasIdentity == nil || *ep2.HasIdentity {
		t.Fatalf("跟随已软删剧的集 has_identity 应为 false，实得 %v", ep2.HasIdentity)
	}

	ep3 := &Item{ItemType: "episode", ImdbID: strPtr("tt1234567")}
	applyIdentityFlags(ep3, nil)
	if ep3.HasIdentity == nil || !*ep3.HasIdentity || ep3.IdentityBound == nil || !*ep3.IdentityBound {
		t.Fatalf("自身带 imdb 的集应 bound=true/has=true，实得 %v/%v", ep3.IdentityBound, ep3.HasIdentity)
	}

	person := &Item{ItemType: "person"}
	applyIdentityFlags(person, nil)
	if person.HasIdentity == nil || !*person.HasIdentity {
		t.Fatalf("非治理类型 has_identity 恒真，实得 %v", person.HasIdentity)
	}

	ext := &Item{ItemType: "movie", ExternalIDs: strPtr(`{"douban": "12345678"}`)}
	applyIdentityFlags(ext, nil)
	if ext.IdentityBound == nil || !*ext.IdentityBound || ext.HasIdentity == nil || !*ext.HasIdentity {
		t.Fatalf("external_ids 豆瓣编号应算绑定，实得 %v/%v", ext.IdentityBound, ext.HasIdentity)
	}
	blank := &Item{ItemType: "movie", ExternalIDs: strPtr(`{"douban": "  "}`), TmdbID: strPtr("   ")}
	applyIdentityFlags(blank, nil)
	if blank.IdentityBound == nil || *blank.IdentityBound {
		t.Fatalf("空白编号不算绑定，实得 %v", blank.IdentityBound)
	}
}
