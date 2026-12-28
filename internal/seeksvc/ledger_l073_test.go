package seeksvc

// L-073 回归：MonthlyQuota 回落读了不存在的键
// media_seek_paid_monthly_limit，管理端 paid_request_monthly
// 旋钮改了不生效。真库门控同 mb13。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMonthlyQuotaFallbackReadsPaidRequestMonthly(t *testing.T) {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS movie_requests;
		DROP TABLE IF EXISTS registration_codes;
		DROP TABLE IF EXISTS user_subscriptions;
		DROP TABLE IF EXISTS subscription_plans;
		DROP TABLE IF EXISTS web_users;
		DROP TABLE IF EXISTS system_configs;
		CREATE TABLE system_configs (key text PRIMARY KEY, value text);
		CREATE TABLE web_users (id bigint PRIMARY KEY, parent_user_id bigint);
		CREATE TABLE subscription_plans (id bigint PRIMARY KEY, entitlements text);
		CREATE TABLE user_subscriptions (user_id bigint, plan_id bigint, status text, end_date timestamp);
		CREATE TABLE movie_requests (user_id bigint, created_at timestamp);
		CREATE TABLE registration_codes (id bigint PRIMARY KEY, used_by text, code_type bigint);
		INSERT INTO web_users (id) VALUES (1);
		INSERT INTO system_configs (key, value) VALUES ('paid_request_monthly', '7');`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	svc := New(Deps{Pool: pool, Log: slog.Default()})
	obj, err := svc.MonthlyQuota(ctx, pool, &UserRef{ID: 1})
	if err != nil {
		t.Fatalf("MonthlyQuota: %v", err)
	}
	limit, _ := obj.Get("monthly_limit")
	if limit != int64(7) {
		t.Fatalf("monthly_limit = %v (%T), want 7（paid_request_monthly 旋钮）", limit, limit)
	}
}
