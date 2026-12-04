package biz

// 迁移后审计第二轮（2026-12-04）RISK 修复回归（biz 侧）：
//   - R1 写侧：applyCoverMirror 的入队 INSERT 曾不写
//     emby_cover_mirrors.created_at（列可空、无 DB 默认），
//     落库即 NULL，covermirror worker 的 ClaimDueRows 扫到
//     必失败。断言入队行 created_at 非空。
//   - R2：subscription_plans.is_popular 可空、无默认；
//     resolvePlan 自动创建「卡码开通」计划的 INSERT 曾漏写
//     该列，scanPlan 又把 is_popular 扫进普通 bool——首次
//     卡码开通后任何读该计划的路径都扫描失败。断言：自动
//     建出的行 is_popular 非空、且 scanPlan 读存量 NULL 行
//     不失败（指针中转，NULL 按 Python falsy 落 false）。
//   - R4 读侧：emby_libraries.is_scanning 可空；obsProbes 的
//     scan 探针曾把 NULL 行在 Scan 错误后静默 continue 跳过，
//     观测口径少算。断言 is_scanning=NULL 的 failed 库被计入。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip，helper
// 见 audit_null_scan_test.go）；测试 schema 的目标列照生产
// 设为可空、无默认。

import (
	"context"
	"log/slog"
	"strings"
	"testing"
)

const auditR2PlanSchema = `
	DROP TABLE IF EXISTS subscription_plans;
	DROP TABLE IF EXISTS system_configs;
	CREATE TABLE system_configs (key text PRIMARY KEY, value text);
	CREATE TABLE subscription_plans (
		id bigserial PRIMARY KEY, name text, description text,
		price numeric, duration_days bigint, features text,
		entitlements text, realm_id bigint, is_active boolean,
		is_popular boolean, sort_order bigint,
		created_at timestamp, updated_at timestamp);`

func TestScanPlanNullIsPopular(t *testing.T) {
	pool := auditNullScanPool(t, auditR2PlanSchema+`
	INSERT INTO subscription_plans
		(id, name, description, price, duration_days, features,
		 entitlements, realm_id, is_active, is_popular, sort_order)
	VALUES (1, '卡码开通', '存量 NULL 行', 0, 30, NULL, NULL, 1,
		false, NULL, 999);`)
	ctx := context.Background()
	p, err := scanPlan(pool.QueryRow(ctx,
		`SELECT `+planCols+` FROM subscription_plans WHERE id = 1`))
	if err != nil {
		t.Fatalf("scanPlan: %v（旧代码在此复现 can't scan NULL into *bool）", err)
	}
	if p.IsPopular {
		t.Errorf("IsPopular = true, want false（NULL 按 Python falsy 落 false）")
	}
}

func TestResolvePlanAutoCreateWritesIsPopular(t *testing.T) {
	pool := auditNullScanPool(t, auditR2PlanSchema)
	ctx := context.Background()
	s := &Server{pool: pool, log: slog.Default()}
	plan, err := s.resolvePlan(ctx, pool, 1)
	if err != nil {
		t.Fatalf("resolvePlan: %v", err)
	}
	if plan == nil {
		t.Fatal("resolvePlan: nil plan")
	}
	var isPopular *bool
	if err := pool.QueryRow(ctx,
		`SELECT is_popular FROM subscription_plans WHERE id = $1`,
		plan.ID).Scan(&isPopular); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if isPopular == nil {
		t.Fatal("自动创建的「卡码开通」计划 is_popular 为 NULL（旧 INSERT 漏列在此复现）")
	}
	if *isPopular {
		t.Errorf("is_popular = true, want false")
	}
	// 第二次解析会经 scanPlan 读到刚建出的行，不许扫描失败。
	plan2, err := s.resolvePlan(ctx, pool, 1)
	if err != nil {
		t.Fatalf("resolvePlan 第二次: %v", err)
	}
	if plan2 == nil || plan2.ID != plan.ID {
		t.Errorf("第二次解析 = %+v, want 同一行 id=%d", plan2, plan.ID)
	}
}

const auditR2MirrorSchema = `
	DROP TABLE IF EXISTS emby_cover_mirrors;
	CREATE TABLE emby_cover_mirrors (
		source_hash text PRIMARY KEY, source_url text, source text,
		backend text, status text, mirror_rel text, content_type text,
		local_path_hint text, attempts integer, last_error_kind text,
		next_attempt_at timestamp, created_at timestamp,
		updated_at timestamp);`

func TestApplyCoverMirrorEnqueueWritesCreatedAt(t *testing.T) {
	pool := auditNullScanPool(t, auditR2MirrorSchema)
	ctx := context.Background()
	old := coverMirrorEnabled
	coverMirrorEnabled = 1
	defer func() { coverMirrorEnabled = old }()
	t.Setenv("EMBY_IMAGE_DIR", t.TempDir())
	s := &Server{pool: pool, log: slog.Default()}
	u := "https://example.com/cover-r2.jpg"
	s.applyCoverMirror(ctx, &libraryCoverRow{},
		coverResult{url: &u, source: "render"})
	var total, nullCreated int64
	if err := pool.QueryRow(ctx,
		`SELECT count(*), count(*) FILTER (WHERE created_at IS NULL)
		 FROM emby_cover_mirrors`).Scan(&total, &nullCreated); err != nil {
		t.Fatalf("count: %v", err)
	}
	if total != 1 {
		t.Fatalf("入队行数 = %d, want 1", total)
	}
	if nullCreated != 0 {
		t.Errorf("created_at 为 NULL 的入队行 = %d, want 0（旧 INSERT 漏列在此复现）", nullCreated)
	}
}

const auditR2ObsLibSchema = `
	DROP TABLE IF EXISTS emby_libraries;
	CREATE TABLE emby_libraries (
		id bigint PRIMARY KEY, name text, scan_status text,
		is_scanning boolean, scan_error text, last_scan_at timestamp);
	INSERT INTO emby_libraries
		(id, name, scan_status, is_scanning, scan_error, last_scan_at)
	VALUES (1, '未扫新库', 'failed', NULL, 'boom', now());`

func TestObsProbesScanCountsNullIsScanning(t *testing.T) {
	pool := auditNullScanPool(t, auditR2ObsLibSchema)
	ctx := context.Background()
	s := &Server{pool: pool, log: slog.Default()}
	var scan *obsProbe
	probes := s.obsProbes(ctx)
	for i := range probes {
		if probes[i].key == "scan" {
			scan = &probes[i]
		}
	}
	if scan == nil {
		t.Fatal("obsProbes: 无 scan 探针")
	}
	if scan.status != "warn" || !strings.Contains(scan.message, "1 个库扫描失败") {
		t.Errorf("scan 探针 = %q / %q, want warn + 计入 failed 库（旧代码把 is_scanning=NULL 行静默跳过）",
			scan.status, scan.message)
	}
}
