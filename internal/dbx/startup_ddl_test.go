package dbx

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---- 版本哈希门 / 目录核实（纯单测，假 Querier） ----

// fakeVersionQuerier 模拟 system_configs 的存在性与版本行读取。
type fakeVersionQuerier struct {
	hasTable   bool
	value      *string
	valueErr   error
	tableErr   error
	tableQuery int
	valueQuery int

	execs   []string
	execArg [][]any
	execErr error
}

func (f *fakeVersionQuerier) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "to_regclass('system_configs')"):
		f.tableQuery++
		return fakeRow{scan: func(dest ...any) error {
			if f.tableErr != nil {
				return f.tableErr
			}
			*(dest[0].(*bool)) = f.hasTable
			return nil
		}}
	case strings.Contains(sql, "FROM system_configs WHERE key"):
		f.valueQuery++
		return fakeRow{scan: func(dest ...any) error {
			if f.valueErr != nil {
				return f.valueErr
			}
			if f.value == nil {
				return pgx.ErrNoRows
			}
			*(dest[0].(**string)) = f.value
			return nil
		}}
	}
	return fakeRow{scan: func(dest ...any) error { return errors.New("unexpected query: " + sql) }}
}

func (f *fakeVersionQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("Query not expected")
}

func (f *fakeVersionQuerier) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execs = append(f.execs, sql)
	f.execArg = append(f.execArg, args)
	if f.execErr != nil {
		return pgconn.CommandTag{}, f.execErr
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestDDLVersionHashStableAndSensitive(t *testing.T) {
	// 已知 SHA256 向量：空串。
	if got := DDLVersionHash(""); got != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("空串 SHA256 = %s", got)
	}
	a := DDLVersionHash("CREATE TRIGGER a AFTER INSERT ON t EXECUTE FUNCTION f();")
	b := DDLVersionHash("CREATE TRIGGER a AFTER INSERT ON t EXECUTE FUNCTION f();")
	if a != b || len(a) != 64 {
		t.Fatalf("同文本哈希应稳定且为 64 位 hex：a=%s b=%s", a, b)
	}
	c := DDLVersionHash("CREATE TRIGGER a AFTER INSERT ON t EXECUTE FUNCTION f() ;")
	if a == c {
		t.Fatal("DDL 文本改动后哈希应变化")
	}
}

func TestDDLVersionApplied(t *testing.T) {
	const hash = "hash-v1"
	str := func(s string) *string { return &s }
	verifyCount := 0
	verifyTrue := func(context.Context, Querier) (bool, error) { verifyCount++; return true, nil }
	verifyFalse := func(context.Context, Querier) (bool, error) { verifyCount++; return false, nil }
	verifyErr := func(context.Context, Querier) (bool, error) { verifyCount++; return true, errors.New("catalog boom") }

	cases := []struct {
		name      string
		q         *fakeVersionQuerier
		verify    func(context.Context, Querier) (bool, error)
		want      bool
		wantVerif bool
	}{
		{"system_configs 表不存在", &fakeVersionQuerier{hasTable: false}, verifyTrue, false, false},
		{"无版本行", &fakeVersionQuerier{hasTable: true}, verifyTrue, false, false},
		{"版本不一致", &fakeVersionQuerier{hasTable: true, value: str("old")}, verifyTrue, false, false},
		{"版本一致但核实不通过", &fakeVersionQuerier{hasTable: true, value: str(hash)}, verifyFalse, false, true},
		{"版本一致但核实报错", &fakeVersionQuerier{hasTable: true, value: str(hash)}, verifyErr, false, true},
		{"版本一致且核实通过", &fakeVersionQuerier{hasTable: true, value: str(hash)}, verifyTrue, true, true},
		{"表存在性查询报错", &fakeVersionQuerier{hasTable: true, tableErr: errors.New("boom")}, verifyTrue, false, false},
		{"版本行读取报错", &fakeVersionQuerier{hasTable: true, valueErr: errors.New("boom")}, verifyTrue, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			verifyCount = 0
			got := DDLVersionApplied(context.Background(), c.q, "k", hash, c.verify)
			if got != c.want {
				t.Fatalf("DDLVersionApplied = %v, want %v", got, c.want)
			}
			if (verifyCount > 0) != c.wantVerif {
				t.Fatalf("verify 调用情况 = %d 次, wantCalled=%v", verifyCount, c.wantVerif)
			}
		})
	}
}

func TestSaveDDLVersion(t *testing.T) {
	// 表不存在：跳过写、不报错。
	missing := &fakeVersionQuerier{hasTable: false}
	if err := SaveDDLVersion(context.Background(), missing, "k", "h"); err != nil {
		t.Fatalf("表不存在应静默跳过：%v", err)
	}
	if len(missing.execs) != 0 {
		t.Fatalf("表不存在不应 Exec，got %v", missing.execs)
	}

	// 表存在：同键 upsert、只写 key/value 两列（不假定 description
	// 等其它列存在——readapi 等夹具库的 system_configs 列集不全），
	// 已有行只改 value。
	present := &fakeVersionQuerier{hasTable: true}
	if err := SaveDDLVersion(context.Background(), present, "k", "h"); err != nil {
		t.Fatalf("SaveDDLVersion: %v", err)
	}
	if len(present.execs) != 1 {
		t.Fatalf("应 Exec 一次，got %d", len(present.execs))
	}
	sql := present.execs[0]
	for _, want := range []string{"INSERT INTO system_configs (key, value)", "ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value"} {
		if !strings.Contains(sql, want) {
			t.Fatalf("upsert SQL 缺少 %q: %s", want, sql)
		}
	}
	if strings.Contains(sql, "description") {
		t.Fatalf("upsert 不应引用 description 列（夹具库可能没有该列）: %s", sql)
	}
	args := present.execArg[0]
	if len(args) != 2 || args[0] != "k" || args[1] != "h" {
		t.Fatalf("upsert 参数 = %v, want [k h]", args)
	}

	// 表存在但写失败：原样返回错误。
	sentinel := errors.New("write boom")
	failing := &fakeVersionQuerier{hasTable: true, execErr: sentinel}
	if err := SaveDDLVersion(context.Background(), failing, "k", "h"); !errors.Is(err, sentinel) {
		t.Fatalf("写失败应原样报错，got %v", err)
	}
}

// fakeCountQuerier 返回预设的行数并记录 SQL / 参数。
type fakeCountQuerier struct {
	n      int
	err    error
	sql    string
	args   []any
	called int
}

func (f *fakeCountQuerier) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.called++
	f.sql = sql
	f.args = args
	return fakeRow{scan: func(dest ...any) error {
		if f.err != nil {
			return f.err
		}
		*(dest[0].(*int)) = f.n
		return nil
	}}
}

func (f *fakeCountQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("Query not expected")
}

func (f *fakeCountQuerier) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("Exec not expected")
}

func TestTriggersPresent(t *testing.T) {
	names := []string{"trg_a", "trg_b"}
	q := &fakeCountQuerier{n: 2}
	ok, err := TriggersPresent(context.Background(), q, "emby_items", names)
	if err != nil || !ok {
		t.Fatalf("两个触发器都在应返回 true：ok=%v err=%v", ok, err)
	}
	if q.called != 1 || !strings.Contains(q.sql, "pg_trigger") || !strings.Contains(q.sql, "tgisinternal") {
		t.Fatalf("应查 pg_trigger（排除内部触发器）：%s", q.sql)
	}
	if len(q.args) != 2 || q.args[0] != "emby_items" {
		t.Fatalf("参数 = %v", q.args)
	}

	q.n = 1
	if ok, err := TriggersPresent(context.Background(), q, "emby_items", names); err != nil || ok {
		t.Fatalf("缺一个触发器应返回 false：ok=%v err=%v", ok, err)
	}

	empty := &fakeCountQuerier{}
	if ok, err := TriggersPresent(context.Background(), empty, "emby_items", nil); err != nil || !ok || empty.called != 0 {
		t.Fatalf("空名单恒 true 且不查库：ok=%v err=%v called=%d", ok, err, empty.called)
	}

	boom := errors.New("catalog down")
	qe := &fakeCountQuerier{err: boom}
	if _, err := TriggersPresent(context.Background(), qe, "emby_items", names); !errors.Is(err, boom) {
		t.Fatalf("目录查询失败应原样报错，got %v", err)
	}
}

func TestFunctionsPresent(t *testing.T) {
	names := []string{"f_ins()", "f_del()"}
	q := &fakeCountQuerier{n: 2}
	ok, err := FunctionsPresent(context.Background(), q, names)
	if err != nil || !ok {
		t.Fatalf("函数都在应返回 true：ok=%v err=%v", ok, err)
	}
	if q.called != 1 || !strings.Contains(q.sql, "to_regprocedure") {
		t.Fatalf("应经 to_regprocedure 核实函数存在：%s", q.sql)
	}
	if len(q.args) != 1 {
		t.Fatalf("参数 = %v", q.args)
	}
	q.n = 1
	if ok, _ := FunctionsPresent(context.Background(), q, names); ok {
		t.Fatal("缺一个函数应返回 false")
	}
	empty := &fakeCountQuerier{}
	if ok, err := FunctionsPresent(context.Background(), empty, nil); err != nil || !ok || empty.called != 0 {
		t.Fatalf("空名单恒 true 且不查库：ok=%v err=%v called=%d", ok, err, empty.called)
	}
}

// ---- 真库测试（MB_TEST_DATABASE_URL 门控；CI 每包独立库） ----

func realDDLPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.MaxConns = 12
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// startupDDLFree 用一条新会话 try-lock 验证全局启动期 DDL 锁当前空闲。
func startupDDLFree(t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx,
		`SELECT pg_try_advisory_lock(hashtextextended('aetrix:startup_ddl', 0))`).Scan(&got); err != nil {
		t.Fatalf("try lock: %v", err)
	}
	if got {
		if _, err := conn.Exec(ctx,
			`SELECT pg_advisory_unlock(hashtextextended('aetrix:startup_ddl', 0))`); err != nil {
			t.Fatalf("unlock: %v", err)
		}
	}
	return got
}

// 并发调用 WithStartupDDLLock 必须被会话级 advisory lock 串行化，
// 且返回后锁已释放（新会话可立即 try-lock）。
func TestWithStartupDDLLockSerializesConcurrentCallers(t *testing.T) {
	pool := realDDLPool(t)
	ctx := context.Background()

	const workers = 4
	var active, maxActive int32
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := WithStartupDDLLock(ctx, pool, func(ctx context.Context) error {
				if !StartupDDLLockHeld(ctx) {
					return errors.New("回调 ctx 应带已持锁标记")
				}
				cur := atomic.AddInt32(&active, 1)
				for {
					old := atomic.LoadInt32(&maxActive)
					if cur <= old || atomic.CompareAndSwapInt32(&maxActive, old, cur) {
						break
					}
				}
				time.Sleep(30 * time.Millisecond)
				atomic.AddInt32(&active, -1)
				return nil
			})
			if err != nil {
				errCh <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("WithStartupDDLLock: %v", err)
	}
	if maxActive != 1 {
		t.Fatalf("临界区最大并发 = %d，应被 advisory lock 串行为 1", maxActive)
	}
	if !startupDDLFree(t, pool) {
		t.Fatal("WithStartupDDLLock 全部返回后锁未释放")
	}
}

// 同 ctx 嵌套调用（含 EnsureIndex 内部自动抢锁路径）不应自锁；
// fn 返回错误或 panic 后锁都必须释放。
func TestWithStartupDDLLockReentrantAndReleasesOnErrorOrPanic(t *testing.T) {
	pool := realDDLPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	nested := 0
	err := WithStartupDDLLock(ctx, pool, func(ctx context.Context) error {
		// 嵌套 WithStartupDDLLock：已持锁标记生效，直接复用不再抢锁。
		if err := WithStartupDDLLock(ctx, pool, func(ctx context.Context) error {
			nested++
			// 嵌套内再调 EnsureColumns（走 pool 的自动抢锁路径）也不应自锁。
			if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS ddl_reentrant_t`); err != nil {
				return err
			}
			if _, err := pool.Exec(ctx, `CREATE TABLE ddl_reentrant_t (id int)`); err != nil {
				return err
			}
			ran, err := EnsureColumns(ctx, pool, "ddl_reentrant_t", []string{"x"},
				`ALTER TABLE ddl_reentrant_t ADD COLUMN IF NOT EXISTS x int`)
			if err != nil {
				return err
			}
			if !ran {
				return errors.New("嵌套 EnsureColumns 应真正执行 ALTER")
			}
			return nil
		}); err != nil {
			return err
		}
		return nil
	})
	if err != nil || nested != 1 {
		t.Fatalf("嵌套持锁调用应正常完成：nested=%d err=%v", nested, err)
	}
	if !startupDDLFree(t, pool) {
		t.Fatal("嵌套调用结束后锁未释放")
	}

	sentinel := errors.New("ensure fn failed")
	if err := WithStartupDDLLock(ctx, pool, func(context.Context) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("fn 错误应原样返回，got %v", err)
	}
	if !startupDDLFree(t, pool) {
		t.Fatal("fn 返回错误后锁未释放")
	}

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("fn panic 应继续展开")
			}
		}()
		_ = WithStartupDDLLock(ctx, pool, func(context.Context) error { panic("boom") })
	}()
	if !startupDDLFree(t, pool) {
		t.Fatal("fn panic 后锁未释放")
	}
}

// 另一会话持有启动期 DDL 锁期间，EnsureColumns / EnsureIndex 必须
// 等待（上一轮 DDL 没跑完就不开始自己的 DDL，这是串行化的本意），
// 解锁后正常完成。
func TestEnsureColumnsAndIndexWaitForStartupDDLLock(t *testing.T) {
	pool := realDDLPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS ddl_lock_t; CREATE TABLE ddl_lock_t (id int)`); err != nil {
		t.Fatalf("setup: %v", err)
	}

	holder, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire holder: %v", err)
	}
	defer holder.Release()
	if _, err := holder.Exec(ctx,
		`SELECT pg_advisory_lock(hashtextextended('aetrix:startup_ddl', 0))`); err != nil {
		t.Fatalf("holder lock: %v", err)
	}
	unlocked := false
	unlockHolder := func() {
		if unlocked {
			return
		}
		unlocked = true
		if _, err := holder.Exec(ctx,
			`SELECT pg_advisory_unlock(hashtextextended('aetrix:startup_ddl', 0))`); err != nil {
			t.Errorf("holder unlock: %v", err)
		}
	}
	defer unlockHolder()

	// EnsureColumns 等锁。
	colsDone := make(chan error, 1)
	go func() {
		ran, err := EnsureColumns(ctx, pool, "ddl_lock_t", []string{"x"},
			`ALTER TABLE ddl_lock_t ADD COLUMN IF NOT EXISTS x int`)
		if err == nil && !ran {
			err = errors.New("应执行 ALTER 并返回 ran=true")
		}
		colsDone <- err
	}()
	select {
	case err := <-colsDone:
		t.Fatalf("持锁期间 EnsureColumns 不应完成：%v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if present, err := ColumnsPresent(ctx, pool, "ddl_lock_t", []string{"x"}); err != nil || present {
		t.Fatalf("持锁期间不应建列：present=%v err=%v", present, err)
	}
	unlockHolder()
	select {
	case err := <-colsDone:
		if err != nil {
			t.Fatalf("解锁后 EnsureColumns 应成功：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("解锁后 EnsureColumns 未完成（疑似自锁）")
	}

	// EnsureIndex 等锁。
	if _, err := holder.Exec(ctx,
		`SELECT pg_advisory_lock(hashtextextended('aetrix:startup_ddl', 0))`); err != nil {
		t.Fatalf("re-lock: %v", err)
	}
	unlocked = false
	const idxDDL = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_ddl_lock_t ON ddl_lock_t (id)`
	idxDone := make(chan error, 1)
	go func() {
		ran, err := EnsureIndex(ctx, pool, "ix_ddl_lock_t", idxDDL)
		if err == nil && !ran {
			err = errors.New("应建索引并返回 ran=true")
		}
		idxDone <- err
	}()
	select {
	case err := <-idxDone:
		t.Fatalf("持锁期间 EnsureIndex 不应完成：%v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if ok, _ := RelationPresent(ctx, pool, "ix_ddl_lock_t"); ok {
		t.Fatal("持锁期间不应创建索引")
	}
	unlockHolder()
	select {
	case err := <-idxDone:
		if err != nil {
			t.Fatalf("解锁后 EnsureIndex 应成功：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("解锁后 EnsureIndex 未完成（疑似自锁）")
	}
	var valid bool
	if err := pool.QueryRow(ctx,
		`SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass('ix_ddl_lock_t')`).Scan(&valid); err != nil || !valid {
		t.Fatalf("索引应为 valid：valid=%v err=%v", valid, err)
	}
}

// 真库：模拟 lock_timeout 撞上其它会话的 ACCESS EXCLUSIVE 锁（55P03），
// 退避一次后锁释放、第 2 次尝试成功建出 valid 索引。
func TestEnsureIndexRealDBRetriesLockTimeoutThenSucceeds(t *testing.T) {
	pool := realDDLPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`DROP TABLE IF EXISTS ddl_retry_t; CREATE TABLE ddl_retry_t (a int); INSERT INTO ddl_retry_t VALUES (1)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	// 独立小池设 lock_timeout，让第 1 次 CIC 等锁 25ms 后以 55P03 失败。
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.MaxConns = 4
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET lock_timeout = '25ms'`)
		return err
	}
	lp, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("lock pool: %v", err)
	}
	defer lp.Close()

	holder, err := lp.Acquire(ctx)
	if err != nil {
		t.Fatalf("holder acquire: %v", err)
	}
	tx, err := holder.Begin(ctx)
	if err != nil {
		holder.Release()
		t.Fatalf("holder begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE ddl_retry_t IN ACCESS EXCLUSIVE MODE`); err != nil {
		tx.Rollback(ctx)
		holder.Release()
		t.Fatalf("hold lock: %v", err)
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = tx.Rollback(ctx)
			holder.Release()
		})
	}
	defer release()

	origBase, origSleep, origJitter := ddlRetryBaseDelay, ddlSleep, ddlJitter
	ddlRetryBaseDelay = 10 * time.Millisecond
	ddlJitter = func(b time.Duration) time.Duration { return b }
	var slept atomic.Int32
	ddlSleep = func(d time.Duration) {
		n := slept.Add(1)
		if n == 1 {
			// 第一次退避时释放表锁：下一次尝试即可成功。
			release()
		}
		time.Sleep(d)
	}
	t.Cleanup(func() {
		ddlRetryBaseDelay, ddlSleep, ddlJitter = origBase, origSleep, origJitter
	})

	const idx = "ix_ddl_retry_t"
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_ddl_retry_t ON ddl_retry_t (a)`
	ran, err := EnsureIndex(ctx, lp, idx, ddl)
	if err != nil || !ran {
		t.Fatalf("lock_timeout 退避重试后应成功：ran=%v err=%v", ran, err)
	}
	if slept.Load() != 1 {
		t.Fatalf("应恰好退避 1 次（第 1 次 55P03 → 第 2 次成功），got %d", slept.Load())
	}
	var valid bool
	if err := pool.QueryRow(ctx,
		`SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, idx).Scan(&valid); err != nil || !valid {
		t.Fatalf("重试后索引应 valid：valid=%v err=%v", valid, err)
	}
}

// 真库：锁一直不放，3 次尝试全部 55P03 后放弃；报错带回 55P03，
// 且表上不留任何 INVALID 残骸。
func TestEnsureIndexRealDBPersistentLockGivesUpWithoutResidue(t *testing.T) {
	pool := realDDLPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`DROP TABLE IF EXISTS ddl_retry_fail_t; CREATE TABLE ddl_retry_fail_t (a int)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.MaxConns = 4
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET lock_timeout = '20ms'`)
		return err
	}
	lp, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("lock pool: %v", err)
	}
	defer lp.Close()

	holder, err := lp.Acquire(ctx)
	if err != nil {
		t.Fatalf("holder acquire: %v", err)
	}
	tx, err := holder.Begin(ctx)
	if err != nil {
		holder.Release()
		t.Fatalf("holder begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE ddl_retry_fail_t IN ACCESS EXCLUSIVE MODE`); err != nil {
		tx.Rollback(ctx)
		holder.Release()
		t.Fatalf("hold lock: %v", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
		holder.Release()
	}()

	origBase, origSleep, origJitter := ddlRetryBaseDelay, ddlSleep, ddlJitter
	ddlRetryBaseDelay = 5 * time.Millisecond
	ddlJitter = func(b time.Duration) time.Duration { return b }
	var slept atomic.Int32
	ddlSleep = func(d time.Duration) { slept.Add(1); time.Sleep(d) }
	t.Cleanup(func() {
		ddlRetryBaseDelay, ddlSleep, ddlJitter = origBase, origSleep, origJitter
	})

	const idx = "ix_ddl_retry_fail_t"
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_ddl_retry_fail_t ON ddl_retry_fail_t (a)`
	ran, err := EnsureIndex(ctx, lp, idx, ddl)
	if err == nil || ran {
		t.Fatalf("持续锁冲突应最终失败：ran=%v err=%v", ran, err)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgCodeLockNotAvail {
		t.Fatalf("最终错误应为 55P03，got %v", err)
	}
	if slept.Load() != 2 {
		t.Fatalf("3 次尝试应退避 2 次，got %d", slept.Load())
	}
	_ = tx.Rollback(ctx)
	holder.Release()
	var rel *string
	if err := pool.QueryRow(ctx,
		`SELECT to_regclass($1)::text`, idx).Scan(&rel); err != nil {
		t.Fatalf("查索引: %v", err)
	}
	if rel != nil {
		t.Fatalf("放弃后不应留下索引残骸，got %s", *rel)
	}
}

// 真库：CONCURRENTLY 中途失败真实留下的 INVALID 索引（用重复值上的
// 唯一索引复现），EnsureIndex 必须先 DROP 残骸再重建出 valid 索引。
func TestEnsureIndexRealDBRepairsGenuineInvalidIndex(t *testing.T) {
	pool := realDDLPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
DROP TABLE IF EXISTS ddl_invalid_t;
CREATE TABLE ddl_invalid_t (a int);
INSERT INTO ddl_invalid_t VALUES (1), (1);`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	// 真实制造 indisvalid=false 残骸：唯一索引在重复值上 CIC 失败。
	if _, err := pool.Exec(ctx,
		`CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS ix_ddl_invalid_t ON ddl_invalid_t (a)`); err == nil {
		t.Fatal("重复值上建唯一索引应失败")
	}
	var present, invalid bool
	if err := pool.QueryRow(ctx, `
SELECT to_regclass('ix_ddl_invalid_t') IS NOT NULL,
       COALESCE((SELECT NOT indisvalid FROM pg_index
                  WHERE indexrelid = to_regclass('ix_ddl_invalid_t')), false)`).Scan(&present, &invalid); err != nil {
		t.Fatalf("查残骸: %v", err)
	}
	if !present || !invalid {
		t.Fatalf("夹具应留下 INVALID 残骸：present=%v invalid=%v", present, invalid)
	}
	var oidBefore uint32
	if err := pool.QueryRow(ctx,
		`SELECT oid FROM pg_class WHERE relname = 'ix_ddl_invalid_t'`).Scan(&oidBefore); err != nil {
		t.Fatalf("oid before: %v", err)
	}

	// 同名的普通索引 DDL：先 DROP INVALID 残骸再建出 valid 索引。
	const ddl = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_ddl_invalid_t ON ddl_invalid_t (a)`
	ran, err := EnsureIndex(ctx, pool, "ix_ddl_invalid_t", ddl)
	if err != nil || !ran {
		t.Fatalf("EnsureIndex 应修复 INVALID 残骸：ran=%v err=%v", ran, err)
	}
	var oidAfter uint32
	var valid bool
	if err := pool.QueryRow(ctx, `
SELECT c.oid, i.indisvalid FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid
 WHERE c.relname = 'ix_ddl_invalid_t'`).Scan(&oidAfter, &valid); err != nil {
		t.Fatalf("查重建后索引: %v", err)
	}
	if !valid {
		t.Fatal("重建后索引应 valid")
	}
	if oidAfter == oidBefore {
		t.Fatal("INVALID 残骸应被 DROP 后重建（OID 应变化）")
	}
	// 再次 EnsureIndex：valid 已存在，跳过（返回 ran=false）。
	ran, err = EnsureIndex(ctx, pool, "ix_ddl_invalid_t", ddl)
	if err != nil || ran {
		t.Fatalf("valid 索引已存在应跳过：ran=%v err=%v", ran, err)
	}
}

// 真库：EnsureColumns 幂等（首次执行、第二次跳过）。
func TestEnsureColumnsRealDBIdempotent(t *testing.T) {
	pool := realDDLPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS ddl_cols_t; CREATE TABLE ddl_cols_t (id int)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	const ddl = `ALTER TABLE ddl_cols_t ADD COLUMN IF NOT EXISTS x text`
	ran, err := EnsureColumns(ctx, pool, "ddl_cols_t", []string{"x"}, ddl)
	if err != nil || !ran {
		t.Fatalf("首次应建列：ran=%v err=%v", ran, err)
	}
	ran, err = EnsureColumns(ctx, pool, "ddl_cols_t", []string{"x"}, ddl)
	if err != nil || ran {
		t.Fatalf("列已存在应跳过：ran=%v err=%v", ran, err)
	}
	if present, err := ColumnsPresent(ctx, pool, "ddl_cols_t", []string{"x"}); err != nil || !present {
		t.Fatalf("列应存在：present=%v err=%v", present, err)
	}
}

// 小连接池（MaxConns=2）下多个并发调用者在持锁连接本身上干活：
// 不会出现「持锁者向池借第二条连接、等待者占满池」的池耗尽自锁
// （WithStartupDDLLockConn 把持锁连接交给回调的本意）。
func TestWithStartupDDLLockConnAvoidsPoolStarvation(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()

	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- WithStartupDDLLockConn(ctx, pool, func(ctx context.Context, conn *pgxpool.Conn) error {
				if conn == nil {
					return errors.New("nil locked conn")
				}
				var one int
				if err := conn.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
					return err
				}
				tx, err := conn.Begin(ctx)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `SELECT 1`); err != nil {
					_ = tx.Rollback(ctx)
					return err
				}
				return tx.Commit(ctx)
			})
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("WithStartupDDLLockConn: %v", err)
		}
	}
	if !startupDDLFree(t, pool) {
		t.Fatal("全部返回后锁未释放")
	}
}

// pollStartupDDLLock 骨架：false 歇一间隔再试、true 即返回；
// try 出错原样返回；等待中 ctx 取消返回 ctx.Err() 且不再试。
func TestPollStartupDDLLock(t *testing.T) {
	attempts := 0
	start := time.Now()
	err := pollStartupDDLLock(context.Background(), 20*time.Millisecond,
		func(context.Context) (bool, error) {
			attempts++
			return attempts >= 3, nil
		})
	if err != nil || attempts != 3 {
		t.Fatalf("轮询取锁 attempts=%d err=%v, want 3/nil", attempts, err)
	}
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
		t.Fatalf("两次落空应至少歇两个间隔，elapsed=%v", elapsed)
	}

	sentinel := errors.New("try boom")
	if err := pollStartupDDLLock(context.Background(), time.Millisecond,
		func(context.Context) (bool, error) { return false, sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("try 错误应原样返回，got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	attempts = 0
	err = pollStartupDDLLock(ctx, 10*time.Millisecond,
		func(context.Context) (bool, error) {
			attempts++
			cancel()
			return false, nil
		})
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("ctx 取消应停轮询：attempts=%d err=%v", attempts, err)
	}
}

// CIC 自死锁回归：持锁方先占锁、等待方开始等锁、持锁方再跑
// CREATE INDEX CONCURRENTLY。旧阻塞取锁下等待方全程挂旧快照，
// CIC 等旧快照、等待方等锁，互等成环、死锁检测打掉一侧
// （旧代码本地复现：等待方吃 40P01）；try-lock 轮询下
// 等待方尝试间释放快照，CIC 正常完成、随后等待方接棒。
func TestStartupDDLLockWaiterDoesNotBlockHolderCIC(t *testing.T) {
	pool := realDDLPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS ddl_cic_t;
		CREATE TABLE ddl_cic_t (id int);
		INSERT INTO ddl_cic_t SELECT generate_series(1, 1000)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS ddl_cic_t`) })

	acquired := make(chan struct{})
	goCIC := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- WithStartupDDLLockConn(ctx, pool,
			func(ctx context.Context, conn *pgxpool.Conn) error {
				close(acquired)
				<-goCIC
				_, err := conn.Exec(ctx,
					`CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_ddl_cic_t ON ddl_cic_t (id)`)
				return err
			})
	}()
	<-acquired

	var waiterEntered atomic.Int32
	waiterDone := make(chan error, 1)
	go func() {
		waiterDone <- WithStartupDDLLock(ctx, pool, func(context.Context) error {
			waiterEntered.Store(1)
			return nil
		})
	}()
	// 等等待方至少轮询数轮（默认间隔 200ms），确认它在等锁
	// 且尝试间不挂快照，再放行持锁方跑 CIC。
	time.Sleep(600 * time.Millisecond)
	if waiterEntered.Load() != 0 {
		t.Fatal("持锁期间等待方不应进入临界区")
	}
	close(goCIC)
	select {
	case err := <-holderDone:
		if err != nil {
			t.Fatalf("持锁方 CIC 应完成：%v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("持锁方 CIC 15s 未完成（疑似等待方旧快照自死锁）")
	}
	select {
	case err := <-waiterDone:
		if err != nil {
			t.Fatalf("等待方接棒应成功：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("解锁后等待方未接棒")
	}
	if waiterEntered.Load() != 1 {
		t.Fatal("等待方应已进入临界区")
	}
	if !startupDDLFree(t, pool) {
		t.Fatal("全部返回后锁未释放")
	}
}
