package enrich

// L-050 回归（enrich 写回面）：identity_gate 的 flush 钩子对每一行
// 都维护 has_identity（season/episode = 自身绑定 OR 所属 series
// 已绑定且未软删；series 判据翻转级联子行）。Go 移植把子行
// has_identity 只留给级联、而级联 CascadeSeriesIdentity 从无调用
// 方——已绑定剧的新集 has_identity 永远 NULL、不上货架。
//
// 本测试不用真库：l050Querier 的 Query 按 id 喂预置行（LoadItem
// 用），Exec 记录全部写语句。

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type l050Exec struct {
	sql  string
	args []any
}

type l050Rows struct {
	fields []string
	rows   []map[string]any
	idx    int
}

func (r *l050Rows) Close()                        {}
func (r *l050Rows) Err() error                    { return nil }
func (r *l050Rows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *l050Rows) FieldDescriptions() []pgconn.FieldDescription {
	out := make([]pgconn.FieldDescription, len(r.fields))
	for i, f := range r.fields {
		out[i].Name = f
	}
	return out
}
func (r *l050Rows) Next() bool {
	if r.idx < len(r.rows) {
		r.idx++
		return true
	}
	return false
}
func (r *l050Rows) Scan(dest ...any) error { return fmt.Errorf("l050Rows: 不应 Scan") }
func (r *l050Rows) Values() ([]any, error) {
	row := r.rows[r.idx-1]
	out := make([]any, len(r.fields))
	for i, f := range r.fields {
		out[i] = row[f]
	}
	return out, nil
}
func (r *l050Rows) RawValues() [][]byte  { return nil }
func (r *l050Rows) Conn() *pgx.Conn      { return nil }
func (r *l050Rows) TypeMap() *pgtype.Map { return nil }

type l050ErrRow struct{ err error }

func (r l050ErrRow) Scan(dest ...any) error { return r.err }

type l050Querier struct {
	byID  map[int64]map[string]any
	execs []l050Exec
}

func (q *l050Querier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.execs = append(q.execs, l050Exec{sql: sql, args: args})
	return pgconn.CommandTag{}, nil
}

func (q *l050Querier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if !strings.Contains(sql, "FROM emby_items WHERE id=") {
		return nil, fmt.Errorf("l050Querier: 未预期的 Query: %s", sql)
	}
	id, _ := args[0].(int64)
	if row, ok := q.byID[id]; ok {
		return &l050Rows{fields: ItemColumns, rows: []map[string]any{row}}, nil
	}
	return &l050Rows{fields: ItemColumns}, nil
}

func (q *l050Querier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return l050ErrRow{err: fmt.Errorf("l050Querier: 未预期的 QueryRow: %s", sql)}
}

// flagArgs 从一条 UPDATE 里取 identity_bound / has_identity 的参数
// 值：SaveItem 的 SET 顺序为脏列在前、identity_bound、
// has_identity、最后 id——按集合子句定位参数下标。
func flagArgs(t *testing.T, e l050Exec) (bound, has bool) {
	t.Helper()
	setPart := e.sql[strings.Index(e.sql, "SET ")+4 : strings.Index(e.sql, " WHERE")]
	parts := strings.Split(setPart, ", ")
	pos := map[string]int{}
	for i, p := range parts {
		kv := strings.SplitN(p, "=", 2)
		pos[strings.TrimSpace(kv[0])] = i
	}
	bi, ok1 := pos["identity_bound"]
	hi, ok2 := pos["has_identity"]
	if !ok1 || !ok2 {
		t.Fatalf("UPDATE 未同时写 identity_bound 与 has_identity: %s", e.sql)
	}
	b, ok := e.args[bi].(bool)
	if !ok {
		t.Fatalf("identity_bound 参数类型 %T", e.args[bi])
	}
	h, ok := e.args[hi].(bool)
	if !ok {
		t.Fatalf("has_identity 参数类型 %T", e.args[hi])
	}
	return b, h
}

// TestL050SaveItemEpisodeFollowsSeries 集自身未绑定、所属剧已绑定
// → 写回必须带 has_identity=true（此前子行根本不写这一列）。
func TestL050SaveItemEpisodeFollowsSeries(t *testing.T) {
	ep := NewItemFromRow(map[string]any{
		"id": int64(11), "item_type": "episode", "series_id": int64(99),
		"name": "第 78 集", "identity_bound": false, "has_identity": nil,
	})
	q := &l050Querier{byID: map[int64]map[string]any{99: {
		"id": int64(99), "item_type": "series", "tmdb_id": "555",
		"identity_bound": true, "deleted_at": nil,
	}}}
	if err := SaveItem(context.Background(), q, ep); err != nil {
		t.Fatalf("SaveItem 失败: %v", err)
	}
	if len(q.execs) != 1 {
		t.Fatalf("应有 1 条 UPDATE，实得 %d: %v", len(q.execs), q.execs)
	}
	bound, has := flagArgs(t, q.execs[0])
	if bound || !has {
		t.Fatalf("集应 bound=false/has=true，实得 %v/%v", bound, has)
	}
	// MB-03/MB-06 扩围：同一条写回顺手刷新 date_modified 并按 name
	// 重算拼音两列（集原 pinyin 为 NULL，应被治愈）。
	for _, frag := range []string{"date_modified=", "pinyin_full=", "pinyin_initials="} {
		if !strings.Contains(q.execs[0].sql, frag) {
			t.Fatalf("UPDATE 未带 %s: %s", frag, q.execs[0].sql)
		}
	}
}

// TestL050SaveItemEpisodeUnboundSeries 剧未绑定且已软删两种形态下
// 集的 has_identity 都应为 false 并真实落库（不是留 NULL）。
func TestL050SaveItemEpisodeUnboundSeries(t *testing.T) {
	for name, seriesRow := range map[string]map[string]any{
		"剧未绑定": {"id": int64(99), "item_type": "series", "tmdb_id": "",
			"identity_bound": false, "deleted_at": nil},
		"剧已软删": {"id": int64(99), "item_type": "series", "tmdb_id": "555",
			"identity_bound": true, "deleted_at": "2026-01-01T00:00:00Z"},
	} {
		ep := NewItemFromRow(map[string]any{
			"id": int64(11), "item_type": "episode", "series_id": int64(99),
			"name": "第 78 集", "identity_bound": false, "has_identity": nil,
		})
		q := &l050Querier{byID: map[int64]map[string]any{99: seriesRow}}
		if err := SaveItem(context.Background(), q, ep); err != nil {
			t.Fatalf("%s: SaveItem 失败: %v", name, err)
		}
		if len(q.execs) != 1 {
			t.Fatalf("%s: 应有 1 条 UPDATE，实得 %d", name, len(q.execs))
		}
		_, has := flagArgs(t, q.execs[0])
		if has {
			t.Fatalf("%s: 集 has_identity 应为 false", name)
		}
	}
}

// TestL050SaveItemSeriesFlipCascades series 由未绑定变已绑定时，
// 同一写回必须级联子行 has_identity（Python after_flush 钩子）。
func TestL050SaveItemSeriesFlipCascades(t *testing.T) {
	s := NewItemFromRow(map[string]any{
		"id": int64(99), "item_type": "series", "name": "某剧",
		"tmdb_id": "", "identity_bound": false, "has_identity": false,
		"deleted_at": nil,
	})
	s.Set("tmdb_id", "777")
	q := &l050Querier{}
	if err := SaveItem(context.Background(), q, s); err != nil {
		t.Fatalf("SaveItem 失败: %v", err)
	}
	if len(q.execs) != 2 {
		t.Fatalf("应有 行 UPDATE + 级联 UPDATE 共 2 条，实得 %d: %v", len(q.execs), q.execs)
	}
	if !strings.Contains(q.execs[1].sql, "child") ||
		!strings.Contains(q.execs[1].sql, "has_identity") {
		t.Fatalf("第二条应为子行级联 UPDATE，实得: %s", q.execs[1].sql)
	}
	if id, ok := q.execs[1].args[0].(int64); !ok || id != 99 {
		t.Fatalf("级联参数应为 series id 99，实得 %v", q.execs[1].args)
	}
}
