package biz

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 本文件是第 6 步 S7 的账本影子模式管线（business-spec §6.2）：
// 开关读 system_configs 的 go_ledger_shadow；影子侧用同一套
// 写账实现在隔离库演算同样的输入，DiffLedgerTables 产出与
// 真实账本的逐行 diff（余额 / 到期 / 流水哈希链全在比对面内）。
// 生产「连续 7 天或满 500 笔差异 0 才许翻 go_ledger_enabled」
// 的长跑在灰度阶段用 cmd/ledger-shadow 驱动本工具。

// LedgerShadowTables 是影子比对的账本表清单（表名, 排序键）。
var LedgerShadowTables = []struct {
	Name    string
	OrderBy string
}{
	{"user_wallet_balances", "user_id"},
	{"wallet_ledger", "id"},
	{"user_subscriptions", "id"},
	{"subscription_orders", "id"},
	{"wallet_topup_orders", "id"},
	{"registration_codes", "id"},
	{"code_redemptions", "id"},
	{"code_batch_claims", "id"},
	{"coupon_codes", "id"},
	{"coupon_usages", "id"},
	{"exchange_discount_credits", "id"},
	{"invite_rebate_accruals", "id"},
	{"invite_promoter_profiles", "user_id"},
	{"agents", "id"},
	{"agent_levels", "id"},
	{"agent_balance_logs", "id"},
	{"agent_purchases", "id"},
	{"agent_sales", "id"},
	{"teams", "id"},
	{"team_members", "id"},
	{"team_orders", "id"},
	{"invite_trial_codes", "id"},
	{"invite_trial_grants", "id"},
	{"invitation_codes", "id"},
	{"user_traffic_exchange_logs", "id"},
	{"emby_series_follows", "id"},
	{"subscription_reminders", "id"},
	{"system_configs", "key"},
}

// ShadowEnabled 读 go_ledger_shadow 开关（"true" 为开）。
func ShadowEnabled(ctx context.Context, pool *pgxpool.Pool) bool {
	var value *string
	err := pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = 'go_ledger_shadow'`,
	).Scan(&value)
	if err != nil || value == nil {
		return false
	}
	return strings.ToLower(strings.TrimSpace(*value)) == "true"
}

// TableDiff 是一张表的比对结果。
type TableDiff struct {
	Table   string
	RowsA   int
	RowsB   int
	Diffs   []string
	Missing bool // 表在一侧不存在
}

// DiffCount 返回总差异行数（行数差 + 内容差）。
func (d TableDiff) DiffCount() int {
	n := len(d.Diffs)
	if d.RowsA > d.RowsB {
		n += d.RowsA - d.RowsB
	} else {
		n += d.RowsB - d.RowsA
	}
	return n
}

type tableColumn struct {
	name       string
	isTemporal bool
}

func ledgerTableColumns(ctx context.Context, pool *pgxpool.Pool,
	table string) ([]tableColumn, error) {
	rows, err := pool.Query(ctx,
		`SELECT column_name, data_type FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = $1
		 ORDER BY ordinal_position`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := []tableColumn{}
	for rows.Next() {
		var name, dtype string
		if err := rows.Scan(&name, &dtype); err != nil {
			return nil, err
		}
		cols = append(cols, tableColumn{name: name,
			isTemporal: strings.Contains(dtype, "timestamp") ||
				dtype == "date"})
	}
	return cols, rows.Err()
}

// dumpLedgerTable 把一张表按排序键导出为规范文本行
// （每列 ::text，PG 本体渲染，两侧同口径）。
func dumpLedgerTable(ctx context.Context, pool *pgxpool.Pool,
	table, orderBy string, tsMode string) ([]string, bool, error) {
	cols, err := ledgerTableColumns(ctx, pool, table)
	if err != nil {
		return nil, false, err
	}
	if len(cols) == 0 {
		return nil, false, nil
	}
	exprs := make([]string, 0, len(cols))
	for _, c := range cols {
		expr := `"` + c.name + `"::text`
		if c.isTemporal {
			switch tsMode {
			case "ignore":
				expr = `'<ts>'`
			case "date":
				expr = `left("` + c.name + `"::text, 10)`
			case "minute":
				expr = `left("` + c.name + `"::text, 16)`
			}
		}
		exprs = append(exprs, expr)
	}
	where := ""
	if table == "system_configs" {
		// 汇率缓存抓取时刻是缓存元数据、非账本状态，两侧各自刷新
		// 必然不同，不入 diff（与 biz-parity-s7 快照同口径）。
		where = ` WHERE "key" <> 'wallet_topup_rate_fetched_at'`
	}
	rows, err := pool.Query(ctx,
		`SELECT `+strings.Join(exprs, ", ")+` FROM "`+table+`"`+where+
			` ORDER BY "`+orderBy+`"`)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, true, err
		}
		parts := make([]string, 0, len(vals))
		for _, v := range vals {
			if v == nil {
				parts = append(parts, "<NULL>")
			} else if s, ok := v.(string); ok {
				parts = append(parts, s)
			} else {
				parts = append(parts, fmt.Sprintf("%v", v))
			}
		}
		out = append(out, strings.Join(parts, " | "))
	}
	return out, true, rows.Err()
}

// DiffLedgerTables 逐行比对真实库（a）与影子库（b）的账本表。
// tsMode: exact | minute | date | ignore（时间列比对粒度）。
func DiffLedgerTables(ctx context.Context, a, b *pgxpool.Pool,
	tsMode string) ([]TableDiff, error) {
	if tsMode == "" {
		tsMode = "minute"
	}
	results := []TableDiff{}
	for _, t := range LedgerShadowTables {
		rowsA, existsA, err := dumpLedgerTable(ctx, a, t.Name, t.OrderBy, tsMode)
		if err != nil {
			return nil, err
		}
		rowsB, existsB, err := dumpLedgerTable(ctx, b, t.Name, t.OrderBy, tsMode)
		if err != nil {
			return nil, err
		}
		d := TableDiff{Table: t.Name, RowsA: len(rowsA), RowsB: len(rowsB)}
		if !existsA || !existsB {
			d.Missing = true
			results = append(results, d)
			continue
		}
		setB := map[string]int{}
		for _, row := range rowsB {
			setB[row]++
		}
		matched := 0
		for _, row := range rowsA {
			if setB[row] > 0 {
				setB[row]--
				matched++
				continue
			}
			if len(d.Diffs) < 20 {
				d.Diffs = append(d.Diffs, "only-real: "+truncateRunes(row, 300))
			}
		}
		// 影子侧多出的行同样记入 Diffs（计数靠 RowsA/RowsB 差补齐
		// 不对称部分；这里把未匹配的影子行也列出便于定位）。
		remaining := []string{}
		for row, n := range setB {
			for i := 0; i < n; i++ {
				remaining = append(remaining, row)
			}
		}
		sort.Strings(remaining)
		for _, row := range remaining {
			if len(d.Diffs) < 20 {
				d.Diffs = append(d.Diffs, "only-shadow: "+truncateRunes(row, 300))
			}
		}
		_ = matched
		results = append(results, d)
	}
	return results, nil
}
