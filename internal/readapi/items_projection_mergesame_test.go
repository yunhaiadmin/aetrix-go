package readapi

// P2-5：emby_episode_projection_state.merge_same 构建模式门回归钉。
//
// 背景：剧集投影（emby_episode_sort_projection）按各库 merge_same 构建
// （关库每行各自主保留，见 itemproj computeEpisodeRows），但状态表原本
// 只记 shelf_gate/row_count，读侧投影门不校验 merge_same——开关拨动后
// 到工人下一轮重建前，剧集投影页/总数会沿用旧模式算出的行（movie 侧
// #570 已补 merge_same 门）。修复：worker 幂等给状态表补 merge_same 列
// （老表缺列 ALTER 补、本轮重建写入），readapi 的 projectionEpisodeGate
// 与 projectionAllLibrariesGate 校验状态值与 emby_libraries 当前值一致
// （空按开，与工人同口径）；不一致/老表缺列/状态值 NULL 一律安全回落
// live。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），fixture 复用
// projFixture + dpPlayedFixture（库 2 merge_same 开：剧集主记录 5 条
// 2001/2004/2009/2011/2012；库 3 merge_same 关：剧集 3 条
// 3001/3002/3003，全库 8 条）。

import (
	"context"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/itemproj"
)

func TestEpisodeProjectionMergeSameGate(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	ctx := context.Background()
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild gate-on: %v", err)
	}

	stateMergeSame := func(libID int64) *bool {
		t.Helper()
		var v *bool
		if err := pool.QueryRow(ctx,
			`SELECT merge_same FROM emby_episode_projection_state WHERE library_id = $1`,
			libID).Scan(&v); err != nil {
			t.Fatalf("read state merge_same lib %d: %v", libID, err)
		}
		return v
	}
	if v := stateMergeSame(2); v == nil || !*v {
		t.Fatalf("lib2 state merge_same = %v, want true", v)
	}
	if v := stateMergeSame(3); v == nil || *v {
		t.Fatalf("lib3 state merge_same = %v, want false", v)
	}

	proj := projServer(t, pool, "2,3", "")
	if _, ok := proj.projectionEpisodeGate(ctx, 2); !ok {
		t.Fatal("lib2 episode gate should pass after rebuild")
	}
	if _, ok := proj.projectionEpisodeGate(ctx, 3); !ok {
		t.Fatal("lib3 episode gate should pass after rebuild")
	}
	if tot, ok := proj.projectionAllLibrariesGate(ctx); !ok || tot != 8 {
		t.Fatalf("all-libs gate after rebuild = (%d,%v), want (8,true)", tot, ok)
	}

	// ---- 1. 拨 merge_same（库 3 false→true）但未重建：门必须拒绝 ----
	if _, err := pool.Exec(ctx, `UPDATE emby_libraries SET merge_same = true WHERE id = 3`); err != nil {
		t.Fatalf("toggle lib3 merge_same: %v", err)
	}
	if _, ok := proj.projectionEpisodeGate(ctx, 3); ok {
		t.Fatal("lib3 gate must reject when merge_same toggled without rebuild")
	}
	if _, ok := proj.projectionEpisodeGate(ctx, 2); !ok {
		t.Fatal("lib2 gate should stay open (its library unchanged)")
	}
	if _, ok := proj.projectionAllLibrariesGate(ctx); ok {
		t.Fatal("all-libs gate must reject when lib3 merge_same toggled without rebuild")
	}
	// 新建 server 避开旧 dedup 缓存；投影服务必须回落 live：库 3 按
	// merge_same=true 去重只剩 3001/3003（若误用旧投影会多出 3002）。
	{
		proj := projServer(t, pool, "2,3", "")
		live := projServer(t, pool, "", "")
		gotP, totP := projSequence(t, proj, "lib3-guid", 2)
		gotL, totL := projSequence(t, live, "lib3-guid", 2)
		want := []string{"g3001", "g3003"}
		if !equalStrs(gotP, gotL) || !equalStrs(gotP, want) || totP != 2 || totL != 2 {
			t.Fatalf("stale merge_same lib3: proj %v tot %d live %v tot %d want %v", gotP, totP, gotL, totL, want)
		}
		// 多键 DatePlayed,SortName：全库门拒绝 → 回落 live。
		seqP, totMP := dpMultiSequence(t, proj, 1, "Movie,Episode")
		seqL, totML := dpMultiSequence(t, live, 1, "Movie,Episode")
		if !equalStrs(seqP, seqL) || totMP != totML || totMP != 7 {
			t.Fatalf("multi-key stale merge_same: proj %v/%d live %v/%d want total 7", seqP, totMP, seqL, totML)
		}
		// 单键 DatePlayed wantTotal：投影总数门拒绝 → 回落 live、总数 7。
		seqSP, totSP := dpSingleKeyEpisodeSequence(t, proj, 1)
		seqSL, totSL := dpSingleKeyEpisodeSequence(t, live, 1)
		if !equalStrs(seqSP, seqSL) || totSP != totSL || totSP != 7 {
			t.Fatalf("single-key stale merge_same: proj %v/%d live %v/%d want total 7", seqSP, totSP, seqSL, totSL)
		}
	}

	// ---- 2. 重建后状态写入新模式，门重新打开且投影与 live 等价 ----
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild merge_same-on: %v", err)
	}
	if v := stateMergeSame(3); v == nil || !*v {
		t.Fatalf("lib3 state merge_same after rebuild = %v, want true", v)
	}
	if _, ok := proj.projectionEpisodeGate(ctx, 3); !ok {
		t.Fatal("lib3 gate should reopen after rebuild")
	}
	if tot, ok := proj.projectionAllLibrariesGate(ctx); !ok || tot != 7 {
		t.Fatalf("all-libs gate after merge_same rebuild = (%d,%v), want (7,true)", tot, ok)
	}
	{
		proj := projServer(t, pool, "2,3", "")
		live := projServer(t, pool, "", "")
		gotP, totP := projSequence(t, proj, "lib3-guid", 2)
		gotL, totL := projSequence(t, live, "lib3-guid", 2)
		if !equalStrs(gotP, gotL) || !equalStrs(gotP, []string{"g3001", "g3003"}) || totP != 2 || totL != 2 {
			t.Fatalf("after merge_same rebuild lib3: proj %v/%d live %v/%d", gotP, totP, gotL, totL)
		}
		seqP, totMP := dpMultiSequence(t, proj, 1, "Movie,Episode")
		seqL, totML := dpMultiSequence(t, live, 1, "Movie,Episode")
		if !equalStrs(seqP, seqL) || totMP != totML || totMP != 7 {
			t.Fatalf("multi-key after merge_same rebuild: proj %v/%d live %v/%d", seqP, totMP, seqL, totML)
		}
	}

	// ---- 3. 关回去（未重建）同样门拒绝，重建后恢复 8 条 ----
	if _, err := pool.Exec(ctx, `UPDATE emby_libraries SET merge_same = false WHERE id = 3`); err != nil {
		t.Fatalf("toggle lib3 merge_same back: %v", err)
	}
	if _, ok := proj.projectionEpisodeGate(ctx, 3); ok {
		t.Fatal("lib3 gate must reject after toggling back without rebuild")
	}
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild merge_same-off: %v", err)
	}
	if v := stateMergeSame(3); v == nil || *v {
		t.Fatalf("lib3 state merge_same after restore rebuild = %v, want false", v)
	}
	if tot, ok := proj.projectionAllLibrariesGate(ctx); !ok || tot != 8 {
		t.Fatalf("all-libs gate after restore = (%d,%v), want (8,true)", tot, ok)
	}

	// ---- 4. 状态值 NULL（老表补列后尚未重建）→ 安全回落 ----
	if _, err := pool.Exec(ctx,
		`UPDATE emby_episode_projection_state SET merge_same = NULL WHERE library_id = 2`); err != nil {
		t.Fatalf("null state merge_same: %v", err)
	}
	if _, ok := proj.projectionEpisodeGate(ctx, 2); ok {
		t.Fatal("lib2 gate must reject NULL merge_same")
	}
	if _, ok := proj.projectionEpisodeGate(ctx, 3); !ok {
		t.Fatal("lib3 gate should stay open when only lib2 state is NULL")
	}
	if _, ok := proj.projectionAllLibrariesGate(ctx); ok {
		t.Fatal("all-libs gate must reject NULL merge_same")
	}
	{
		proj := projServer(t, pool, "2,3", "")
		live := projServer(t, pool, "", "")
		gotP, totP := projSequence(t, proj, "lib2-guid", 2)
		gotL, totL := projSequence(t, live, "lib2-guid", 2)
		if !equalStrs(gotP, gotL) || totP != totL {
			t.Fatalf("NULL state lib2: proj %v/%d live %v/%d", gotP, totP, gotL, totL)
		}
	}
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild after null: %v", err)
	}
	if v := stateMergeSame(2); v == nil || !*v {
		t.Fatalf("lib2 state merge_same after rebuild = %v, want true", v)
	}
	if _, ok := proj.projectionAllLibrariesGate(ctx); !ok {
		t.Fatal("all-libs gate should reopen after rebuild")
	}

	// ---- 5. 老表缺列（部署过渡期 readapi 新码 + worker 旧表）→ 安全回落；
	// worker Rebuild 的 ensureEpisodeTables 幂等补列并写入 ----
	if _, err := pool.Exec(ctx,
		`ALTER TABLE emby_episode_projection_state DROP COLUMN merge_same`); err != nil {
		t.Fatalf("drop merge_same column: %v", err)
	}
	if _, ok := proj.projectionEpisodeGate(ctx, 3); ok {
		t.Fatal("legacy state table without merge_same must fail closed")
	}
	if _, ok := proj.projectionAllLibrariesGate(ctx); ok {
		t.Fatal("all-libs gate must fail closed on legacy state table")
	}
	{
		proj := projServer(t, pool, "2,3", "")
		live := projServer(t, pool, "", "")
		seqP, totMP := dpMultiSequence(t, proj, 1, "Movie,Episode")
		seqL, totML := dpMultiSequence(t, live, 1, "Movie,Episode")
		if !equalStrs(seqP, seqL) || totMP != totML {
			t.Fatalf("legacy state table multi-key: proj %v/%d live %v/%d", seqP, totMP, seqL, totML)
		}
	}
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild migrate legacy state table: %v", err)
	}
	var colCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_attribute
		  WHERE attrelid = to_regclass('emby_episode_projection_state')
		    AND attname = 'merge_same' AND NOT attisdropped`).Scan(&colCount); err != nil {
		t.Fatalf("check column: %v", err)
	}
	if colCount != 1 {
		t.Fatalf("merge_same column not re-added: count=%d", colCount)
	}
	if v := stateMergeSame(2); v == nil || !*v {
		t.Fatalf("lib2 merge_same after migration rebuild = %v, want true", v)
	}
	if v := stateMergeSame(3); v == nil || *v {
		t.Fatalf("lib3 merge_same after migration rebuild = %v, want false", v)
	}
	if tot, ok := proj.projectionAllLibrariesGate(ctx); !ok || tot != 8 {
		t.Fatalf("all-libs gate after migration rebuild = (%d,%v), want (8,true)", tot, ok)
	}
}

// dpMultiSequence 以 limit 4 逐页取多键 DatePlayed,SortName 全序列（staff）。
func dpMultiSequence(t *testing.T, s *Server, userID int64, types string) ([]string, int64) {
	t.Helper()
	var all []string
	var total int64
	for start := 0; ; start += 4 {
		page, tot, _ := dpMultiQuery(t, s, userID, types, start, 4, true)
		if start == 0 {
			total = tot
		}
		all = append(all, page...)
		if len(page) < 4 {
			break
		}
	}
	return all, total
}

// dpSingleKeyEpisodeSequence 以 limit 4 逐页取单键 DatePlayed 降序全库
// Episode 序列（EnableTotalRecordCount=true，staff）。
func dpSingleKeyEpisodeSequence(t *testing.T, s *Server, userID int64) ([]string, int64) {
	t.Helper()
	var all []string
	var total int64
	for start := 0; ; start += 4 {
		page, tot, _ := dpAsQuery(t, s, userID, true, "Episode", "Descending", start, 4, true)
		if start == 0 {
			total = tot
		}
		all = append(all, page...)
		if len(page) < 4 {
			break
		}
	}
	return all, total
}
