package mergeversions

// ensureTargetSeason 新建季行身份两列回归（L-050 亲审补尾）：
// INSERT 列清单此前缺 identity_bound / has_identity，新季行两列
// 落 NULL。Python 侧 _ensure_target_season 走 ORM，identity_gate
// 的 flush 钩子对新建 season 行同样计算：季行自身无任何编号 →
// identity_bound=false；has_identity 按 _resolved_verdict 的
// season 口径 = 自身 OR 所属 series 有效判据（已绑定且未软删）。
//
// 本测试不用真库：foldFakeTx 记录 INSERT 的 SQL 与参数，
// Query 恒空（无既有季行、无 guid 冲突行）。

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

// foldFakeRows 空结果集。
type foldFakeRows struct{}

func (foldFakeRows) Close()                        {}
func (foldFakeRows) Err() error                    { return nil }
func (foldFakeRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (foldFakeRows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (foldFakeRows) Next() bool             { return false }
func (foldFakeRows) Scan(dest ...any) error { return fmt.Errorf("foldFakeRows: 不应 Scan") }
func (foldFakeRows) Values() ([]any, error) { return nil, fmt.Errorf("foldFakeRows: 不支持 Values") }
func (foldFakeRows) RawValues() [][]byte    { return nil }
func (foldFakeRows) Conn() *pgx.Conn        { return nil }
func (foldFakeRows) TypeMap() *pgtype.Map   { return nil }

// foldFakeRow 实现 pgx.Row：item 非空时按 scanItem 的 dest 顺序
// （= item 结构体字段顺序）填整行；否则按单 id 填。
type foldFakeRow struct {
	id   int64
	item *item
	err  error
}

func (r *foldFakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if r.item != nil {
		v := reflect.ValueOf(r.item).Elem()
		if len(dest) != v.NumField() {
			return fmt.Errorf("foldFakeRow: 整行 Scan 预期 %d 个 dest，实得 %d", v.NumField(), len(dest))
		}
		for i := 0; i < v.NumField(); i++ {
			reflect.ValueOf(dest[i]).Elem().Set(v.Field(i))
		}
		return nil
	}
	if len(dest) != 1 {
		return fmt.Errorf("foldFakeRow: 预期 1 个 dest，实得 %d", len(dest))
	}
	*dest[0].(*int64) = r.id
	return nil
}

type foldFakeTx struct {
	insertSQL  string
	insertArgs []any
	loaded     *item
}

func (tx *foldFakeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return foldFakeRows{}, nil
}

func (tx *foldFakeTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "INSERT INTO emby_items"):
		tx.insertSQL = sql
		tx.insertArgs = args
		return &foldFakeRow{id: tx.loaded.ID}
	case strings.Contains(sql, "WHERE id = $1"):
		return &foldFakeRow{item: tx.loaded}
	default:
		return &foldFakeRow{err: fmt.Errorf("foldFakeTx: 未预期的 SQL: %s", sql)}
	}
}

func (tx *foldFakeTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

// insertArg 按列名从捕获的 INSERT 里取对应值：VALUES 里该列的
// 表达式是 $n 时返回第 n 个参数，是字面量时按字面量返回
// （false/true → bool，其余原样字符串）。
func insertArg(t *testing.T, tx *foldFakeTx, col string) any {
	t.Helper()
	open := strings.Index(tx.insertSQL, "(")
	cls := strings.Index(tx.insertSQL, ")")
	if open < 0 || cls < 0 || cls < open {
		t.Fatalf("INSERT 语句无列清单: %s", tx.insertSQL)
	}
	cols := strings.Split(tx.insertSQL[open+1:cls], ",")
	colIdx := -1
	for i := range cols {
		if strings.TrimSpace(cols[i]) == col {
			colIdx = i
			break
		}
	}
	if colIdx < 0 {
		t.Fatalf("INSERT 列清单缺 %s: %s", col, tx.insertSQL)
	}
	rest := tx.insertSQL[cls+1:]
	vOpen := strings.Index(rest, "(")
	vCls := strings.Index(rest, ")")
	if vOpen < 0 || vCls < 0 || vCls < vOpen {
		t.Fatalf("INSERT 语句无 VALUES 清单: %s", tx.insertSQL)
	}
	vals := strings.Split(rest[vOpen+1:vCls], ",")
	if colIdx >= len(vals) {
		t.Fatalf("列 %s 无对应 VALUES 表达式", col)
	}
	expr := strings.TrimSpace(vals[colIdx])
	if strings.HasPrefix(expr, "$") {
		var n int
		if _, err := fmt.Sscanf(expr, "$%d", &n); err != nil || n < 1 || n > len(tx.insertArgs) {
			t.Fatalf("列 %s 的占位符 %s 越界（共 %d 个参数）", col, expr, len(tx.insertArgs))
		}
		return tx.insertArgs[n-1]
	}
	switch expr {
	case "true":
		return true
	case "false":
		return false
	}
	return expr
}

func TestEnsureTargetSeasonIdentityFlags(t *testing.T) {
	tmdb := "1399"
	cases := []struct {
		name      string
		primary   *item
		wantBound bool
		wantHasID bool
	}{
		{"绑定剧", &item{ID: 21, LibraryID: 2, ItemType: "series", TMDBID: &tmdb}, false, true},
		{"未绑定剧", &item{ID: 22, LibraryID: 2, ItemType: "series"}, false, false},
		{"绑定但已软删", &item{ID: 23, LibraryID: 2, ItemType: "series", TMDBID: &tmdb,
			DeletedAt: func() *time.Time { tm := time.Now(); return &tm }()}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tx := &foldFakeTx{loaded: &item{ID: 999, ItemType: "season"}}
			r := &Runner{}
			stats := &foldStats{}
			got, err := r.ensureTargetSeason(context.Background(), tx, c.primary, 1, stats)
			if err != nil {
				t.Fatalf("ensureTargetSeason: %v", err)
			}
			if got == nil || got.ID != 999 {
				t.Fatalf("ensureTargetSeason 返回 %+v, want id=999", got)
			}
			if b, ok := insertArg(t, tx, "identity_bound").(bool); !ok || b != c.wantBound {
				t.Errorf("identity_bound 参数 = %v, want %v", insertArg(t, tx, "identity_bound"), c.wantBound)
			}
			if b, ok := insertArg(t, tx, "has_identity").(bool); !ok || b != c.wantHasID {
				t.Errorf("has_identity 参数 = %v, want %v", insertArg(t, tx, "has_identity"), c.wantHasID)
			}
		})
	}
}
