package biz

// 线路权益分开（2026-12-30）后端两件回归：
//   - #2 跨线路买同档套餐：同套餐换线路识别为切换（switch + 抵扣 +
//     履约关旧行新开目标线路行），同线路同档才是 renew；存量空
//     line_category 按国际线路规范化。
//   - #7 落单展示名按线路大类：国内直连落「移动直连版 / 移动家庭版」
//     （与前端 planDisplayName 同口径），国际线路保持原名。
// 真库用例走 MB_TEST_DATABASE_URL 门控（未设自动 skip，与
// econ_promo_newyear_test 同口径）。

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPlanDisplayNameForLine(t *testing.T) {
	sp := func(v string) *string { return &v }
	cases := []struct {
		label    string
		planName string
		line     string
		ents     *string
		want     string
	}{
		{"国内直连·个人档", "Global 国际版", "国内直连", sp(`{"sub_account_limit": 0}`), "移动直连版"},
		{"国内直连·家庭档", "Global 家庭版", "国内直连", sp(`{"sub_account_limit": 2}`), "移动家庭版"},
		{"国际线路·个人档原名", "Global 国际版", "国际线路", sp(`{"sub_account_limit": 0}`), "Global 国际版"},
		{"国际线路·家庭档原名", "Global 家庭版", "国际线路", sp(`{"sub_account_limit": 2}`), "Global 家庭版"},
		{"未知大类原名", "Global 国际版", "某线路", sp(`{"sub_account_limit": 0}`), "Global 国际版"},
		{"大类缺失原名", "Global 家庭版", "", sp(`{"sub_account_limit": 2}`), "Global 家庭版"},
		{"权益缺失回退看原名·家庭", "Global 家庭版", "国内直连", nil, "移动家庭版"},
		{"权益缺失回退看原名·个人", "Global 国际版", "国内直连", nil, "移动直连版"},
		{"权益为真源压过原名", "Global 国际版", "国内直连", sp(`{"sub_account_limit": 2}`), "移动家庭版"},
		{"权益零值压过家庭原名", "Global 家庭版", "国内直连", sp(`{"sub_account_limit": 0}`), "移动直连版"},
		{"权益坏JSON回退原名", "Global 家庭版", "国内直连", sp(`not-json`), "移动家庭版"},
		{"空权益对象回退原名", "Mystery", "国内直连", sp(`{}`), "移动直连版"},
		{"空白线路不算国内直连", "Global 国际版", "  ", sp(`{"sub_account_limit": 2}`), "Global 国际版"},
	}
	for _, c := range cases {
		if got := planDisplayName(c.planName, c.line, c.ents); got != c.want {
			t.Errorf("%s: planDisplayName(%q,%q)=%q, want %q",
				c.label, c.planName, c.line, got, c.want)
		}
	}
}

// lineSwitchTestAmount 断言金额落在期望值 ±tol。
func lineSwitchTestAmount(t *testing.T, got string, want, tol float64, label string) {
	t.Helper()
	f, err := strconv.ParseFloat(strings.TrimSpace(got), 64)
	if err != nil {
		t.Fatalf("%s: parse %q: %v", label, got, err)
	}
	if f < want-tol || f > want+tol {
		t.Fatalf("%s: got %s, want %.2f ± %.2f", label, got, want, tol)
	}
}

// lineSwitchSetup 建最小真库 schema（不预建 line_category，验证懒建列
// 兜底），并种入套餐 / 订阅 / 已付订单。
func lineSwitchSetup(t *testing.T) (*pgxpool.Pool, *Server) {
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
	schema := []string{
		`DROP TABLE IF EXISTS user_subscriptions, subscription_orders,
			subscription_plans, subscription_reminders, invitation_records,
			exchange_discount_credits, system_configs, web_users CASCADE`,
		`CREATE TABLE web_users (id bigint PRIMARY KEY, username text)`,
		`CREATE TABLE system_configs (key text PRIMARY KEY, value text)`,
		`CREATE TABLE exchange_discount_credits (
			id bigserial PRIMARY KEY, user_id bigint, discount_pct bigint,
			expires_at timestamp, status text, used_order_id text)`,
		`CREATE TABLE subscription_plans (
			id bigint PRIMARY KEY, name text NOT NULL, description text,
			price numeric NOT NULL DEFAULT 0, duration_days bigint,
			features text, entitlements text, realm_id bigint,
			is_active boolean NOT NULL DEFAULT true,
			is_popular boolean NOT NULL DEFAULT false, sort_order bigint)`,
		`CREATE TABLE user_subscriptions (
			id bigserial PRIMARY KEY, user_id bigint NOT NULL, plan_id bigint,
			realm_id bigint, start_date timestamp, end_date timestamp,
			status text NOT NULL DEFAULT 'active',
			auto_renew boolean NOT NULL DEFAULT false,
			created_at timestamp, updated_at timestamp)`,
		`CREATE TABLE subscription_orders (
			id bigserial PRIMARY KEY, order_id text NOT NULL,
			user_id bigint NOT NULL, plan_id bigint, subscription_id bigint,
			item_name text, amount numeric, list_price numeric,
			discount_amount numeric, payment_method text,
			status text NOT NULL DEFAULT 'pending', payment_url text,
			paid_at timestamp, days_granted bigint, closed_at timestamp,
			refunded_at timestamp, refund_reason text,
			coupon_usage_id bigint, created_at timestamp)`,
		`CREATE TABLE subscription_reminders (
			id bigserial PRIMARY KEY, subscription_id bigint)`,
		`CREATE TABLE invitation_records (inviter_id bigint, invitee_id bigint)`,
	}
	for _, q := range schema {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("schema: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DROP TABLE IF EXISTS user_subscriptions, subscription_orders,
				subscription_plans, subscription_reminders, invitation_records,
				exchange_discount_credits, system_configs, web_users CASCADE`)
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(pool, log, "line-switch-test-secret")
	if err := s.ensureLineCategoryColumns(ctx); err != nil {
		t.Fatalf("ensure line_category columns: %v", err)
	}
	now := shanghaiNowNaive()
	start := now.AddDate(0, 0, -10)
	end := now.AddDate(0, 0, 20)
	stmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO web_users (id, username)
			VALUES (1,'u1'),(2,'u2'),(3,'u3'),(4,'u4'),(5,'u5'),
			       (6,'u6'),(7,'u7'),(8,'u8'),(9,'u9')`, nil},
		{`INSERT INTO subscription_plans
			(id, name, price, duration_days, entitlements, realm_id, is_active, is_popular, sort_order)
			VALUES
			(1, 'Global 国际版', 3.60, 30, '{"sub_account_limit": 0, "line_category": "国际线路"}', 1, true, false, 1),
			(2, 'Global 家庭版', 10.80, 30, '{"sub_account_limit": 2, "line_category": "国际线路"}', 1, true, false, 2),
			(3, 'Legacy 无声明', 3.60, 30, NULL, 1, true, false, 3)`, nil},
		// 101 国内直连（明值）；102 存量空 line_category（套餐声明国际线路）。
		{`INSERT INTO user_subscriptions
			(id, user_id, plan_id, realm_id, start_date, end_date, status, line_category)
			VALUES (101, 1, 2, 1, $1, $2, 'active', '国内直连')`, []any{start, end}},
		{`INSERT INTO user_subscriptions
			(id, user_id, plan_id, realm_id, start_date, end_date, status)
			VALUES (102, 2, 2, 1, $1, $2, 'active')`, []any{start, end}},
		// 103 个人档 国内直连。
		{`INSERT INTO user_subscriptions
			(id, user_id, plan_id, realm_id, start_date, end_date, status, line_category)
			VALUES (103, 3, 1, 1, $1, $2, 'active', '国内直连')`, []any{start, end}},
		// 105 履约：国内直连家庭版（切国际线路）。
		{`INSERT INTO user_subscriptions
			(id, user_id, plan_id, realm_id, start_date, end_date, status, line_category)
			VALUES (105, 5, 2, 1, $1, $2, 'active', '国内直连')`, []any{start, end}},
		// 106 履约：国内直连同档续费。
		{`INSERT INTO user_subscriptions
			(id, user_id, plan_id, realm_id, start_date, end_date, status, line_category)
			VALUES (106, 6, 2, 1, $1, $2, 'active', '国内直连')`, []any{start, end}},
		// 107 履约：存量空 line_category + 国际线路同档 → renew。
		{`INSERT INTO user_subscriptions
			(id, user_id, plan_id, realm_id, start_date, end_date, status)
			VALUES (107, 7, 2, 1, $1, $2, 'active')`, []any{start, end}},
		// 108 履约：存量空 line_category + 国内直连同档 → 线路切换。
		{`INSERT INTO user_subscriptions
			(id, user_id, plan_id, realm_id, start_date, end_date, status)
			VALUES (108, 8, 2, 1, $1, $2, 'active')`, []any{start, end}},
		// 109 存量空 line_category + 套餐无声明 → 缺省国际线路。
		{`INSERT INTO user_subscriptions
			(id, user_id, plan_id, realm_id, start_date, end_date, status)
			VALUES (109, 9, 3, 1, $1, $2, 'active')`, []any{start, end}},
		// 已付订单（剩余价值抵扣基数）：101/102 各 9.00，103 3.60，109 9.00。
		{`INSERT INTO subscription_orders
			(order_id, user_id, plan_id, subscription_id, item_name, amount,
			 list_price, discount_amount, status, created_at)
			VALUES
			('PAID101', 1, 2, 101, '移动家庭版', 9.00, 9.00, 0, 'paid', $1),
			('PAID102', 2, 2, 102, 'Global 家庭版', 9.00, 9.00, 0, 'paid', $1),
			('PAID103', 3, 1, 103, '移动直连版', 3.60, 3.60, 0, 'paid', $1),
			('PAID109', 9, 3, 109, 'Legacy 无声明', 9.00, 9.00, 0, 'paid', $1)`,
			[]any{start}},
	}
	for _, st := range stmts {
		if _, err := pool.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return pool, s
}

func TestSwitchCreditCrossLineRealPG(t *testing.T) {
	pool, s := lineSwitchSetup(t)
	ctx := context.Background()
	loadPlan := func(id int64) *planRow {
		p, err := s.planByIDQ(ctx, pool, id)
		if err != nil || p == nil {
			t.Fatalf("load plan %d: %v", id, err)
		}
		return p
	}
	plan1 := loadPlan(1)
	plan2 := loadPlan(2)
	plan3 := loadPlan(3)

	// 无现行订阅 → new
	credit, st, reason, lineSwitch, err := s.switchCredit(ctx, 4, plan1, "国内直连")
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	if st != "new" || reason != "new" || lineSwitch || credit != "0.00" {
		t.Fatalf("new got (%q,%q,%v,%q)", st, reason, lineSwitch, credit)
	}

	// 同线路同档 → renew，无抵扣
	credit, st, reason, lineSwitch, err = s.switchCredit(ctx, 1, plan2, "国内直连")
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if st != "renew" || reason != "renew" || lineSwitch || credit != "0.00" {
		t.Fatalf("renew got (%q,%q,%v,%q)", st, reason, lineSwitch, credit)
	}

	// 同套餐不同线路（国内直连 → 国际线路）→ switch + line_switch，抵扣 ≈ 9×20/30 = 6.00
	credit, st, reason, lineSwitch, err = s.switchCredit(ctx, 1, plan2, "国际线路")
	if err != nil {
		t.Fatalf("line switch: %v", err)
	}
	if st != "switch" || reason != "line" || !lineSwitch {
		t.Fatalf("line switch got (%q,%q,%v,%q)", st, reason, lineSwitch, credit)
	}
	lineSwitchTestAmount(t, credit, 6.00, 0.02, "line switch credit")

	// 换套餐（同线路）→ switch + plan，不标 line_switch
	credit, st, reason, lineSwitch, err = s.switchCredit(ctx, 1, plan1, "国内直连")
	if err != nil {
		t.Fatalf("plan switch: %v", err)
	}
	if st != "switch" || reason != "plan" || lineSwitch {
		t.Fatalf("plan switch got (%q,%q,%v,%q)", st, reason, lineSwitch, credit)
	}
	lineSwitchTestAmount(t, credit, 6.00, 0.02, "plan switch credit")

	// 存量空 line_category 视作国际线路：目标国际线路 → renew
	credit, st, reason, lineSwitch, err = s.switchCredit(ctx, 2, plan2, "国际线路")
	if err != nil {
		t.Fatalf("legacy renew: %v", err)
	}
	if st != "renew" || reason != "renew" || lineSwitch || credit != "0.00" {
		t.Fatalf("legacy renew got (%q,%q,%v,%q)", st, reason, lineSwitch, credit)
	}

	// 存量空 line_category 买国内直连 → 线路切换
	credit, st, reason, lineSwitch, err = s.switchCredit(ctx, 2, plan2, "国内直连")
	if err != nil {
		t.Fatalf("legacy line switch: %v", err)
	}
	if st != "switch" || reason != "line" || !lineSwitch {
		t.Fatalf("legacy line switch got (%q,%q,%v,%q)", st, reason, lineSwitch, credit)
	}
	lineSwitchTestAmount(t, credit, 6.00, 0.02, "legacy line switch credit")

	// 套餐未声明 line_category 的存量空订阅，缺省按国际线路：目标国际线路 → renew
	credit, st, reason, lineSwitch, err = s.switchCredit(ctx, 9, plan3, "国际线路")
	if err != nil {
		t.Fatalf("legacy default renew: %v", err)
	}
	if st != "renew" || reason != "renew" || lineSwitch || credit != "0.00" {
		t.Fatalf("legacy default renew got (%q,%q,%v,%q)", st, reason, lineSwitch, credit)
	}

	// 试算全量价：同套餐换线路（个人档 国内直连 3.60 → 国际线路）
	// 列表价 3.60，抵扣 ≈ 2.40（3.60×20/30），应付 ≈ 1.20。
	res, herr := s.pricePurchaseFull(ctx, 3, plan1, "", 1, "国际线路")
	if herr != nil {
		t.Fatalf("pricePurchaseFull line switch: %v", herr.Detail)
	}
	if res.SwitchType != "switch" || res.SwitchReason != "line" || !res.LineSwitch {
		t.Fatalf("price line switch got (%q,%q,%v)", res.SwitchType, res.SwitchReason, res.LineSwitch)
	}
	lineSwitchTestAmount(t, res.ListPrice, 3.60, 0.001, "line switch list")
	lineSwitchTestAmount(t, res.SwitchCredit, 2.40, 0.02, "line switch credit")
	lineSwitchTestAmount(t, res.PayableAmount, 1.20, 0.02, "line switch payable")

	// 试算全量价：同套餐同线路 → renew，无抵扣、应付=列表价。
	res, herr = s.pricePurchaseFull(ctx, 1, plan2, "", 1, "国内直连")
	if herr != nil {
		t.Fatalf("pricePurchaseFull renew: %v", herr.Detail)
	}
	if res.SwitchType != "renew" || res.SwitchReason != "renew" || res.LineSwitch || res.SwitchCredit != "0.00" {
		t.Fatalf("price renew got (%q,%q,%v,%q)", res.SwitchType, res.SwitchReason, res.LineSwitch, res.SwitchCredit)
	}
	lineSwitchTestAmount(t, res.ListPrice, 16.20, 0.001, "renew domestic list")

	// 试算全量价：存量空 line_category 买国际线路 → renew。
	res, herr = s.pricePurchaseFull(ctx, 2, plan2, "", 1, "国际线路")
	if herr != nil {
		t.Fatalf("pricePurchaseFull legacy renew: %v", herr.Detail)
	}
	if res.SwitchType != "renew" || res.SwitchCredit != "0.00" {
		t.Fatalf("price legacy renew got (%q,%q)", res.SwitchType, res.SwitchCredit)
	}
	lineSwitchTestAmount(t, res.ListPrice, 10.80, 0.001, "legacy renew list")
}

// insertLineSwitchPendingOrder 落一笔待支付订单（带 line_category）。
func insertLineSwitchPendingOrder(t *testing.T, pool *pgxpool.Pool,
	orderID string, userID, planID int64, itemName string, days int64, line string) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(context.Background(),
		`INSERT INTO subscription_orders
		 (order_id, user_id, plan_id, item_name, amount, list_price,
		  discount_amount, status, days_granted, created_at, line_category)
		 VALUES ($1,$2,$3,$4,0,0,0,'pending',$5,$6,$7) RETURNING id`,
		orderID, userID, planID, itemName, days, shanghaiNowNaive(), line).Scan(&id)
	if err != nil {
		t.Fatalf("insert order %s: %v", orderID, err)
	}
	return id
}

func runLineSwitchFulfill(t *testing.T, s *Server, pool *pgxpool.Pool, orderPK int64) *subOrderRow {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	order, err := s.subOrderByID(ctx, tx, orderPK)
	if err != nil || order == nil {
		tx.Rollback(ctx)
		t.Fatalf("load order %d: %v", orderPK, err)
	}
	if _, err := s.fulfillOrder(ctx, tx, order); err != nil {
		tx.Rollback(ctx)
		t.Fatalf("fulfill %s: %v", order.OrderID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return order
}

func TestFulfillOrderCrossLineRealPG(t *testing.T) {
	pool, s := lineSwitchSetup(t)
	ctx := context.Background()
	now := shanghaiNowNaive()

	// A. 同套餐换线路（国内直连 → 国际线路）：旧行关闭，新开目标线路订阅行。
	orderA := insertLineSwitchPendingOrder(t, pool, "LINEA", 5, 2, "移动家庭版", 30, "国际线路")
	fulfilledA := runLineSwitchFulfill(t, s, pool, orderA)
	var endOldA time.Time
	var lineOldA *string
	if err := pool.QueryRow(ctx,
		`SELECT end_date, line_category FROM user_subscriptions WHERE id = 105`).
		Scan(&endOldA, &lineOldA); err != nil {
		t.Fatalf("old sub 105: %v", err)
	}
	if endOldA.After(now.Add(time.Minute)) {
		t.Fatalf("line switch must close old sub at now, got end=%v now=%v", endOldA, now)
	}
	var newID, newPlan int64
	var newEnd time.Time
	var newLineCat string
	if err := pool.QueryRow(ctx,
		`SELECT id, plan_id, end_date, COALESCE(line_category,'')
		   FROM user_subscriptions
		  WHERE user_id = 5 AND id <> 105 AND end_date > $1
		  ORDER BY id DESC LIMIT 1`, now).
		Scan(&newID, &newPlan, &newEnd, &newLineCat); err != nil {
		t.Fatalf("new sub after line switch: %v", err)
	}
	if newID == 105 {
		t.Fatalf("line switch must open a new subscription row, still 105")
	}
	if newPlan != 2 || newLineCat != "国际线路" {
		t.Fatalf("new sub plan=%d line=%q, want 2/国际线路", newPlan, newLineCat)
	}
	wantEnd := now.AddDate(0, 0, 30)
	if d := newEnd.Sub(wantEnd); d < -time.Minute || d > time.Minute {
		t.Fatalf("new sub end=%v, want ≈%v", newEnd, wantEnd)
	}
	if fulfilledA.SubscriptionID == nil || *fulfilledA.SubscriptionID != newID {
		t.Fatalf("order linked to sub %v, want %d", fulfilledA.SubscriptionID, newID)
	}

	// B. 同线路同档：顺延同一订阅行，不新开、不关旧。
	orderB := insertLineSwitchPendingOrder(t, pool, "LINEB", 6, 2, "移动家庭版", 30, "国内直连")
	fulfilledB := runLineSwitchFulfill(t, s, pool, orderB)
	if fulfilledB.SubscriptionID == nil || *fulfilledB.SubscriptionID != 106 {
		t.Fatalf("renew order linked to %v, want 106", fulfilledB.SubscriptionID)
	}
	var endB time.Time
	var lineB string
	if err := pool.QueryRow(ctx,
		`SELECT end_date, COALESCE(line_category,'') FROM user_subscriptions WHERE id = 106`).
		Scan(&endB, &lineB); err != nil {
		t.Fatalf("sub 106: %v", err)
	}
	if lineB != "国内直连" {
		t.Fatalf("renew changed line_category to %q", lineB)
	}
	// 旧到期 now+20d，顺延 30 天 → now+50d。
	wantB := now.AddDate(0, 0, 50)
	if d := endB.Sub(wantB); d < -time.Minute || d > time.Minute {
		t.Fatalf("renew end=%v, want ≈%v", endB, wantB)
	}
	var activeCountB int64
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM user_subscriptions
		  WHERE user_id = 6 AND status = 'active' AND end_date > $1`, now).Scan(&activeCountB); err != nil {
		t.Fatalf("count user6: %v", err)
	}
	if activeCountB != 1 {
		t.Fatalf("renew user6 active rows=%d, want 1", activeCountB)
	}

	// C. 存量空 line_category + 买国际线路同档 → 视作同线路 renew（顺延原行）。
	orderC := insertLineSwitchPendingOrder(t, pool, "LINEC", 7, 2, "Global 家庭版", 30, "国际线路")
	fulfilledC := runLineSwitchFulfill(t, s, pool, orderC)
	if fulfilledC.SubscriptionID == nil || *fulfilledC.SubscriptionID != 107 {
		t.Fatalf("legacy renew linked to %v, want 107", fulfilledC.SubscriptionID)
	}
	var endC time.Time
	if err := pool.QueryRow(ctx,
		`SELECT end_date FROM user_subscriptions WHERE id = 107`).Scan(&endC); err != nil {
		t.Fatalf("sub 107: %v", err)
	}
	if d := endC.Sub(now.AddDate(0, 0, 50)); d < -time.Minute || d > time.Minute {
		t.Fatalf("legacy renew end=%v, want ≈ now+50d", endC)
	}
	var activeCountC int64
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM user_subscriptions
		  WHERE user_id = 7 AND status = 'active' AND end_date > $1`, now).Scan(&activeCountC); err != nil {
		t.Fatalf("count user7: %v", err)
	}
	if activeCountC != 1 {
		t.Fatalf("legacy renew user7 active rows=%d, want 1", activeCountC)
	}

	// D. 存量空 line_category 买国内直连 → 线路切换（关旧行、新开国内直连行）。
	orderD := insertLineSwitchPendingOrder(t, pool, "LINED", 8, 2, "移动家庭版", 30, "国内直连")
	fulfilledD := runLineSwitchFulfill(t, s, pool, orderD)
	if fulfilledD.SubscriptionID == nil || *fulfilledD.SubscriptionID == 108 {
		t.Fatalf("legacy line switch must open new sub, got %v", fulfilledD.SubscriptionID)
	}
	var endOldD time.Time
	if err := pool.QueryRow(ctx,
		`SELECT end_date FROM user_subscriptions WHERE id = 108`).Scan(&endOldD); err != nil {
		t.Fatalf("old sub 108: %v", err)
	}
	if endOldD.After(now.Add(time.Minute)) {
		t.Fatalf("legacy line switch must close old sub at now, got %v", endOldD)
	}
	var newLineD string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(line_category,'') FROM user_subscriptions
		  WHERE user_id = 8 AND id <> 108 AND end_date > $1
		  ORDER BY id DESC LIMIT 1`, now).
		Scan(&newLineD); err != nil {
		t.Fatalf("new sub user8: %v", err)
	}
	if newLineD != "国内直连" {
		t.Fatalf("legacy line switch new line=%q, want 国内直连", newLineD)
	}
}
