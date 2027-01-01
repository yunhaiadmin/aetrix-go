package biz

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
)

// 本文件是 S6 的管理端经济面（api/admin_economy.py 的读端点与
// B13 配置 PUT 族 + api/admin.py 的 GET /economy/plans|orders）。
// 写账类 POST/PUT/DELETE（建套餐/改套餐/标已付等）归 S7。

// adminAuditSys 写一条 target=system 的审计（对齐 _audit+commit）。
func (s *Server) adminAuditSys(ctx context.Context, r *http.Request, adminID int64, action string, details *PyObj) {
	_ = s.core.Audit.Write(ctx, s.pool, &adminID, action,
		strPtr("system"), nil, details, nil)
}

// saveConfigTx 在独立事务里跑 bizcfg.SaveConfig 并提交；
// ValueError 原样返回（调用方转 400）。
func (s *Server) saveConfigTx(ctx context.Context, schema string, values []bizcfg.KeyValue, descriptions map[string]string) ([]string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	saved, err := s.cfg.SaveConfig(ctx, tx, schema, values, descriptions)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return saved, nil
}

// normalizedOf 复算单个键的 normalize 结果（审计 changed 用）。
func normalizedOf(schema, key string, value any) *string {
	spec, ok := bizcfg.Schemas[schema][key]
	if !ok {
		return nil
	}
	style := "word"
	if spec.Kind == "bool" && spec.Style != "" {
		style = spec.Style
	}
	v, err := bizcfg.Normalize(key, spec, value, style)
	if err != nil {
		return nil
	}
	return v
}

// writeConfigErr 把 SaveConfig 的错误转成端点响应。
func writeConfigErr(w http.ResponseWriter, err error) {
	var ve *bizcfg.ValueError
	if errors.As(err, &ve) {
		writeDetail(w, http.StatusBadRequest, ve.Msg)
		return
	}
	writeInternalError(w, "config_save_failed")
}

// boolPtrOrNil 把 *bool 转成 JSON 值（nil → null）。
func boolPtrOrNil(p *bool) any {
	if p == nil {
		return nil
	}
	return *p
}

// daysLeftFloor 对齐 Python (end - now).days（timedelta 向下取整）。
func daysLeftFloor(end, now time.Time) int64 {
	d := end.Sub(now)
	days := int64(d / (24 * time.Hour))
	if d < 0 && d%(24*time.Hour) != 0 {
		days--
	}
	if days < 0 {
		return 0
	}
	return days
}

// ---------- GET /economy/invitations ----------

func (s *Server) hAdminEconomyInvitations(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 100, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	var inviterID *int64
	if raw := r.URL.Query().Get("inviter_id"); raw != "" {
		n, ok := queryIntBounded(w, r, "inviter_id", 0, math.MinInt64, math.MaxInt64)
		if !ok {
			return
		}
		inviterID = &n
	}
	if limit > 200 {
		limit = 200
	}
	ctx := r.Context()
	where := ""
	args := []any{}
	if inviterID != nil {
		where = " WHERE inviter_id = $1"
		args = append(args, *inviterID)
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM invitation_records`+where, args...).Scan(&total); err != nil {
		writeInternalError(w, "admin_economy_invitations_count_invitation_records_failed")
		return
	}
	args = append(args, limit)
	rows, err := s.pool.Query(ctx,
		`SELECT id, inviter_id, invitee_id, created_at FROM invitation_records`+
			where+` ORDER BY created_at DESC LIMIT $`+strconv.Itoa(len(args)),
		args...)
	if err != nil {
		writeInternalError(w, "admin_economy_invitations_query_invitation_records_failed")
		return
	}
	defer rows.Close()
	type rec struct {
		id, inviter, invitee int64
		created              *time.Time
	}
	var recs []rec
	var ids []int64
	for rows.Next() {
		var rc rec
		if err := rows.Scan(&rc.id, &rc.inviter, &rc.invitee, &rc.created); err != nil {
			writeInternalError(w, "admin_economy_invitations_scan_invitation_records_failed")
			return
		}
		recs = append(recs, rc)
		ids = append(ids, rc.inviter, rc.invitee)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "admin_economy_invitations_rows_err_invitation_records_failed")
		return
	}
	names := s.usernameMap(ctx, idSet(ids))
	nameOf := func(id int64) string {
		if n, ok := names[id]; ok {
			return n
		}
		return "未知"
	}
	items := []any{}
	for _, rc := range recs {
		o := newPyObj()
		o.Set("id", rc.id)
		o.Set("inviter", nameOf(rc.inviter))
		o.Set("inviter_id", rc.inviter)
		o.Set("invitee", nameOf(rc.invitee))
		o.Set("invitee_id", rc.invitee)
		o.Set("created_at", pyISOPtr(rc.created))
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("records", items)
	writeJSON(w, http.StatusOK, out)
}

// idSet 把 id 列表转成既有 usernameMap 的集合入参。
func idSet(ids []int64) map[int64]bool {
	out := map[int64]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// ---------- 经济设置（GET/PUT /economy/settings） ----------

// economyConfigKeys 对齐 admin_economy.ECONOMY_CONFIG_KEYS（有序）。
var economyConfigKeys = []struct{ Key, Type string }{
	{"media_seek_daily_limit", "int"},
	{"media_seek_daily_vote_limit", "int"},
	{"media_seek_auto_approve_enabled", "bool"},
	{"media_seek_fulfill_interval_minutes", "int"},
	{"paid_request_monthly", "int"},
	{"code_default_plan_id", "int"},
	{"subscription_purchase_enabled", "bool"},
	{"subscription_line_name", "str"},
	{"wallet_enabled", "bool"},
	{"wallet_min_topup_amount", "int"},
	{"wallet_topup_max_amount", "int"},
	{"wallet_topup_fee_pct", "float"},
	{"wallet_topup_fee_pct_alipay", "float"},
	{"wallet_topup_fee_pct_wxpay", "float"},
	{"wallet_topup_fee_pct_qqpay", "float"},
	{"wallet_topup_bonus_pct", "int"},
	{"wallet_topup_bonus_start", "str"},
	{"wallet_topup_bonus_end", "str"},
	{"wallet_topup_bonus_label", "str"},
	{"wallet_topup_cny_rate", "float"},
	{"wallet_topup_rate_buffer_pct", "int"},
	{"wallet_topup_rate_manual_override", "bool"},
	{"wallet_topup_rate_max_stale_hours", "int"},
	{"wallet_invite_rebate_percent", "int"},
	{"wallet_invite_rebate_cap", "int"},
	{"wallet_invite_rebate_mode", "str"},
	{"wallet_invite_rebate_tier_threshold", "int"},
	{"wallet_invite_rebate_tier_percent", "int"},
	{"traffic_balance_price_per_100gb", "int"},
	{"traffic_enforce_enabled", "bool"},
	{"traffic_exchange_packages", "str"},
	{"wallet_refund_to_balance", "bool"},
	{"wallet_auto_renew_enabled", "bool"},
	{"payment_gateway_url", "str"},
	{"payment_partner_id", "str"},
	{"payment_partner_key", "secret"},
	{"usdt_gateway_url", "str"},
	{"usdt_gateway_pid", "str"},
	{"usdt_gateway_key", "secret"},
	{"crypto_pay_options", "str"},
	{"payment_qqpay_enabled", "bool"},
	{"site_url", "str"},
	{"subscription_required", "bool"},
	{"subscription_gate_message", "str"},
	{"allow_download", "bool"},
	{"device_limit_per_user", "int"},
	{"device_limit_auto_evict", "bool"},
	{"login_log_retention_days", "int"},
	{"max_pending_orders_per_user", "int"},
	{"topup_order_expire_minutes", "int"},
	{"stream_accel_enabled", "bool"},
	{"stream_accel_domain", "str"},
	{"series_merge_interval_sec", "int"},
	{"series_merge_batch_limit", "int"},
}

var economyKeyType = func() map[string]string {
	m := map[string]string{}
	for _, k := range economyConfigKeys {
		m[k.Key] = k.Type
	}
	return m
}()

var seekSettingsKeys = map[string]bool{
	"media_seek_daily_limit":              true,
	"media_seek_daily_vote_limit":         true,
	"media_seek_auto_approve_enabled":     true,
	"media_seek_fulfill_interval_minutes": true,
	"paid_request_monthly":                true,
}

var economyMissingOn = map[string]string{
	"stream_accel_enabled":     "true",
	"wallet_enabled":           "true",
	"wallet_refund_to_balance": "true",
	"traffic_enforce_enabled":  "true",
}

func (s *Server) hAdminEconomySettingsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	settings := newPyObj()
	for _, k := range economyConfigKeys {
		var val *string
		var exists bool
		err := s.pool.QueryRow(ctx,
			`SELECT value FROM system_configs WHERE key = $1`, k.Key).Scan(&val)
		if err == nil {
			exists = true
		} else if err != pgx.ErrNoRows {
			writeInternalError(w, "admin_economy_settings_get_query_system_configs_failed")
			return
		}
		if !exists && seekSettingsKeys[k.Key] {
			continue
		}
		if k.Type == "secret" {
			if exists && val != nil && *val != "" {
				settings.Set(k.Key, "******")
			} else {
				settings.Set(k.Key, "")
			}
			continue
		}
		if exists {
			settings.Set(k.Key, strPtrOrNil(val))
		} else if def, ok := economyMissingOn[k.Key]; ok {
			settings.Set(k.Key, def)
		} else {
			settings.Set(k.Key, "")
		}
	}
	out := newPyObj()
	out.Set("settings", settings)
	writeJSON(w, http.StatusOK, out)
}

// pyStrOrEmpty 对齐 Python str(value or "")。
func pyStrOrEmpty(v any) string {
	if v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t // "" 本身即空；非空原样（str(x)==x）
	case bool:
		if t {
			return "True"
		}
		return ""
	case PyNum:
		if f, err := strconv.ParseFloat(t.Raw, 64); err == nil && f == 0 {
			return ""
		}
		return pyNumStr(t.Raw)
	}
	return ""
}

var ipv4Re = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)

// domainReMatch 等价 Python 正则
// ^(?!-)[A-Za-z0-9-]{1,63}(?<!-)(\.(?!-)[A-Za-z0-9-]{1,63}(?<!-))*\.[A-Za-z]{2,}$
// （RE2 无前瞻/后顾，手工逐标签校验：标签 1–63 字符、字母数字与
// 连字符、不以连字符起止；末标签全字母且 ≥2；至少两标签）。
func domainReMatch(domain string) bool {
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for i, lb := range labels {
		if len(lb) < 1 || len(lb) > 63 {
			return false
		}
		if lb[0] == '-' || lb[len(lb)-1] == '-' {
			return false
		}
		for _, c := range lb {
			isAlnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9')
			if i == len(labels)-1 {
				if !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') {
					return false
				}
			} else if !isAlnum && c != '-' {
				return false
			}
		}
	}
	return len(labels[len(labels)-1]) >= 2
}

// validateAccelDomain 对齐 stream_accel.validate_domain。
func validateAccelDomain(raw string) error {
	text := strings.TrimSpace(strings.ToLower(raw))
	if i := strings.Index(text, "://"); i >= 0 {
		text = text[i+3:]
	}
	if i := strings.Index(text, "/"); i >= 0 {
		text = text[:i]
	}
	if i := strings.Index(text, "?"); i >= 0 {
		text = text[:i]
	}
	if strings.HasPrefix(text, "[") {
		text = ""
	} else if i := strings.Index(text, ":"); i >= 0 {
		text = text[:i]
	}
	domain := strings.Trim(strings.TrimSpace(text), ".")
	if domain == "" {
		return fmt.Errorf("加速域名不能为空（例如 cdn.example.com）")
	}
	if utf8.RuneCountInString(domain) > 253 {
		return fmt.Errorf("加速域名过长")
	}
	if !domainReMatch(domain) {
		return fmt.Errorf("加速域名格式非法：%s（应为类似 cdn.example.com 的域名）", pyReprStr(raw))
	}
	if ipv4Re.MatchString(domain) {
		return fmt.Errorf("加速域名不能是 IP 地址，请填写域名")
	}
	if domain == "localhost" {
		return fmt.Errorf("加速域名不能是 localhost")
	}
	return nil
}

func (s *Server) hAdminEconomySettingsPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{dictField("settings", false)})
	if !ok {
		return
	}
	settings, _ := fields["settings"].(*PyObj)
	if settings == nil {
		settings = newPyObj()
	}
	ctx := r.Context()
	get := func(key string) (any, bool) {
		v, has := settings.Get(key)
		return v, has
	}
	// stream_accel 联动校验（落库前）。
	_, hasEnabled := get("stream_accel_enabled")
	_, hasDomain := get("stream_accel_domain")
	if hasEnabled || hasDomain {
		final := func(key string) string {
			if v, has := get(key); has {
				return pyStrOrEmpty(v)
			}
			var val *string
			err := s.pool.QueryRow(ctx,
				`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&val)
			if err == nil && val != nil {
				return *val
			}
			return ""
		}
		var enabled bool
		if hasEnabled {
			enabled = truthyStr(strings.ToLower(strings.TrimSpace(final("stream_accel_enabled"))))
		} else {
			enabled = truthyStr(strings.ToLower(strings.TrimSpace(
				s.ecfg(ctx, "stream_accel_enabled", "true"))))
		}
		if enabled {
			if err := validateAccelDomain(final("stream_accel_domain")); err != nil {
				writeDetail(w, http.StatusBadRequest, err.Error())
				return
			}
		}
	}
	// payment_partner_key 格式校验。
	if v, has := get("payment_partner_key"); has {
		isMask := false
		if sv, isStr := v.(string); isStr && (sv == "" || sv == "******") {
			isMask = true
		}
		if !isMask {
			pk := PyStr(v)
			bad := pk != strings.TrimSpace(pk) ||
				strings.IndexFunc(pk, func(c rune) bool {
					return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
				}) >= 0 ||
				utf8.RuneCountInString(pk) > 128
			if bad {
				writeDetail(w, http.StatusBadRequest, fmt.Sprintf(
					"支付商户密钥格式异常（当前 %d 字符），易支付商户密钥一般为 32 位左右，请到商户后台核对后重新粘贴，不要把整段无关文本粘进来。",
					utf8.RuneCountInString(pk)))
				return
			}
		}
	}
	// payment_gateway_url 格式校验。
	if v, has := get("payment_gateway_url"); has && pyTruthy(v) {
		gw := strings.TrimSpace(PyStr(v))
		if gw != "" && !strings.HasPrefix(gw, "http://") && !strings.HasPrefix(gw, "https://") {
			writeDetail(w, http.StatusBadRequest,
				"支付网关地址格式异常：请填写以 http:// 或 https:// 开头的完整 URL 地址。")
			return
		}
	}
	// usdt_gateway_key 格式校验（口径同 payment_partner_key）。
	if v, has := get("usdt_gateway_key"); has {
		isMask := false
		if sv, isStr := v.(string); isStr && (sv == "" || sv == "******") {
			isMask = true
		}
		if !isMask {
			pk := PyStr(v)
			bad := pk != strings.TrimSpace(pk) ||
				strings.IndexFunc(pk, func(c rune) bool {
					return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
				}) >= 0 ||
				utf8.RuneCountInString(pk) > 128
			if bad {
				writeDetail(w, http.StatusBadRequest, fmt.Sprintf(
					"USDT 商户密钥格式异常（当前 %d 字符），请到 USDT 网关后台核对后重新粘贴，不要把整段无关文本粘进来。",
					utf8.RuneCountInString(pk)))
				return
			}
		}
	}
	// usdt_gateway_url 格式校验（口径同 payment_gateway_url）。
	if v, has := get("usdt_gateway_url"); has && pyTruthy(v) {
		gw := strings.TrimSpace(PyStr(v))
		if gw != "" && !strings.HasPrefix(gw, "http://") && !strings.HasPrefix(gw, "https://") {
			writeDetail(w, http.StatusBadRequest,
				"USDT 网关地址格式异常：请填写以 http:// 或 https:// 开头的完整 URL 地址。")
			return
		}
	}
	// crypto_pay_options 格式校验：逗号分隔的「资产.网络」列表
	// （如 usdt.tron,ton.ton），词元非法直接打回，不许静默吞掉
	// 管理员的笔误；留空＝不启用数字货币。
	if v, has := get("crypto_pay_options"); has && pyTruthy(v) {
		for _, tok := range strings.Split(PyStr(v), ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			if !validCryptoTypeToken(tok) {
				writeDetail(w, http.StatusBadRequest, fmt.Sprintf(
					"数字货币收款配置格式异常：「%s」不是「资产.网络」形式（如 usdt.tron、ton.ton），请核对后重新填写。",
					tok))
				return
			}
		}
	}
	// 过滤 + 落库。
	values := []bizcfg.KeyValue{}
	isSecret := map[string]bool{}
	for _, key := range settings.Keys {
		typ, known := economyKeyType[key]
		if !known {
			continue
		}
		v, _ := get(key)
		if typ == "secret" && (!pyTruthy(v) || (func() bool { sv, ok := v.(string); return ok && sv == "******" })()) {
			continue
		}
		values = append(values, bizcfg.KeyValue{Key: key, Value: nativeCfgValue(v)})
		isSecret[key] = typ == "secret"
	}
	var saved []string
	if len(values) > 0 {
		var err error
		saved, err = s.saveConfigTx(ctx, "economy", values, nil)
		if err != nil {
			writeConfigErr(w, err)
			return
		}
	}
	changed := newPyObj()
	changedKeys := []any{}
	for _, key := range saved {
		if isSecret[key] {
			changed.Set(key, "（已更新）")
		} else {
			var raw any
			for _, kv := range values {
				if kv.Key == key {
					raw = kv.Value
				}
			}
			nv := normalizedOf("economy", key, raw)
			if nv == nil {
				changed.Set(key, "")
			} else {
				changed.Set(key, *nv)
			}
		}
		changedKeys = append(changedKeys, key)
	}
	s.adminAuditSys(ctx, r, admin.ID, "economy_update_settings", changed)
	out := newPyObj()
	out.Set("success", true)
	out.Set("changed", changedKeys)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 防盗链（hotlink-config） ----------

var hotlinkDescriptions = map[string]string{
	"hotlink_protection_enabled":    "防盗链总开关：关闭后播放端点跳过播放签名校验（兼容老客户端）",
	"play_sign_ttl_seconds":         "播放签名固定有效期（秒），范围 60~86400（旧口径：条目播放已改按时长发放，本键不再驱动条目播放签发，保留兼容）",
	"play_sign_ttl_buffer_seconds":  "播放签名按时长发放的缓冲（秒）：有效期 = 条目时长 + 本值，范围 0~86400",
	"play_sign_ttl_min_seconds":     "播放签名按时长发放的下限（秒）：有效期不低于本值，范围 60~86400",
	"play_sign_ttl_max_seconds":     "播放签名按时长发放的上限（秒）：有效期不高于本值，范围 60~86400",
	"play_sign_ttl_unknown_seconds": "条目时长未知时播放签名有效期（秒），范围 60~86400（仍受下限/上限钳制）",
	"play_allowed_referers":         "播放防盗链 Referer 白名单（逗号分隔域名），空=不检查",
}

// clampCfgInt 对齐 play_sign._clamp_ttl / items_dedup_cache._clamp_int。
func clampCfgInt(raw string, lo, hi, def int64) int64 {
	n, err := parsePyIntStrict(raw)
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

// switchByWords 对齐 truthy/falsy 集判定（缺失/非法回默认）。
func switchByWords(raw string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	if truthyStr(v) {
		return true
	}
	if falsyStr(v) {
		return false
	}
	return def
}

// normalizeHost 对齐 play_sign._normalize_host。
func normalizeHost(raw string) string {
	h := strings.ToLower(strings.TrimSpace(raw))
	if h == "" {
		return ""
	}
	if strings.Contains(h, "://") {
		u, err := url.Parse(h)
		if err != nil {
			return ""
		}
		h = u.Hostname()
	} else {
		if i := strings.Index(h, "/"); i >= 0 {
			h = h[:i]
		}
		if i := strings.Index(h, ":"); i >= 0 {
			h = h[:i]
		}
	}
	h = strings.TrimRight(strings.TrimSpace(h), ".")
	if h == "" || strings.ContainsAny(h, " \t\n\r\v\f") {
		return ""
	}
	return h
}

// allowedReferers 对齐 play_sign.get_allowed_referers（直查行）。
func (s *Server) allowedReferers(ctx context.Context) []string {
	var val *string
	err := s.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = 'play_allowed_referers'`).Scan(&val)
	if err != nil || val == nil || strings.TrimSpace(*val) == "" {
		return []string{}
	}
	hosts := []string{}
	seen := map[string]bool{}
	for _, part := range strings.Split(*val, ",") {
		h := normalizeHost(part)
		if h != "" && !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	return hosts
}

func (s *Server) hotlinkPayload(ctx context.Context) *PyObj {
	enabled := switchByWords(s.ecfg(ctx, "hotlink_protection_enabled", ""), true)
	ttl := clampCfgInt(s.ecfg(ctx, "play_sign_ttl_seconds", ""), 60, 86400, 900)
	refs := []any{}
	for _, h := range s.allowedReferers(ctx) {
		refs = append(refs, h)
	}
	defaults := newPyObj()
	defaults.Set("enabled", true)
	defaults.Set("play_sign_ttl", int64(900))
	o := newPyObj()
	o.Set("enabled", enabled)
	o.Set("play_sign_ttl", ttl)
	o.Set("allowed_referers", refs)
	o.Set("defaults", defaults)
	return o
}

func (s *Server) hAdminHotlinkGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, s.hotlinkPayload(r.Context()))
}

func (s *Server) hAdminHotlinkPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		intField("play_sign_ttl", 900, true),
		optStrField("allowed_referers", -1),
	})
	if !ok {
		return
	}
	ttl := intFieldVal(fields, "play_sign_ttl", 900)
	refsRaw, hasRefs := fields["allowed_referers"]
	ctx := r.Context()
	// 写前状态 payload（对齐 Python autoflush=False 下的读回旧值）。
	prePayload := s.hotlinkPayload(ctx)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "admin_hotlink_put_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	if hasRefs && refsRaw != nil {
		rawStr, _ := refsRaw.(string)
		hosts := []string{}
		seen := map[string]bool{}
		for _, part := range strings.Split(rawStr, ",") {
			h := normalizeHost(part)
			if h != "" && !seen[h] {
				seen[h] = true
				hosts = append(hosts, h)
			}
		}
		if _, err := s.cfg.SaveConfig(ctx, tx, "hotlink",
			[]bizcfg.KeyValue{{Key: "play_allowed_referers", Value: strings.Join(hosts, ",")}},
			hotlinkDescriptions); err != nil {
			writeConfigErr(w, err)
			return
		}
	}
	if _, err := s.cfg.SaveConfig(ctx, tx, "hotlink",
		[]bizcfg.KeyValue{{Key: "play_sign_ttl_seconds", Value: ttl}},
		hotlinkDescriptions); err != nil {
		writeConfigErr(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "admin_hotlink_put_tx_commit_failed")
		return
	}
	details := newPyObj()
	details.Set("play_sign_ttl", ttl)
	if hasRefs && refsRaw != nil {
		details.Set("allowed_referers", refsRaw)
	}
	s.adminAuditSys(ctx, r, admin.ID, "hotlink_update_config", details)
	writeJSON(w, http.StatusOK, prePayload)
}

// ---------- 列表去重缓存（items-dedup-cache-config） ----------

func (s *Server) itemsCachePayload(ctx context.Context) *PyObj {
	enabled := switchByWords(s.ecfg(ctx, "items_dedup_cache_enabled", ""), true)
	ttl := clampCfgInt(s.ecfg(ctx, "items_dedup_cache_ttl_seconds", ""), 10, 3600, 60)
	maxEntries := clampCfgInt(s.ecfg(ctx, "items_dedup_cache_max_entries", ""), 100, 20000, 2000)
	defaults := newPyObj()
	defaults.Set("enabled", true)
	defaults.Set("ttl_seconds", int64(60))
	defaults.Set("max_entries", int64(2000))
	o := newPyObj()
	o.Set("enabled", enabled)
	o.Set("ttl_seconds", ttl)
	o.Set("max_entries", maxEntries)
	o.Set("defaults", defaults)
	return o
}

func (s *Server) hAdminItemsCacheGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, s.itemsCachePayload(r.Context()))
}

func (s *Server) hAdminItemsCachePut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		boolField("enabled", true),
		intField("ttl_seconds", 60, true),
		intField("max_entries", 2000, true),
	})
	if !ok {
		return
	}
	enabled := boolFieldVal(fields, "enabled", true)
	ttl := intFieldVal(fields, "ttl_seconds", 60)
	maxEntries := intFieldVal(fields, "max_entries", 2000)
	if ttl < 10 || ttl > 3600 {
		writeDetail(w, http.StatusBadRequest, "缓存有效期需在 10~3600 秒之间")
		return
	}
	if maxEntries < 100 || maxEntries > 20000 {
		writeDetail(w, http.StatusBadRequest, "缓存条目上限需在 100~20000 之间")
		return
	}
	ctx := r.Context()
	// Python write_config 在 autoflush=False 的会话里落库后读回
	// config_payload，未提交前读到的仍是旧值（且会把旧值回填
	// store 60s 缓存）；响应体按写前状态返回，DB 终态由提交决定。
	prePayload := s.itemsCachePayload(ctx)
	if _, err := s.saveConfigTx(ctx, "items_cache", []bizcfg.KeyValue{
		{Key: "items_dedup_cache_ttl_seconds", Value: ttl},
		{Key: "items_dedup_cache_max_entries", Value: maxEntries},
	}, nil); err != nil {
		writeConfigErr(w, err)
		return
	}
	details := newPyObj()
	details.Set("enabled", enabled)
	details.Set("ttl_seconds", ttl)
	details.Set("max_entries", maxEntries)
	s.adminAuditSys(ctx, r, admin.ID, "items_dedup_cache_update_config", details)
	writeJSON(w, http.StatusOK, prePayload)
}

// ---------- 转存（transfer-config） ----------

// sysConfigBool 对齐 transfer_variant._system_config_bool。
func (s *Server) sysConfigBool(ctx context.Context, key string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(s.ecfg(ctx, key, "")))
	if falsyStr(raw) {
		return false
	}
	if truthyStr(raw) {
		return true
	}
	return def
}

// sysConfigInt 对齐 transfer_variant._system_config_int（>0 才认）。
func (s *Server) sysConfigInt(ctx context.Context, key string) (int64, bool) {
	n, err := parsePyIntStrict(s.ecfg(ctx, key, ""))
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func workerConcurrency() int64 {
	return clampInt64(envx.Int64Min(os.Getenv("TRANSFER_WORKER_CONCURRENCY"), 4, 1), 1, 16)
}

func workerPerUserMax() int64 {
	return envx.Int64Min(os.Getenv("TRANSFER_WORKER_PER_USER_MAX"), 2, 1)
}

type pausedRule struct {
	Provider  string
	ErrorKind string
}

// coercePaused 对齐 transfer_variant.coerce_paused_categories。
// strict 时非法返回错误文案。
func coercePaused(raw string, strict bool) ([]pausedRule, string) {
	fail := func(msg string) ([]pausedRule, string) {
		if strict {
			return nil, msg
		}
		return []pausedRule{}, ""
	}
	if strings.TrimSpace(raw) == "" {
		return []pausedRule{}, ""
	}
	v, jerr := ParsePyJSON([]byte(raw))
	if jerr != nil {
		return fail("transfer_paused_categories 必须是合法的 JSON 数组")
	}
	arr, ok := v.([]any)
	if !ok {
		return fail("transfer_paused_categories 必须是规则数组")
	}
	rules := []pausedRule{}
	seen := map[string]bool{}
	for _, item := range arr {
		provider, kind := "", ""
		if obj, isObj := item.(*PyObj); isObj {
			if pv, has := obj.Get("provider"); has && pv != nil {
				provider = strings.TrimSpace(PyStr(pv))
			}
			if kv, has := obj.Get("error_kind"); has && kv != nil {
				kind = strings.TrimSpace(PyStr(kv))
			}
		}
		valid := (provider == "drive" || provider == "pan115" || provider == "quark") &&
			kind != "" && utf8.RuneCountInString(kind) <= 64
		if !valid {
			if strict {
				return nil, "transfer_paused_categories 每条规则必须含合法的 provider（drive/pan115/quark）与 error_kind（'*' 表示该 provider 全部类别）"
			}
			continue
		}
		key := provider + "\x00" + kind
		if seen[key] {
			continue
		}
		seen[key] = true
		rules = append(rules, pausedRule{provider, kind})
	}
	if len(rules) > 50 {
		if strict {
			return nil, "transfer_paused_categories 最多 50 条"
		}
		rules = rules[:50]
	}
	return rules, ""
}

// pyJSONDumpSpaces 对齐 json.dumps(ensure_ascii=False)（", "/": " 分隔）。
func pyJSONDumpSpaces(v any) string {
	var b strings.Builder
	writePyJSONDump(&b, v)
	return b.String()
}

func writePyJSONDump(b *strings.Builder, v any) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		b.WriteString(pyJSONString(t))
	case PyNum:
		b.WriteString(pyNumStr(t.Raw))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case []any:
		b.WriteString("[")
		for i, e := range t {
			if i > 0 {
				b.WriteString(", ")
			}
			writePyJSONDump(b, e)
		}
		b.WriteString("]")
	case *PyObj:
		b.WriteString("{")
		for i, k := range t.Keys {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(pyJSONString(k))
			b.WriteString(": ")
			writePyJSONDump(b, t.Vals[k])
		}
		b.WriteString("}")
	default:
		b.WriteString("null")
	}
}

// pyJSONString 对齐 json.dumps 的字符串转义（ensure_ascii=False）。
func pyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if c < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, c)
			} else {
				b.WriteRune(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func (s *Server) transferPayload(ctx context.Context) *PyObj {
	intOr := func(key string, lo, hi, def int64) int64 {
		if n, ok := s.sysConfigInt(ctx, key); ok {
			return clampInt64(n, lo, hi)
		}
		return def
	}
	fastLane := int64(8)
	if n, ok := s.sysConfigInt(ctx, "transfer_fast_lane_concurrency"); ok {
		fastLane = clampInt64(n, 1, 32)
	} else if strings.TrimSpace(os.Getenv("TRANSFER_WORKER_CONCURRENCY")) != "" {
		fastLane = workerConcurrency()
	}
	perOwner := clampInt64(workerPerUserMax(), 1, 16)
	if n, ok := s.sysConfigInt(ctx, "transfer_per_owner_inflight"); ok {
		perOwner = clampInt64(n, 1, 16)
	}
	rules, _ := coercePaused(s.ecfg(ctx, "transfer_paused_categories", ""), false)
	ruleVals := []any{}
	for _, rl := range rules {
		o := newPyObj()
		o.Set("provider", rl.Provider)
		o.Set("error_kind", rl.ErrorKind)
		ruleVals = append(ruleVals, o)
	}
	o := newPyObj()
	o.Set("cross_provider_transfer_enabled", s.sysConfigBool(ctx, "cross_provider_transfer_enabled", true))
	o.Set("transfer_cross_lane_concurrency", intOr("transfer_cross_lane_concurrency", 1, 8, 2))
	o.Set("transfer_series_preheat_enabled", s.sysConfigBool(ctx, "transfer_series_preheat_enabled", true))
	o.Set("transfer_series_preheat_daily_max", intOr("transfer_series_preheat_daily_max", 1, 16, 2))
	o.Set("transfer_series_preheat_next_count", intOr("transfer_series_preheat_next_count", 1, 10, 3))
	o.Set("transfer_cross_aging_sec", intOr("transfer_cross_aging_sec", 60, 86400, 1800))
	o.Set("transfer_fast_lane_concurrency", fastLane)
	o.Set("transfer_per_owner_inflight", perOwner)
	o.Set("transfer_manifest_accounting_enabled", s.sysConfigBool(ctx, "transfer_manifest_accounting_enabled", true))
	o.Set("transfer_manifest_takeover_enabled", s.sysConfigBool(ctx, "transfer_manifest_takeover_enabled", true))
	o.Set("transfer_rebind_waiver_window_days", intOr("transfer_rebind_waiver_window_days", 1, 365, 7))
	o.Set("transfer_rebind_waiver_max_uses", intOr("transfer_rebind_waiver_max_uses", 1, 20, 1))
	o.Set("transfer_paused_categories", pyJSONDumpSpaces(ruleVals))
	return o
}

func (s *Server) hAdminTransferGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, s.transferPayload(r.Context()))
}

func (s *Server) hAdminTransferPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		boolField("cross_provider_transfer_enabled", true),
		intField("transfer_cross_lane_concurrency", 2, true),
		boolField("transfer_series_preheat_enabled", true),
		intField("transfer_series_preheat_daily_max", 2, true),
		intField("transfer_series_preheat_next_count", 3, true),
		intField("transfer_cross_aging_sec", 1800, true),
		intField("transfer_fast_lane_concurrency", 8, true),
		intField("transfer_per_owner_inflight", 2, true),
		intField("transfer_rebind_waiver_window_days", 7, true),
		intField("transfer_rebind_waiver_max_uses", 1, true),
		boolField("transfer_manifest_accounting_enabled", true),
		boolField("transfer_manifest_takeover_enabled", true),
		defStrField("transfer_paused_categories", "[]", -1, -1),
	})
	if !ok {
		return
	}
	bv := func(k string, def bool) bool { return boolFieldVal(fields, k, def) }
	iv := func(k string, def int64) int64 { return intFieldVal(fields, k, def) }
	pausedRaw := strFieldVal(fields, "transfer_paused_categories")
	rules, errMsg := coercePaused(pausedRaw, true)
	if errMsg != "" {
		writeDetail(w, http.StatusBadRequest, errMsg)
		return
	}
	ruleVals := []any{}
	for _, rl := range rules {
		o := newPyObj()
		o.Set("provider", rl.Provider)
		o.Set("error_kind", rl.ErrorKind)
		ruleVals = append(ruleVals, o)
	}
	boolStr := func(b bool) string {
		if b {
			return "true"
		}
		return "false"
	}
	values := []bizcfg.KeyValue{
		{Key: "cross_provider_transfer_enabled", Value: boolStr(bv("cross_provider_transfer_enabled", true))},
		{Key: "transfer_manifest_accounting_enabled", Value: boolStr(bv("transfer_manifest_accounting_enabled", true))},
		{Key: "transfer_manifest_takeover_enabled", Value: boolStr(bv("transfer_manifest_takeover_enabled", true))},
		{Key: "transfer_cross_lane_concurrency", Value: strconv.FormatInt(iv("transfer_cross_lane_concurrency", 2), 10)},
		{Key: "transfer_series_preheat_enabled", Value: boolStr(bv("transfer_series_preheat_enabled", true))},
		{Key: "transfer_series_preheat_daily_max", Value: strconv.FormatInt(iv("transfer_series_preheat_daily_max", 2), 10)},
		{Key: "transfer_series_preheat_next_count", Value: strconv.FormatInt(iv("transfer_series_preheat_next_count", 3), 10)},
		{Key: "transfer_cross_aging_sec", Value: strconv.FormatInt(iv("transfer_cross_aging_sec", 1800), 10)},
		{Key: "transfer_fast_lane_concurrency", Value: strconv.FormatInt(iv("transfer_fast_lane_concurrency", 8), 10)},
		{Key: "transfer_per_owner_inflight", Value: strconv.FormatInt(iv("transfer_per_owner_inflight", 2), 10)},
		{Key: "transfer_rebind_waiver_window_days", Value: strconv.FormatInt(iv("transfer_rebind_waiver_window_days", 7), 10)},
		{Key: "transfer_rebind_waiver_max_uses", Value: strconv.FormatInt(iv("transfer_rebind_waiver_max_uses", 1), 10)},
		{Key: "transfer_paused_categories", Value: pyJSONDumpSpaces(ruleVals)},
	}
	ctx := r.Context()
	prePayload := s.transferPayload(ctx)
	if _, err := s.saveConfigTx(ctx, "transfer", values, nil); err != nil {
		writeConfigErr(w, err)
		return
	}
	details := newPyObj()
	details.Set("cross_provider_transfer_enabled", bv("cross_provider_transfer_enabled", true))
	details.Set("transfer_cross_lane_concurrency", iv("transfer_cross_lane_concurrency", 2))
	details.Set("transfer_series_preheat_enabled", bv("transfer_series_preheat_enabled", true))
	details.Set("transfer_series_preheat_daily_max", iv("transfer_series_preheat_daily_max", 2))
	details.Set("transfer_series_preheat_next_count", iv("transfer_series_preheat_next_count", 3))
	details.Set("transfer_cross_aging_sec", iv("transfer_cross_aging_sec", 1800))
	details.Set("transfer_fast_lane_concurrency", iv("transfer_fast_lane_concurrency", 8))
	details.Set("transfer_per_owner_inflight", iv("transfer_per_owner_inflight", 2))
	details.Set("transfer_rebind_waiver_window_days", iv("transfer_rebind_waiver_window_days", 7))
	details.Set("transfer_rebind_waiver_max_uses", iv("transfer_rebind_waiver_max_uses", 1))
	details.Set("transfer_paused_categories", pausedRaw)
	s.adminAuditSys(ctx, r, admin.ID, "transfer_update_config", details)
	writeJSON(w, http.StatusOK, prePayload)
}

// ---------- 挂载直读（mount-serving-config） ----------

var mountServingDescriptions = map[string]string{
	"mount_serving_enabled":         "挂载直读出流总开关（默认开；白名单为空时无行为变化）",
	"mount_serving_mount_ids":       "挂载直读白名单：逗号分隔的 storage_mounts id，默认空",
	"mount_serving_local_roots":     "挂载直读本地根映射：id=/绝对路径，逗号分隔，默认空",
	"mount_serving_probe_budget_ms": "PlaybackInfo 挂载直读探测预算（毫秒，默认 2000，范围 100~10000）",
}

// parseMountIDs 对齐 mount_serving.parse_mount_ids。
func parseMountIDs(raw string, strict bool) ([]int64, string) {
	out := []int64{}
	for _, part := range strings.Split(raw, ",") {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		n, err := parsePyIntStrict(token)
		if err != nil || n <= 0 {
			if strict {
				return nil, fmt.Sprintf("挂载直读白名单必须是逗号分隔的正整数 id：%s", pyReprStr(token))
			}
			continue
		}
		found := false
		for _, x := range out {
			if x == n {
				found = true
			}
		}
		if !found {
			out = append(out, n)
		}
	}
	return out, ""
}

// parseLocalRoots 对齐 mount_serving.parse_local_roots。
func parseLocalRoots(raw string, strict bool) (map[int64]string, []int64, string) {
	out := map[int64]string{}
	var order []int64
	for _, part := range strings.Split(raw, ",") {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		key, value, found := strings.Cut(token, "=")
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		id, err := parsePyIntStrict(key)
		bad := err != nil || id <= 0 || !found || !strings.HasPrefix(value, "/")
		if bad {
			if strict {
				return nil, nil, fmt.Sprintf("挂载直读本地根映射格式须为 id=/绝对路径：%s", pyReprStr(token))
			}
			continue
		}
		if _, dup := out[id]; dup && strict {
			return nil, nil, fmt.Sprintf("挂载直读本地根映射 id 重复：%d", id)
		}
		if _, dup := out[id]; !dup {
			order = append(order, id)
		}
		out[id] = value
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	return out, order, ""
}

func joinLocalRoots(roots map[int64]string, order []int64) string {
	parts := []string{}
	for _, id := range order {
		parts = append(parts, strconv.FormatInt(id, 10)+"="+roots[id])
	}
	return strings.Join(parts, ",")
}

func (s *Server) mountServingPayload(ctx context.Context) *PyObj {
	rawEnabled := strings.ToLower(strings.TrimSpace(s.ecfg(ctx, "mount_serving_enabled", "")))
	enabled := true
	if rawEnabled != "" && falsyStr(rawEnabled) {
		enabled = false
	}
	ids, _ := parseMountIDs(s.ecfg(ctx, "mount_serving_mount_ids", ""), false)
	idVals := []any{}
	for _, id := range ids {
		idVals = append(idVals, id)
	}
	roots, order, _ := parseLocalRoots(s.ecfg(ctx, "mount_serving_local_roots", ""), false)
	probe := clampCfgInt(s.ecfg(ctx, "mount_serving_probe_budget_ms", ""), 100, 10000, 2000)
	defaults := newPyObj()
	defaults.Set("enabled", true)
	defaults.Set("mount_ids", []any{})
	defaults.Set("local_roots", "")
	defaults.Set("probe_budget_ms", int64(2000))
	o := newPyObj()
	o.Set("enabled", enabled)
	o.Set("mount_ids", idVals)
	o.Set("local_roots", joinLocalRoots(roots, order))
	o.Set("probe_budget_ms", probe)
	o.Set("defaults", defaults)
	return o
}

func (s *Server) hAdminMountServingGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, s.mountServingPayload(r.Context()))
}

// pyIntCoerce 对齐 Python int(value)（JSON 值域）；失败回 ok=false。
func pyIntCoerce(v any) (int64, bool) {
	switch t := v.(type) {
	case PyNum:
		if n, err := parsePyIntStrict(t.Raw); err == nil {
			return n, true
		}
		f, err := strconv.ParseFloat(t.Raw, 64)
		if err != nil {
			return 0, false
		}
		return int64(f), true
	case string:
		n, err := parsePyIntStrict(t)
		if err != nil {
			return 0, false
		}
		return n, true
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// pyRepr 对齐 Python repr（错误文案里的值形态）。
func pyRepr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return pyReprStr(t)
	case bool:
		if t {
			return "True"
		}
		return "False"
	case PyNum:
		return pyNumStr(t.Raw)
	case []any:
		parts := []string{}
		for _, e := range t {
			parts = append(parts, pyRepr(e))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case *PyObj:
		parts := []string{}
		for _, k := range t.Keys {
			parts = append(parts, pyReprStr(k)+": "+pyRepr(t.Vals[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return "None"
}

func (s *Server) hAdminMountServingPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		boolField("enabled", true),
		defStrField("local_roots", "", 0, -1),
	})
	if !ok {
		return
	}
	enabled := boolFieldVal(fields, "enabled", true)
	localRoots := strFieldVal(fields, "local_roots")
	// mount_ids：pydantic list 类型，非数组 422。
	var mountIDsRaw []any
	if v, has := body.Get("mount_ids"); has && v != nil {
		arr, isArr := v.([]any)
		if !isArr {
			writeFieldErrors(w, []fieldError{{
				typ: "list_type", loc: []any{"body", "mount_ids"},
				msg: "Input should be a valid list", input: v,
			}})
			return
		}
		mountIDsRaw = arr
	}
	ids := []int64{}
	for _, item := range mountIDsRaw {
		n, okc := pyIntCoerce(item)
		if !okc || n <= 0 {
			writeDetail(w, http.StatusBadRequest,
				fmt.Sprintf("挂载直读白名单必须是正整数 id：%s", pyRepr(item)))
			return
		}
		found := false
		for _, x := range ids {
			if x == n {
				found = true
			}
		}
		if !found {
			ids = append(ids, n)
		}
	}
	roots, order, errMsg := parseLocalRoots(localRoots, true)
	if errMsg != "" {
		writeDetail(w, http.StatusBadRequest, errMsg)
		return
	}
	idStrs := []string{}
	for _, id := range ids {
		idStrs = append(idStrs, strconv.FormatInt(id, 10))
	}
	boolStr := "false"
	if enabled {
		boolStr = "true"
	}
	ctx := r.Context()
	prePayload := s.mountServingPayload(ctx)
	if _, err := s.saveConfigTx(ctx, "mount_serving", []bizcfg.KeyValue{
		{Key: "mount_serving_enabled", Value: boolStr},
		{Key: "mount_serving_mount_ids", Value: strings.Join(idStrs, ",")},
		{Key: "mount_serving_local_roots", Value: joinLocalRoots(roots, order)},
	}, mountServingDescriptions); err != nil {
		writeConfigErr(w, err)
		return
	}
	details := newPyObj()
	details.Set("enabled", enabled)
	idVals := []any{}
	for _, item := range mountIDsRaw {
		idVals = append(idVals, item)
	}
	details.Set("mount_ids", idVals)
	details.Set("local_roots", localRoots)
	s.adminAuditSys(ctx, r, admin.ID, "mount_serving_update_config", details)
	writeJSON(w, http.StatusOK, prePayload)
}

// ---------- 交付编排（delivery-plan-config） ----------

var deliveryPlanDescriptions = map[string]string{
	"delivery_plan_enabled":    "播放交付编排器总开关（默认开；关=不预计算计划、点播热路径不读计划）",
	"delivery_plan_ttl_sec":    "交付计划有效期（秒，30–3600，默认 600）：过期计划热路径当不存在",
	"playback_prewarm_enabled": "起播预热开关（默认开；详情打开时异步预解析/轻探测/签名预备，不拉视频字节；关=详情不预热）",
}

func (s *Server) deliveryPlanPayload(ctx context.Context) *PyObj {
	rawEnabled := strings.ToLower(strings.TrimSpace(s.ecfg(ctx, "delivery_plan_enabled", "")))
	enabled := true
	if rawEnabled != "" && falsyStr(rawEnabled) {
		enabled = false
	}
	rawPrewarm := strings.ToLower(strings.TrimSpace(s.ecfg(ctx, "playback_prewarm_enabled", "")))
	prewarmEnabled := true
	if rawPrewarm != "" && falsyStr(rawPrewarm) {
		prewarmEnabled = false
	}
	ttl := clampCfgInt(s.ecfg(ctx, "delivery_plan_ttl_sec", ""), 30, 3600, 600)
	defaults := newPyObj()
	defaults.Set("enabled", true)
	defaults.Set("ttl_sec", int64(600))
	defaults.Set("prewarm_enabled", true)
	o := newPyObj()
	o.Set("enabled", enabled)
	o.Set("ttl_sec", ttl)
	o.Set("prewarm_enabled", prewarmEnabled)
	o.Set("defaults", defaults)
	return o
}

func (s *Server) hAdminDeliveryPlanGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, s.deliveryPlanPayload(r.Context()))
}

func (s *Server) hAdminDeliveryPlanPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		boolField("enabled", true),
		intField("ttl_sec", 120, true),
		boolField("prewarm_enabled", true),
	})
	if !ok {
		return
	}
	enabled := boolFieldVal(fields, "enabled", true)
	ttl := intFieldVal(fields, "ttl_sec", 120)
	ctx := r.Context()
	// prewarm_enabled 缺省时保留现值：旧版管理前端保存交付编排
	// 不许顺手把起播预热开关重置回默认开。
	prewarmEnabled := true
	if _, has := body.Get("prewarm_enabled"); has {
		prewarmEnabled = boolFieldVal(fields, "prewarm_enabled", true)
	} else if raw := strings.ToLower(strings.TrimSpace(
		s.ecfg(ctx, "playback_prewarm_enabled", ""))); raw != "" && falsyStr(raw) {
		prewarmEnabled = false
	}
	boolStr := "false"
	if enabled {
		boolStr = "true"
	}
	prewarmStr := "false"
	if prewarmEnabled {
		prewarmStr = "true"
	}
	if _, err := s.saveConfigTx(ctx, "delivery_plan", []bizcfg.KeyValue{
		{Key: "delivery_plan_enabled", Value: boolStr},
		{Key: "delivery_plan_ttl_sec", Value: strconv.FormatInt(ttl, 10)},
		{Key: "playback_prewarm_enabled", Value: prewarmStr},
	}, deliveryPlanDescriptions); err != nil {
		writeConfigErr(w, err)
		return
	}
	details := newPyObj()
	details.Set("enabled", enabled)
	details.Set("ttl_sec", ttl)
	details.Set("prewarm_enabled", prewarmEnabled)
	s.adminAuditSys(ctx, r, admin.ID, "delivery_plan_update_config", details)
	writeJSON(w, http.StatusOK, s.deliveryPlanPayload(ctx))
}

// ---------- Drive API 限速（drive-api-config） ----------

func (s *Server) driveAPIPayload(ctx context.Context) *PyObj {
	qps := 8.0
	raw := strings.TrimSpace(s.ecfg(ctx, "drive_api_qps", ""))
	if raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(f) {
			qps = f
		}
	}
	if qps < 1 {
		qps = 1
	}
	if qps > 20 {
		qps = 20
	}
	defaults := newPyObj()
	defaults.Set("qps", 8.0)
	o := newPyObj()
	o.Set("qps", qps)
	o.Set("defaults", defaults)
	return o
}

func (s *Server) hAdminDriveAPIGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, s.driveAPIPayload(r.Context()))
}

func (s *Server) hAdminDriveAPIPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	qps := 8.0
	if v, has := body.Get("qps"); has && v != nil {
		switch t := v.(type) {
		case PyNum:
			f, err := strconv.ParseFloat(t.Raw, 64)
			if err != nil {
				writeFieldErrors(w, []fieldError{{
					typ: "float_parsing", loc: []any{"body", "qps"},
					msg: "Input should be a valid number, unable to parse string as a number", input: v,
				}})
				return
			}
			qps = f
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
			if err != nil {
				writeFieldErrors(w, []fieldError{{
					typ: "float_parsing", loc: []any{"body", "qps"},
					msg: "Input should be a valid number, unable to parse string as a number", input: v,
				}})
				return
			}
			qps = f
		default:
			writeFieldErrors(w, []fieldError{{
				typ: "float_type", loc: []any{"body", "qps"},
				msg: "Input should be a valid number", input: v,
			}})
			return
		}
	}
	ctx := r.Context()
	prePayload := s.driveAPIPayload(ctx)
	if _, err := s.saveConfigTx(ctx, "drive_api", []bizcfg.KeyValue{
		{Key: "drive_api_qps", Value: qps},
	}, nil); err != nil {
		writeConfigErr(w, err)
		return
	}
	details := newPyObj()
	details.Set("qps", qps)
	s.adminAuditSys(ctx, r, admin.ID, "drive_api_update_config", details)
	writeJSON(w, http.StatusOK, prePayload)
}

// ---------- 经济统计 / 用户详情 / 趋势 / 订阅总览 ----------

func (s *Server) hAdminEconomyStats(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	var pending, todayPaid, invitations int64
	var revenue *string
	now := shanghaiNowNaive()
	todayStartUTC := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Add(-8 * time.Hour)
	err := s.pool.QueryRow(ctx, `
		SELECT
		  (SELECT count(*) FROM subscription_orders WHERE status = 'pending'),
		  (SELECT coalesce(sum(amount), 0)::text FROM subscription_orders WHERE status = 'paid'),
		  (SELECT count(*) FROM subscription_orders
		    WHERE status = 'paid' AND paid_at >= $1 AND paid_at < $2),
		  (SELECT count(*) FROM invitation_records)`,
		todayStartUTC, todayStartUTC.AddDate(0, 0, 1)).Scan(&pending, &revenue, &todayPaid, &invitations)
	if err != nil {
		writeInternalError(w, "admin_economy_stats_count_subscription_orders_failed")
		return
	}
	rev := 0.0
	if revenue != nil {
		rev = pyRoundN(decFloat(*revenue), 2)
	}
	orders := newPyObj()
	orders.Set("pending", pending)
	orders.Set("revenue", rev)
	orders.Set("today_paid_count", todayPaid)
	out := newPyObj()
	out.Set("orders", orders)
	out.Set("invitations", invitations)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminUserDetail(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := parseIntParam(w, params["user_id"], []any{"path", "user_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	var username string
	var email *string
	// is_active/is_staff 可空（审计 R6）：指针中转扫，NULL 按
	// Python falsy 落 false——曾扫进普通 bool，NULL 行用户
	// 详情整面 500。
	var isActivePtr, isStaffPtr *bool
	var lastLogin, created *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT username, email, is_active, is_staff, last_login_at, created_at
		 FROM web_users WHERE id = $1`, userID).
		Scan(&username, &email, &isActivePtr, &isStaffPtr, &lastLogin, &created)
	isActive := isActivePtr != nil && *isActivePtr
	isStaff := isStaffPtr != nil && *isStaffPtr
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	if err != nil {
		writeInternalError(w, "admin_user_detail_query_user_failed")
		return
	}
	now := shanghaiNowNaive()
	// 订阅（end_date desc 取 10）。
	type subT struct {
		id, planID int64
		start, end *time.Time
		status     string
	}
	var subs []subT
	rows, err := s.pool.Query(ctx,
		`SELECT id, plan_id, start_date, end_date, status FROM user_subscriptions
		 WHERE user_id = $1 ORDER BY end_date DESC LIMIT 10`, userID)
	if err != nil {
		writeInternalError(w, "admin_user_detail_query_user_subscriptions_failed")
		return
	}
	for rows.Next() {
		var st subT
		var status *string
		if err := rows.Scan(&st.id, &st.planID, &st.start, &st.end, &status); err != nil {
			rows.Close()
			writeInternalError(w, "admin_user_detail_scan_user_subscriptions_failed")
			return
		}
		if status != nil {
			st.status = *status
		}
		subs = append(subs, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeInternalError(w, "admin_user_detail_rows_err_user_subscriptions_failed")
		return
	}
	// 订单（created_at desc 取 10）。
	type ordT struct {
		orderID  string
		itemName *string
		planID   *int64
		amount   string
		status   string
		created  *time.Time
	}
	var ords []ordT
	orows, err := s.pool.Query(ctx,
		`SELECT order_id, item_name, plan_id, amount::text, status, created_at
		 FROM subscription_orders WHERE user_id = $1
		 ORDER BY created_at DESC LIMIT 10`, userID)
	if err != nil {
		writeInternalError(w, "admin_user_detail_query_subscription_orders_failed")
		return
	}
	for orows.Next() {
		var o ordT
		var status *string
		if err := orows.Scan(&o.orderID, &o.itemName, &o.planID, &o.amount, &status, &o.created); err != nil {
			orows.Close()
			writeInternalError(w, "admin_user_detail_scan_subscription_orders_failed")
			return
		}
		if status != nil {
			o.status = *status
		}
		ords = append(ords, o)
	}
	orows.Close()
	if err := orows.Err(); err != nil {
		writeInternalError(w, "admin_user_detail_rows_err_subscription_orders_failed")
		return
	}
	planIDs := []int64{}
	for _, st := range subs {
		planIDs = append(planIDs, st.planID)
	}
	for _, o := range ords {
		if o.planID != nil {
			planIDs = append(planIDs, *o.planID)
		}
	}
	planNames := map[int64]string{}
	if len(planIDs) > 0 {
		prows, err := s.pool.Query(ctx,
			`SELECT id, name FROM subscription_plans WHERE id = ANY($1)`, planIDs)
		if err != nil {
			writeInternalError(w, "admin_user_detail_query_subscription_plans_failed")
			return
		}
		for prows.Next() {
			var id int64
			var name *string
			if err := prows.Scan(&id, &name); err != nil {
				prows.Close()
				writeInternalError(w, "admin_user_detail_scan_subscription_plans_failed")
				return
			}
			if name != nil {
				planNames[id] = *name
			}
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			writeInternalError(w, "admin_user_detail_rows_err_subscription_plans_failed")
			return
		}
	}
	planName := func(id *int64) string {
		if id != nil {
			if n, ok := planNames[*id]; ok {
				return n
			}
			return fmt.Sprintf("套餐 #%d", *id)
		}
		return "套餐 #None"
	}
	subRow := func(st subT) *PyObj {
		o := newPyObj()
		o.Set("id", st.id)
		pid := st.planID
		o.Set("plan_name", planName(&pid))
		o.Set("start_date", pyISOPtr(st.start))
		o.Set("end_date", pyISOPtr(st.end))
		var dl int64
		if st.end != nil {
			dl = daysLeftFloor(*st.end, now)
		}
		o.Set("days_left", dl)
		o.Set("status", st.status)
		return o
	}
	var activeRow *PyObj
	history := []any{}
	for _, st := range subs {
		row := subRow(st)
		history = append(history, row)
		if activeRow == nil && st.status == "active" && st.end != nil && st.end.After(now) {
			activeRow = row
		}
	}
	var paidTotal *string
	if err := s.pool.QueryRow(ctx,
		`SELECT coalesce(sum(amount), 0)::text FROM subscription_orders
		 WHERE user_id = $1 AND status = 'paid'`, userID).Scan(&paidTotal); err != nil {
		s.log.Warn("admin user paid total read failed", "user_id", userID, "error", err)
	}
	paidFloat := 0.0
	if paidTotal != nil {
		paidFloat = pyRoundN(decFloat(*paidTotal), 2)
	}
	orderItems := []any{}
	for _, o := range ords {
		item := newPyObj()
		item.Set("order_id", o.orderID)
		name := ""
		if o.itemName != nil && *o.itemName != "" {
			name = *o.itemName
		} else {
			name = planName(o.planID)
		}
		item.Set("item_name", name)
		item.Set("amount", decFloat(o.amount))
		item.Set("status", o.status)
		item.Set("created_at", pyISOPtr(o.created))
		orderItems = append(orderItems, item)
	}
	// 邀请。
	var inviteCount, plays, watched int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM invitation_records WHERE inviter_id = $1`, userID).Scan(&inviteCount); err != nil {
		s.log.Warn("admin user invite count read failed", "user_id", userID, "error", err)
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_playback_sessions WHERE user_id = $1`, userID).Scan(&plays); err != nil {
		s.log.Warn("admin user plays count read failed", "user_id", userID, "error", err)
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_user_media_data WHERE user_id = $1 AND played = true`, userID).Scan(&watched); err != nil {
		s.log.Warn("admin user watched count read failed", "user_id", userID, "error", err)
	}
	irows, err := s.pool.Query(ctx,
		`SELECT invitee_id, created_at FROM invitation_records
		 WHERE inviter_id = $1 ORDER BY created_at DESC LIMIT 10`, userID)
	if err != nil {
		writeInternalError(w, "admin_user_detail_count_invitation_records_failed")
		return
	}
	type invT struct {
		invitee int64
		created *time.Time
	}
	var invs []invT
	var inviteeIDs []int64
	for irows.Next() {
		var it invT
		if err := irows.Scan(&it.invitee, &it.created); err != nil {
			irows.Close()
			writeInternalError(w, "admin_user_detail_scan_invitation_records_failed")
			return
		}
		invs = append(invs, it)
		inviteeIDs = append(inviteeIDs, it.invitee)
	}
	irows.Close()
	inviteeNames := s.usernameMap(ctx, idSet(inviteeIDs))
	inviteeItems := []any{}
	for _, it := range invs {
		o := newPyObj()
		name := "未知"
		if n, ok := inviteeNames[it.invitee]; ok {
			name = n
		}
		o.Set("username", name)
		o.Set("created_at", pyISOPtr(it.created))
		inviteeItems = append(inviteeItems, o)
	}
	profile := newPyObj()
	profile.Set("id", userID)
	profile.Set("username", username)
	profile.Set("email", strPtrOrNil(email))
	profile.Set("is_active", isActive)
	profile.Set("is_staff", isStaff)
	profile.Set("last_login_at", pyISOPtr(lastLogin))
	profile.Set("created_at", pyISOPtr(created))
	subscription := newPyObj()
	if activeRow != nil {
		subscription.Set("active", activeRow)
	} else {
		subscription.Set("active", nil)
	}
	subscription.Set("history", history)
	ordersObj := newPyObj()
	ordersObj.Set("paid_total", paidFloat)
	ordersObj.Set("subscription", orderItems)
	invitation := newPyObj()
	invitation.Set("count", inviteCount)
	invitation.Set("invitees", inviteeItems)
	watch := newPyObj()
	watch.Set("plays", plays)
	watch.Set("watched_items", watched)
	out := newPyObj()
	out.Set("profile", profile)
	out.Set("subscription", subscription)
	out.Set("orders", ordersObj)
	out.Set("invitation", invitation)
	out.Set("watch", watch)
	writeJSON(w, http.StatusOK, out)
}

// hAdminStatsTrend GET /stats/trend
func (s *Server) hAdminStatsTrend(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	days, ok := queryIntBounded(w, r, "days", 14, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	days = clampInt64(days, 1, 90)
	ctx := r.Context()
	now := shanghaiNowNaive()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	startDay := today.AddDate(0, 0, -int(days-1))
	start := startDay.Add(-8 * time.Hour)
	bucket := func(rows pgx.Rows, err error) (map[string]int64, error) {
		out := map[string]int64{}
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var ts *time.Time
			var cnt int64
			if err := rows.Scan(&ts, &cnt); err != nil {
				return nil, err
			}
			if ts == nil {
				continue
			}
			key := ts.Add(8 * time.Hour).Format("2006-01-02")
			out[key] += cnt
		}
		return out, rows.Err()
	}
	usersMap, err := bucket(s.pool.Query(ctx,
		`SELECT created_at, count(*) FROM web_users
		 WHERE created_at >= $1 GROUP BY created_at`, start))
	if err != nil {
		writeInternalError(w, "admin_stats_trend_daily_bucket_user_failed")
		return
	}
	playsMap, err := bucket(s.pool.Query(ctx,
		`SELECT start_time, count(*) FROM emby_playback_sessions
		 WHERE start_time >= $1 GROUP BY start_time`, start))
	if err != nil {
		writeInternalError(w, "admin_stats_trend_daily_bucket_emby_playback_sessions_failed")
		return
	}
	itemsMap, err := bucket(s.pool.Query(ctx,
		`SELECT date_added, count(*) FROM emby_items
		 WHERE date_added >= $1 AND deleted_at IS NULL AND merged_into_id IS NULL
		 GROUP BY date_added`, start))
	if err != nil {
		writeInternalError(w, "admin_stats_trend_daily_bucket_emby_items_failed")
		return
	}
	newsubsMap, err := bucket(s.pool.Query(ctx,
		`SELECT created_at, count(*) FROM user_subscriptions
		 WHERE created_at >= $1 GROUP BY created_at`, start))
	if err != nil {
		writeInternalError(w, "admin_stats_trend_daily_bucket_user_subscriptions_failed")
		return
	}
	// 营收按日（Decimal 精确累加）。
	revMap := map[string]*big.Rat{}
	{
		rows, err := s.pool.Query(ctx,
			`SELECT paid_at, sum(amount)::text FROM subscription_orders
			 WHERE status = 'paid' AND paid_at >= $1 GROUP BY paid_at`, start)
		if err != nil {
			writeInternalError(w, "admin_stats_trend_query_subscription_orders_failed")
			return
		}
		defer rows.Close()
		for rows.Next() {
			var ts *time.Time
			var sum *string
			if err := rows.Scan(&ts, &sum); err != nil {
				writeInternalError(w, "admin_stats_trend_scan_subscription_orders_failed")
				return
			}
			if ts == nil || sum == nil {
				continue
			}
			key := ts.Add(8 * time.Hour).Format("2006-01-02")
			amt, _ := ratParse(*sum)
			if amt == nil {
				continue
			}
			if cur, ok := revMap[key]; ok {
				revMap[key] = new(big.Rat).Add(cur, amt)
			} else {
				revMap[key] = amt
			}
		}
		if err := rows.Err(); err != nil {
			writeInternalError(w, "admin_stats_trend_rows_err_subscription_orders_failed")
			return
		}
	}
	series := []any{}
	var totUsers, totPlays, totItems, totSubs int64
	totRev := 0.0
	for i := int64(0); i < days; i++ {
		day := startDay.AddDate(0, 0, int(i))
		key := day.Format("2006-01-02")
		rev := 0.0
		if amt, ok := revMap[key]; ok {
			f, _ := amt.Float64()
			rev = pyRoundN(f, 2)
		}
		o := newPyObj()
		o.Set("date", key)
		o.Set("new_users", usersMap[key])
		o.Set("plays", playsMap[key])
		o.Set("new_items", itemsMap[key])
		o.Set("revenue", rev)
		o.Set("new_subscriptions", newsubsMap[key])
		series = append(series, o)
		totUsers += usersMap[key]
		totPlays += playsMap[key]
		totItems += itemsMap[key]
		totSubs += newsubsMap[key]
		totRev += rev
	}
	// hourly：最近 24 个上海整点桶。
	hourCursor := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), 0, 0, 0, time.UTC)
	firstHour := hourCursor.Add(-23 * time.Hour)
	winStart := firstHour.Add(-8 * time.Hour)
	winEnd := hourCursor.Add(time.Hour).Add(-8 * time.Hour)
	hourBucket := func(query string) (map[string]int64, error) {
		rows, err := s.pool.Query(ctx, query, winStart, winEnd)
		out := map[string]int64{}
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var ts *time.Time
			var cnt int64
			if err := rows.Scan(&ts, &cnt); err != nil {
				return nil, err
			}
			if ts == nil {
				continue
			}
			key := ts.Add(8 * time.Hour).Format("2006-01-02 15:00")
			out[key] += cnt
		}
		return out, rows.Err()
	}
	playHours, err := hourBucket(
		`SELECT start_time, count(*) FROM emby_playback_sessions
		 WHERE start_time >= $1 AND start_time < $2 GROUP BY start_time`)
	if err != nil {
		writeInternalError(w, "admin_stats_trend_hourly_bucket_emby_playback_sessions_failed")
		return
	}
	itemHours, err := hourBucket(
		`SELECT date_added, count(*) FROM emby_items
		 WHERE date_added >= $1 AND date_added < $2
		   AND deleted_at IS NULL AND merged_into_id IS NULL
		 GROUP BY date_added`)
	if err != nil {
		writeInternalError(w, "admin_stats_trend_hourly_bucket_emby_items_failed")
		return
	}
	hourlySeries := []any{}
	for i := 0; i < 24; i++ {
		hour := firstHour.Add(time.Duration(i) * time.Hour)
		key := hour.Format("2006-01-02 15:00")
		o := newPyObj()
		o.Set("hour", key)
		o.Set("plays", playHours[key])
		o.Set("new_items", itemHours[key])
		hourlySeries = append(hourlySeries, o)
	}
	totals := newPyObj()
	totals.Set("new_users", totUsers)
	totals.Set("plays", totPlays)
	totals.Set("new_items", totItems)
	totals.Set("revenue", pyRoundN(totRev, 2))
	totals.Set("new_subscriptions", totSubs)
	hourly := newPyObj()
	hourly.Set("hours", int64(24))
	hourly.Set("series", hourlySeries)
	out := newPyObj()
	out.Set("days", days)
	out.Set("series", series)
	out.Set("totals", totals)
	out.Set("hourly", hourly)
	writeJSON(w, http.StatusOK, out)
}

// hAdminEconomySubscriptions GET /economy/subscriptions
func (s *Server) hAdminEconomySubscriptions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	statusFilter := r.URL.Query().Get("status_filter")
	limit, ok := queryIntBounded(w, r, "limit", 50, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	offset, ok := queryIntBounded(w, r, "offset", 0, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	if limit > 200 {
		limit = 200
	}
	ctx := r.Context()
	now := shanghaiNowNaive()
	weekLater := now.AddDate(0, 0, 7)
	var total, activeCount, expiringCount, expiredCount int64
	err := s.pool.QueryRow(ctx, `
		SELECT
		  (SELECT count(*) FROM user_subscriptions WHERE status = 'active' AND end_date > $1),
		  (SELECT count(*) FROM user_subscriptions WHERE status = 'active' AND end_date > $1 AND end_date <= $2),
		  (SELECT count(*) FROM user_subscriptions WHERE (status = 'expired' OR end_date <= $1))`,
		now, weekLater).Scan(&activeCount, &expiringCount, &expiredCount)
	if err != nil {
		writeInternalError(w, "admin_economy_subscriptions_summary_counts_failed")
		return
	}
	{
		q := `SELECT count(*) FROM user_subscriptions`
		var cArgs []any
		switch statusFilter {
		case "active":
			q += ` WHERE status = 'active' AND end_date > $1`
			cArgs = []any{now}
		case "expiring":
			q += ` WHERE status = 'active' AND end_date > $1 AND end_date <= $2`
			cArgs = []any{now, weekLater}
		case "expired":
			q += ` WHERE (status = 'expired' OR end_date <= $1)`
			cArgs = []any{now}
		}
		if err := s.pool.QueryRow(ctx, q, cArgs...).Scan(&total); err != nil {
			writeInternalError(w, "admin_economy_subscriptions_count_total_failed")
			return
		}
	}
	listArgs := []any{}
	listWhere := ""
	switch statusFilter {
	case "active":
		listWhere = ` WHERE status = 'active' AND end_date > $1`
		listArgs = []any{now}
	case "expiring":
		listWhere = ` WHERE status = 'active' AND end_date > $1 AND end_date <= $2`
		listArgs = []any{now, weekLater}
	case "expired":
		listWhere = ` WHERE (status = 'expired' OR end_date <= $1)`
		listArgs = []any{now}
	}
	listArgs = append(listArgs, limit, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, plan_id, start_date, end_date, status
		 FROM user_subscriptions`+listWhere+`
		 ORDER BY end_date ASC LIMIT $`+strconv.Itoa(len(listArgs)-1)+
			` OFFSET $`+strconv.Itoa(len(listArgs)),
		listArgs...)
	if err != nil {
		writeInternalError(w, "admin_economy_subscriptions_query_user_subscriptions_failed")
		return
	}
	defer rows.Close()
	type subT struct {
		id, userID, planID int64
		start, end         *time.Time
		status             string
	}
	var subs []subT
	var userIDs, planIDs []int64
	for rows.Next() {
		var st subT
		var status *string
		if err := rows.Scan(&st.id, &st.userID, &st.planID, &st.start, &st.end, &status); err != nil {
			writeInternalError(w, "admin_economy_subscriptions_scan_user_subscriptions_failed")
			return
		}
		if status != nil {
			st.status = *status
		}
		subs = append(subs, st)
		userIDs = append(userIDs, st.userID)
		planIDs = append(planIDs, st.planID)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "admin_economy_subscriptions_rows_err_user_subscriptions_failed")
		return
	}
	names := s.usernameMap(ctx, idSet(userIDs))
	planNames := map[int64]string{}
	if len(planIDs) > 0 {
		prows, err := s.pool.Query(ctx,
			`SELECT id, name FROM subscription_plans WHERE id = ANY($1)`, planIDs)
		if err == nil {
			for prows.Next() {
				var id int64
				var name *string
				if err := prows.Scan(&id, &name); err == nil && name != nil {
					planNames[id] = *name
				}
			}
			prows.Close()
		}
	}
	items := []any{}
	for _, st := range subs {
		o := newPyObj()
		o.Set("id", st.id)
		o.Set("user_id", st.userID)
		name := "未知"
		if n, ok := names[st.userID]; ok {
			name = n
		}
		o.Set("username", name)
		if n, ok := planNames[st.planID]; ok {
			o.Set("plan_name", n)
		} else {
			o.Set("plan_name", fmt.Sprintf("套餐 #%d", st.planID))
		}
		o.Set("start_date", pyISOPtr(st.start))
		o.Set("end_date", pyISOPtr(st.end))
		var dl int64
		if st.end != nil {
			dl = daysLeftFloor(*st.end, now)
		}
		o.Set("days_left", dl)
		status := "expired"
		if st.status == "active" && st.end != nil && st.end.After(now) {
			status = "active"
		}
		o.Set("status", status)
		items = append(items, o)
	}
	summary := newPyObj()
	summary.Set("active", activeCount)
	summary.Set("expiring_7d", expiringCount)
	summary.Set("expired", expiredCount)
	out := newPyObj()
	out.Set("total", total)
	out.Set("summary", summary)
	out.Set("subscriptions", items)
	writeJSON(w, http.StatusOK, out)
}

// ---------- admin.py：GET /economy/plans 与 /economy/orders ----------

func (s *Server) hAdminEconomyPlans(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	var realmParam *int64
	if raw := r.URL.Query().Get("realm_id"); raw != "" {
		n, ok := queryIntBounded(w, r, "realm_id", 0, math.MinInt64, math.MaxInt64)
		if !ok {
			return
		}
		realmParam = &n
	}
	onlyActive := false
	if raw := r.URL.Query().Get("only_active"); raw != "" {
		b, ok := queryBoolParam(w, r, "only_active")
		if !ok {
			return
		}
		onlyActive = b
	}
	activeID, err := s.activeRealmID(ctx, s.pool)
	if err != nil {
		writeInternalError(w, "admin_economy_plans_active_realm_id_failed")
		return
	}
	var scopeID *int64
	if realmParam != nil && *realmParam == 0 {
		scopeID = nil
	} else if realmParam != nil {
		scopeID = realmParam
	} else {
		scopeID = &activeID
	}
	where := ""
	args := []any{}
	if scopeID != nil {
		where = " WHERE realm_id = $1"
		args = append(args, *scopeID)
	}
	if onlyActive {
		if where == "" {
			where = " WHERE is_active = true"
		} else {
			where += " AND is_active = true"
		}
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, name, description, price::text, duration_days,
		        features::text, entitlements::text, is_active, is_popular,
		        sort_order, realm_id
		 FROM subscription_plans`+where+` ORDER BY sort_order, id`, args...)
	if err != nil {
		writeInternalError(w, "admin_economy_plans_query_subscription_plans_failed")
		return
	}
	defer rows.Close()
	realmNames := s.realmNamesAll(ctx)
	plans := []any{}
	for rows.Next() {
		var id, duration int64
		// sort_order 可空口径：指针中转扫，NULL 按 0 落值（R7 硬化）。
		var sortOrderPtr *int64
		var name *string
		var desc, price, features, entitlements *string
		var isActive, isPopular *bool
		var realmID *int64
		if err := rows.Scan(&id, &name, &desc, &price, &duration,
			&features, &entitlements, &isActive, &isPopular, &sortOrderPtr, &realmID); err != nil {
			writeInternalError(w, "admin_economy_plans_scan_subscription_plans_failed")
			return
		}
		sortOrder := int64(0)
		if sortOrderPtr != nil {
			sortOrder = *sortOrderPtr
		}
		o := newPyObj()
		o.Set("id", id)
		o.Set("name", strPtrOrNil(name))
		o.Set("description", strPtrOrNil(desc))
		priceF := 0.0
		if price != nil {
			priceF = decFloat(*price)
		}
		o.Set("price", priceF)
		o.Set("duration_days", duration)
		o.Set("features", parseJSONText(features))
		o.Set("entitlements", parseJSONText(entitlements))
		o.Set("is_active", boolPtrOrNil(isActive))
		o.Set("is_popular", boolPtrOrNil(isPopular))
		o.Set("sort_order", sortOrder)
		o.Set("realm_id", intPtrOrNil(realmID))
		realmName := ""
		if realmID != nil {
			realmName = realmNames[*realmID]
		}
		o.Set("realm_name", realmName)
		plans = append(plans, o)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "admin_economy_plans_rows_err_subscription_plans_failed")
		return
	}
	realms, err := s.listRealmsFull(ctx, s.pool)
	if err != nil {
		writeInternalError(w, "admin_economy_plans_list_realms_full_failed")
		return
	}
	realmList := []any{}
	for _, rl := range realms {
		o := newPyObj()
		o.Set("id", rl.ID)
		o.Set("name", rl.Name)
		realmList = append(realmList, o)
	}
	out := newPyObj()
	out.Set("plans", plans)
	out.Set("realm_id", intPtrOrNil(scopeID))
	out.Set("active_realm_id", activeID)
	out.Set("realms", realmList)
	writeJSON(w, http.StatusOK, out)
}

// parseJSONText 把 JSON 列文本解成 PyJSON 值（空回 nil）。
func parseJSONText(text *string) any {
	if text == nil {
		return nil
	}
	v, err := ParsePyJSON([]byte(*text))
	if err != nil {
		return nil
	}
	return v
}

// queryBoolParam 对齐 FastAPI bool 查询参数解析。
func queryBoolParam(w http.ResponseWriter, r *http.Request, name string) (bool, bool) {
	raw := r.URL.Query().Get(name)
	switch strings.ToLower(raw) {
	case "true", "1", "yes", "on", "y", "t":
		return true, true
	case "false", "0", "no", "off", "f", "n":
		return false, true
	}
	writeFieldErrors(w, []fieldError{{
		typ: "bool_parsing", loc: []any{"query", name},
		msg: "Input should be a valid boolean, unable to interpret input", input: raw,
	}})
	return false, false
}

func (s *Server) hAdminEconomyOrders(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 50, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	offset, ok := queryIntBounded(w, r, "offset", 0, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	limit, offset = paginationClamp(limit, offset)
	statusFilter := r.URL.Query().Get("status_filter")
	kind := r.URL.Query().Get("kind")
	search := r.URL.Query().Get("search")
	ctx := r.Context()
	fetch := offset + limit
	var total int64
	items := []any{}
	if kind == "" || kind == "subscription" {
		where := ""
		args := []any{}
		if statusFilter != "" {
			args = append(args, statusFilter)
			where += fmt.Sprintf(" WHERE o.status = $%d", len(args))
		}
		if search != "" {
			args = append(args, "%"+search+"%")
			join := " JOIN web_users u ON o.user_id = u.id"
			cond := fmt.Sprintf("(o.order_id ILIKE $%d OR u.username ILIKE $%d)", len(args), len(args))
			if where == "" {
				where = join + " WHERE " + cond
			} else {
				where = join + where + " AND " + cond
			}
		}
		var countQ string
		if strings.Contains(where, "JOIN") {
			countQ = `SELECT count(*) FROM subscription_orders o` + where
		} else {
			countQ = `SELECT count(*) FROM subscription_orders o` + where
		}
		if err := s.pool.QueryRow(ctx, countQ, args...).Scan(&total); err != nil {
			writeInternalError(w, "admin_economy_orders_count_subscription_orders_failed")
			return
		}
		args = append(args, fetch)
		promoCols := "0::bigint, NULL::text"
		if s.promoColsOK {
			promoCols = "o.promo_bonus_days, o.promo_source"
		}
		rows, err := s.pool.Query(ctx,
			`SELECT o.order_id, o.item_name, o.user_id, o.amount::text,
			        o.status, o.payment_method, o.created_at, o.paid_at, `+promoCols+`
			 FROM subscription_orders o`+where+`
			 ORDER BY o.created_at DESC NULLS LAST LIMIT $`+strconv.Itoa(len(args)),
			args...)
		if err != nil {
			writeInternalError(w, "admin_economy_orders_query_subscription_orders_failed")
			return
		}
		defer rows.Close()
		type ordT struct {
			orderID   string
			item      *string
			userID    int64
			amount    string
			status    *string
			method    *string
			created   *time.Time
			paid      *time.Time
			promoDays int64
			promoSrc  *string
		}
		var ords []ordT
		var userIDs []int64
		for rows.Next() {
			var o ordT
			if err := rows.Scan(&o.orderID, &o.item, &o.userID, &o.amount,
				&o.status, &o.method, &o.created, &o.paid, &o.promoDays, &o.promoSrc); err != nil {
				writeInternalError(w, "admin_economy_orders_scan_subscription_orders_failed")
				return
			}
			ords = append(ords, o)
			userIDs = append(userIDs, o.userID)
		}
		if err := rows.Err(); err != nil {
			writeInternalError(w, "admin_economy_orders_rows_err_subscription_orders_failed")
			return
		}
		names := s.usernameMap(ctx, idSet(userIDs))
		for _, o := range ords {
			item := newPyObj()
			item.Set("order_id", o.orderID)
			item.Set("kind", "subscription")
			itemName := "订阅 - "
			if o.item != nil {
				itemName += *o.item
			} else {
				itemName += "None"
			}
			item.Set("item_name", itemName)
			name := "未知"
			if n, ok := names[o.userID]; ok {
				name = n
			}
			item.Set("username", name)
			item.Set("user_id", o.userID)
			item.Set("amount", decFloat(o.amount))
			item.Set("status", strPtrOrNil(o.status))
			item.Set("payment_method", strPtrOrNil(o.method))
			item.Set("created_at", pyISOPtr(o.created))
			item.Set("paid_at", pyISOPtr(o.paid))
			item.Set("promo_bonus_days", o.promoDays)
			item.Set("promo_source", strPtrOrNil(o.promoSrc))
			items = append(items, item)
		}
		// Python 侧按 created_at ISO 串 desc 稳定排序后切片。
		sort.SliceStable(items, func(i, j int) bool {
			ci, _ := items[i].(*PyObj).Vals["created_at"].(string)
			cj, _ := items[j].(*PyObj).Vals["created_at"].(string)
			return ci > cj
		})
		if offset < int64(len(items)) {
			end := offset + limit
			if end > int64(len(items)) {
				end = int64(len(items))
			}
			items = items[offset:end]
		} else {
			items = []any{}
		}
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("orders", items)
	// 跨年活动计数（管理端可见）：按来源订单数/赠送天数＋邀请发放数。
	if s.promoColsOK {
		summary := newPyObj()
		srows, serr := s.pool.Query(ctx,
			`SELECT promo_source, count(*), COALESCE(sum(promo_bonus_days),0)
			 FROM subscription_orders
			 WHERE promo_source IS NOT NULL AND status = 'paid'
			 GROUP BY promo_source`)
		if serr == nil {
			for srows.Next() {
				var src string
				var cnt, days int64
				if err := srows.Scan(&src, &cnt, &days); err == nil {
					entry := newPyObj()
					entry.Set("orders", cnt)
					entry.Set("bonus_days", days)
					summary.Set(src, entry)
				}
			}
			srows.Close()
		}
		var inviteGrants int64
		_ = s.pool.QueryRow(ctx,
			`SELECT count(*) FROM promo_grants WHERE kind = 'invite'`).Scan(&inviteGrants)
		summary.Set("invite_grants", inviteGrants)
		out.Set("promo_summary", summary)
	}
	writeJSON(w, http.StatusOK, out)
}
