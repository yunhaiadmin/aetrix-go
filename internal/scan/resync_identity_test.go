package scan

// ResyncChildrenOfSeries 回归（L-050 亲审补尾）：旧实现直接抄
// series.has_identity 级联子行，没带 identity_gate 的「所属 series
// 未软删」条件——批量软删刚把 series.deleted_at 置上，子行却被
// 刷成已删剧的旧 has_identity（绑定剧删后子行仍 true）。
//
// Python resync_children_of_series 口径：逐 series 算有效判据
// （_row_effective：identity_bound 在位以它为准、否则原始字段现算，
// 且 deleted_at 为空）；有效 → 子行 has_identity=true；无效（含已
// 软删）→ 子行 has_identity=子行自身 identity_bound。
//
// 本测试不用真库：resyncQuerier 记录 Exec 的 SQL 与参数，
// LoadItemsByIDs 的 Query 返回预置 series 行。

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// resyncRows 按预置 items 逐行产出（Scan 顺序与 scanOneItem 一致）。
type resyncRows struct {
	items []*Item
	idx   int
}

func (r *resyncRows) Close()                        {}
func (r *resyncRows) Err() error                    { return nil }
func (r *resyncRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *resyncRows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (r *resyncRows) Next() bool {
	if r.idx < len(r.items) {
		r.idx++
		return true
	}
	return false
}
func (r *resyncRows) Scan(dest ...any) error {
	it := r.items[r.idx-1]
	if len(dest) != 1+len(itemFieldIdx) {
		return fmt.Errorf("resyncRows: 预期 %d 个 dest，实得 %d", 1+len(itemFieldIdx), len(dest))
	}
	*dest[0].(*int64) = it.ID
	v := reflect.ValueOf(it).Elem()
	for i, fi := range itemFieldIdx {
		reflect.ValueOf(dest[1+i]).Elem().Set(v.Field(fi))
	}
	return nil
}
func (r *resyncRows) Values() ([]any, error) { return nil, fmt.Errorf("resyncRows: 不支持 Values") }
func (r *resyncRows) RawValues() [][]byte    { return nil }
func (r *resyncRows) Conn() *pgx.Conn        { return nil }
func (r *resyncRows) TypeMap() *pgtype.Map   { return nil }

type resyncQuerier struct {
	byID  map[int64]*Item
	execs []l050Call
}

func (q *resyncQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if !strings.Contains(sql, "WHERE id = ANY($1)") {
		return nil, fmt.Errorf("resyncQuerier: 未预期的 Query: %s", sql)
	}
	ids, _ := args[0].([]int64)
	rows := &resyncRows{}
	for _, id := range ids {
		if it, ok := q.byID[id]; ok {
			rows.items = append(rows.items, it)
		}
	}
	return rows, nil
}

func (q *resyncQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return &l050Row{err: fmt.Errorf("resyncQuerier: 未预期的 QueryRow: %s", sql)}
}

func (q *resyncQuerier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.execs = append(q.execs, l050Call{sql: sql, args: args})
	return pgconn.CommandTag{}, nil
}

// partitionExec 找 SET 片段命中的那条 UPDATE，返回其 series_id 分区。
func partitionExec(t *testing.T, q *resyncQuerier, setFragment string) []int64 {
	t.Helper()
	for _, c := range q.execs {
		if strings.Contains(c.sql, setFragment) {
			ids, ok := c.args[0].([]int64)
			if !ok {
				t.Fatalf("分区参数不是 []int64: %v", c.args)
			}
			return ids
		}
	}
	return nil
}

func TestResyncChildrenOfSeriesDeletedSeriesFallsBackToOwn(t *testing.T) {
	now := time.Now()
	boundDeleted := &Item{ID: 11, ItemType: "series", TmdbID: strPtr("123"), DeletedAt: &now}
	boundDeleted.HasIdentity = boolPtrV(true) // 软删前的旧物化值，不许再抄给子行
	boundAlive := &Item{ID: 12, ItemType: "series", TmdbID: strPtr("456")}
	unboundAlive := &Item{ID: 13, ItemType: "series"}
	q := &resyncQuerier{byID: map[int64]*Item{11: boundDeleted, 12: boundAlive, 13: unboundAlive}}

	s := &Store{}
	if err := s.ResyncChildrenOfSeries(context.Background(), q, []int64{11, 12, 13}); err != nil {
		t.Fatalf("ResyncChildrenOfSeries: %v", err)
	}

	// 有效分区（未软删且已绑定）只有 12：子行 has_identity=true。
	if got := partitionExec(t, q, "has_identity=true"); !reflect.DeepEqual(got, []int64{12}) {
		t.Errorf("has_identity=true 分区 = %v, want [12]", got)
	}
	// 无效分区（已软删的 11、未绑定的 13）：子行回落自身 identity_bound。
	if got := partitionExec(t, q, "has_identity=identity_bound"); !reflect.DeepEqual(got, []int64{11, 13}) {
		t.Errorf("has_identity=identity_bound 分区 = %v, want [11 13]", got)
	}
	// 旧实现「抄 series.has_identity」的语句形态不许再出现。
	for _, c := range q.execs {
		if strings.Contains(c.sql, "FROM emby_items s") || strings.Contains(c.sql, "s.has_identity") {
			t.Errorf("仍在抄 series.has_identity: %s", c.sql)
		}
	}
}

func TestResyncChildrenOfSeriesEmptyIDs(t *testing.T) {
	q := &resyncQuerier{byID: map[int64]*Item{}}
	s := &Store{}
	if err := s.ResyncChildrenOfSeries(context.Background(), q, nil); err != nil {
		t.Fatalf("ResyncChildrenOfSeries(nil): %v", err)
	}
	if len(q.execs) != 0 {
		t.Errorf("空 ids 不应发 UPDATE，实得 %v", q.execs)
	}
}
