package seeksvc

// #358 深审 P2-1 回归：求片重复处置后端守卫。
// 旧口径 reviewSeekTx 只挡终态（rejected/completed/withdrawn），
// approved 仍在 activeStatuses 里：同一行连点确认两次批准、或批准
// 后再批准，第二次照样落库 + 审计 + 通知用户。守卫口径：
//   - 同状态重复审核（approved→approved / rejected→rejected）拒绝；
//   - 状态变更（pending→approved/rejected、approved→rejected）放行，
//     管理员纠正决定不受影响；
//   - 终态再审核拒绝（既有口径不回退）。
// 真库自证：MB_TEST_DATABASE_URL 未设时跳过（与 mb13_test 同口径）。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestReviewSeekRepeatGuard(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS movie_requests;
		CREATE TABLE movie_requests (
			id bigserial PRIMARY KEY, user_id bigint, movie_name text,
			year text, type text, tmdb_id text, season text, note text,
			status text, admin_note text, emby_item_id text, realm_id bigint,
			push_target text, push_status text, push_message text,
			pushed_at timestamp, created_at timestamp, updated_at timestamp,
			vote_count bigint, title_only boolean, request_kind text,
			request_detail text, poster_url text);
		INSERT INTO movie_requests (id, user_id, movie_name, type, status, vote_count, title_only)
		VALUES (1, 7, '守卫测试片', 'movie', 'pending', 0, false),
		       (2, 7, '终态测试片', 'movie', 'rejected', 0, false)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	svc := New(Deps{Pool: pool, Log: slog.Default()})
	admin := &UserRef{ID: 1, Username: "admin", IsStaff: true, IsActive: true}

	if _, herr := svc.ReviewSeek(ctx, admin, 1, "approved", ""); herr != nil {
		t.Fatalf("首次批准应成功: %v", herr)
	}
	if _, herr := svc.ReviewSeek(ctx, admin, 1, "approved", ""); herr == nil {
		t.Fatal("重复批准应被拒绝（旧口径会再次落库+通知）")
	}
	// 管理员纠正决定：approved→rejected 仍放行。
	if _, herr := svc.ReviewSeek(ctx, admin, 1, "rejected", "纠正：片源不存在"); herr != nil {
		t.Fatalf("approved→rejected 纠正应成功: %v", herr)
	}
	if _, herr := svc.ReviewSeek(ctx, admin, 1, "rejected", "再拒一次"); herr == nil {
		t.Fatal("终态重复拒绝应被拒绝")
	}
	if _, herr := svc.ReviewSeek(ctx, admin, 2, "approved", ""); herr == nil {
		t.Fatal("已拒绝的求片再批准应被拒绝")
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM movie_requests WHERE id = 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "rejected" {
		t.Fatalf("最终状态应为 rejected，实际 %s", status)
	}
}

// #358 深审 P2-4/P2-5 回归：管理端求片列表 status_filter + 分页。
// 旧口径不收 status_filter、全状态 LIMIT 200：pending 会被已处理
// 行挤出窗口，总览批处理只能前端过滤。守卫口径：过滤在 SQL 层、
// limit/offset 精确分页、非法状态 400、不传过滤保持旧口径
// （除 withdrawn 外全状态、默认上限 200）。
func TestAdminListStatusFilterPaging(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS movie_requests;
		DROP TABLE IF EXISTS server_realms;
		DROP TABLE IF EXISTS web_users;
		DROP TABLE IF EXISTS emby_items;
		CREATE TABLE movie_requests (
			id bigserial PRIMARY KEY, user_id bigint, movie_name text,
			year text, type text, tmdb_id text, season text, note text,
			status text, admin_note text, emby_item_id text, realm_id bigint,
			push_target text, push_status text, push_message text,
			pushed_at timestamp, created_at timestamp, updated_at timestamp,
			vote_count bigint, title_only boolean, request_kind text,
			request_detail text, poster_url text);
		CREATE TABLE server_realms (
			id bigserial PRIMARY KEY, name text, slug text, url text,
			description text, allow_download boolean, is_active boolean,
			sort_order bigint, created_at timestamp);
		CREATE TABLE web_users (id bigint PRIMARY KEY, username text);
		CREATE TABLE emby_items (
			id bigserial PRIMARY KEY, guid text, name text, item_type text,
			production_year bigint, tmdb_id text, poster_path text,
			primary_image_url text, parent_id bigint, series_id bigint,
			library_id bigint, merged_into_id bigint, is_hidden boolean,
			deleted_at timestamp, date_added timestamp);
		INSERT INTO web_users VALUES (7, 'tester');
		INSERT INTO movie_requests (user_id, movie_name, type, status, vote_count, title_only, created_at)
		SELECT 7, 'pending-' || g, 'movie', 'pending', 0, false,
		       timestamp '2026-01-01' + (g || ' minutes')::interval
		FROM generate_series(1, 25) g;
		INSERT INTO movie_requests (user_id, movie_name, type, status, vote_count, title_only, created_at)
		SELECT 7, 'approved-' || g, 'movie', 'approved', 0, false,
		       timestamp '2026-02-01' + (g || ' minutes')::interval
		FROM generate_series(1, 30) g;
		INSERT INTO movie_requests (user_id, movie_name, type, status, vote_count, title_only, created_at)
		VALUES (7, 'withdrawn-1', 'movie', 'withdrawn', 0, false, timestamp '2026-03-01')`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	svc := New(Deps{Pool: pool, Log: slog.Default()})
	realmAll := int64(0)
	pending := "pending"

	page1, err := svc.AdminList(ctx, &realmAll, nil, &pending, 20, 0)
	if err != nil {
		t.Fatalf("pending 第一页: %v", err)
	}
	if len(page1) != 20 {
		t.Fatalf("pending 第一页应 20 条，实际 %d", len(page1))
	}
	page2, err := svc.AdminList(ctx, &realmAll, nil, &pending, 20, 20)
	if err != nil {
		t.Fatalf("pending 第二页: %v", err)
	}
	if len(page2) != 5 {
		t.Fatalf("pending 第二页应 5 条，实际 %d", len(page2))
	}
	seen := map[any]bool{}
	for _, page := range [][]any{page1, page2} {
		for _, raw := range page {
			obj := raw.(*Obj)
			if st, _ := obj.Get("status"); st != "pending" {
				t.Fatalf("过滤后不应混入非 pending 行: %v", st)
			}
			id, _ := obj.Get("id")
			if seen[id] {
				t.Fatalf("分页重叠 id=%v", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != 25 {
		t.Fatalf("两页合计应覆盖全部 25 条 pending，实际 %d", len(seen))
	}

	// 不传过滤：旧口径（除 withdrawn 外全状态，默认上限 200）。
	all, err := svc.AdminList(ctx, &realmAll, nil, nil, 0, 0)
	if err != nil {
		t.Fatalf("无过滤列表: %v", err)
	}
	if len(all) != 55 {
		t.Fatalf("无过滤应 55 条（25 pending + 30 approved），实际 %d", len(all))
	}

	bogus := "bogus"
	if _, err := svc.AdminList(ctx, &realmAll, nil, &bogus, 20, 0); err == nil {
		t.Fatal("非法 status_filter 应报错")
	} else if herr, ok := err.(*Error); !ok || herr.Status != 400 {
		t.Fatalf("非法 status_filter 应 400，实际 %v", err)
	}
}
