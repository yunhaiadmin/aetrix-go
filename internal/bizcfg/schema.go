package bizcfg

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// 本文件是 business-spec R-18 配置三件套的写侧缺口（S5a 补齐）：
// config_schema.normalize 的校验引擎 + config_service.save_config
// 的编排（整批校验→落库/删行→失效）+ config_self_heal 的补种机制
// （只补缺失、绝不覆盖）。读侧仍走 Reader（全仓唯一带缓存 reader，
// R-5），不许各包直查/直写 system_configs。
//
// 家族登记随消费片增补：S5a 先落 player_blacklist（F6 写面消费）；
// 其余家族（economy 等）的 spec 表随 S5b/S6/S7 各自消费片登记，
// 引擎本体一套，不许另写第二套校验。

// ValueError 对齐 config_schema.ConfigValueError（调用方转 400）。
type ValueError struct{ Msg string }

func (e *ValueError) Error() string { return e.Msg }

// Spec 对齐 config_schema 的 spec 元组：
// ("int", lo, hi) | ("float", lo, hi[, places]) | ("bool"[, style]) |
// ("str",) | ("enum", allowed...) | ("raw",) | ("int_list", lo, hi) |
// ("json_rules",)。
type Spec struct {
	Kind    string
	Lo      float64
	Hi      float64
	Places  int // float 小数位上限；-1 = 未声明
	Style   string
	Allowed []string
}

func IntSpec(lo, hi int64) Spec {
	return Spec{Kind: "int", Lo: float64(lo), Hi: float64(hi), Places: -1}
}
func FloatSpec(lo, hi float64) Spec {
	return Spec{Kind: "float", Lo: lo, Hi: hi, Places: -1}
}

// DecimalPlacesSpec 是带小数位上限的 float 校验（如手续费百分比
// 0~100 且最多两位小数）：按 Decimal 指数语义校小数位数并归一化
// （"5.50"→"5.5"、"5.00"→"5"），非法值回 ValueError 由端点转 400。
func DecimalPlacesSpec(lo, hi float64, places int) Spec {
	return Spec{Kind: "float", Lo: lo, Hi: hi, Places: places}
}
func BoolSpec() Spec      { return Spec{Kind: "bool", Places: -1} }
func BoolDigitSpec() Spec { return Spec{Kind: "bool", Style: "digit", Places: -1} }
func StrSpec() Spec       { return Spec{Kind: "str", Places: -1} }
func RawSpec() Spec       { return Spec{Kind: "raw", Places: -1} }
func EnumSpec(allowed ...string) Spec {
	return Spec{Kind: "enum", Allowed: allowed, Places: -1}
}
func IntListSpec(lo, hi int64) Spec {
	return Spec{Kind: "int_list", Lo: float64(lo), Hi: float64(hi), Places: -1}
}
func JSONRulesSpec() Spec   { return Spec{Kind: "json_rules", Places: -1} }
func JSONDrawerSpec() Spec  { return Spec{Kind: "json_drawer", Places: -1} }
func JSONLandingSpec() Spec { return Spec{Kind: "json_landing", Places: -1} }

var boolTrueWords = map[string]bool{"1": true, "true": true, "yes": true, "on": true}
var boolFalseWords = map[string]bool{"0": true, "false": true, "no": true, "off": true}

// pyStr 对齐 Python str() 对 JSON 标量的渲染（本包自带一份，
// 与 biz.PyStr 同口径；包间不许反向 import）。
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return pyNumStr(t.String())
	case float64:
		return pyFloatStr(t)
	case float32:
		return pyFloatStr(float64(t))
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case int32:
		return strconv.FormatInt(int64(t), 10)
	default:
		return ""
	}
}

func pyNumStr(raw string) string {
	if !strings.ContainsAny(raw, ".eE") {
		return raw
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return raw
	}
	return pyFloatStr(f)
}

func pyFloatStr(f float64) string {
	if f == float64(int64(f)) && f < 1e16 && f > -1e16 {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// numParts 把 JSON 数字拆成 (是否整数, 整数值, 浮点值)。
func numParts(v any) (isNum bool, isInt bool, i int64, f float64) {
	switch t := v.(type) {
	case json.Number:
		if n, err := strconv.ParseInt(t.String(), 10, 64); err == nil {
			return true, true, n, float64(n)
		}
		if fv, err := strconv.ParseFloat(t.String(), 64); err == nil {
			return true, false, 0, fv
		}
	case int:
		return true, true, int64(t), float64(t)
	case int64:
		return true, true, t, float64(t)
	case int32:
		return true, true, int64(t), float64(t)
	case float64:
		return true, t == math.Trunc(t), int64(t), t
	case float32:
		fv := float64(t)
		return true, fv == math.Trunc(fv), int64(fv), fv
	}
	return false, false, 0, 0
}

// Normalize 对齐 config_schema.normalize：返回落库字符串；
// nil（*string 的 nil）表示「未设置」（调用方删行）。
func Normalize(key string, spec Spec, value any, boolStyle string) (*string, error) {
	kind := spec.Kind
	if kind == "raw" {
		if value == nil {
			return nil, nil
		}
		s := pyStr(value)
		return &s, nil
	}
	if value == nil {
		return nil, nil
	}
	if s, ok := value.(string); ok && strings.TrimSpace(s) == "" {
		return nil, nil
	}
	switch kind {
	case "bool":
		style := spec.Style
		if style == "" {
			style = boolStyle
		}
		if b, ok := value.(bool); ok {
			if style == "digit" {
				if b {
					s := "1"
					return &s, nil
				}
				s := "0"
				return &s, nil
			}
			if b {
				s := "true"
				return &s, nil
			}
			s := "false"
			return &s, nil
		}
		if isNum, isInt, i, _ := numParts(value); isNum && isInt && (i == 0 || i == 1) {
			if style == "digit" {
				s := strconv.FormatInt(i, 10)
				return &s, nil
			}
			if i == 1 {
				s := "true"
				return &s, nil
			}
			s := "false"
			return &s, nil
		}
		s := strings.ToLower(strings.TrimSpace(pyStr(value)))
		if boolTrueWords[s] {
			if style == "digit" {
				r := "1"
				return &r, nil
			}
			r := "true"
			return &r, nil
		}
		if boolFalseWords[s] {
			if style == "digit" {
				r := "0"
				return &r, nil
			}
			r := "false"
			return &r, nil
		}
		return nil, &ValueError{Msg: fmt.Sprintf("%s 必须是开关值（true/false 或 1/0）", key)}
	case "str":
		s := pyStr(value)
		return &s, nil
	case "enum":
		s := strings.TrimSpace(pyStr(value))
		for _, a := range spec.Allowed {
			if s == a {
				return &s, nil
			}
		}
		return nil, &ValueError{Msg: fmt.Sprintf("%s 必须是 %s 之一", key, pyTupleStr(spec.Allowed))}
	case "json_rules":
		return NormalizePlayerBlacklistRules(value)
	case "json_drawer":
		return NormalizeSiteDrawer(value)
	case "json_landing":
		return NormalizeLanding(value)
	}
	lo, hi := spec.Lo, spec.Hi
	switch kind {
	case "int":
		if _, isBool := value.(bool); isBool {
			return nil, &ValueError{Msg: fmt.Sprintf("%s 必须是整数", key)}
		}
		var n int64
		if isNum, isInt, i, f := numParts(value); isNum {
			if !isInt {
				_ = f
				return nil, &ValueError{Msg: fmt.Sprintf("%s 必须是整数", key)}
			}
			n = i
		} else {
			v, err := strconv.ParseInt(strings.TrimSpace(pyStr(value)), 10, 64)
			if err != nil {
				return nil, &ValueError{Msg: fmt.Sprintf("%s 必须是整数", key)}
			}
			n = v
		}
		if float64(n) < lo || float64(n) > hi {
			return nil, &ValueError{Msg: fmt.Sprintf("%s 需在 %s~%s 之间", key, pyBoundStr(lo), pyBoundStr(hi))}
		}
		s := strconv.FormatInt(n, 10)
		return &s, nil
	case "float":
		if _, isBool := value.(bool); isBool {
			return nil, &ValueError{Msg: fmt.Sprintf("%s 必须是数字", key)}
		}
		raw := strings.TrimSpace(pyStr(value))
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, &ValueError{Msg: fmt.Sprintf("%s 必须是数字", key)}
		}
		if math.IsNaN(f) || f < lo || f > hi {
			return nil, &ValueError{Msg: fmt.Sprintf("%s 需在 %s~%s 之间", key, pyBoundStr(lo), pyBoundStr(hi))}
		}
		if spec.Places >= 0 {
			s, err := normalizeDecimalPlaces(key, raw, spec.Places)
			if err != nil {
				return nil, err
			}
			return &s, nil
		}
		return &raw, nil
	case "int_list":
		raw := strings.ReplaceAll(pyStr(value), "，", ",")
		var parts []string
		for _, p := range strings.Split(raw, ",") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) == 0 {
			return nil, nil
		}
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			n, err := strconv.ParseInt(p, 10, 64)
			if err != nil {
				return nil, &ValueError{Msg: fmt.Sprintf("%s 必须是逗号分隔的整数", key)}
			}
			if float64(n) < lo || float64(n) > hi {
				return nil, &ValueError{Msg: fmt.Sprintf("%s 每项需在 %s~%s 之间", key, pyBoundStr(lo), pyBoundStr(hi))}
			}
			out = append(out, strconv.FormatInt(n, 10))
		}
		s := strings.Join(out, ",")
		return &s, nil
	}
	return nil, &ValueError{Msg: fmt.Sprintf("%s 类型未知", key)}
}

// pyBoundStr 对齐 Python f"{lo}" 对 int/float 边界的渲染。
func pyBoundStr(f float64) string {
	if f == math.Trunc(f) && math.Abs(f) < 1e16 {
		return strconv.FormatInt(int64(f), 10)
	}
	return pyFloatStr(f)
}

// pyTupleStr 对齐 Python 元组的 repr（enum 错误文案用）：
// 元素走 repr（单引号，含单引号时转义/改双引号）。
func pyTupleStr(items []string) string {
	var b strings.Builder
	b.WriteByte('(')
	for i, s := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyReprStr(s))
	}
	if len(items) == 1 {
		b.WriteByte(',')
	}
	b.WriteByte(')')
	return b.String()
}

// pyReprStr 对齐 Python repr(str) 的常见形态。
func pyReprStr(s string) string {
	q := '\''
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteRune(q)
	for _, c := range s {
		switch {
		case c == q || c == '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c == '\n':
			b.WriteString("\\n")
		case c == '\r':
			b.WriteString("\\r")
		case c == '\t':
			b.WriteString("\\t")
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "\\x%02x", c)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteRune(q)
	return b.String()
}

// normalizeDecimalPlaces 对齐 Decimal 小数位校验 + 归一化
// （"0.10"→"0.1"、"2.00"→"2"）。
func normalizeDecimalPlaces(key, raw string, places int) (string, error) {
	// 小数位数 = 小数点后有效位数（含尾零，按 Decimal 指数语义：
	// Decimal("0.10").as_tuple().exponent == -2 → 2 位）。
	mant := raw
	exp := 0
	if i := strings.IndexAny(mant, "eE"); i >= 0 {
		e, err := strconv.Atoi(mant[i+1:])
		if err != nil {
			return "", &ValueError{Msg: fmt.Sprintf("%s 必须是数字", key)}
		}
		exp = e
		mant = mant[:i]
	}
	frac := 0
	if i := strings.IndexByte(mant, '.'); i >= 0 {
		frac = len(mant) - i - 1
	}
	digits := frac - exp
	if digits < 0 {
		digits = 0
	}
	if digits > places {
		return "", &ValueError{Msg: fmt.Sprintf("%s 最多 %d 位小数", key, places)}
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return "", &ValueError{Msg: fmt.Sprintf("%s 必须是数字", key)}
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if s == "" || s == "-0" {
		s = "0"
	}
	return s, nil
}

// ---- 播放器黑名单规则（config_schema.coerce/normalize_player_blacklist_rules） ----

// BlacklistRule 对齐规则 dict 的键序（label, match, exclude）。
type BlacklistRule struct {
	Label   string
	Match   []string
	Exclude []string
}

// CoercePlayerBlacklistRules 对齐 coerce_player_blacklist_rules：
// strict=true 任一结构问题抛 ValueError；strict=false 跳过坏规则/坏项。
func CoercePlayerBlacklistRules(value any, strict bool) ([]BlacklistRule, error) {
	list, ok := value.([]any)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: "player_login_blacklist 必须是规则数组"}
		}
		return []BlacklistRule{}, nil
	}
	rules := []BlacklistRule{}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			if strict {
				return nil, &ValueError{Msg: "player_login_blacklist 每条规则必须是对象"}
			}
			continue
		}
		patterns := func(field string) ([]string, error) {
			raw, present := m[field]
			if !present || raw == nil {
				return []string{}, nil
			}
			arr, ok := raw.([]any)
			if !ok {
				if strict {
					return nil, &ValueError{Msg: fmt.Sprintf("player_login_blacklist 规则的 %s 必须是字符串数组", field)}
				}
				return []string{}, nil
			}
			out := []string{}
			for _, p := range arr {
				ps, ok := p.(string)
				if !ok {
					if strict {
						return nil, &ValueError{Msg: fmt.Sprintf("player_login_blacklist 规则的 %s 必须是字符串数组", field)}
					}
					return []string{}, nil
				}
				if t := strings.TrimSpace(ps); t != "" {
					out = append(out, strings.ToLower(t))
				}
			}
			return out, nil
		}
		match, err := patterns("match")
		if err != nil {
			return nil, err
		}
		exclude, err := patterns("exclude")
		if err != nil {
			return nil, err
		}
		label := ""
		if lv, present := m["label"]; present && lv != nil {
			label = pyStr(lv)
		}
		rules = append(rules, BlacklistRule{Label: label, Match: match, Exclude: exclude})
	}
	return rules, nil
}

// NormalizePlayerBlacklistRules 对齐 normalize_player_blacklist_rules：
// JSON 文本或已解析 list → canonical JSON 文本（json.dumps
// ensure_ascii=False、默认分隔符 ", " / ": "）。
func NormalizePlayerBlacklistRules(value any) (*string, error) {
	if s, ok := value.(string); ok {
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err != nil {
			return nil, &ValueError{Msg: "player_login_blacklist 必须是合法的 JSON 数组"}
		}
		value = parsed
	}
	rules, err := CoercePlayerBlacklistRules(value, true)
	if err != nil {
		return nil, err
	}
	out := DumpPyJSONRules(rules)
	return &out, nil
}

// DumpPyJSONRules 把规则列渲染成 Python json.dumps 的 canonical
// 文本（键序 label/match/exclude、分隔符带空格、非 ASCII 原样）。
func DumpPyJSONRules(rules []BlacklistRule) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, r := range rules {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("{\"label\": ")
		b.WriteString(dumpPyStr(r.Label))
		b.WriteString(", \"match\": ")
		b.WriteString(dumpPyStrList(r.Match))
		b.WriteString(", \"exclude\": ")
		b.WriteString(dumpPyStrList(r.Exclude))
		b.WriteByte('}')
	}
	b.WriteByte(']')
	return b.String()
}

func dumpPyStrList(items []string) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, s := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(dumpPyStr(s))
	}
	b.WriteByte(']')
	return b.String()
}

// dumpPyStr 对齐 json.dumps(ensure_ascii=False) 的字符串转义：
// 只转义 " \ 与控制字符（\n \r \t \b \f 及 \u00XX）。
func dumpPyStr(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '"':
			b.WriteString("\\\"")
		case '\\':
			b.WriteString("\\\\")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		case '\b':
			b.WriteString("\\b")
		case '\f':
			b.WriteString("\\f")
		default:
			if c < 0x20 {
				fmt.Fprintf(&b, "\\u%04x", c)
			} else {
				b.WriteRune(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ParseRulesJSON 是运行时读侧：把已存 JSON 文本解析成 any
// （供 CoercePlayerBlacklistRules strict=false 消费）。
func ParseRulesJSON(raw string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// ---- 家族登记 + save_config 编排（config_service.save_config） ----

// Schemas 是家族名 → 校验注册表（config_service.SCHEMAS 的 Go 侧
// 登记点，随消费片增补；S5a 先落 player_blacklist）。
var Schemas = map[string]map[string]Spec{
	"player_blacklist": {
		"player_login_blacklist": JSONRulesSpec(),
	},
	// 第 6 步 S5b 补登记（config_schema 对应家族逐字对齐；
	// _BIG = 10**9）。
	"alerts": {
		"system_alerts_enabled":    BoolDigitSpec(),
		"alert_check_interval_sec": IntSpec(60, 86400),
		"webhook_alert_url":        StrSpec(),
		"webhook_alert_secret":     StrSpec(),
	},
	"registration": {
		"registration_mode":           EnumSpec("open", "closed"),
		"registration_closed_message": StrSpec(),
		"register_ratelimit_enabled":  BoolSpec(),
		"register_ratelimit_max":      IntSpec(1, 1000000000),
		"register_ratelimit_window":   IntSpec(60, 1000000000),
	},
	"web_softdecode": {
		"web_softdecode_enabled": BoolSpec(),
	},
	// Phase 0 网页 remux 播放器灰度开关（默认关，零行为变化；
	// 管理端 /api/admin/remux/config 与公开读口 /api/site/web-remux）。
	"web_remux": {
		"web_remux_enabled": BoolSpec(),
	},
	"danmaku": {
		"danmaku_enabled":              BoolSpec(),
		"danmaku_blocked_words":        StrSpec(),
		"danmaku_min_interval_seconds": IntSpec(0, 3600),
		"danmaku_max_text_length":      IntSpec(1, 500),
	},
	"danmu_api": {
		"danmu_api_lines":                    StrSpec(),
		"danmu_api_external_enabled":         BoolSpec(),
		"danmu_api_external_url":             StrSpec(),
		"danmu_api_external_timeout_seconds": IntSpec(3, 60),
	},
	"site_drawer": {
		"site_drawer_config": JSONDrawerSpec(),
	},
	"privacy_policy": {
		"privacy_policy_md": StrSpec(),
	},
	"landing": {
		"landing_content": JSONLandingSpec(),
	},
	"install_app": {
		"install_app_ios_url":        StrSpec(),
		"install_app_android_url":    StrSpec(),
		"install_app_android_tv_url": StrSpec(),
		"install_app_apple_tv_url":   StrSpec(),
		"install_app_windows_url":    StrSpec(),
		"install_app_macos_url":      StrSpec(),
	},
	"guide": {
		"client_server_address": StrSpec(),
	},
	// 第 6 步 S6 补登记（config_schema 对应家族逐字对齐；
	// _BIG = 10**9）。
	"economy": {
		"media_seek_daily_limit":              IntSpec(0, 1000000000),
		"media_seek_daily_vote_limit":         IntSpec(0, 1000000000),
		"media_seek_auto_approve_enabled":     BoolSpec(),
		"media_seek_fulfill_interval_minutes": IntSpec(1, 1440),
		"paid_request_monthly":                IntSpec(0, 10000),
		"code_default_plan_id":                IntSpec(0, 1000000000),
		"subscription_purchase_enabled":       BoolSpec(),
		"subscription_line_name":              StrSpec(),
		"wallet_enabled":                      BoolSpec(),
		"wallet_min_topup_amount":             IntSpec(0, 1000000000),
		"wallet_topup_max_amount":             IntSpec(0, 1000000000),
		// 充值手续费（2026-12-27 扩展：分渠道 + 小数百分比，旧键降为
		// 全局兑底；与老 config_schema 的 IntSpec(0,100) 不同，新口径为
		// 0~100 最多两位小数，计算侧转整数基点无浮点误差）。
		"wallet_topup_fee_pct":                DecimalPlacesSpec(0, 100, 2),
		"wallet_topup_fee_pct_alipay":         DecimalPlacesSpec(0, 100, 2),
		"wallet_topup_fee_pct_wxpay":          DecimalPlacesSpec(0, 100, 2),
		"wallet_topup_fee_pct_qqpay":          DecimalPlacesSpec(0, 100, 2),
		"wallet_topup_bonus_pct":              IntSpec(0, 100),
		"wallet_topup_bonus_start":            StrSpec(),
		"wallet_topup_bonus_end":              StrSpec(),
		"wallet_topup_bonus_label":            StrSpec(),
		"promo_newyear_enabled":               BoolSpec(),
		"promo_newyear_start":                 StrSpec(),
		"promo_newyear_end":                   StrSpec(),
		"promo_newyear_annual_bonus_days":     IntSpec(0, 365),
		"promo_newyear_return_bonus_days":     IntSpec(0, 365),
		"promo_newyear_invite_bonus_days":     IntSpec(0, 365),
		"wallet_topup_cny_rate":               FloatSpec(0.0001, 1000000),
		"wallet_topup_rate_buffer_pct":        IntSpec(0, 100),
		"wallet_topup_rate_manual_override":   BoolSpec(),
		"wallet_topup_rate_max_stale_hours":   IntSpec(1, 8760),
		"wallet_invite_rebate_percent":        IntSpec(0, 100),
		"wallet_invite_rebate_cap":            IntSpec(0, 1000000000),
		"wallet_invite_rebate_mode":           EnumSpec("tiered", "flat"),
		"wallet_invite_rebate_tier_threshold": IntSpec(0, 1000000000),
		"wallet_invite_rebate_tier_percent":   IntSpec(0, 100),
		"traffic_balance_price_per_100gb":     IntSpec(0, 1000000000),
		"traffic_enforce_enabled":             BoolSpec(),
		"traffic_exchange_packages":           RawSpec(),
		"wallet_refund_to_balance":            BoolSpec(),
		"wallet_auto_renew_enabled":           BoolSpec(),
		"payment_gateway_url":                 RawSpec(),
		"payment_partner_id":                  RawSpec(),
		"payment_partner_key":                 RawSpec(),
		"usdt_gateway_url":                    RawSpec(),
		"usdt_gateway_pid":                    RawSpec(),
		"usdt_gateway_key":                    RawSpec(),
		"crypto_pay_options":                  RawSpec(),
		"payment_qqpay_enabled":               BoolSpec(),
		"site_url":                            RawSpec(),
		"subscription_required":               BoolSpec(),
		"subscription_gate_message":           RawSpec(),
		"allow_download":                      BoolSpec(),
		"device_limit_per_user":               IntSpec(0, 1000000000),
		"device_limit_auto_evict":             BoolSpec(),
		"login_log_retention_days":            IntSpec(0, 1000000000),
		"max_pending_orders_per_user":         IntSpec(0, 1000000000),
		"topup_order_expire_minutes":          IntSpec(0, 1000000000),
		"stream_accel_enabled":                BoolSpec(),
		"stream_accel_domain":                 RawSpec(),
		"series_merge_interval_sec":           IntSpec(3600, 604800),
		"series_merge_batch_limit":            IntSpec(10, 100000),
	},
	// 播放策略开关（playback_policy.py 写面）：管理员在「客户端策略」页
	// 可热切换，Default 与消费方缺省一致（直链默认开、中继默认关）。
	"playback": {
		"drive_direct_play_enabled": BoolSpec(),
		"drive_relay_enabled":       BoolSpec(),
		"mount_direct_play_enabled": BoolSpec(),
	},
	"hotlink": {
		"play_sign_ttl_seconds": IntSpec(60, 86400),
		"play_allowed_referers": RawSpec(),
	},
	"items_cache": {
		"items_dedup_cache_ttl_seconds": IntSpec(10, 3600),
		"items_dedup_cache_max_entries": IntSpec(100, 20000),
	},
	"transfer": {
		"cross_provider_transfer_enabled":      BoolSpec(),
		"transfer_cross_lane_concurrency":      IntSpec(1, 8),
		"transfer_series_preheat_enabled":      BoolSpec(),
		"transfer_series_preheat_daily_max":    IntSpec(1, 16),
		"transfer_series_preheat_next_count":   IntSpec(1, 10),
		"transfer_cross_aging_sec":             IntSpec(60, 86400),
		"transfer_fast_lane_concurrency":       IntSpec(1, 32),
		"transfer_per_owner_inflight":          IntSpec(1, 16),
		"transfer_rebind_waiver_window_days":   IntSpec(1, 365),
		"transfer_rebind_waiver_max_uses":      IntSpec(1, 20),
		"transfer_manifest_accounting_enabled": BoolSpec(),
		"transfer_manifest_takeover_enabled":   BoolSpec(),
		"transfer_paused_categories":           StrSpec(),
		"usercopy_probe_ok_reuse_ttl_sec":      IntSpec(0, 3600),
	},
	"mount_serving": {
		"mount_serving_enabled":         BoolSpec(),
		"mount_serving_mount_ids":       RawSpec(),
		"mount_serving_local_roots":     RawSpec(),
		"mount_serving_probe_budget_ms": IntSpec(100, 10000),
	},
	"delivery_plan": {
		"delivery_plan_enabled":    BoolSpec(),
		"delivery_plan_ttl_sec":    IntSpec(30, 3600),
		"playback_prewarm_enabled": BoolSpec(),
	},
	"drive_api": {
		"drive_api_qps": FloatSpec(1, 20),
	},
	"coupons": {
		"coupon_reserve_hours": IntSpec(0, 720),
	},
	"reminders": {
		"expiry_reminder_days": StrSpec(),
	},
	"team": {
		"team_purchase_enabled":             BoolSpec(),
		"team_premium_enabled":              BoolSpec(),
		"team_global_min_traffic_gb":        IntSpec(1, 1000000),
		"team_premium_min_traffic_gb":       IntSpec(1, 1000000),
		"team_max_traffic_gb":               IntSpec(1, 10000000),
		"team_premium_price_per_1000gb_fen": IntSpec(0, 1000000000),
		"team_global_price_anchors":         RawSpec(),
		"team_sub_account_divisor":          IntSpec(1, 1000000),
	},
	"welfare": {
		"recharge_ratio":                     FloatSpec(0.0001, 1000000),
		"recharge_quick_amounts":             IntListSpec(1, 1000000),
		"bot_rate_limit_seconds":             IntSpec(0, 3600),
		"bot_group_rate_limit":               IntSpec(0, 100000),
		"bot_channel_guard_enabled":          BoolSpec(),
		"bot_channel_whitelist":              StrSpec(),
		"bot_leave_action":                   EnumSpec("none"),
		"bot_group_ids":                      StrSpec(),
		"bot_update_digest_enabled":          BoolSpec(),
		"bot_update_digest_interval_minutes": IntSpec(1, 1440),
		"bot_update_digest_chat_id":          StrSpec(),
		"bot_playrank_enabled":               BoolSpec(),
		"bot_playrank_time":                  StrSpec(),
		"bot_playrank_top_n":                 IntSpec(1, 20),
		"bot_playrank_users_enabled":         BoolSpec(),
		"bot_playrank_series_enabled":        BoolSpec(),
		"bot_playrank_movies_enabled":        BoolSpec(),
		"bot_playrank_poster_enabled":        BoolSpec(),
		"tg_notify_store_arrival_enabled":    BoolSpec(),
		"tg_notify_transfer_done_enabled":    BoolSpec(),
		"tg_notify_new_request_enabled":      BoolSpec(),
		"tg_notify_merge_window_sec":         IntSpec(0, 3600),
		"tg_notify_group_arrival_enabled":    BoolSpec(),
	},
}

// SaveConfig 对齐 config_service.save_config：整批先校验（任一
// 非法整批拒绝、不落库），非空值经 store.write_values 语义落库
// （description 仅新行），空值（Normalize 回 nil）删行；写后失效
// 本进程缓存。事务边界由调用方的 q 决定（传 tx 则随调用方提交）。
// 返回实际处理的键列表（输入序）。
func (r *Reader) SaveConfig(ctx context.Context, q Querier, schema string, values []KeyValue, descriptions map[string]string) ([]string, error) {
	specs, ok := Schemas[schema]
	if !ok {
		return nil, &ValueError{Msg: fmt.Sprintf("未知的配置家族：%s", schema)}
	}
	type normKV struct {
		key string
		val *string
	}
	norm := make([]normKV, 0, len(values))
	for _, kv := range values {
		spec, ok := specs[kv.Key]
		if !ok {
			return nil, &ValueError{Msg: fmt.Sprintf("%s 家族未知配置键：%s", schema, kv.Key)}
		}
		style := "word"
		if spec.Kind == "bool" && spec.Style != "" {
			style = spec.Style
		}
		v, err := Normalize(kv.Key, spec, kv.Value, style)
		if err != nil {
			return nil, err
		}
		norm = append(norm, normKV{key: kv.Key, val: v})
	}
	now := wallNow()
	var delKeys []string
	for _, kv := range norm {
		if kv.val != nil {
			desc := descriptions[kv.key]
			if _, err := q.Exec(ctx,
				`INSERT INTO system_configs (key, value, description, updated_at)
				 VALUES ($1, $2, $3, $4)
				 ON CONFLICT (key) DO UPDATE
				 SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
				kv.key, *kv.val, desc, now); err != nil {
				return nil, err
			}
		} else {
			delKeys = append(delKeys, kv.key)
		}
	}
	if len(delKeys) > 0 {
		if _, err := q.Exec(ctx,
			`DELETE FROM system_configs WHERE key = ANY($1)`, delKeys); err != nil {
			return nil, err
		}
	}
	keys := make([]string, 0, len(norm))
	for _, kv := range norm {
		keys = append(keys, kv.key)
		r.Invalidate(kv.key)
	}
	return keys, nil
}

// KeyValue 是 SaveConfig 的一对输入（保输入序，对齐 Python dict 序）。
type KeyValue struct {
	Key   string
	Value any
}

// ---- 自愈补种（config_self_heal.heal_system_config 的机制面） ----

// SeedItem 是一条默认值登记（key, 默认值, 说明）。
type SeedItem struct {
	Key         string
	Value       string
	Description string
}

// SeedMissing 对齐 heal_system_config 的 _insert_missing：只插入
// 库里没有的键，绝不覆盖已有行；返回实际补入的键。异常由调用方
// 记日志消化（Python 口径：自愈失败不阻断启动）。
func (r *Reader) SeedMissing(ctx context.Context, q Querier, items []SeedItem) ([]string, error) {
	if q == nil {
		q = r.pool
	}
	var inserted []string
	now := wallNow()
	for _, it := range items {
		var exists bool
		err := q.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM system_configs WHERE key = $1)`,
			it.Key).Scan(&exists)
		if err != nil {
			return inserted, err
		}
		if exists {
			continue
		}
		tag, err := q.Exec(ctx,
			`INSERT INTO system_configs (key, value, description, updated_at)
			 VALUES ($1, $2, $3, $4) ON CONFLICT (key) DO NOTHING`,
			it.Key, it.Value, it.Description, now)
		if err != nil {
			return inserted, err
		}
		if tag.RowsAffected() == 1 {
			inserted = append(inserted, it.Key)
		}
	}
	return inserted, nil
}

var _ = pgx.ErrNoRows
