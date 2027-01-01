package dbx

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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
	// execErrs 按顺序逐次消耗的 Exec 错误（nil 表示该次成功）；耗尽后
	// 回落到 execErr（旧测试只用 execErr 恒定报错）。
	execErrs []error
	// errMatch 非空时只有 SQL 含该子串的 Exec 才消耗 execErrs（其余
	// Exec 如清残骸的 DROP 正常成功），为空则任何 Exec 都消耗。
	errMatch string
	// execHook 在每次 Exec 后回调（用于模拟失败留下 INVALID 残骸
	// / DROP 清掉残骸等目录状态变化）。
	execHook func(f *fakeDDLQuerier, sql string, err error)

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
	var err error
	if len(f.execErrs) > 0 && (f.errMatch == "" || strings.Contains(sql, f.errMatch)) {
		err = f.execErrs[0]
		f.execErrs = f.execErrs[1:]
	} else {
		err = f.execErr
	}
	if f.execHook != nil {
		f.execHook(f, sql, err)
	}
	if err != nil {
		return pgconn.CommandTag{}, err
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

// ---- 2026-12-30 启动期 DDL 死锁根治：EnsureIndex 锁冲突重试与残骸清理 ----

func pgCodeErr(code string) error {
	return &pgconn.PgError{Code: code, Message: "simulated " + code}
}

// withFastDDLRetry 把退避注入成确定值（不真睡），返回记录到的退避序列。
func withFastDDLRetry(t *testing.T, base time.Duration) *[]time.Duration {
	t.Helper()
	origAttempts, origBase, origSleep, origJitter := ddlEnsureAttempts, ddlRetryBaseDelay, ddlSleep, ddlJitter
	var sleeps []time.Duration
	ddlRetryBaseDelay = base
	ddlSleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	ddlJitter = func(b time.Duration) time.Duration { return b }
	t.Cleanup(func() {
		ddlEnsureAttempts, ddlRetryBaseDelay, ddlSleep, ddlJitter = origAttempts, origBase, origSleep, origJitter
	})
	return &sleeps
}

// 模拟 CREATE INDEX CONCURRENTLY 失败留下 INVALID 残骸、DROP 清掉残骸、
// 成功建出 valid 索引。
func residueHook(ddl, drop string) func(*fakeDDLQuerier, string, error) {
	return func(f *fakeDDLQuerier, sql string, err error) {
		switch {
		case sql == ddl && err != nil:
			f.relExists, f.relInvalid = true, true
		case sql == drop:
			f.relExists, f.relInvalid = false, false
		case sql == ddl && err == nil:
			f.relExists, f.relInvalid = true, false
		}
	}
}

func TestIsRetryableDDLErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"deadlock", pgCodeErr("40P01"), true},
		{"lock_not_available", pgCodeErr("55P03"), true},
		{"query_canceled", pgCodeErr("57014"), true},
		{"wrapped_deadlock", fmt.Errorf("ddl failed: %w", pgCodeErr("40P01")), true},
		{"syntax_error", pgCodeErr("42601"), false},
		{"context_canceled", context.Canceled, false},
		{"context_deadline", context.DeadlineExceeded, false},
	}
	for _, c := range cases {
		if got := isRetryableDDLErr(c.err); got != c.want {
			t.Errorf("%s: isRetryableDDLErr = %v, want %v", c.name, got, c.want)
		}
	}
}

// 40P01 死锁一次后重试成功：失败留下的 INVALID 残骸必须在重试前
// DROP 掉（否则 CREATE ... IF NOT EXISTS 会因同名关系存在而跳过）。
func TestEnsureIndexRetriesDeadlockAndCleansResidueBeforeRetry(t *testing.T) {
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_retry ON t (a)`
	const drop = `DROP INDEX CONCURRENTLY IF EXISTS "ix_retry"`
	sleeps := withFastDDLRetry(t, 200*time.Millisecond)
	q := &fakeDDLQuerier{execErrs: []error{pgCodeErr("40P01"), nil}, errMatch: "CREATE INDEX"}
	q.execHook = residueHook(ddl, drop)

	ran, err := EnsureIndex(context.Background(), q, "ix_retry", ddl)
	if err != nil || !ran {
		t.Fatalf("死锁一次后重试应成功：ran=%v err=%v", ran, err)
	}
	want := []string{ddl, drop, ddl}
	if strings.Join(q.execs, " | ") != strings.Join(want, " | ") {
		t.Fatalf("exec 序列 = %v, want %v", q.execs, want)
	}
	if len(*sleeps) != 1 || (*sleeps)[0] != 200*time.Millisecond {
		t.Fatalf("退避序列 = %v, want [200ms]", *sleeps)
	}
	if !q.relExists || q.relInvalid {
		t.Fatalf("重试成功后索引应为 valid：exists=%v invalid=%v", q.relExists, q.relInvalid)
	}
}

// 55P03 lock_not_available / 57014 query_canceled 同样最多尝试 3 次，
// 第 3 次成功；退避按 1×、2× 基准递增。
func TestEnsureIndexRetriesLockAndTimeoutThenSucceedsOnThirdAttempt(t *testing.T) {
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_retry3 ON t (a)`
	const drop = `DROP INDEX CONCURRENTLY IF EXISTS "ix_retry3"`
	for _, code := range []string{"55P03", "57014"} {
		t.Run(code, func(t *testing.T) {
			sleeps := withFastDDLRetry(t, 100*time.Millisecond)
			q := &fakeDDLQuerier{execErrs: []error{pgCodeErr(code), pgCodeErr(code), nil}, errMatch: "CREATE INDEX"}
			q.execHook = residueHook(ddl, drop)

			ran, err := EnsureIndex(context.Background(), q, "ix_retry3", ddl)
			if err != nil || !ran {
				t.Fatalf("%s 两次失败后第 3 次应成功：ran=%v err=%v", code, ran, err)
			}
			want := []string{ddl, drop, ddl, drop, ddl}
			if strings.Join(q.execs, " | ") != strings.Join(want, " | ") {
				t.Fatalf("exec 序列 = %v, want %v", q.execs, want)
			}
			if len(*sleeps) != 2 || (*sleeps)[0] != 100*time.Millisecond || (*sleeps)[1] != 200*time.Millisecond {
				t.Fatalf("退避序列 = %v, want [100ms 200ms]", *sleeps)
			}
			if !q.relExists || q.relInvalid {
				t.Fatalf("最终应为 valid 索引：exists=%v invalid=%v", q.relExists, q.relInvalid)
			}
		})
	}
}

// 3 次都失败：放弃并返回原错误，且最终失败后立刻清掉 INVALID 残骸
// （DROP 必须是最后一次 Exec，不能留给下次启动）。
func TestEnsureIndexFinalFailureCleansInvalidResidueAfterThreeAttempts(t *testing.T) {
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_fail ON t (a)`
	const drop = `DROP INDEX CONCURRENTLY IF EXISTS "ix_fail"`
	sleeps := withFastDDLRetry(t, 50*time.Millisecond)
	// 多备一个 nil：若错误地多尝试了第 4 次，会被测出来。
	q := &fakeDDLQuerier{execErrs: []error{
		pgCodeErr("40P01"), pgCodeErr("40P01"), pgCodeErr("40P01"), nil,
	}, errMatch: "CREATE INDEX"}
	q.execHook = residueHook(ddl, drop)

	ran, err := EnsureIndex(context.Background(), q, "ix_fail", ddl)
	if err == nil || ran {
		t.Fatalf("3 次均失败应报错：ran=%v err=%v", ran, err)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40P01" {
		t.Fatalf("应原样带回 40P01 错误，got %v", err)
	}
	want := []string{ddl, drop, ddl, drop, ddl, drop}
	if strings.Join(q.execs, " | ") != strings.Join(want, " | ") {
		t.Fatalf("exec 序列 = %v, want %v（3 次建索引＋每次失败后清残骸）", q.execs, want)
	}
	if len(*sleeps) != 2 {
		t.Fatalf("只在第 1/2 次失败后重试退避，got %v", *sleeps)
	}
	if q.relExists || q.relInvalid {
		t.Fatalf("最终失败后不应留下 INVALID 残骸：exists=%v invalid=%v", q.relExists, q.relInvalid)
	}
}

// 非可重试错误（如语法错 42601）：只尝试 1 次不重试，但仍清掉残留残骸。
func TestEnsureIndexNonRetryableErrorNoRetryButCleansResidue(t *testing.T) {
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_syntax ON t (a)`
	const drop = `DROP INDEX CONCURRENTLY IF EXISTS "ix_syntax"`
	sleeps := withFastDDLRetry(t, 50*time.Millisecond)
	q := &fakeDDLQuerier{execErrs: []error{pgCodeErr("42601"), nil}, errMatch: "CREATE INDEX"}
	q.execHook = residueHook(ddl, drop)

	ran, err := EnsureIndex(context.Background(), q, "ix_syntax", ddl)
	if err == nil || ran {
		t.Fatalf("语法错应直接报错：ran=%v err=%v", ran, err)
	}
	want := []string{ddl, drop}
	if strings.Join(q.execs, " | ") != strings.Join(want, " | ") {
		t.Fatalf("不可重试错误不应重试，但应清残骸：execs=%v", q.execs)
	}
	if len(*sleeps) != 0 {
		t.Fatalf("不可重试错误不应退避睡眠，got %v", *sleeps)
	}
}

// ctx 已取消时即使错误码可重试也不再重试。
func TestEnsureIndexCanceledContextStopsRetry(t *testing.T) {
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_cancel ON t (a)`
	sleeps := withFastDDLRetry(t, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	q := &fakeDDLQuerier{execErrs: []error{pgCodeErr("57014"), nil}, errMatch: "CREATE INDEX"}
	q.execHook = func(f *fakeDDLQuerier, sql string, err error) {
		if sql == ddl && err != nil {
			cancel()
		}
	}
	ran, err := EnsureIndex(ctx, q, "ix_cancel", ddl)
	if err == nil || ran {
		t.Fatalf("ctx 取消后应报错：ran=%v err=%v", ran, err)
	}
	creates := 0
	for _, e := range q.execs {
		if e == ddl {
			creates++
		}
	}
	if creates != 1 || len(*sleeps) != 0 {
		t.Fatalf("ctx 取消不应继续重试：creates=%d sleeps=%v", creates, *sleeps)
	}
}

// ---- 2027-01-01 D 单 P2：EnsureColumns 锁冲突重试（EnsureIndex 同口径）----

// 40P01 死锁一次后重试成功，退避一档。
func TestEnsureColumnsRetriesDeadlockThenSucceeds(t *testing.T) {
	const ddl = "ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS pinyin_initials text"
	sleeps := withFastDDLRetry(t, 200*time.Millisecond)
	q := &fakeDDLQuerier{columnsCount: 0, execErrs: []error{pgCodeErr("40P01"), nil}}
	ran, err := EnsureColumns(context.Background(), q, "emby_items", []string{"pinyin_initials"}, ddl)
	if err != nil || !ran {
		t.Fatalf("死锁一次后重试应成功：ran=%v err=%v", ran, err)
	}
	if len(q.execs) != 2 || q.execs[0] != ddl || q.execs[1] != ddl {
		t.Fatalf("exec 序列 = %v, want 两次原 DDL", q.execs)
	}
	if len(*sleeps) != 1 || (*sleeps)[0] != 200*time.Millisecond {
		t.Fatalf("退避序列 = %v, want [200ms]", *sleeps)
	}
}

// 55P03 / 57014 同样最多尝试 3 次，第 3 次成功；退避 1×、2×。
func TestEnsureColumnsRetriesLockCodesThirdAttempt(t *testing.T) {
	const ddl = "ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS pinyin_initials text"
	for _, code := range []string{"55P03", "57014"} {
		t.Run(code, func(t *testing.T) {
			sleeps := withFastDDLRetry(t, 100*time.Millisecond)
			q := &fakeDDLQuerier{columnsCount: 0,
				execErrs: []error{pgCodeErr(code), pgCodeErr(code), nil}}
			ran, err := EnsureColumns(context.Background(), q, "emby_items", []string{"pinyin_initials"}, ddl)
			if err != nil || !ran {
				t.Fatalf("%s 两次失败后第 3 次应成功：ran=%v err=%v", code, ran, err)
			}
			if len(q.execs) != 3 {
				t.Fatalf("exec 次数 = %d, want 3", len(q.execs))
			}
			if len(*sleeps) != 2 || (*sleeps)[0] != 100*time.Millisecond || (*sleeps)[1] != 200*time.Millisecond {
				t.Fatalf("退避序列 = %v, want [100ms 200ms]", *sleeps)
			}
		})
	}
}

// 3 次都失败：放弃并原样带回 40P01，不多试第 4 次。
func TestEnsureColumnsFinalFailureAfterThreeAttempts(t *testing.T) {
	const ddl = "ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS pinyin_initials text"
	sleeps := withFastDDLRetry(t, 50*time.Millisecond)
	q := &fakeDDLQuerier{columnsCount: 0, execErrs: []error{
		pgCodeErr("40P01"), pgCodeErr("40P01"), pgCodeErr("40P01"), nil,
	}}
	ran, err := EnsureColumns(context.Background(), q, "emby_items", []string{"pinyin_initials"}, ddl)
	if err == nil || ran {
		t.Fatalf("3 次均失败应报错：ran=%v err=%v", ran, err)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "40P01" {
		t.Fatalf("应原样带回 40P01 错误，got %v", err)
	}
	if len(q.execs) != 3 || len(*sleeps) != 2 {
		t.Fatalf("exec=%d sleeps=%v, want 3 次尝试 2 次退避", len(q.execs), *sleeps)
	}
}

// 非可重试错误（如语法错 42601）只尝试 1 次。
func TestEnsureColumnsNonRetryableNoRetry(t *testing.T) {
	const ddl = "ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS pinyin_initials text"
	sleeps := withFastDDLRetry(t, 50*time.Millisecond)
	q := &fakeDDLQuerier{columnsCount: 0, execErrs: []error{pgCodeErr("42601"), nil}}
	ran, err := EnsureColumns(context.Background(), q, "emby_items", []string{"pinyin_initials"}, ddl)
	if err == nil || ran || len(q.execs) != 1 || len(*sleeps) != 0 {
		t.Fatalf("不可重试错误不应重试：ran=%v err=%v execs=%d sleeps=%v", ran, err, len(q.execs), *sleeps)
	}
}

// ctx 已取消时即使错误码可重试也不再重试。
func TestEnsureColumnsCanceledContextStopsRetry(t *testing.T) {
	const ddl = "ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS pinyin_initials text"
	sleeps := withFastDDLRetry(t, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	q := &fakeDDLQuerier{columnsCount: 0, execErrs: []error{pgCodeErr("40P01"), nil}}
	q.execHook = func(f *fakeDDLQuerier, sql string, err error) {
		if err != nil {
			cancel()
		}
	}
	ran, err := EnsureColumns(ctx, q, "emby_items", []string{"pinyin_initials"}, ddl)
	if err == nil || ran || len(q.execs) != 1 || len(*sleeps) != 0 {
		t.Fatalf("ctx 取消不应继续重试：ran=%v err=%v execs=%d sleeps=%v", ran, err, len(q.execs), *sleeps)
	}
}
