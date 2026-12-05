package biz

// MB-13 / MB-18 回归（深挖报告 go-port-missed-behaviors-20261202）：
//   - MB-13：server_realms / server_realm_lines 的时间戳——Python
//     ORM 写 default/onupdate，Go 的 seeksvc 建服/建线路径与 biz
//     建线路径漏写 created_at/updated_at（biz 建服路径已写）。
//   - MB-18：remote_servers 的 Go 更新路径（biz upsertLegacyTx、
//     seeksvc 健康检查/回填/启停、管理端更新）不 bump updated_at
//     （Python onupdate 每次更新都 bump）；server_realms /
//     server_realm_lines 的 biz 更新路径同理一并补。
//
// 本文件两组：①真库自证（MB_TEST_DATABASE_URL 未设时跳过）钉
// upsertLegacyTx 的 updated_at 推进与建线时间戳；②源码守卫扫
// biz/seeksvc 全部静态 SQL 字面量，钉住每条相关 INSERT/UPDATE
// 的时间戳列（动态拼 SET 的两处由函数级断言 + 真库自证覆盖）。

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ---- 源码守卫 ----

func mbReadSrc(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// mbCheckStatements 扫源码中全部静态 SQL 字面量语句：定位关键字
// 所在的反引号字面量，若字面量后紧跟 +（动态拼接）则跳过（该类
// 由函数级断言与真库自证覆盖），否则按语句类别断言时间戳列。
func mbCheckStatements(t *testing.T, path, src string) {
	t.Helper()
	keywords := []string{
		"INSERT INTO server_realms", "INSERT INTO server_realm_lines",
		"UPDATE remote_servers", "UPDATE server_realms",
		"UPDATE server_realm_lines",
	}
	for _, kw := range keywords {
		for at := 0; ; {
			i := strings.Index(src[at:], kw)
			if i < 0 {
				break
			}
			i += at
			at = i + len(kw)
			open := strings.LastIndex(src[:i], "`")
			cls := strings.Index(src[i:], "`")
			if open < 0 || cls < 0 {
				t.Fatalf("%s: 关键字 %s 不在反引号字面量内", path, kw)
			}
			cls += i
			if cls+1 < len(src) && src[cls+1] == '+' {
				continue // 动态拼接，跳过
			}
			lit := src[open+1 : cls]
			if strings.HasPrefix(kw, "INSERT") {
				if !strings.Contains(lit, "created_at") || !strings.Contains(lit, "updated_at") {
					t.Errorf("%s: INSERT 服/线路缺 created_at/updated_at（MB-13）: %.80s", path, lit)
				}
			} else if !strings.Contains(lit, "updated_at") {
				t.Errorf("%s: UPDATE 服/线路未 bump updated_at（MB-18）: %.80s", path, lit)
			}
		}
	}
}

func TestMB1318StaticSQLTimestampGuard(t *testing.T) {
	files := []string{
		"adminrealms.go", "accounts.go",
		"../seeksvc/ports.go", "../seeksvc/realms.go",
		"../seeksvc/servers.go", "../seeksvc/servers_api.go",
	}
	for _, f := range files {
		mbCheckStatements(t, f, mbReadSrc(t, f))
	}
	// 动态拼 SET 处（updateLine）：函数体必须出现 updated_at
	// 赋值。updateRealm 原也在此列，2026-12 单服收口后改服写路径
	// 已整体下线（服不再可改），该断言随之移除；服表其余静态
	// UPDATE 仍由上面的字面量扫描覆盖。
	src := mbReadSrc(t, "adminrealms.go")
	for _, fn := range []string{"func (s *Server) updateLine("} {
		i := strings.Index(src, fn)
		if i < 0 {
			t.Fatalf("未找到 %s", fn)
		}
		body := src[i:]
		if j := strings.Index(body[len(fn):], "\nfunc "); j >= 0 {
			body = body[:len(fn)+j]
		}
		if !strings.Contains(body, `"updated_at"`) {
			t.Errorf("%s 函数体未给 updated_at 赋值（MB-18）", fn)
		}
	}
}

// ---- 真库自证 ----

func mbBizPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS remote_servers;
		DROP TABLE IF EXISTS server_realm_lines;
		CREATE TABLE remote_servers (
			id bigserial PRIMARY KEY, name text, kind text, url text,
			config text, realm_id bigint, is_enabled boolean,
			is_active boolean, created_at timestamp, updated_at timestamp,
			last_checked_at timestamp, last_check_ok boolean);
		CREATE TABLE server_realm_lines (
			id bigserial PRIMARY KEY, realm_id bigint, name text,
			url text, category text, quota_bytes bigint,
			usage_offset_bytes bigint, period_started_at timestamp,
			sort_order bigint, is_active boolean,
			created_at timestamp, updated_at timestamp);`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	return pool
}

func TestMB18UpsertLegacyBumpsUpdatedAt(t *testing.T) {
	pool := mbBizPool(t)
	ctx := context.Background()
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `
		INSERT INTO remote_servers (id, name, kind, url, realm_id, is_enabled, is_active, created_at, updated_at)
		VALUES (1, '主服', 'emby', 'https://old.aetrix.love', 9, true, false, $1, $1),
		       (2, '兄弟服', 'emby', 'https://sib.aetrix.love', 9, true, true, $1, $1)`, old)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	s := &Server{pool: pool, log: slog.Default()}
	scope := int64(9)
	reachable := true
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := s.upsertLegacyTx(ctx, tx, "emby", "https://new.aetrix.love", "", true, &reachable, "", &scope); err != nil {
		t.Fatalf("upsertLegacyTx: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	for _, id := range []int64{1, 2} {
		var ua *time.Time
		if err := pool.QueryRow(ctx, `SELECT updated_at FROM remote_servers WHERE id = $1`, id).Scan(&ua); err != nil {
			t.Fatal(err)
		}
		if ua == nil || !ua.After(old) {
			t.Fatalf("remote_servers id=%d 的 updated_at 应被 bump（MB-18），实得 %v", id, ua)
		}
	}
}

func TestMB13BizLineInsertsWriteTimestamps(t *testing.T) {
	pool := mbBizPool(t)
	ctx := context.Background()
	s := &Server{pool: pool, log: slog.Default()}
	realm := &realmFullRow{ID: 5, URL: "https://media.aetrix.love"}
	if _, err := s.createLine(ctx, realm, "主线路", "https://line.aetrix.love", nil, nil, true, nil); err != nil {
		t.Fatalf("createLine: %v", err)
	}
	realm2 := &realmFullRow{ID: 6, URL: "https://media.aetrix.love"}
	if _, err := s.ensureRealmLines(ctx, realm2); err != nil {
		t.Fatalf("ensureRealmLines: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM server_realm_lines
		WHERE created_at IS NOT NULL AND updated_at IS NOT NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("两条建线路径都应写 created_at/updated_at（MB-13），合规行数 = %d", n)
	}
}
