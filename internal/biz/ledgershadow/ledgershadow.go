package ledgershadow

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

// systemConfigsExcludedKeys 是 system_configs 比对的排除键清单，
// 分两组，都不是账本状态、入 diff 只会让长跑恒红：
//
//   - §4.4 清洗键：影子库播种后按设计故意置空/关闭（外发通道凭据
//     与开关），与真实库恒分叉；
//   - 实时自走键：心跳、检查/回填水位，真实库随运行时刻自走，
//     与快照定格的影子库恒分叉。
//
// wallet_topup_rate_fetched_at 是汇率缓存抓取时刻（缓存元数据、
// 两侧各自刷新必然不同，与 biz-parity-s7 快照同口径），一并列入。
var systemConfigsExcludedKeys = []string{
	"wallet_topup_rate_fetched_at",
	// 汇率自动抓取值（机器刷新、影子侧无抓取任务恒冻结；人工覆盖
	// 键是另一键名、不在此列，仍受比对）。
	"wallet_topup_rate_auto",
	// §4.4 清洗键（影子侧故意置空/关闭）
	"telegram_bot_token",
	"bot_group_ids",
	"bot_update_digest_chat_id",
	"seekli_api_key",
	"seekli_mailbox_id",
	"email_smtp_host",
	"email_smtp_user",
	"email_smtp_password",
	"webhook_alert_url",
	"webhook_alert_secret",
	"email_enabled",
	// 实时自走键（心跳/水位，非账本状态）
	"chase_new_last_check",
	"tg_bot_poller_heartbeat",
	"webp_backfill_last_id",
	"drive_changes_heartbeat",
	"thumb_backfill_last_id",
}

// systemConfigsExcludedKeyPrefixes / Suffixes 是自走键的模式族：
// page token 键名带动态后缀（drive_changes_page_token_<随机串>），
// 心跳/水位键则以固定后缀成族出现（*_heartbeat / *_last_id /
// *_last_check）。逐个登记精确键追不上它们的新增速度，按模式整族
// 排除——这些后缀的键按定义就是运行时状态、不是账本配置。
var systemConfigsExcludedKeyPrefixes = []string{
	"drive_changes_page_token_",
	// TG 入库摘要任务的运行簿记整族（last_run/watermark/backfill
	// 时刻），键随任务自走、非配置。
	"bot_update_digest_",
}

var systemConfigsExcludedKeySuffixes = []string{
	"_heartbeat",
	"_last_id",
	"_last_check",
	"_last_run",
	"_watermark",
	// 第四轮补族（2026-12-03 生产 diff 实证）：水位/进度
	// （*_max_id、*_wm）、轮询偏移（*_offset）、最近错误
	// （*_last_error）、每日标记（*_last_daily）同为运行时状态。
	"_max_id",
	"_wm",
	"_offset",
	"_last_error",
	"_last_daily",
}

// systemConfigsKeyExcluded 是排除口径的单一判定（精确清单＋模式
// 族），SQL 侧由 systemConfigsWhere 镜像构造、测试侧用本函数过滤
// 行集，两边必须同口径。
func systemConfigsKeyExcluded(key string) bool {
	for _, k := range systemConfigsExcludedKeys {
		if key == k {
			return true
		}
	}
	for _, p := range systemConfigsExcludedKeyPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	for _, s := range systemConfigsExcludedKeySuffixes {
		if strings.HasSuffix(key, s) {
			return true
		}
	}
	return false
}

// systemConfigsWhere 由排除清单构造 dumpLedgerTable 的 WHERE 子句
// （与 systemConfigsKeyExcluded 同口径：精确键 NOT IN＋模式族
// NOT LIKE，LIKE 元字符转义）。
func systemConfigsWhere() string {
	quoted := make([]string, 0, len(systemConfigsExcludedKeys))
	for _, k := range systemConfigsExcludedKeys {
		quoted = append(quoted, "'"+k+"'")
	}
	where := ` WHERE "key" NOT IN (` + strings.Join(quoted, ", ") + `)`
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	for _, p := range systemConfigsExcludedKeyPrefixes {
		where += ` AND "key" NOT LIKE '` + esc.Replace(p) + `%'`
	}
	for _, s := range systemConfigsExcludedKeySuffixes {
		where += ` AND "key" NOT LIKE '%` + esc.Replace(s) + `'`
	}
	return where
}

// redactDiffRow 只作用于展示明细：system_configs 行串列序为
// id | key | value | description | updated_at，把下标 2 的 value
// 换成 <redacted>（配置值多为凭据，diff 明细会落盘/上报，不许
// 原文出现）。比对本身仍用完整行——脱敏不影响检出能力；其他表
// 的行原样返回。
func redactDiffRow(table, row string) string {
	if table != "system_configs" {
		return row
	}
	parts := strings.Split(row, " | ")
	if len(parts) > 2 {
		parts[2] = "<redacted>"
	}
	return strings.Join(parts, " | ")
}

// diffRowSets 比对两侧行集，返回展示用差异明细：only-real 在前、
// only-shadow 按行排序在后，合计最多 20 条。行匹配用完整行，
// 明细经 redactDiffRow 脱敏后再截断。
func diffRowSets(table string, rowsA, rowsB []string) []string {
	setB := map[string]int{}
	for _, row := range rowsB {
		setB[row]++
	}
	diffs := []string{}
	for _, row := range rowsA {
		if setB[row] > 0 {
			setB[row]--
			continue
		}
		if len(diffs) < 20 {
			diffs = append(diffs,
				"only-real: "+truncateRunes(redactDiffRow(table, row), 300))
		}
	}
	// 影子侧多出的行同样记入明细（计数靠 RowsA/RowsB 差补齐
	// 不对称部分；这里把未匹配的影子行也列出便于定位）。
	remaining := []string{}
	for row, n := range setB {
		for i := 0; i < n; i++ {
			remaining = append(remaining, row)
		}
	}
	sort.Strings(remaining)
	for _, row := range remaining {
		if len(diffs) < 20 {
			diffs = append(diffs,
				"only-shadow: "+truncateRunes(redactDiffRow(table, row), 300))
		}
	}
	return diffs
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
		// 排除清单见 systemConfigsExcludedKeys（清洗键＋自走键＋
		// 汇率缓存抓取时刻，皆非账本状态）。
		where = systemConfigsWhere()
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
		d.Diffs = diffRowSets(t.Name, rowsA, rowsB)
		results = append(results, d)
	}
	return results, nil
}

// truncateRunes 按码点截断到 n 个字符（原 econ_codes.go 助手同名同实现）。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
