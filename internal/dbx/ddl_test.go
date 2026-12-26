package dbx

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// fakeRow 让测试按需返回扫描结果。
type fakeRow struct {
	scan func(dest ...any) error
}

func (r fakeRow) Scan(dest ...any) error { return r.scan(dest...) }

// fakeDDLQuerier 记录所有查询与 DDL 执行，模拟 pg_catalog 预检答案。
type fakeDDLQuerier struct {
	columnsCount int
	columnsErr   error
	relExists    bool
	relInvalid   bool
	relErr       error
	queryErr     error
	execErr      error

	queries []string
	execs   []string
}

func (f *fakeDDLQuerier) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.queries = append(f.queries, sql)
	switch {
	case strings.Contains(sql, "pg_attribute"):
		if f.queryErr != nil {
			return fakeRow{scan: func(dest ...any) error { return f.queryErr }}
		}
		n := f.columnsCount
		return fakeRow{scan: func(dest ...any) error {
			*(dest[0].(*int)) = n
			return nil
		}}
	case strings.Contains(sql, "to_regclass"):
		if f.relErr != nil {
			return fakeRow{scan: func(dest ...any) error { return f.relErr }}
		}
		ok, valid := f.relExists, !f.relInvalid
		return fakeRow{scan: func(dest ...any) error {
			*(dest[0].(*bool)) = ok
			if len(dest) > 1 {
				*(dest[1].(*bool)) = valid
			}
			return nil
		}}
	}
	return fakeRow{scan: func(dest ...any) error { return errors.New("unexpected query: " + sql) }}
}

func (f *fakeDDLQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("Query not expected")
}

func (f *fakeDDLQuerier) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.execs = append(f.execs, sql)
	if f.execErr != nil {
		return pgconn.CommandTag{}, f.execErr
	}
	return pgconn.NewCommandTag("ALTER TABLE"), nil
}

func TestEnsureColumnsSkipsDDLWhenAllColumnsPresent(t *testing.T) {
	q := &fakeDDLQuerier{columnsCount: 2}
	const ddl = `ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS tvdb_id text, ADD COLUMN IF NOT EXISTS networks text`
	ran, err := EnsureColumns(context.Background(), q, "emby_items", []string{"tvdb_id", "networks"}, ddl)
	if err != nil {
		t.Fatalf("EnsureColumns: %v", err)
	}
	if ran {
		t.Fatal("列已全部存在时不应执行 DDL")
	}
	if len(q.execs) != 0 {
		t.Fatalf("列已全部存在时 Exec 不应被调用，got %d: %v", len(q.execs), q.execs)
	}
	// 预检必须是系统目录只读查询，且带表名与列集参数。
	if len(q.queries) != 1 {
		t.Fatalf("预检查询次数 = %d, want 1", len(q.queries))
	}
	if !strings.Contains(q.queries[0], "pg_attribute") {
		t.Fatalf("预检应查 pg_attribute，got: %s", q.queries[0])
	}
	if strings.Contains(strings.ToUpper(q.queries[0]), "ALTER TABLE") {
		t.Fatalf("预检不应包含 DDL: %s", q.queries[0])
	}
}

func TestEnsureColumnsRunsDDLWhenColumnMissing(t *testing.T) {
	q := &fakeDDLQuerier{columnsCount: 1}
	const ddl = `ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS tvdb_id text`
	ran, err := EnsureColumns(context.Background(), q, "emby_items", []string{"tvdb_id", "networks"}, ddl)
	if err != nil {
		t.Fatalf("EnsureColumns: %v", err)
	}
	if !ran {
		t.Fatal("有列缺失时应执行 DDL")
	}
	if len(q.execs) != 1 || q.execs[0] != ddl {
		t.Fatalf("应执行一次原 DDL，got: %v", q.execs)
	}
}

func TestEnsureColumnsDedupsColumnList(t *testing.T) {
	// 入参列名重复时不重复计数（count 按去重后的列数比较）。
	q := &fakeDDLQuerier{columnsCount: 2}
	ran, err := EnsureColumns(context.Background(), q, "t", []string{"a", "a", " b "}, "ALTER TABLE t ADD COLUMN IF NOT EXISTS a text, ADD COLUMN IF NOT EXISTS b text")
	if err != nil {
		t.Fatalf("EnsureColumns: %v", err)
	}
	if ran || len(q.execs) != 0 {
		t.Fatalf("去重后 2 列齐全应跳过 DDL，ran=%v execs=%v", ran, q.execs)
	}
}

func TestEnsureColumnsPrecheckErrorDoesNotRunDDL(t *testing.T) {
	sentinel := errors.New("db down")
	q := &fakeDDLQuerier{queryErr: sentinel}
	ran, err := EnsureColumns(context.Background(), q, "emby_items", []string{"tvdb_id"}, "ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS tvdb_id text")
	if !errors.Is(err, sentinel) {
		t.Fatalf("预检失败应原样报错，got: %v", err)
	}
	if ran || len(q.execs) != 0 {
		t.Fatalf("预检失败不应执行 DDL, ran=%v execs=%v", ran, q.execs)
	}
}

func TestEnsureColumnsExecErrorPropagates(t *testing.T) {
	sentinel := errors.New("lock timeout")
	q := &fakeDDLQuerier{columnsCount: 0, execErr: sentinel}
	ran, err := EnsureColumns(context.Background(), q, "emby_items", []string{"tvdb_id"}, "ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS tvdb_id text")
	if !errors.Is(err, sentinel) {
		t.Fatalf("DDL 失败应原样报错，got: %v", err)
	}
	if ran || len(q.execs) != 1 {
		t.Fatalf("DDL 应被尝试一次, ran=%v execs=%d", ran, len(q.execs))
	}
}

func TestEnsureColumnsEmptyColumnListSkipsQueryAndDDL(t *testing.T) {
	q := &fakeDDLQuerier{}
	ran, err := EnsureColumns(context.Background(), q, "emby_items", nil, "ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS x text")
	if err != nil || ran || len(q.queries) != 0 || len(q.execs) != 0 {
		t.Fatalf("空列集应直接跳过，ran=%v err=%v queries=%d execs=%d", ran, err, len(q.queries), len(q.execs))
	}
}

func TestEnsureIndexSkipsWhenPresentAndRunsWhenMissing(t *testing.T) {
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_emby_items_tvdb_id ON emby_items (tvdb_id)`

	present := &fakeDDLQuerier{relExists: true}
	ran, err := EnsureIndex(context.Background(), present, "ix_emby_items_tvdb_id", ddl)
	if err != nil || ran || len(present.execs) != 0 {
		t.Fatalf("索引已存在应跳过 DDL，ran=%v err=%v execs=%v", ran, err, present.execs)
	}
	if len(present.queries) != 1 || !strings.Contains(present.queries[0], "to_regclass") {
		t.Fatalf("索引预检应走 to_regclass，got: %v", present.queries)
	}

	missing := &fakeDDLQuerier{relExists: false}
	ran, err = EnsureIndex(context.Background(), missing, "ix_emby_items_tvdb_id", ddl)
	if err != nil || !ran || len(missing.execs) != 1 || missing.execs[0] != ddl {
		t.Fatalf("索引缺失应执行 DDL，ran=%v err=%v execs=%v", ran, err, missing.execs)
	}
}

func TestEnsureIndexPrecheckErrorPropagates(t *testing.T) {
	sentinel := errors.New("catalog boom")
	q := &fakeDDLQuerier{relErr: sentinel}
	ran, err := EnsureIndex(context.Background(), q, "idx", "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx ON t (a)")
	if !errors.Is(err, sentinel) || ran || len(q.execs) != 0 {
		t.Fatalf("索引预检失败应报错且不执行 DDL，ran=%v err=%v execs=%v", ran, err, q.execs)
	}
}

// 索引已存在但 invalid（CONCURRENTLY 建索引中途死锁留下的残骸，
// step151 生产 idx_item_probe_counts 实证）：必须先 DROP 再重建，
// 不能只看存在就跳过。
func TestEnsureIndexRebuildsInvalidIndex(t *testing.T) {
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_probe_counts ON emby_items (item_type, probe_status)`
	q := &fakeDDLQuerier{relExists: true, relInvalid: true}
	ran, err := EnsureIndex(context.Background(), q, "idx_item_probe_counts", ddl)
	if err != nil || !ran {
		t.Fatalf("invalid 索引应重建，ran=%v err=%v", ran, err)
	}
	if len(q.execs) != 2 ||
		!strings.HasPrefix(q.execs[0], `DROP INDEX CONCURRENTLY IF EXISTS "idx_item_probe_counts"`) ||
		q.execs[1] != ddl {
		t.Fatalf("应先 DROP 残骸再建索引，execs=%v", q.execs)
	}
}
