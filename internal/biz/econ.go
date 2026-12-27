package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件是第 6 步 S6（经济读面＋配置写）的共享层：Decimal 口径、
// 配置读点（store.get_value / read_value / economy._get_config）、
// 钱包服务层（wallet.py 的 config/balance/ledger）、充值汇率
// （wallet_topup.py）、分页参数（api/pagination.py）。横切只许
// 一套：配置读写走 bizcfg，审计走 core.Audit，本文件不另起炉灶。

// ---------- Decimal（big.Rat 精确实现 Python decimal 常用口径） ----------

// ratParse 解析十进制文本为有理数（Decimal(str) 的精确口径）。
func ratParse(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

// ratQuantize 按 ROUND_HALF_UP（.5 远离零）量化到 places 位小数。
func ratQuantize(r *big.Rat, places int) *big.Rat {
	scale := new(big.Rat).SetInt(pow10(places))
	scaled := new(big.Rat).Mul(r, scale)
	num := new(big.Int).Set(scaled.Num())
	den := scaled.Denom()
	twoNum := new(big.Int).Mul(num, big.NewInt(2))
	var q *big.Int
	if scaled.Sign() >= 0 {
		q = new(big.Int).Div(new(big.Int).Add(twoNum, den),
			new(big.Int).Mul(den, big.NewInt(2)))
	} else {
		q = new(big.Int).Neg(new(big.Int).Div(
			new(big.Int).Add(new(big.Int).Neg(twoNum), den),
			new(big.Int).Mul(den, big.NewInt(2))))
	}
	return new(big.Rat).SetFrac(q, pow10(places))
}

func pow10(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

// ratFormat 把已量化到 places 位的有理数渲染成定点字符串
// （恰好 places 位小数，对齐 f"{d:.2f}" 的定点形态）。
func ratFormat(r *big.Rat, places int) string {
	scaled := new(big.Rat).Mul(r, new(big.Rat).SetInt(pow10(places)))
	if !scaled.IsInt() {
		scaled = ratQuantize(r, places)
		scaled.Mul(scaled, new(big.Rat).SetInt(pow10(places)))
	}
	n := scaled.Num()
	neg := n.Sign() < 0
	digits := new(big.Int).Abs(n).String()
	if places > 0 {
		for len(digits) <= places {
			digits = "0" + digits
		}
		intPart := digits[:len(digits)-places]
		fracPart := digits[len(digits)-places:]
		if neg {
			return "-" + intPart + "." + fracPart
		}
		return intPart + "." + fracPart
	}
	if neg {
		return "-" + digits
	}
	return digits
}

// decMoney2 对齐 wallet.money / agents.money：Decimal(str(v))
// 两位 ROUND_HALF_UP 后以字符串返回（"%.2f" 形态）。
func decMoney2(text string) string {
	r, ok := ratParse(text)
	if !ok {
		return "0.00"
	}
	return ratFormat(ratQuantize(r, 2), 2)
}

// decMoneyFloat 对齐 float(money(v))：先量化两位再转 float64。
func decMoneyFloat(text string) float64 {
	f, _ := strconv.ParseFloat(decMoney2(text), 64)
	return f
}

// decFloat 对齐 float(Decimal(text))（不量化）。
func decFloat(text string) float64 {
	f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil {
		return 0
	}
	return f
}

// decNormalizeF 对齐 format(Decimal.normalize(), "f")：去尾零
// 定点渲染（汇率快照口径 format(rate.normalize(), "f")）。
func decNormalizeF(text string) string {
	r, ok := ratParse(text)
	if !ok {
		return text
	}
	if r.IsInt() {
		return r.Num().String()
	}
	// 量化到足够精度后逐位去尾零：Decimal 本身精度由文本决定，
	// 这里以 12 位为上限渲染再去尾零（汇率/金额量级足够）。
	s := ratFormat(ratQuantize(r, 12), 12)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "-0" {
		s = "0"
	}
	return s
}

// pyIntOf 对齐 Python int(Decimal) 的截断（向零）。
func ratTruncInt(r *big.Rat) int64 {
	q := new(big.Int).Quo(r.Num(), r.Denom())
	return q.Int64()
}

// ---------- 配置读点 ----------

// ecfg 对齐 store.get_value（60 秒热缓存 + env 接管叠加）。
func (s *Server) ecfg(ctx context.Context, key, def string) string {
	if v, ok := bizcfg.SwitchEnvValue(key); ok {
		return v
	}
	return s.cfg.GetString(ctx, key, def)
}

// ecfgDirect 对齐 store.get_value(ttl=0) / read_value（直查 + env）。
func (s *Server) ecfgDirect(ctx context.Context, q bizcfg.Querier, key, def string) string {
	return s.cfg.ReadValueWithEnv(ctx, q, key, def)
}

// ecfgRealm 对齐 economy._get_config：env 接管（base 键）优先，
// 否则按服读 realm_config（store 热读）。
func (s *Server) ecfgRealm(ctx context.Context, key, def string, realmID *int64) string {
	if v, ok := bizcfg.SwitchEnvValue(key); ok {
		return v
	}
	return s.realmConfigGet(ctx, s.pool, key, realmID, def)
}

// truthyStr 对齐各处 (1,true,yes,on) 真值集（strip+lower）。
func truthyStr(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// falsyStr 对齐 (0,false,no,off) 假值集。
func falsyStr(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// cfgBoolDefault 对齐 play_sign._config_bool 式判定：truthy→真、
// falsy→假、缺失/非法→默认。
func cfgBoolDefault(raw string, found bool, def bool) bool {
	if !found {
		return def
	}
	v := strings.ToLower(strings.TrimSpace(raw))
	if truthyStr(v) {
		return true
	}
	if falsyStr(v) {
		return false
	}
	return def
}

// cfgIntClamp 对齐各 payload 的 int 配置读：解析失败回默认、
// 成功钳制到 [lo, hi]。
func cfgIntClamp(raw string, def, lo, hi int64) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return def
	}
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

// ---------- 分页（api/pagination.py） ----------

// paginationClamp 对齐 api/pagination.pagination_params(limit,
// offset)：limit 钳 [1, 200]、offset 钳 ≥0（入参是端点已解析的
// 整数；FastAPI 声明 int 的端点在解析失败时先 422，见各 handler
// 的 reqQueryInt 调用）。
// nativeCfgValue 把 JSON 解析出的 PyNum 转回原生数值：Python
// save_config 收到的是 pydantic 已转型的 int/float，bizcfg.Normalize
// 的数值分支按原生类型走，PyNum 须先还原。
func nativeCfgValue(v any) any {
	if n, ok := v.(PyNum); ok {
		if strings.ContainsAny(n.Raw, ".eE") {
			if f, err := strconv.ParseFloat(n.Raw, 64); err == nil {
				return f
			}
			return n.Raw
		}
		if i, err := strconv.ParseInt(n.Raw, 10, 64); err == nil {
			return i
		}
		return n.Raw
	}
	return v
}

func paginationClamp(limit, offset int64) (int64, int64) {
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// clampPage 对齐 wallet.ledger_query 的 page/page_size 钳制：
// page = max(int(page or 1), 1)；page_size = min(max(int(
// page_size or 20), 1), 100)——0 视为未传回 20。
func clampPage(page, pageSize int64) (int64, int64) {
	if page == 0 {
		page = 1
	}
	if page < 1 {
		page = 1
	}
	if pageSize == 0 {
		pageSize = 20
	}
	if pageSize < 1 {
		pageSize = 1
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return page, pageSize
}

// ---------- 钱包服务层（backend/wallet.py） ----------

// walletConfigKeys 是 WALLET_CONFIG_DEFAULTS 的定义序（管理端
// GET settings 的出参序与校验集）。
var walletConfigKeys = []string{
	"wallet_enabled", "wallet_min_topup_amount", "wallet_topup_max_amount",
	"wallet_topup_fee_pct", "wallet_topup_fee_pct_alipay",
	"wallet_topup_fee_pct_wxpay", "wallet_topup_fee_pct_qqpay",
	"wallet_topup_bonus_pct",
	"wallet_topup_bonus_start", "wallet_topup_bonus_end",
	"wallet_topup_bonus_label", "wallet_topup_cny_rate",
	"wallet_topup_rate_buffer_pct", "wallet_topup_rate_manual_override",
	"wallet_topup_rate_max_stale_hours",
	"wallet_invite_rebate_percent", "wallet_invite_rebate_cap",
	"wallet_invite_rebate_mode", "wallet_invite_rebate_tier_threshold",
	"wallet_invite_rebate_tier_percent", "traffic_balance_price_per_100gb",
	"wallet_refund_to_balance", "wallet_auto_renew_enabled",
}

type walletCfg struct {
	Enabled        bool
	MinTopupAmount int64
	TopupMaxAmount int64
	// 充值手续费（基点 bp，1% = 100bp；全程整数，不做浮点运算）。
	// TopupFeeBp 是全局默认（wallet_topup_fee_pct，旧键兼容小数文本）；
	// TopupFeeBpByMethod 只装显式配置且合法的渠道专属费率（缺省回退全局）。
	TopupFeeBp           int64
	TopupFeeText         string            // 全局默认的管理端回显文本
	TopupFeeBpByMethod   map[string]int64  // method → bp（仅显式配置）
	TopupFeeTextByMethod map[string]string // method → 管理端回显文本（未配置为空）
	TopupBonusPct        int64
	TopupBonusStart      string
	TopupBonusEnd        string
	TopupBonusLabel      string
	TopupCnyRate         float64
	RateBufferPct        int64
	RateManual           bool
	RateMaxStaleHours    int64
	RebatePercent        int64
	RebateCap            int64
	RebateMode           string
	RebateTierThresh     int64
	RebateTierPct        int64
	TrafficPrice         int64
	RefundToBalance      bool
	AutoRenewEnabled     bool
	raw                  map[string]string
}

// walletConfig 对齐 wallet.wallet_config：20 键全走 ttl=0 直查，
// 默认值串化口径（bool→"true"/"false"；手动价缺省为空，非法不再回落 7.2）。
func (s *Server) walletConfig(ctx context.Context, q bizcfg.Querier) walletCfg {
	get := func(key, def string) string {
		return s.ecfgDirect(ctx, q, key, def)
	}
	raw := map[string]string{}
	for _, k := range walletConfigKeys {
		raw[k] = ""
	}
	parseBool := func(key, def string) bool {
		v := get(key, def)
		raw[key] = v
		return truthyStr(v)
	}
	parseInt := func(key string, def int64) int64 {
		v := get(key, strconv.FormatInt(def, 10))
		raw[key] = v
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return def
		}
		return n
	}
	c := walletCfg{raw: raw}
	c.Enabled = parseBool("wallet_enabled", "true")
	c.MinTopupAmount = parseInt("wallet_min_topup_amount", 100)
	c.TopupMaxAmount = parseInt("wallet_topup_max_amount", 7000)
	// 充值手续费（分渠道 + 小数费率）：旧键 wallet_topup_fee_pct 作全局
	// 兜底，渠道专属键显式配置时覆盖；非法值记日志并回退（渠道→全局，
	// 全局→0），绝不静默把非法渠道值当成 0%。
	{
		v := get("wallet_topup_fee_pct", "0")
		raw["wallet_topup_fee_pct"] = v
		if bp, ok := parseFeePctBp(v); ok {
			c.TopupFeeBp = bp
			c.TopupFeeText = formatFeeBpPct(bp)
		} else {
			s.log.Warn("biz: invalid wallet_topup_fee_pct, fallback to 0",
				"value", v)
			c.TopupFeeBp = 0
			c.TopupFeeText = strings.TrimSpace(v)
		}
	}
	c.TopupFeeBpByMethod = map[string]int64{}
	c.TopupFeeTextByMethod = map[string]string{}
	for _, ch := range topupFeeChannelKeys {
		v := get(ch.Key, "")
		raw[ch.Key] = v
		if strings.TrimSpace(v) == "" {
			continue
		}
		if bp, ok := parseFeePctBp(v); ok {
			c.TopupFeeBpByMethod[ch.Method] = bp
			c.TopupFeeTextByMethod[ch.Method] = formatFeeBpPct(bp)
		} else {
			s.log.Warn("biz: invalid topup channel fee, fallback to global",
				"key", ch.Key, "value", v)
			c.TopupFeeTextByMethod[ch.Method] = strings.TrimSpace(v)
		}
	}
	// 充值赠金（2026-12-11 双十二）：百分比＋活动窗口（上海
	// 墙钟文本）＋展示文案，缺省 0%＝关闭、行为与现在一致。
	c.TopupBonusPct = parseInt("wallet_topup_bonus_pct", 0)
	for _, kv := range []struct {
		key string
		dst *string
	}{
		{"wallet_topup_bonus_start", &c.TopupBonusStart},
		{"wallet_topup_bonus_end", &c.TopupBonusEnd},
		{"wallet_topup_bonus_label", &c.TopupBonusLabel},
	} {
		v := get(kv.key, "")
		raw[kv.key] = v
		*kv.dst = v
	}
	{
		v := get("wallet_topup_cny_rate", "")
		raw["wallet_topup_cny_rate"] = v
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			f = 0
		}
		c.TopupCnyRate = f
	}
	c.RateBufferPct = parseInt("wallet_topup_rate_buffer_pct", 2)
	c.RateManual = parseBool("wallet_topup_rate_manual_override", "false")
	c.RateMaxStaleHours = parseInt("wallet_topup_rate_max_stale_hours", 24)
	c.RebatePercent = parseInt("wallet_invite_rebate_percent", 5)
	c.RebateCap = parseInt("wallet_invite_rebate_cap", 0)
	{
		v := get("wallet_invite_rebate_mode", "tiered")
		raw["wallet_invite_rebate_mode"] = v
		c.RebateMode = v
	}
	c.RebateTierThresh = parseInt("wallet_invite_rebate_tier_threshold", 5000)
	c.RebateTierPct = parseInt("wallet_invite_rebate_tier_percent", 1)
	c.TrafficPrice = parseInt("traffic_balance_price_per_100gb", 30)
	c.RefundToBalance = parseBool("wallet_refund_to_balance", "true")
	c.AutoRenewEnabled = parseBool("wallet_auto_renew_enabled", "true")
	return c
}

// walletSettingsPayload 对齐 admin_wallet.get_wallet_settings 的
// settings 出参：bool 键出 "true"/"false"、余键 str(value)。
func (s *Server) walletSettingsPayload(ctx context.Context, q bizcfg.Querier) *PyObj {
	c := s.walletConfig(ctx, q)
	out := newPyObj()
	boolKeys := map[string]bool{
		"wallet_enabled": true, "wallet_topup_rate_manual_override": true,
		"wallet_refund_to_balance": true, "wallet_auto_renew_enabled": true,
	}
	vals := map[string]any{
		"wallet_enabled": c.Enabled, "wallet_min_topup_amount": c.MinTopupAmount,
		"wallet_topup_max_amount":             c.TopupMaxAmount,
		"wallet_topup_fee_pct":                c.TopupFeeText,
		"wallet_topup_fee_pct_alipay":         c.TopupFeeTextByMethod["alipay"],
		"wallet_topup_fee_pct_wxpay":          c.TopupFeeTextByMethod["wxpay"],
		"wallet_topup_fee_pct_qqpay":          c.TopupFeeTextByMethod["qqpay"],
		"wallet_topup_bonus_pct":              c.TopupBonusPct,
		"wallet_topup_bonus_start":            c.TopupBonusStart,
		"wallet_topup_bonus_end":              c.TopupBonusEnd,
		"wallet_topup_bonus_label":            c.TopupBonusLabel,
		"wallet_topup_cny_rate":               c.TopupCnyRate,
		"wallet_topup_rate_buffer_pct":        c.RateBufferPct,
		"wallet_topup_rate_manual_override":   c.RateManual,
		"wallet_topup_rate_max_stale_hours":   c.RateMaxStaleHours,
		"wallet_invite_rebate_percent":        c.RebatePercent,
		"wallet_invite_rebate_cap":            c.RebateCap,
		"wallet_invite_rebate_mode":           c.RebateMode,
		"wallet_invite_rebate_tier_threshold": c.RebateTierThresh,
		"wallet_invite_rebate_tier_percent":   c.RebateTierPct,
		"traffic_balance_price_per_100gb":     c.TrafficPrice,
		"wallet_refund_to_balance":            c.RefundToBalance,
		"wallet_auto_renew_enabled":           c.AutoRenewEnabled,
	}
	for _, k := range walletConfigKeys {
		if boolKeys[k] {
			if vals[k].(bool) {
				out.Set(k, "true")
			} else {
				out.Set(k, "false")
			}
			continue
		}
		switch v := vals[k].(type) {
		case int64:
			out.Set(k, strconv.FormatInt(v, 10))
		case float64:
			out.Set(k, pyFloatStr(v))
		case string:
			out.Set(k, v)
		}
	}
	return out
}

// walletBalance 对齐 wallet.get_balance：无行回 0，money 两位。
// 返回 Decimal 文本（已量化）。
func (s *Server) walletBalance(ctx context.Context, q bizcfg.Querier, userID int64) (string, error) {
	var bal *string
	err := q.QueryRow(ctx,
		`SELECT balance::text FROM user_wallet_balances WHERE user_id = $1`,
		userID).Scan(&bal)
	if err != nil {
		if err == pgx.ErrNoRows {
			return "0.00", nil
		}
		return "0.00", err
	}
	if bal == nil {
		return "0.00", nil
	}
	return decMoney2(*bal), nil
}

type walletLedgerRow struct {
	ID           int64
	UserID       int64
	Kind         string
	Amount       string
	BalanceAfter string
	RefID        *string
	Note         *string
	OperatorID   *int64
	CreatedAt    *time.Time
}

const walletLedgerCols = `id, user_id, kind, amount::text, balance_after::text, ref_id, note, operator_id, created_at`

func scanWalletLedger(row interface{ Scan(...any) error }) (*walletLedgerRow, error) {
	l := &walletLedgerRow{}
	err := row.Scan(&l.ID, &l.UserID, &l.Kind, &l.Amount, &l.BalanceAfter,
		&l.RefID, &l.Note, &l.OperatorID, &l.CreatedAt)
	return l, err
}

// walletLedgerDTO 对齐 wallet.ledger_dict。
func walletLedgerDTO(l *walletLedgerRow) *PyObj {
	o := newPyObj()
	o.Set("id", l.ID)
	o.Set("user_id", l.UserID)
	o.Set("kind", l.Kind)
	o.Set("amount", decMoney2(l.Amount))
	o.Set("balance_after", decMoney2(l.BalanceAfter))
	o.Set("ref_id", strPtrOrNil(l.RefID))
	o.Set("note", strPtrOrNil(l.Note))
	o.Set("operator_id", intPtrOrNil(l.OperatorID))
	o.Set("created_at", pyISOPtr(l.CreatedAt))
	return o
}

// walletLedgerQuery 对齐 wallet.ledger_query：id desc 分页。
func (s *Server) walletLedgerQuery(ctx context.Context, q bizcfg.Querier,
	userID int64, kind string, page, pageSize int64) ([]*walletLedgerRow, int64, error) {
	page, pageSize = clampPage(page, pageSize)
	where := `user_id = $1`
	args := []any{userID}
	if kind != "" {
		where += ` AND kind = $2`
		args = append(args, kind)
	}
	var total int64
	if err := q.QueryRow(ctx,
		`SELECT count(*) FROM wallet_ledger WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, pageSize, (page-1)*pageSize)
	rows, err := q.Query(ctx,
		`SELECT `+walletLedgerCols+` FROM wallet_ledger WHERE `+where+
			` ORDER BY id DESC LIMIT $`+strconv.Itoa(len(args)-1)+
			` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*walletLedgerRow
	for rows.Next() {
		l, err := scanWalletLedger(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, l)
	}
	return out, total, rows.Err()
}

// walletCredit 对齐 wallet.credit 的入账支：S7 起改为统一写账
// 入口 walletApply 的薄包装（横切只许一套，见 econ_ledger.go）。
// 金额 <= 0 时 Python 抛 WalletError——既有调用方（礼品卡过期
// 退款）只在金额 > 0 时调用，错误按内部错误上抛。
func (s *Server) walletCredit(ctx context.Context, q bizcfg.Querier,
	userID int64, amountText, kind string, refID, note *string) (int64, error) {
	entry, _, err := s.walletCreditFull(ctx, q, userID, amountText, kind, refID, note, nil, "")
	if err != nil {
		return 0, err
	}
	return entry.ID, nil
}

// ---------- 充值汇率（backend/wallet_topup.py） ----------

// topupManualRate 对齐 _manual_rate：wallet_config 的手填价。
// 手填价缺失或非法（≤0/解析失败）时报错，不再静默回 7.2。
func (s *Server) topupManualRate(ctx context.Context, q bizcfg.Querier) (string, error) {
	raw := strings.TrimSpace(s.ecfgDirect(ctx, q, "wallet_topup_cny_rate", ""))
	if raw == "" {
		return "", fmt.Errorf("manual topup rate not configured")
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || f <= 0 {
		return "", fmt.Errorf("invalid manual topup rate %q", raw)
	}
	return pyFloatStr(f), nil
}

// topupReadCache 对齐 _read_cache。
func (s *Server) topupReadCache(ctx context.Context, q bizcfg.Querier) (rate string, fetchedAt *time.Time) {
	raw := s.ecfgDirect(ctx, q, "wallet_topup_rate_auto", "")
	if r, ok := ratParse(raw); ok && r.Sign() > 0 {
		rate = decNormalizeF(raw)
		_ = r
	}
	rawAt := s.ecfgDirect(ctx, q, "wallet_topup_rate_fetched_at", "")
	if rawAt != "" {
		if t, err := parseISOAny(strings.TrimSpace(rawAt)); err == nil {
			fetchedAt = &t
		}
	}
	return rate, fetchedAt
}

// parseISOAny 解析 datetime.fromisoformat 的常见输出形态。
func parseISOAny(s string) (time.Time, error) {
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("bad iso: %s", s)
}

var topupRateSources = []string{
	"https://api.frankfurter.dev/v1/latest?base=USD&symbols=CNY",
	"https://open.er-api.com/v6/latest/USD",
}

// topupFetchMarketRate 对齐 _fetch_market_rate：主→备抓 rates.CNY。
func topupFetchMarketRate() (string, bool) {
	client := &http.Client{Timeout: 3 * time.Second}
	for _, url := range topupRateSources {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "aetrix-wallet-topup/1.0")
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			continue
		}
		var doc struct {
			Rates map[string]json.Number `json:"rates"`
		}
		dec := json.NewDecoder(strings.NewReader(string(body)))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil {
			continue
		}
		raw, ok := doc.Rates["CNY"]
		if !ok {
			continue
		}
		// Python: Decimal(str(raw))，raw 是 httpx 解析的 float/int。
		text := raw.String()
		if f, ferr := strconv.ParseFloat(text, 64); ferr == nil {
			text = pyFloatStr(f)
		}
		if r, ok := ratParse(text); ok && r.Sign() > 0 {
			return text, true
		}
	}
	return "", false
}

// topupCacheTooStale 判定缓存价是否超出可用上限：取价时间缺失
// （无法证明新鲜）或年龄超过上限小时数时，旧价不可再用。
// 上限 ≤0 时按缺省 24 小时计。
func topupCacheTooStale(fetchedAt *time.Time, maxStaleHours int64) bool {
	if fetchedAt == nil {
		return true
	}
	capHours := maxStaleHours
	if capHours <= 0 {
		capHours = 24
	}
	return shanghaiNowNaive().Sub(*fetchedAt) > time.Duration(capHours)*time.Hour
}

// topupResolveMarket 对齐 resolve_market_rate（allow_refresh=True）。
// 缓存过期后拉取失败：限内旧价可继续用（记 Warn），超上限拒绝
// 成交（返回错误）；无缓存且拉取失败时回落手动价，手动价非法
// 亦报错。
func (s *Server) topupResolveMarket(ctx context.Context, q bizcfg.Querier) (string, error) {
	cfg := s.walletConfig(ctx, q)
	if cfg.RateManual {
		return s.topupManualRate(ctx, q)
	}
	cached, fetchedAt := s.topupReadCache(ctx, q)
	if cached != "" {
		stale := fetchedAt == nil ||
			shanghaiNowNaive().Sub(*fetchedAt) > time.Hour
		if stale {
			if fresh, ok := topupFetchMarketRate(); ok {
				s.topupWriteCache(ctx, q, fresh)
				return fresh, nil
			}
			if topupCacheTooStale(fetchedAt, cfg.RateMaxStaleHours) {
				s.log.Error("topup rate cache too stale, refusing stale price",
					"fetched_at", fetchedTextOf(fetchedAt),
					"max_stale_hours", cfg.RateMaxStaleHours)
				return "", fmt.Errorf("topup rate cache too stale")
			}
			s.log.Warn("topup rate refresh failed, using cached rate within staleness cap",
				"fetched_at", fetchedTextOf(fetchedAt),
				"max_stale_hours", cfg.RateMaxStaleHours)
		}
		return cached, nil
	}
	if fresh, ok := topupFetchMarketRate(); ok {
		s.topupWriteCache(ctx, q, fresh)
		return fresh, nil
	}
	return s.topupManualRate(ctx, q)
}

// fetchedTextOf 把取价时间格式化为日志用文本，缺失时回 ""。
func fetchedTextOf(fetchedAt *time.Time) string {
	if fetchedAt == nil {
		return ""
	}
	return pyISO(*fetchedAt)
}

// topupWriteCache 对齐 _write_cache（write_values + commit；
// pgx 池执行即自动提交）。写缓存失败记 Error 日志，不再静默丢掉。
func (s *Server) topupWriteCache(ctx context.Context, q bizcfg.Querier, rate string) {
	if _, err := s.cfg.WriteValues(ctx, q, map[string]string{
		"wallet_topup_rate_auto":       rate,
		"wallet_topup_rate_fetched_at": pyISO(shanghaiNowNaive()),
	}); err != nil {
		s.log.Error("topup rate cache write failed", "rate", rate, "error", err)
	}
}

// topupEffectiveRate 对齐 effective_rate：市场价 × (1+缓冲%)，
// 量化 6 位 HALF_UP，返回 Decimal 文本。缓冲为负不许反向打折：
// 负缓冲钳到 0（批 10 拦事故用例钉死该形态）。
func (s *Server) topupEffectiveRate(ctx context.Context, q bizcfg.Querier) (string, error) {
	market, err := s.topupResolveMarket(ctx, q)
	if err != nil {
		return "", err
	}
	cfg := s.walletConfig(ctx, q)
	mr, ok := ratParse(market)
	if !ok {
		return "", fmt.Errorf("bad market rate %q", market)
	}
	buf := cfg.RateBufferPct
	if buf < 0 {
		buf = 0
	}
	factor := new(big.Rat).SetFrac64(100+buf, 100)
	eff := new(big.Rat).Mul(mr, factor)
	return ratFormat(ratQuantize(eff, 6), 6), nil
}

// fenToUSDText 对齐 wallet._fen_to_usd_text：Decimal(fen)/100 的
// normalize "f" 渲染（尾零去除、整数无小数点）。
func fenToUSDText(fen int64) string {
	r := new(big.Rat).SetFrac64(fen, 100)
	return decNormalizeF(ratFormat(ratQuantize(r, 2), 2))
}

// ---------- 用户名批量查 ----------

// usernamesByID 对齐各处 {u.id: u.username} 批量查；缺失不在表内。
func (s *Server) usernamesByID(ctx context.Context, q bizcfg.Querier, ids []int64) map[int64]string {
	out := map[int64]string{}
	if len(ids) == 0 {
		return out
	}
	seen := map[int64]bool{}
	uniq := ids[:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	rows, err := q.Query(ctx,
		`SELECT id, username FROM web_users WHERE id = ANY($1)`, uniq)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err == nil {
			out[id] = name
		}
	}
	return out
}

// usernameOr 对齐各 DTO 的缺失回退（"未知" / f"用户 {id}" 等）。
func usernameOr(names map[int64]string, id int64, fallback string) string {
	if n, ok := names[id]; ok {
		return n
	}
	return fallback
}

// jsonNormValue 把 ParsePyJSON 的产物转成 Python json.loads 的
// 等价形态：PyNum 整数→int64、小数→float64（JSON 列直出用）。
func jsonNormValue(v any) any {
	switch t := v.(type) {
	case PyNum:
		if n, ok := t.Int64(); ok {
			return n
		}
		f, _ := strconv.ParseFloat(t.Raw, 64)
		return f
	case *PyObj:
		o := newPyObj()
		for _, k := range t.Keys {
			o.Set(k, jsonNormValue(t.Vals[k]))
		}
		return o
	case []any:
		for i := range t {
			t[i] = jsonNormValue(t[i])
		}
		return t
	default:
		return v
	}
}

// jsonTextNorm 解析 JSON 文本列并归一（坏 JSON 回 nil，对齐
// SQLAlchemy JSON 列恒合法的前提，异常不外抛）。
func jsonTextNorm(text *string) any {
	if text == nil {
		return nil
	}
	v, jerr := ParsePyJSON([]byte(*text))
	if jerr != nil {
		return nil
	}
	return jsonNormValue(v)
}
