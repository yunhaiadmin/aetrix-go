package seeksvc

// 本文件是 seeksvc 的「端口层」：把 Python 侧被求片簇消费的横切
// helper（integrations/store、realms、entitlements、codes 白名单、
// sub_accounts、subscriptions、library_scope、notify_prefs）在本包
// 内自带一份实现。仓内先例（readapi 与 biz 各带一份 scope 口径）
// 支持这种重复移植，行为由对拍钉住。

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---------------- integrations/store 口径 ----------------

// panelRemovedSwitches 对齐 integrations/store.PANEL_REMOVED_SWITCHES
// （与 biz/securitysvc.go 同表，本包自带一份）。
var panelRemovedSwitches = map[string]string{
	"backup_enabled": "BACKUP_ENABLED", "bot_cmd_bind": "BOT_CMD_BIND",
	"bot_cmd_redeem": "BOT_CMD_REDEEM", "bot_enabled": "BOT_ENABLED",
	"coupon_enabled": "COUPON_ENABLED", "drive_direct_play_enabled": "DRIVE_DIRECT_PLAY_ENABLED",
	"enrich_douban_ban_downgrade": "ENRICH_DOUBAN_BAN_DOWNGRADE",
	"enrich_tmdb_batch":           "ENRICH_TMDB_BATCH", "exchange_enabled": "EXCHANGE_ENABLED",
	"expiry_reminder_enabled":           "EXPIRY_REMINDER_ENABLED",
	"hotlink_protection_enabled":        "HOTLINK_PROTECTION_ENABLED",
	"invitation_enabled":                "INVITATION_ENABLED",
	"items_dedup_cache_enabled":         "ITEMS_DEDUP_CACHE_ENABLED",
	"items_list_cache_enabled":          "ITEMS_LIST_CACHE_ENABLED",
	"media_seek_enabled":                "MEDIA_SEEK_ENABLED",
	"media_seek_notify_voters":          "MEDIA_SEEK_NOTIFY_VOTERS",
	"media_seek_vote_enabled":           "MEDIA_SEEK_VOTE_ENABLED",
	"meta_source_enabled_anilist":       "META_SOURCE_ENABLED_ANILIST",
	"meta_source_enabled_bangumi":       "META_SOURCE_ENABLED_BANGUMI",
	"meta_source_enabled_douban":        "META_SOURCE_ENABLED_DOUBAN",
	"meta_source_enabled_omdb":          "META_SOURCE_ENABLED_OMDB",
	"meta_source_enabled_tmdb":          "META_SOURCE_ENABLED_TMDB",
	"meta_source_enabled_tvdb":          "META_SOURCE_ENABLED_TVDB",
	"meta_source_enabled_tvmaze":        "META_SOURCE_ENABLED_TVMAZE",
	"meta_sources_prefer_chinese":       "META_SOURCES_PREFER_CHINESE",
	"new_media_notify_enabled":          "NEW_MEDIA_NOTIFY_ENABLED",
	"register_ratelimit_enabled":        "REGISTER_RATELIMIT_ENABLED",
	"series_merge_enabled":              "SERIES_MERGE_ENABLED",
	"series_merge_loose_enabled":        "SERIES_MERGE_LOOSE_ENABLED",
	"series_merge_require_year":         "SERIES_MERGE_REQUIRE_YEAR",
	"series_merge_season_fold_enabled":  "SERIES_MERGE_SEASON_FOLD_ENABLED",
	"teaser_enabled":                    "TEASER_ENABLED",
	"tg_bind_guide_enabled":             "TG_BIND_GUIDE_ENABLED",
	"cross_provider_transfer_enabled":   "CROSS_PROVIDER_TRANSFER_ENABLED",
	"danmaku_enabled":                   "DANMAKU_ENABLED",
	"danmu_api_external_enabled":        "DANMU_API_EXTERNAL_ENABLED",
	"drive_binding_enabled":             "DRIVE_BINDING_ENABLED",
	"login_lockout_enabled":             "LOGIN_LOCKOUT_ENABLED",
	"media_seek_auto_approve_enabled":   "MEDIA_SEEK_AUTO_APPROVE_ENABLED",
	"mount_serving_enabled":             "MOUNT_SERVING_ENABLED",
	"payment_qqpay_enabled":             "PAYMENT_QQPAY_ENABLED",
	"subscription_purchase_enabled":     "SUBSCRIPTION_PURCHASE_ENABLED",
	"transfer_series_preheat_enabled":   "TRANSFER_SERIES_PREHEAT_ENABLED",
	"wallet_auto_renew_enabled":         "WALLET_AUTO_RENEW_ENABLED",
	"wallet_enabled":                    "WALLET_ENABLED",
	"wallet_refund_to_balance":          "WALLET_REFUND_TO_BALANCE",
	"wallet_topup_rate_manual_override": "WALLET_TOPUP_RATE_MANUAL_OVERRIDE",
	"web_softdecode_enabled":            "WEB_SOFTDECODE_ENABLED",
}

// switchEnvValue 对齐 store.switch_env_value：键在摘面板表内且 env
// 显式设置（去空白后非空）→ 返回 env 原文；否则 ok=false。
func switchEnvValue(key string) (string, bool) {
	envName, ok := panelRemovedSwitches[key]
	if !ok {
		return "", false
	}
	v := os.Getenv(envName)
	if strings.TrimSpace(v) == "" {
		return "", false
	}
	return v, true
}

// cfgRow 直查 system_configs 行（media_seek 的 ORM 直读口径：无缓存、
// 无 env 叠加）。found=false 表示无行（或值 NULL 时 value=""、found
// 仍为 true——Python `cfg.value is not None` 另判，调用方按需处理）。
func cfgRow(ctx context.Context, q Querier, key string) (value string, found bool, err error) {
	var v *string
	err = q.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if v == nil {
		return "", true, nil
	}
	return *v, true, nil
}

// cfgRowNullable 同 cfgRow 但区分值 NULL（found 且 valuePtr=nil）。
func cfgRowNullable(ctx context.Context, q Querier, key string) (*string, bool, error) {
	var v *string
	err := q.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err == pgx.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}

// cfgGet 对齐 store.get_value：热读（bizcfg 缓存）+ env 摘面板叠加；
// 无 Cfg 时退化为直查。行不存在回 def（def 不叠加 env 之前——Python
// _apply_switch_env 在组装 out 后统一叠加，env 命中时连缺省也被覆盖）。
func (s *Service) cfgGet(ctx context.Context, q Querier, key, def string) string {
	var out string
	if s.deps.Cfg != nil {
		out = s.deps.Cfg.GetString(ctx, key, def)
	} else {
		v, found, err := cfgRow(ctx, q, key)
		if err != nil || !found {
			out = def
		} else {
			out = v
		}
	}
	if ev, ok := switchEnvValue(key); ok {
		out = ev
	}
	return out
}

// cfgSetRow 对齐 servers.set_config / realms.set_realm_config 的直写
// 形态：行在则改值，不在则插入（description 仅新行用），并失效热缓存。
func (s *Service) cfgSetRow(ctx context.Context, q Querier, key, value, description string) error {
	_, err := q.Exec(ctx,
		`INSERT INTO system_configs (key, value, description) VALUES ($1, $2, $3)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		key, value, description)
	if err != nil {
		return err
	}
	if s.deps.Cfg != nil {
		s.deps.Cfg.Invalidate(key)
	}
	return nil
}

// ---------------- realms ----------------

// RealmRow 是 server_realms 的最小行面。
type RealmRow struct {
	ID            int64
	Name          string
	Slug          string
	URL           string
	Description   string
	AllowDownload *bool
	IsActive      bool
	SortOrder     int64
	CreatedAt     *time.Time
}

const realmCols = `id, name, slug, url, description, allow_download, is_active, sort_order, created_at`

func scanRealm(row interface{ Scan(dest ...any) error }) (*RealmRow, error) {
	r := &RealmRow{}
	var url, desc *string
	var sortOrder *int64
	err := row.Scan(&r.ID, &r.Name, &r.Slug, &url, &desc,
		&r.AllowDownload, &r.IsActive, &sortOrder, &r.CreatedAt)
	if err != nil {
		return nil, err
	}
	if url != nil {
		r.URL = *url
	}
	if desc != nil {
		r.Description = *desc
	}
	if sortOrder != nil {
		r.SortOrder = *sortOrder
	}
	return r, nil
}

// listRealms 对齐 realms.list_realms（sort_order, id 序）。
func (s *Service) listRealms(ctx context.Context, q Querier, includeDisabled bool) ([]*RealmRow, error) {
	sql := `SELECT ` + realmCols + ` FROM server_realms`
	if !includeDisabled {
		sql += ` WHERE is_active = true`
	}
	sql += ` ORDER BY sort_order, id`
	rows, err := q.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*RealmRow
	for rows.Next() {
		r, err := scanRealm(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// getRealm 对齐 realms.get_realm。
func (s *Service) getRealm(ctx context.Context, q Querier, realmID *int64) (*RealmRow, error) {
	if realmID == nil {
		return nil, nil
	}
	r, err := scanRealm(q.QueryRow(ctx,
		`SELECT `+realmCols+` FROM server_realms WHERE id = $1`, *realmID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return r, err
}

// realmBySlug 对齐 realms.realm_by_slug（slug 先 strip+lower）。
func (s *Service) realmBySlug(ctx context.Context, q Querier, slug string) (*RealmRow, error) {
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" {
		return nil, nil
	}
	r, err := scanRealm(q.QueryRow(ctx,
		`SELECT `+realmCols+` FROM server_realms WHERE slug = $1`, slug))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return r, err
}

// legacyRealmID 对齐 realms.legacy_realm_id（id 最小的服）。
func (s *Service) legacyRealmID(ctx context.Context, q Querier) (*int64, error) {
	var id *int64
	err := q.QueryRow(ctx,
		`SELECT id FROM server_realms ORDER BY id LIMIT 1`).Scan(&id)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return id, err
}

// ensureDefaultRealm 对齐 realms.ensure_default_realm：无任何服时
// 建默认服（Python 在其内部 commit；Go 侧随调用方事务提交）。
func (s *Service) ensureDefaultRealm(ctx context.Context, q Querier) (*RealmRow, error) {
	legacy, err := s.legacyRealmID(ctx, q)
	if err != nil {
		return nil, err
	}
	if legacy != nil {
		return s.getRealm(ctx, q, legacy)
	}
	var id int64
	err = q.QueryRow(ctx,
		`INSERT INTO server_realms (name, slug, url, description, is_active, sort_order)
		 VALUES ('默认服', 'main', '', '首次启动自动创建；可改名，也可以再添加更多服', true, 0)
		 RETURNING id`).Scan(&id)
	if err != nil {
		return nil, err
	}
	return s.getRealm(ctx, q, &id)
}

// activeRealmID 对齐 realms.active_realm_id：active_realm_id 配置行
// 指向且启用的服，否则默认服。
func (s *Service) activeRealmID(ctx context.Context, q Querier) (int64, error) {
	raw, found, err := cfgRow(ctx, q, "active_realm_id")
	if err != nil {
		return 0, err
	}
	if found {
		trimmed := strings.TrimSpace(raw)
		if isASCIIDigits(trimmed) {
			id, _ := strconv.ParseInt(trimmed, 10, 64)
			realm, err := s.getRealm(ctx, q, &id)
			if err != nil {
				return 0, err
			}
			if realm != nil && realm.IsActive {
				return realm.ID, nil
			}
		}
	}
	def, err := s.ensureDefaultRealm(ctx, q)
	if err != nil {
		return 0, err
	}
	return def.ID, nil
}

// realmConfigBases 对齐 realms.REALM_CONFIG_BASES。
var realmConfigBases = map[string]bool{
	"emby_active_mode": true, "emby_managed_url": true,
	"emby_managed_enabled": true, "emby_managed_reachable": true,
	"emby_external_url": true, "emby_external_enabled": true,
	"emby_external_reachable": true, "emby_external_api_key": true,
	"subscription_purchase_enabled":        true,
	"subscription_points_purchase_enabled": true,
	"subscription_line_name":               true,
	"emby_managed_mounts_health":           true,
}

// realmKey 对齐 realms.realm_key：base 不在 REALM_CONFIG_BASES 或
// realm 为默认服 → 原键；否则 `<base>__r<id>`。
func (s *Service) realmKey(ctx context.Context, q Querier, base string, realmID *int64) (string, error) {
	if realmID == nil {
		return base, nil
	}
	if !realmConfigBases[base] {
		return base, nil
	}
	legacy, err := s.legacyRealmID(ctx, q)
	if err != nil {
		return "", err
	}
	if legacy != nil && *realmID == *legacy {
		return base, nil
	}
	return base + "__r" + strconv.FormatInt(*realmID, 10), nil
}

// realmConfig 对齐 realms.realm_config（realmID 空 → 当前服；走
// store.get_value 热读口径）。
func (s *Service) realmConfig(ctx context.Context, q Querier, base string, realmID *int64, def string) (string, error) {
	rid := realmID
	if rid == nil {
		active, err := s.activeRealmID(ctx, q)
		if err != nil {
			return "", err
		}
		rid = &active
	}
	key, err := s.realmKey(ctx, q, base, rid)
	if err != nil {
		return "", err
	}
	return s.cfgGet(ctx, q, key, def), nil
}

// setRealmConfig 对齐 realms.set_realm_config。
func (s *Service) setRealmConfig(ctx context.Context, q Querier, base, value string, realmID *int64, description string) error {
	rid := realmID
	if rid == nil {
		active, err := s.activeRealmID(ctx, q)
		if err != nil {
			return err
		}
		rid = &active
	}
	key, err := s.realmKey(ctx, q, base, rid)
	if err != nil {
		return err
	}
	return s.cfgSetRow(ctx, q, key, value, description)
}

// realmPublicURL 对齐 realms.realm_public_url。
func (s *Service) realmPublicURL(ctx context.Context, q Querier, realmID *int64) (string, error) {
	var realm *RealmRow
	var err error
	if realmID != nil {
		realm, err = s.getRealm(ctx, q, realmID)
	} else {
		active, aerr := s.activeRealmID(ctx, q)
		if aerr != nil {
			return "", aerr
		}
		realm, err = s.getRealm(ctx, q, &active)
	}
	if err != nil {
		return "", err
	}
	if realm == nil {
		return strings.TrimRight(s.envGet("EMBY_PUBLIC_URL", ""), "/"), nil
	}
	if strings.TrimSpace(realm.URL) != "" {
		return strings.TrimRight(strings.TrimSpace(realm.URL), "/"), nil
	}
	mode, err := s.realmConfig(ctx, q, "emby_active_mode", &realm.ID, "managed_ea")
	if err != nil {
		return "", err
	}
	var url string
	if mode == "external" {
		url, err = s.realmConfig(ctx, q, "emby_external_url", &realm.ID, "")
	} else {
		url, err = s.realmConfig(ctx, q, "emby_managed_url", &realm.ID, "")
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(url) != "" {
		return strings.TrimRight(strings.TrimSpace(url), "/"), nil
	}
	legacy, err := s.legacyRealmID(ctx, q)
	if err != nil {
		return "", err
	}
	if legacy != nil && realm.ID == *legacy {
		return strings.TrimRight(s.envGet("EMBY_PUBLIC_URL", ""), "/"), nil
	}
	return "", nil
}

// ---------------- subscriptions ----------------

// hasActiveSubscription 对齐 subscriptions.has_active_subscription
// （realmID nil = 不过滤；注意 Python 经 resolve_realm_id 处理——
// 本包消费点均传 nil 或显式 id，与 biz 口径一致不过滤回落）。
func (s *Service) hasActiveSubscription(ctx context.Context, q Querier, userID int64, realmID *int64) (bool, error) {
	sql := `SELECT EXISTS(SELECT 1 FROM user_subscriptions
		WHERE user_id = $1 AND status = 'active' AND end_date > $2`
	args := []any{userID, wallNow()}
	if realmID != nil {
		sql += ` AND realm_id = $3`
		args = append(args, *realmID)
	}
	sql += `)`
	var found bool
	err := q.QueryRow(ctx, sql, args...).Scan(&found)
	return found, err
}

// activeSubscriptionPlan 对齐 subscriptions.active_subscription +
// entitlements._resolve_user_plan 的取数面：生效中订阅（end_date
// desc 首行）的 plan_id；无 → nil。
func (s *Service) activeSubscriptionPlan(ctx context.Context, q Querier, userID int64) (*int64, error) {
	var planID *int64
	err := q.QueryRow(ctx,
		`SELECT plan_id FROM user_subscriptions
		 WHERE user_id = $1 AND status = 'active' AND end_date > $2
		 ORDER BY end_date DESC LIMIT 1`, userID, wallNow()).Scan(&planID)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return planID, err
}

// userEntitlement 对齐 entitlements.get_user_entitlement（仅 int 键
// media_seek_monthly_limit 的消费面）：套餐 entitlements JSON 里该
// 键的声明值；未声明/值非法 → nil。
func (s *Service) userEntitlement(ctx context.Context, q Querier, userID int64, key string) (*int64, error) {
	planID, err := s.activeSubscriptionPlan(ctx, q, userID)
	if err != nil || planID == nil {
		return nil, err
	}
	var raw *string
	err = q.QueryRow(ctx,
		`SELECT entitlements FROM subscription_plans WHERE id = $1`, *planID).Scan(&raw)
	if err == pgx.ErrNoRows || raw == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ents := parseEntitlementsJSON(*raw)
	v, ok := ents[key]
	if !ok {
		return nil, nil
	}
	iv, ok := intOf(v)
	if !ok {
		return nil, nil
	}
	return &iv, nil
}

// parseEntitlementsJSON 解析套餐 entitlements（JSON 文本或已解析
// dict 的落库形态）；坏数据回空表（与 entitlements._plan_entitlements
// 的容错口径一致）。
func parseEntitlementsJSON(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]any{}
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return map[string]any{}
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// ---------------- codes 白名单 ----------------

// whitelistTraces 对齐 codes._whitelist_traces：有白名单码
// （code_type=3）核销痕迹的 user_id 集合。实现与 biz/accounts.go
// whitelistTraces 同源同口径（该函数的取数形态已在 S2 对拍钉住）：
// 核销记录为主、used_by CSV 兜底。
func (s *Service) whitelistTraces(ctx context.Context, q Querier) (map[int64]bool, error) {
	rows, err := q.Query(ctx,
		`SELECT id, used_by FROM registration_codes WHERE code_type = 3`)
	if err != nil {
		return nil, err
	}
	type codeInfo struct{ usedBy string }
	codes := map[int64]*codeInfo{}
	var codeIDs []int64
	for rows.Next() {
		var id int64
		var usedBy *string
		if err := rows.Scan(&id, &usedBy); err != nil {
			rows.Close()
			return nil, err
		}
		ci := &codeInfo{}
		if usedBy != nil {
			ci.usedBy = *usedBy
		}
		codes[id] = ci
		codeIDs = append(codeIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	found := map[int64]bool{}
	if len(codes) == 0 {
		return found, nil
	}
	rrows, err := q.Query(ctx,
		`SELECT user_id, code_id FROM code_redemptions
		 WHERE code_kind = 'reg' AND code_id = ANY($1)`, codeIDs)
	if err != nil {
		return nil, err
	}
	for rrows.Next() {
		var uid, cid int64
		if err := rrows.Scan(&uid, &cid); err != nil {
			rrows.Close()
			return nil, err
		}
		found[uid] = true
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return nil, err
	}
	for _, ci := range codes {
		for _, part := range strings.Split(ci.usedBy, ",") {
			part = strings.TrimSpace(part)
			if part == "" || !isASCIIDigits(part) {
				continue
			}
			uid, err := strconv.ParseInt(part, 10, 64)
			if err != nil {
				return nil, err
			}
			found[uid] = true
		}
	}
	return found, nil
}

// whitelistPermanentActive 对齐 codes._whitelist_status 的
// is_permanent_active（与 biz/accounts.go 同口径）：存在 status=
// 'active' 且 end_date > now + 18250 天的订阅。
func (s *Service) whitelistPermanentActive(ctx context.Context, q Querier, userID int64) (bool, error) {
	var found bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM user_subscriptions
		 WHERE user_id = $1 AND status = 'active' AND end_date > $2)`,
		userID, wallNow().Add(18250*24*time.Hour)).Scan(&found)
	return found, err
}

// isWhitelistAccount 对齐 codes.is_whitelist_account。
func (s *Service) isWhitelistAccount(ctx context.Context, q Querier, userID int64) (bool, error) {
	traces, err := s.whitelistTraces(ctx, q)
	if err != nil {
		return false, err
	}
	if !traces[userID] {
		return false, nil
	}
	return s.whitelistPermanentActive(ctx, q, userID)
}

// whitelistAccountIDs 对齐 codes.whitelist_account_ids。
func (s *Service) whitelistAccountIDs(ctx context.Context, q Querier) (map[int64]bool, error) {
	traces, err := s.whitelistTraces(ctx, q)
	if err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	for uid := range traces {
		ok, err := s.whitelistPermanentActive(ctx, q, uid)
		if err != nil {
			return nil, err
		}
		if ok {
			out[uid] = true
		}
	}
	return out, nil
}

// ---------------- sub_accounts ----------------

// rootUserID 对齐 sub_accounts 的主账号解析（跟随 parent_user_id
// 链到根；biz/subaccounts.go rootID 同口径，含环/深度保护）。
func (s *Service) rootUserID(ctx context.Context, q Querier, user *UserRef) int64 {
	if user.ParentUserID == nil {
		return user.ID
	}
	current := *user.ParentUserID
	seen := map[int64]bool{user.ID: true}
	for depth := 0; depth < 32; depth++ {
		if seen[current] {
			return current
		}
		seen[current] = true
		var parent *int64
		err := q.QueryRow(ctx,
			`SELECT parent_user_id FROM web_users WHERE id = $1`, current).Scan(&parent)
		if err != nil || parent == nil {
			return current
		}
		current = *parent
	}
	return current
}

// effectiveUserID 对齐 sub_accounts.effective_user_id。
func (s *Service) effectiveUserID(ctx context.Context, q Querier, user *UserRef) int64 {
	if user.ParentUserID == nil {
		return user.ID
	}
	return s.rootUserID(ctx, q, user)
}

// familyUserIDs 对齐 sub_accounts.family_user_ids：主账号 + 全部
// 直接子账号（id 序）。
func (s *Service) familyUserIDs(ctx context.Context, q Querier, rootID int64) []int64 {
	out := []int64{rootID}
	rows, err := q.Query(ctx,
		`SELECT id FROM web_users WHERE parent_user_id = $1 ORDER BY id ASC`, rootID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			out = append(out, id)
		}
	}
	return out
}

// ---------------- library_scope ----------------

// scopeEffectiveIDs 对齐 library_scope.effective_ids_safe：读失败
// fail-closed（工作人员回 nil 不过滤，其余回空集）。
func (s *Service) scopeEffectiveIDs(ctx context.Context, q Querier, user *UserRef) map[int64]bool {
	ids, err := s.scopeEffectiveIDsRaw(ctx, q, user)
	if err != nil {
		if user != nil && user.IsStaff {
			return nil
		}
		s.deps.Log.Warn("读取媒体库可见范围失败，本次按不可见处理（fail-closed）",
			"user", userIDOrZero(user), "error", err)
		return map[int64]bool{}
	}
	return ids
}

func userIDOrZero(u *UserRef) int64 {
	if u == nil {
		return 0
	}
	return u.ID
}

func (s *Service) scopeEffectiveIDsRaw(ctx context.Context, q Querier, user *UserRef) (map[int64]bool, error) {
	if user == nil {
		return nil, nil
	}
	if user.IsStaff {
		return nil, nil
	}
	overrides, err := s.scopeUserOverrides(ctx, q)
	if err != nil {
		return nil, err
	}
	if ov, ok := overrides[strconv.FormatInt(user.ID, 10)]; ok && ov.Enabled {
		ids, err := s.scopeResolveIDs(ctx, q, ov.Libraries)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			return idSet(ids), nil
		}
	}
	// 服务器默认
	enabledRaw := s.scopeRaw(ctx, q, "library_scope_default_enabled", "0")
	librariesRaw := s.scopeRaw(ctx, q, "library_scope_default_libraries", "[]")
	ids, err := s.scopeResolveIDs(ctx, q, parseScopeIDList(librariesRaw))
	if err != nil {
		return nil, err
	}
	if !scopeTruthy(enabledRaw) || len(ids) == 0 {
		return nil, nil
	}
	return idSet(ids), nil
}

func idSet(ids []int64) map[int64]bool {
	out := make(map[int64]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out
}

// scopeRaw 对齐 library_scope._raw（store.get_value 热读 + strip）。
func (s *Service) scopeRaw(ctx context.Context, q Querier, key, def string) string {
	return strings.TrimSpace(s.cfgGet(ctx, q, key, def))
}

func scopeTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// parseScopeIDList 对齐 library_scope._parse_list。
func parseScopeIDList(raw string) []int64 {
	var parsed any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return nil
	}
	list, ok := parsed.([]any)
	if !ok {
		return nil
	}
	var out []int64
	seen := map[int64]bool{}
	for _, one := range list {
		v, ok := intOf(one)
		if !ok || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if len(out) >= 500 {
			break
		}
	}
	return out
}

type scopeOverride struct {
	Enabled   bool
	Libraries []int64
}

// scopeUserOverrides 对齐 library_scope._parse_overrides。
func (s *Service) scopeUserOverrides(ctx context.Context, q Querier) (map[string]scopeOverride, error) {
	raw := s.scopeRaw(ctx, q, "library_scope_user_overrides", "{}")
	out := map[string]scopeOverride{}
	var parsed any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return out, nil
	}
	m, ok := parsed.(map[string]any)
	if !ok {
		return out, nil
	}
	count := 0
	for key, value := range m {
		if count >= 2000 {
			break
		}
		count++
		uid, ok := intOf(key)
		if !ok {
			continue
		}
		vm, ok := value.(map[string]any)
		if !ok {
			continue
		}
		enabled := true
		if ev, present := vm["enabled"]; present {
			enabled = pyTruthy(ev)
		}
		var libs []int64
		if lv, present := vm["libraries"]; present {
			if arr, ok := lv.([]any); ok {
				seen := map[int64]bool{}
				for _, one := range arr {
					v, ok := intOf(one)
					if !ok || seen[v] {
						continue
					}
					seen[v] = true
					libs = append(libs, v)
				}
			}
		}
		out[strconv.FormatInt(uid, 10)] = scopeOverride{Enabled: enabled, Libraries: libs}
	}
	return out, nil
}

// scopeResolveIDs 对齐 library_scope._resolve：只保留还存在的库 id。
func (s *Service) scopeResolveIDs(ctx context.Context, q Querier, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx,
		`SELECT id FROM emby_libraries WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		known[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []int64
	for _, id := range ids {
		if known[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// scopeClause 把可见范围拼进 MediaItem 查询（对齐 scope_query）：
// allowed=nil 不过滤；空集恒假；否则 library_id IS NULL OR IN (...)。
// 返回 SQL 片段与参数（参数从 argN 起编号）。
func scopeClause(allowed map[int64]bool, argN int) (string, []any) {
	if allowed == nil {
		return "", nil
	}
	if len(allowed) == 0 {
		return " AND false", nil
	}
	ids := make([]int64, 0, len(allowed))
	for id := range allowed {
		ids = append(ids, id)
	}
	// 排序保证 SQL 形态稳定（Python sorted(allowed)）。
	for i := 0; i < len(ids); i++ {
		for j := i + 1; j < len(ids); j++ {
			if ids[j] < ids[i] {
				ids[i], ids[j] = ids[j], ids[i]
			}
		}
	}
	return " AND (library_id IS NULL OR library_id = ANY($" + strconv.Itoa(argN) + "))", []any{ids}
}

// ---------------- notify_prefs ----------------

// tgAllowed 对齐 notify_prefs.tg_allowed(db, user_id, CAT_SEEK)：
// 读 web_users.tg_notify_seek；查不到/异常 → True（默认收）。
func (s *Service) tgAllowed(ctx context.Context, q Querier, userID int64) bool {
	var allowed *bool
	err := q.QueryRow(ctx,
		`SELECT tg_notify_seek FROM web_users WHERE id = $1`, userID).Scan(&allowed)
	if err != nil {
		s.deps.Log.Warn("通知偏好读取失败，按默认收处理",
			"user", userID, "error", err)
		return true
	}
	if allowed == nil {
		return true
	}
	return *allowed
}

// EmbyBackendGate 对齐 emby_server/portal.ensure_emby_backend_available
// 的管理端形态（账号卡例外只对用户端 /api/user/emby/server 生效，
// 管理端路径不适用）：external 模式 → 503；分离 EA 已填地址但未
// 启用或未连通 → 503。blocked=false 表示放行。S5a 的 require_staff
// 路由组（媒体库/扫描治理面）共用此一处实现，不许各面另写。
func (s *Service) EmbyBackendGate(ctx context.Context, q Querier) (int, string, bool) {
	if q == nil {
		q = s.deps.Pool
	}
	realmID, err := s.activeRealmID(ctx, q)
	if err != nil {
		return 0, "", false
	}
	cfg := func(base, def string) string {
		v, err := s.realmConfig(ctx, q, base, &realmID, def)
		if err != nil {
			return def
		}
		return strings.ToLower(strings.TrimSpace(v))
	}
	if cfg("emby_active_mode", "managed_ea") == "external" {
		return 503, "当前已接入已有 Emby 服，本项目自建媒体库功能已停用", true
	}
	managedURL := cfg("emby_managed_url", "")
	if managedURL != "" &&
		(cfg("emby_managed_enabled", "") != "true" || cfg("emby_managed_reachable", "") != "true") {
		return 503, "分离部署的 EA 尚未连接成功，请先部署 EA 并在后台「服务器」页添加它为后端服", true
	}
	return 0, "", false
}

// PlaybackNode 对齐 mount_health.playback_node（当前服）：
// managed_ea 且已启用 → "ea"；external 且已启用 → "external"；
// 其余 "panel"。读失败由调用方回落 "panel"（端点 _runtime 口径）。
func (s *Service) PlaybackNode(ctx context.Context, q Querier) (string, error) {
	if q == nil {
		q = s.deps.Pool
	}
	realmID, err := s.activeRealmID(ctx, q)
	if err != nil {
		return "", err
	}
	cfg := func(base, def string) string {
		v, err := s.realmConfig(ctx, q, base, &realmID, def)
		if err != nil {
			return def
		}
		return strings.TrimSpace(v)
	}
	mode := cfg("emby_active_mode", "")
	if mode == "managed_ea" &&
		strings.ToLower(cfg("emby_managed_enabled", "false")) == "true" {
		return "ea", nil
	}
	if mode == "external" &&
		strings.ToLower(cfg("emby_external_enabled", "false")) == "true" {
		return "external", nil
	}
	return "panel", nil
}
