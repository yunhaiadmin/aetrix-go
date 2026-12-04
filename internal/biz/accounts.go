package biz

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是 S2 的账号与判定层：web_users 全行视图、usernames 撞名
// 口径、subscriptions/realms/teams/entitlements 的只读判定、
// devices 的配置直查、白名单身份（codes 口径）与 _user_out 组装。
// 判定口径逐条对齐 Python 现行实现；Python 的进程内缓存
// （realms 快照 60s、entitlements 60s）不带——行为等价、仅陈旧
// 窗口差（对拍夹具双边冷进程无感），见规格 §14。

// pyISO 对齐 Python datetime.isoformat()（timespec=auto：微秒
// 非零时带 6 位小数，否则到秒；naive 无时区后缀）。
func pyISO(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		return fmt.Sprintf("%s.%06d", base, us)
	}
	return base
}

func pyISOPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return pyISO(*t)
}

// truncRunes 按 Python str[:n] 切片口径截断（码点数）。
func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// ---- web_users 全行视图 ----

type fullUser struct {
	webUser
	Email           string
	PasswordHash    string
	PublicID        *string
	ParentUserID    *int64
	EmbyUsername    string
	RegisterChannel string
	CreatedAt       *time.Time
	LastLoginAt     *time.Time
}

const fullUserCols = `id, username, is_active, is_staff, admin_role, token_version,
	telegram_id, tg_notify_seek, email, password_hash, public_id, parent_user_id,
	emby_username, register_channel, created_at, last_login_at`

func scanFullUser(row interface{ Scan(dest ...any) error }) (*fullUser, error) {
	u := &fullUser{}
	var role, email, pwHash, publicID, embyName, regCh *string
	// is_active/is_staff 生产可空无默认：Python ORM 有 default
	// 从不落空，但旁路写入（如早期团队成员建号漏列）可能落
	// NULL。指针中转扫，NULL 按 Python falsy 语义落 false
	//（is_active NULL = 账号禁用、is_staff NULL = 非管理员），
	// 不再让整行扫描失败把用户当不存在。
	var isActive, isStaff *bool
	err := row.Scan(&u.ID, &u.Username, &isActive, &isStaff, &role,
		&u.TokenVersion, &u.TelegramID, &u.TgNotifySeek,
		&email, &pwHash, &publicID, &u.ParentUserID,
		&embyName, &regCh, &u.CreatedAt, &u.LastLoginAt)
	if err != nil {
		return nil, err
	}
	if isActive != nil {
		u.IsActive = *isActive
	}
	if isStaff != nil {
		u.IsStaff = *isStaff
	}
	if role != nil {
		u.AdminRole = *role
	}
	if email != nil {
		u.Email = *email
	}
	if pwHash != nil {
		u.PasswordHash = *pwHash
	}
	u.PublicID = publicID
	if embyName != nil {
		u.EmbyUsername = *embyName
	}
	if regCh != nil {
		u.RegisterChannel = *regCh
	}
	return u, nil
}

func (s *Server) fullUserByID(ctx context.Context, q webauth.Querier, id int64) (*fullUser, error) {
	if q == nil {
		q = s.pool
	}
	return scanFullUser(q.QueryRow(ctx, `SELECT `+fullUserCols+` FROM web_users WHERE id = $1`, id))
}

func (s *Server) fullUserByUsername(ctx context.Context, username string) (*fullUser, error) {
	return scanFullUser(s.pool.QueryRow(ctx,
		`SELECT `+fullUserCols+` FROM web_users WHERE username = $1`, username))
}

// wrapWebUser 把 fullUser 收成鉴权用的 webUser 视图。
func (u *fullUser) web() *webUser { return &u.webUser }

// ---- usernames.py（大小写不敏感撞名，全站唯一口径） ----

func ciKey(username string) string {
	return strings.ToLower(webauth.PyStrip(username))
}

// findUsersByUsernameCI 对齐 usernames.find_users_by_username_ci：
// lower(username) == key（可选连带 emby_username），id 升序。
// 只回 id 集（S2 消费点只需存在性/首个）。
func (s *Server) findUserIDsByUsernameCI(ctx context.Context, q webauth.Querier, username string, includeEmby bool, excludeUserID *int64) ([]int64, error) {
	key := ciKey(username)
	if key == "" {
		return nil, nil
	}
	if q == nil {
		q = s.pool
	}
	sql := `SELECT id FROM web_users WHERE lower(username) = $1`
	if includeEmby {
		sql = `SELECT id FROM web_users WHERE (lower(username) = $1 OR lower(emby_username) = $1)`
	}
	args := []any{key}
	if excludeUserID != nil {
		sql += ` AND id != $2`
		args = append(args, *excludeUserID)
	}
	sql += ` ORDER BY id ASC`
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// usernameConflict 对齐 usernames.username_conflict：含接线名的
// 首个命中 id（无 → 0）。
func (s *Server) usernameConflict(ctx context.Context, q webauth.Querier, username string, excludeUserID *int64) (int64, error) {
	ids, err := s.findUserIDsByUsernameCI(ctx, q, username, true, excludeUserID)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	return ids[0], nil
}

// ---- 配置直查（subscriptions._config_value / devices._config_*） ----

// configValueDirect 对齐 subscriptions._config_value：直查行值，
// 无行 → nil（不走热读缓存、无 env 接管）。
func (s *Server) configValueDirect(ctx context.Context, q webauth.Querier, key string) (*string, error) {
	if q == nil {
		q = s.pool
	}
	var v *string
	err := q.QueryRow(ctx, `SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}

// configIntDirect 对齐 devices._config_int：行不存在/值为空 →
// 默认；int() 解析失败 → 默认；解析成功原样返回（不钳制）。
// Python int 无界：超大值以 ±2^62 哨兵等价（比较语义不变）。
func (s *Server) configIntDirect(ctx context.Context, q webauth.Querier, key string, def int64) int64 {
	v, err := s.configValueDirect(ctx, q, key)
	if err != nil || v == nil || webauth.PyStrip(*v) == "" {
		return def
	}
	bi, ok := new(big.Int).SetString(strings.ReplaceAll(webauth.PyStrip(*v), "_", ""), 10)
	if !ok {
		// Python int() 还认正负号与首尾空白（已 strip）；SetString
		// 对 "+5" 不认，补一手。
		if n, ok2 := webauth.PyIntFromString(*v); ok2 {
			return n
		}
		return def
	}
	if !bi.IsInt64() {
		if bi.Sign() < 0 {
			return -1 << 62
		}
		return 1 << 62
	}
	return bi.Int64()
}

// configBoolDirect 对齐 devices._config_bool：行不存在 → 默认；
// 行存在但值为空串 → 默认；值是 NULL 时 Python 走 str(None) =
// "None" → 不在真值集 → False（不回默认）；其余按真值集
// {1,true,yes,on}（去空白小写）。
func (s *Server) configBoolDirect(ctx context.Context, q webauth.Querier, key string, def bool) bool {
	if q == nil {
		q = s.pool
	}
	var v *string
	err := q.QueryRow(ctx, `SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil {
		return def
	}
	if v == nil {
		return false
	}
	t := webauth.PyStrip(*v)
	if t == "" {
		return def
	}
	switch strings.ToLower(t) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// deviceLimit 对齐 devices.device_limit：max(config, 0)。
func (s *Server) deviceLimit(ctx context.Context, q webauth.Querier) int64 {
	if n := s.configIntDirect(ctx, q, "device_limit_per_user", 0); n > 0 {
		return n
	}
	return 0
}

// deviceAutoEvict 对齐 devices.device_auto_evict。
func (s *Server) deviceAutoEvict(ctx context.Context, q webauth.Querier) bool {
	return s.configBoolDirect(ctx, q, "device_limit_auto_evict", false)
}

// ---- realms（realms.py 只读面） ----

type realmRow struct {
	ID            int64
	Name          string
	Slug          string
	AllowDownload *bool
	IsActive      bool
	SortOrder     int64
}

const realmCols = `id, name, slug, allow_download, is_active, sort_order`

func scanRealm(row interface{ Scan(dest ...any) error }) (*realmRow, error) {
	r := &realmRow{}
	var name, slug *string
	err := row.Scan(&r.ID, &name, &slug, &r.AllowDownload, &r.IsActive, &r.SortOrder)
	if err != nil {
		return nil, err
	}
	if name != nil {
		r.Name = *name
	}
	if slug != nil {
		r.Slug = *slug
	}
	return r, nil
}

// listRealms 对齐 realms.list_realms（order sort_order, id）。
func (s *Server) listRealms(ctx context.Context, q webauth.Querier, includeDisabled bool) ([]*realmRow, error) {
	if q == nil {
		q = s.pool
	}
	sql := `SELECT ` + realmCols + ` FROM server_realms`
	if !includeDisabled {
		sql += ` WHERE is_active IS TRUE`
	}
	sql += ` ORDER BY sort_order, id`
	rows, err := q.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*realmRow
	for rows.Next() {
		r, err := scanRealm(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) realmByID(ctx context.Context, q webauth.Querier, id int64) (*realmRow, error) {
	if q == nil {
		q = s.pool
	}
	r, err := scanRealm(q.QueryRow(ctx, `SELECT `+realmCols+` FROM server_realms WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return r, err
}

// legacyRealmID 对齐 realms.legacy_realm_id（id 最小者，无 → 0）。
func (s *Server) legacyRealmID(ctx context.Context, q webauth.Querier) (int64, error) {
	if q == nil {
		q = s.pool
	}
	var id *int64
	err := q.QueryRow(ctx, `SELECT id FROM server_realms ORDER BY id ASC LIMIT 1`).Scan(&id)
	if err == pgx.ErrNoRows || id == nil {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return *id, nil
}

// ensureDefaultRealm 对齐 realms.ensure_default_realm：无服时建
// 「默认服」并提交（读路径带写，与 Python 同形）。q 须可写连接
// （池）；在事务内调用时 Python 亦是独立 commit 语义近似——S2
// 消费点均在事务外。
func (s *Server) ensureDefaultRealm(ctx context.Context) (int64, error) {
	id, err := s.legacyRealmID(ctx, nil)
	if err != nil || id != 0 {
		return id, err
	}
	err = s.pool.QueryRow(ctx,
		`INSERT INTO server_realms (name, slug, url, description, is_active, sort_order, created_at, updated_at)
		 VALUES ('默认服', 'main', '', '首次启动自动创建；可改名，也可以再添加更多服', true, 0, $1, $1)
		 RETURNING id`, webauth.NowWall()).Scan(&id)
	return id, err
}

// activeRealmID 对齐 realms.active_realm_id：配置 active_realm_id
// （strip 后全为数字才用）指向且 is_active 的服，否则默认服
// （无服时创建）。返回 int（Python 恒有值）。
func (s *Server) activeRealmID(ctx context.Context, q webauth.Querier) (int64, error) {
	v, err := s.configValueDirect(ctx, q, "active_realm_id")
	if err != nil {
		return 0, err
	}
	if v != nil {
		t := webauth.PyStrip(*v)
		allDigits := t != ""
		for _, c := range t {
			if !unicode.IsDigit(c) {
				allDigits = false
				break
			}
		}
		if allDigits {
			if id, ok := webauth.PyIntFromString(t); ok {
				r, err := s.realmByID(ctx, q, id)
				if err != nil {
					return 0, err
				}
				if r != nil && r.IsActive {
					return r.ID, nil
				}
			}
		}
	}
	return s.ensureDefaultRealm(ctx)
}

// scopedRealmID 对齐 subscriptions._scoped_realm_id：进程级解析
// 器未装（面板进程）→ 回落 active_realm_id；异常 → 0（不过滤）。
func (s *Server) scopedRealmID(ctx context.Context, q webauth.Querier) int64 {
	id, err := s.activeRealmID(ctx, q)
	if err != nil {
		s.log.Warn("resolve active realm failed, unfiltered", "error", err)
		return 0
	}
	return id
}

// downloadPolicyOf 对齐 realms.download_policy_of（快照直查）。
func (s *Server) downloadPolicyOf(ctx context.Context, q webauth.Querier, realmID int64) (*bool, error) {
	if realmID == 0 {
		return nil, nil
	}
	r, err := s.realmByID(ctx, q, realmID)
	if err != nil || r == nil {
		return nil, err
	}
	return r.AllowDownload, nil
}

// ---- subscriptions 判定（subscriptions.py） ----

// hasActiveSubscription 对齐 subscriptions.has_active_subscription：
// status='active' 且 end_date > now；realmID 非 0 时按服过滤。
// resolve 口径（不回落面板服）：realmID 传 0 = 不过滤。
func (s *Server) hasActiveSubscription(ctx context.Context, q webauth.Querier, userID, realmID int64) (bool, error) {
	if q == nil {
		q = s.pool
	}
	var found bool
	sql := `SELECT EXISTS(SELECT 1 FROM user_subscriptions
		WHERE user_id = $1 AND status = 'active' AND end_date > $2`
	args := []any{userID, webauth.NowWall()}
	if realmID != 0 {
		sql += ` AND realm_id = $3`
		args = append(args, realmID)
	}
	sql += `)`
	err := q.QueryRow(ctx, sql, args...).Scan(&found)
	return found, err
}

type subscriptionRow struct {
	ID        int64
	UserID    int64
	PlanID    int64
	RealmID   *int64
	StartDate *time.Time
	EndDate   *time.Time
	Status    string
	AutoRenew bool
}

const subscriptionCols = `id, user_id, plan_id, realm_id, start_date, end_date, status, auto_renew`

func scanSubscription(row interface{ Scan(dest ...any) error }) (*subscriptionRow, error) {
	sub := &subscriptionRow{}
	var status *string
	// auto_renew 可空（审计 R2）：指针中转扫，NULL 按 Python
	// falsy 落 false——曾扫进普通 bool，NULL 行账号卡/订阅读面
	// 整单 500（生产已实爆）。
	var autoRenew *bool
	err := row.Scan(&sub.ID, &sub.UserID, &sub.PlanID, &sub.RealmID,
		&sub.StartDate, &sub.EndDate, &status, &autoRenew)
	if err != nil {
		return nil, err
	}
	if status != nil {
		sub.Status = *status
	}
	if autoRenew != nil {
		sub.AutoRenew = *autoRenew
	}
	return sub, nil
}

// activeSubscription 对齐 subscriptions.active_subscription：
// 生效中订阅按 end_date desc 首行。
func (s *Server) activeSubscription(ctx context.Context, q webauth.Querier, userID, realmID int64) (*subscriptionRow, error) {
	if q == nil {
		q = s.pool
	}
	sql := `SELECT ` + subscriptionCols + ` FROM user_subscriptions
		WHERE user_id = $1 AND status = 'active' AND end_date > $2`
	args := []any{userID, webauth.NowWall()}
	if realmID != 0 {
		sql += ` AND realm_id = $3`
		args = append(args, realmID)
	}
	sql += ` ORDER BY end_date DESC LIMIT 1`
	sub, err := scanSubscription(q.QueryRow(ctx, sql, args...))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return sub, err
}

// latestSubscription 对齐 user_grants 的 latest_subscription 取法
// （该用户该服 end_date desc 首行，不限状态）。
func (s *Server) latestSubscription(ctx context.Context, q webauth.Querier, userID, realmID int64) (*subscriptionRow, error) {
	if q == nil {
		q = s.pool
	}
	sub, err := scanSubscription(q.QueryRow(ctx,
		`SELECT `+subscriptionCols+` FROM user_subscriptions
		 WHERE user_id = $1 AND realm_id = $2 ORDER BY end_date DESC LIMIT 1`,
		userID, realmID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return sub, err
}

// subscriptionRequired 对齐 subscriptions.subscription_required：
// 配置缺失/空 → True，否则 strip+lower == "true"。
func (s *Server) subscriptionRequired(ctx context.Context, q webauth.Querier) (bool, error) {
	v, err := s.configValueDirect(ctx, q, "subscription_required")
	if err != nil {
		return true, err
	}
	if v == nil || webauth.PyStrip(*v) == "" {
		return true, nil
	}
	return strings.ToLower(webauth.PyStrip(*v)) == "true", nil
}

// gateMessage 对齐 subscriptions.gate_message。
func (s *Server) gateMessage(ctx context.Context, q webauth.Querier) string {
	v, err := s.configValueDirect(ctx, q, "subscription_gate_message")
	if err == nil && v != nil {
		if t := webauth.PyStrip(*v); t != "" {
			return t
		}
	}
	return "需要有效的会员订阅才能播放，请先开通会员"
}

// getUserTeam 对齐 teams.get_user_team（DV-78 回改，与
// econGetUserTeam 同形）：两步法团长优先——①团长：未解散团队
// id DESC 首行；②成员：先取成员行，再查团队，团队不存在或
// dissolved → 无。返回 (teamID, role)；无 → (0, "")。
func (s *Server) getUserTeam(ctx context.Context, q webauth.Querier, userID int64) (int64, string, error) {
	if q == nil {
		q = s.pool
	}
	var ownedID *int64
	err := q.QueryRow(ctx,
		`SELECT id FROM teams WHERE owner_id = $1 AND status != 'dissolved'
		 ORDER BY id DESC LIMIT 1`, userID).Scan(&ownedID)
	if err != nil && err != pgx.ErrNoRows {
		return 0, "", err
	}
	if ownedID != nil {
		return *ownedID, "owner", nil
	}
	var teamID *int64
	var role *string
	err = q.QueryRow(ctx,
		`SELECT team_id, role FROM team_members WHERE user_id = $1`, userID).
		Scan(&teamID, &role)
	if err == pgx.ErrNoRows {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	if teamID == nil {
		return 0, "", nil
	}
	var teamStatus *string
	err = q.QueryRow(ctx,
		`SELECT status FROM teams WHERE id = $1`, *teamID).Scan(&teamStatus)
	if err == pgx.ErrNoRows {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	if teamStatus != nil && *teamStatus == "dissolved" {
		return 0, "", nil
	}
	r := ""
	if role != nil {
		r = *role
	}
	return *teamID, r, nil
}

// playEligibleTeam 对齐 teams.play_eligible_team：团队 status =
// 'active' 且 plan_expires_at 非空且 > now 才算。返回 team id。
func (s *Server) playEligibleTeam(ctx context.Context, q webauth.Querier, userID int64) (int64, error) {
	teamID, _, err := s.getUserTeam(ctx, q, userID)
	if err != nil || teamID == 0 {
		return 0, err
	}
	if q == nil {
		q = s.pool
	}
	var status *string
	var expires *time.Time
	err = q.QueryRow(ctx, `SELECT status, plan_expires_at FROM teams WHERE id = $1`, teamID).Scan(&status, &expires)
	if err != nil {
		return 0, err
	}
	if status == nil || *status != "active" {
		return 0, nil
	}
	if expires == nil || !expires.After(webauth.NowWall()) {
		return 0, nil
	}
	return teamID, nil
}

// viewGrant 对齐 subscriptions.view_grant：scoped 服订阅或团队
// 资格任一成立。
func (s *Server) viewGrant(ctx context.Context, q webauth.Querier, userID, realmID int64) (bool, error) {
	target := realmID
	if target == 0 {
		target = s.scopedRealmID(ctx, q)
	}
	ok, err := s.hasActiveSubscription(ctx, q, userID, target)
	if err != nil || ok {
		return ok, err
	}
	team, err := s.playEligibleTeam(ctx, q, userID)
	return team != 0, err
}

// canPlay 对齐 subscriptions.can_play（staff/付费墙关/团队/订阅/
// 子账号权益链）。
func (s *Server) canPlay(ctx context.Context, q webauth.Querier, user *fullUser, realmID int64) (bool, error) {
	if user.IsStaff {
		return true, nil
	}
	required, err := s.subscriptionRequired(ctx, q)
	if err != nil {
		return false, err
	}
	if !required {
		return true, nil
	}
	team, err := s.playEligibleTeam(ctx, q, user.ID)
	if err != nil {
		return false, err
	}
	if team != 0 {
		return true, nil
	}
	effID := s.effectiveUserID(ctx, q, user)
	ok, err := s.hasActiveSubscription(ctx, q, effID, realmID)
	if err != nil || !ok {
		return ok, err
	}
	if isSubAccount(user) {
		limit := s.subAccountLimit(ctx, q, user)
		return limit > 0, nil
	}
	return true, nil
}

// downloadAllowed 对齐 subscriptions.download_allowed。
func (s *Server) downloadAllowed(ctx context.Context, q webauth.Querier, realmID int64) (bool, error) {
	v, err := s.configValueDirect(ctx, q, "allow_download")
	if err != nil {
		return false, err
	}
	globalAllowed := true
	if v != nil && webauth.PyStrip(*v) != "" {
		globalAllowed = strings.ToLower(webauth.PyStrip(*v)) == "true"
	}
	if !globalAllowed {
		return false, nil
	}
	target := realmID
	if target == 0 {
		target = s.scopedRealmID(ctx, q)
	}
	policy, err := s.downloadPolicyOf(ctx, q, target)
	if err != nil {
		return false, err
	}
	if policy != nil {
		return *policy, nil
	}
	return true, nil
}

// ---- entitlements（entitlements.py 只读面） ----

var entitlementSpecs = map[string]struct {
	typ    string
	min    int64
	max    int64
	maxLen int
}{
	"media_seek_monthly_limit": {min: 1, max: 1000},
	"concurrent_streams":       {min: 1, max: 20},
	"monthly_traffic_bytes":    {min: 1, max: 1125899906842624},
	"sub_account_limit":        {min: 0, max: 20},
	"line_category":            {typ: "str", maxLen: 80},
}

// parseEntitlements 对齐 entitlements.parse_entitlements：raw 须
// 为 JSON 对象（biz 以已解码形态传入：*PyObj 或 map），未登记键
// 与非法值逐项剔除；int 键须真 int（bool 不算）；str 键归一为
// strip 后值。返回值 map[string]any（int64 或 string）。
func parseEntitlements(raw any) map[string]any {
	out := map[string]any{}
	obj, ok := raw.(*PyObj)
	if !ok || obj == nil {
		return out
	}
	for _, key := range obj.Keys {
		spec, known := entitlementSpecs[key]
		if !known {
			continue
		}
		value := obj.Vals[key]
		if spec.typ == "str" {
			str, ok := value.(string)
			if !ok {
				continue
			}
			trimmed := webauth.PyStrip(str)
			if n := utf8.RuneCountInString(trimmed); n < 1 || n > spec.maxLen {
				continue
			}
			out[key] = trimmed
			continue
		}
		num, isNum := value.(PyNum)
		if !isNum {
			continue
		}
		n, ok := num.Int64()
		if !ok {
			continue
		}
		// 真 int 判定：字面量不得带小数/指数（Python isinstance
		// (int) 对 JSON 解出的 float 不成立；json 解码后 2.0 是
		// float → 非法剔除）。PyNum.Raw 保字面：含 . 或 e 即非 int。
		if strings.ContainsAny(num.Raw, ".eE") {
			continue
		}
		if n < spec.min || n > spec.max {
			continue
		}
		out[key] = n
	}
	return out
}

// planEntitlements 读套餐行 entitlements JSON 并归一（套餐不存
// 在 → 空）。entitlements 列在 PG 里是 json/jsonb 类型时 pgx 以
// []byte 给出——用 ParsePyJSON 解码保持数值字面形态。
func (s *Server) planEntitlements(ctx context.Context, q webauth.Querier, planID int64) (map[string]any, error) {
	if q == nil {
		q = s.pool
	}
	var raw []byte
	err := q.QueryRow(ctx, `SELECT entitlements FROM subscription_plans WHERE id = $1`, planID).Scan(&raw)
	if err == pgx.ErrNoRows {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	v, jerr := ParsePyJSON(raw)
	if jerr != nil {
		return map[string]any{}, nil
	}
	return parseEntitlements(v), nil
}

// userEntitlement 对齐 entitlements.get_user_entitlement（int
// 键）：当前套餐（active_subscription 口径）声明值；无 → nil。
// key 未登记或为 str 键时 Python 抛 KeyError——Go 侧调用方只传
// 已登记 int 键，未登记按 nil 处理（消费点均为内部常量）。
func (s *Server) userEntitlement(ctx context.Context, q webauth.Querier, userID int64, key string) (*int64, error) {
	sub, err := s.activeSubscription(ctx, q, userID, 0)
	if err != nil || sub == nil {
		return nil, err
	}
	ents, err := s.planEntitlements(ctx, q, sub.PlanID)
	if err != nil {
		return nil, err
	}
	if v, ok := ents[key].(int64); ok {
		return &v, nil
	}
	return nil, nil
}

// ---- realms.stats（realms.py stats） ----

// realmStats 对齐 realms.stats：计数全部走 SQL 聚合。
func (s *Server) realmStats(ctx context.Context, q webauth.Querier, realmID int64) (*PyObj, error) {
	if q == nil {
		q = s.pool
	}
	now := webauth.NowWall()
	rows, err := q.Query(ctx,
		`SELECT id, is_enabled FROM emby_libraries WHERE realm_id = $1`, realmID)
	if err != nil {
		return nil, err
	}
	var libIDs []int64
	enabledLibs := 0
	for rows.Next() {
		var id int64
		var enabled *bool
		if err := rows.Scan(&id, &enabled); err != nil {
			rows.Close()
			return nil, err
		}
		libIDs = append(libIDs, id)
		// is_enabled 可空口径：NULL 按 falsy 落 false（R7 硬化）。
		if enabled != nil && *enabled {
			enabledLibs++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var itemCount int64
	if len(libIDs) > 0 {
		sql := `SELECT count(id) FROM emby_items WHERE library_id = ANY($1) AND merged_into_id IS NULL`
		if softDeleteEnabled() {
			sql += ` AND deleted_at IS NULL`
		}
		if err := q.QueryRow(ctx, sql, libIDs).Scan(&itemCount); err != nil {
			return nil, err
		}
	}
	planRows, err := q.Query(ctx,
		`SELECT id FROM subscription_plans WHERE realm_id = $1`, realmID)
	if err != nil {
		return nil, err
	}
	var planIDs []any
	for planRows.Next() {
		var id int64
		if err := planRows.Scan(&id); err != nil {
			planRows.Close()
			return nil, err
		}
		planIDs = append(planIDs, id)
	}
	planRows.Close()
	if err := planRows.Err(); err != nil {
		return nil, err
	}
	if planIDs == nil {
		planIDs = []any{}
	}
	var activeSubs, expiring, subscribers, mounts, pendingRequests int64
	err = q.QueryRow(ctx,
		`SELECT
			(SELECT count(id) FROM user_subscriptions WHERE realm_id = $1 AND status = 'active' AND end_date > $2),
			(SELECT count(id) FROM user_subscriptions WHERE realm_id = $1 AND status = 'active' AND end_date > $2 AND end_date <= $3),
			(SELECT count(DISTINCT user_id) FROM user_subscriptions WHERE realm_id = $1 AND status = 'active' AND end_date > $2),
			(SELECT count(id) FROM storage_mounts WHERE realm_id = $1),
			(SELECT count(id) FROM movie_requests WHERE realm_id = $1 AND status = 'pending')`,
		realmID, now, now.Add(7*24*time.Hour)).Scan(
		&activeSubs, &expiring, &subscribers, &mounts, &pendingRequests)
	if err != nil {
		return nil, err
	}
	nodeRows, err := q.Query(ctx,
		`SELECT last_check_ok FROM remote_servers WHERE realm_id = $1 AND kind = 'ea'`, realmID)
	if err != nil {
		return nil, err
	}
	nodes, nodesOnline := 0, 0
	for nodeRows.Next() {
		var ok *bool
		if err := nodeRows.Scan(&ok); err != nil {
			nodeRows.Close()
			return nil, err
		}
		nodes++
		if ok != nil && *ok {
			nodesOnline++
		}
	}
	nodeRows.Close()
	if err := nodeRows.Err(); err != nil {
		return nil, err
	}
	out := newPyObj()
	out.Set("libraries", int64(len(libIDs)))
	out.Set("enabled_libraries", int64(enabledLibs))
	out.Set("items", itemCount)
	out.Set("mounts", mounts)
	out.Set("plans", int64(len(planIDs)))
	out.Set("plan_ids", planIDs)
	out.Set("active_subscriptions", activeSubs)
	out.Set("expiring_subscriptions", expiring)
	out.Set("subscribers", subscribers)
	out.Set("nodes", int64(nodes))
	out.Set("nodes_online", int64(nodesOnline))
	out.Set("pending_requests", pendingRequests)
	return out, nil
}

// softDeleteEnabled 对齐 emby_server.soft_delete.soft_delete_enabled：
// env MEDIA_SOFT_DELETE（未设时缺省 "1"）strip+lower 在真值集内。
func softDeleteEnabled() bool {
	raw, ok := os.LookupEnv("MEDIA_SOFT_DELETE")
	if !ok {
		raw = "1"
	}
	switch strings.ToLower(webauth.PyStrip(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ---- 白名单身份（codes.py 口径） ----

type whitelistTrace struct {
	codeID        int64
	codeCreatedAt *time.Time
	redeemedAt    *time.Time
}

// whitelistTraces 对齐 codes._whitelist_traces：白名单码（code_type
// =3）的核销痕迹 user_id → (code, redeemed_at)；核销记录为主、
// used_by CSV 兜底（setdefault 先到先得）。
func (s *Server) whitelistTraces(ctx context.Context, q webauth.Querier) (map[int64]*whitelistTrace, error) {
	if q == nil {
		q = s.pool
	}
	rows, err := q.Query(ctx,
		`SELECT id, created_at, used_by FROM registration_codes WHERE code_type = 3`)
	if err != nil {
		return nil, err
	}
	type codeInfo struct {
		createdAt *time.Time
		usedBy    string
	}
	codes := map[int64]*codeInfo{}
	var codeIDs []int64
	for rows.Next() {
		var id int64
		var created *time.Time
		var usedBy *string
		if err := rows.Scan(&id, &created, &usedBy); err != nil {
			rows.Close()
			return nil, err
		}
		ci := &codeInfo{createdAt: created}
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
	found := map[int64]*whitelistTrace{}
	if len(codes) == 0 {
		return found, nil
	}
	rrows, err := q.Query(ctx,
		`SELECT user_id, code_id, created_at FROM code_redemptions
		 WHERE code_kind = 'reg' AND code_id = ANY($1)`, codeIDs)
	if err != nil {
		return nil, err
	}
	for rrows.Next() {
		var uid, cid int64
		var created *time.Time
		if err := rrows.Scan(&uid, &cid, &created); err != nil {
			rrows.Close()
			return nil, err
		}
		if _, dup := found[uid]; !dup {
			found[uid] = &whitelistTrace{codeID: cid, codeCreatedAt: codes[cid].createdAt, redeemedAt: created}
		}
	}
	rrows.Close()
	if err := rrows.Err(); err != nil {
		return nil, err
	}
	for cid, ci := range codes {
		for _, part := range strings.Split(ci.usedBy, ",") {
			part = webauth.PyStrip(part)
			if part == "" || !pyIsDigit(part) {
				continue
			}
			uid, ok := webauth.PyIntFromString(part)
			if !ok {
				// Python int(part) 在 isdigit 为真但不可转时抛
				// ValueError（冒泡）；调用方（_user_out）整体
				// 吞异常回 None，此处以 error 上抛等价。
				return nil, errors.New("whitelist used_by int parse failed")
			}
			if _, dup := found[uid]; !dup {
				found[uid] = &whitelistTrace{codeID: cid, codeCreatedAt: ci.createdAt, redeemedAt: nil}
			}
		}
	}
	return found, nil
}

// pyIsDigit 对齐 Python str.isdigit（Unicode 数字，含上标等）。
func pyIsDigit(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !unicode.IsDigit(c) {
			return false
		}
	}
	return true
}

// whitelistPermanentActive 对齐 codes._whitelist_status 的
// is_permanent_active：存在 status='active' 且 end_date >
// now + 18250 天的订阅。
func (s *Server) whitelistPermanentActive(ctx context.Context, q webauth.Querier, userID int64) (bool, error) {
	if q == nil {
		q = s.pool
	}
	var found bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM user_subscriptions
		 WHERE user_id = $1 AND status = 'active' AND end_date > $2)`,
		userID, webauth.NowWall().Add(18250*24*time.Hour)).Scan(&found)
	return found, err
}

// isWhitelistAccount 对齐 codes.is_whitelist_account。
func (s *Server) isWhitelistAccount(ctx context.Context, q webauth.Querier, userID int64) (bool, error) {
	traces, err := s.whitelistTraces(ctx, q)
	if err != nil {
		return false, err
	}
	if _, ok := traces[userID]; !ok {
		return false, nil
	}
	return s.whitelistPermanentActive(ctx, q, userID)
}

func (s *Server) whitelistSerialFor(ctx context.Context, q webauth.Querier, userID int64) (*int64, error) {
	if q == nil {
		q = s.pool
	}
	var serial *int64
	err := q.QueryRow(ctx,
		`SELECT serial FROM whitelist_serials WHERE user_id = $1`, userID).Scan(&serial)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return serial, err
}

// ensureWhitelistSerials 对齐 codes.ensure_whitelist_serials：
// 自提交、最多 3 轮（撞唯一约束整体回滚重算）。返回
// {user_id: serial}（含此前已分配）。
func (s *Server) ensureWhitelistSerials(ctx context.Context) (map[int64]int64, error) {
	for attempt := 0; attempt < 3; attempt++ {
		done, mapping, err := s.ensureWhitelistSerialsOnce(ctx)
		if err != nil {
			return nil, err
		}
		if done {
			return mapping, nil
		}
	}
	// 三轮未成：返回当前已落库状态。
	return s.whitelistSerialMap(ctx, nil)
}

func (s *Server) whitelistSerialMap(ctx context.Context, q webauth.Querier) (map[int64]int64, error) {
	if q == nil {
		q = s.pool
	}
	rows, err := q.Query(ctx, `SELECT user_id, serial FROM whitelist_serials`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var uid, serial int64
		if err := rows.Scan(&uid, &serial); err != nil {
			return nil, err
		}
		out[uid] = serial
	}
	return out, rows.Err()
}

func (s *Server) ensureWhitelistSerialsOnce(ctx context.Context) (bool, map[int64]int64, error) {
	traces, err := s.whitelistTraces(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	if len(traces) == 0 {
		return true, map[int64]int64{}, nil
	}
	existing, err := s.whitelistSerialMap(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	var missing []int64
	for uid := range traces {
		if _, ok := existing[uid]; !ok {
			missing = append(missing, uid)
		}
	}
	if len(missing) == 0 {
		return true, existing, nil
	}
	// 每人最早核销时间（MIN 聚合）。
	earliest := map[int64]*time.Time{}
	erows, err := s.pool.Query(ctx,
		`SELECT user_id, min(created_at) FROM code_redemptions
		 WHERE code_kind = 'reg' AND code_id IN
		   (SELECT id FROM registration_codes WHERE code_type = 3)
		 GROUP BY user_id`)
	if err != nil {
		return false, nil, err
	}
	for erows.Next() {
		var uid int64
		var first *time.Time
		if err := erows.Scan(&uid, &first); err != nil {
			erows.Close()
			return false, nil, err
		}
		earliest[uid] = first
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return false, nil, err
	}
	sortKey := func(uid int64) (time.Time, int64) {
		tr := traces[uid]
		var when *time.Time
		if e := earliest[uid]; e != nil {
			when = e
		} else if tr.redeemedAt != nil {
			when = tr.redeemedAt
		} else {
			when = tr.codeCreatedAt
		}
		if when == nil {
			return time.Time{}, uid
		}
		return *when, uid
	}
	for i := 0; i < len(missing); i++ {
		for j := i + 1; j < len(missing); j++ {
			wi, ui := sortKey(missing[i])
			wj, uj := sortKey(missing[j])
			if wj.Before(wi) || (wj.Equal(wi) && uj < ui) {
				missing[i], missing[j] = missing[j], missing[i]
			}
		}
	}
	var maxSerial int64
	for _, v := range existing {
		if v > maxSerial {
			maxSerial = v
		}
	}
	next := maxSerial + 1
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback(ctx)
	for _, uid := range missing {
		if _, err := tx.Exec(ctx,
			`INSERT INTO whitelist_serials (user_id, serial, assigned_at) VALUES ($1, $2, $3)`,
			uid, next, webauth.NowWall()); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return false, nil, nil // 撞约束：回滚后重算（下一轮）
			}
			return false, nil, err
		}
		existing[uid] = next
		next++
	}
	if err := tx.Commit(ctx); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return false, nil, nil
		}
		return false, nil, err
	}
	return true, existing, nil
}

// whitelistIdentityPayload 对齐 codes.whitelist_identity_payload。
func (s *Server) whitelistIdentityPayload(ctx context.Context, q webauth.Querier, userID int64) (*PyObj, error) {
	ok, err := s.isWhitelistAccount(ctx, q, userID)
	if err != nil || !ok {
		return nil, err
	}
	serial, err := s.whitelistSerialFor(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	if serial == nil {
		if _, err := s.ensureWhitelistSerials(ctx); err != nil {
			return nil, err
		}
		serial, err = s.whitelistSerialFor(ctx, q, userID)
		if err != nil || serial == nil {
			return nil, err
		}
	}
	out := newPyObj()
	out.Set("serial", *serial)
	out.Set("title", "创世元老")
	out.Set("label", fmt.Sprintf("No.%d", *serial))
	return out, nil
}

// ---- models.new_public_id / 列默认 ----

const publicIDAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// newPublicID 对齐 models.new_public_id：10 位随机、查库防撞、
// 最多 20 次，连续碰撞抛错。
func (s *Server) newPublicID(ctx context.Context, q webauth.Querier) (string, error) {
	if q == nil {
		q = s.pool
	}
	for i := 0; i < 20; i++ {
		var sb strings.Builder
		for j := 0; j < 10; j++ {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(publicIDAlphabet))))
			if err != nil {
				return "", err
			}
			sb.WriteByte(publicIDAlphabet[n.Int64()])
		}
		candidate := sb.String()
		var exists bool
		err := q.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM web_users WHERE public_id = $1)`, candidate).Scan(&exists)
		if err != nil {
			return "", err
		}
		if !exists {
			return candidate, nil
		}
	}
	return "", errors.New("new_public_id: too many collisions")
}

// generatePublicID 对齐 models.generate_public_id（列默认：不查
// 库防撞，撞唯一约束由 DB 兜底）。
func generatePublicID() string {
	var sb strings.Builder
	for j := 0; j < 10; j++ {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(publicIDAlphabet))))
		if err != nil {
			panic(err)
		}
		sb.WriteByte(publicIDAlphabet[n.Int64()])
	}
	return sb.String()
}

// commitWithRetry 对齐 db_retry.retry_write 的 commit 口径：
// attempts=3、base_delay=0.25（0.25→0.5），只对写锁/死锁类
// 错误重试。fn 执行一次完整事务（begin→…→commit），失败可重入。
func commitWithRetry(fn func() error) error {
	var err error
	delay := 250 * time.Millisecond
	for attempt := 0; attempt < 3; attempt++ {
		if err = fn(); err == nil {
			return nil
		}
		if !isRetryableWriteErr(err) || attempt == 2 {
			return err
		}
		time.Sleep(delay)
		delay *= 2
	}
	return err
}

func isRetryableWriteErr(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// 40P01 死锁 / 40001 序列化失败（Python 侧对 PG 只认死锁
		// 族；SQLite 的 database is locked 在 PG 部署下不存在）。
		return pgErr.Code == "40P01" || pgErr.Code == "40001"
	}
	return false
}

// ---- _user_out（emby_portal._user_out） ----

// userOut 对齐 emby_portal._user_out：子账号派生经 sub_accounts
// 有效账号解析（异常按本人处理）；白名单身份异常一律 None。
func (s *Server) userOut(ctx context.Context, q webauth.Querier, user *fullUser) *PyObj {
	if q == nil {
		q = s.pool
	}
	effectiveID := user.ID
	isSub := false
	var parentUsername any
	if isSubAccount(user) {
		isSub = true
		effectiveID = s.effectiveUserID(ctx, q, user)
		parent := s.effectiveUser(ctx, q, user)
		if parent != nil {
			parentUsername = parent.Username
		}
	}
	isVip, err := s.hasActiveSubscription(ctx, q, effectiveID, 0)
	if err != nil {
		isVip = false
	}
	requiresSub, err := s.subscriptionRequired(ctx, q)
	if err != nil {
		requiresSub = false
	}
	download, err := s.downloadAllowed(ctx, q, 0)
	if err != nil {
		download = true
	}
	var whitelist any
	if payload, err := s.whitelistIdentityPayload(ctx, q, user.ID); err == nil && payload != nil {
		whitelist = payload
	}
	out := newPyObj()
	out.Set("id", user.ID)
	if user.PublicID != nil {
		out.Set("public_id", *user.PublicID)
	} else {
		out.Set("public_id", nil)
	}
	out.Set("username", user.Username)
	if user.Email != "" {
		out.Set("email", user.Email)
	} else {
		out.Set("email", nil)
	}
	out.Set("is_vip", isVip)
	out.Set("is_active", user.IsActive)
	out.Set("is_staff", user.IsStaff)
	out.Set("subscription_required", requiresSub)
	out.Set("download_allowed", download)
	out.Set("device_limit", s.deviceLimit(ctx, q))
	out.Set("whitelist_identity", whitelist)
	out.Set("is_sub_account", isSub)
	out.Set("parent_username", parentUsername)
	out.Set("created_at", pyISOPtr(user.CreatedAt))
	return out
}
