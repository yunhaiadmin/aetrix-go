package biz

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是 A1/A3 的服务层：已摘面板开关 env 接管（store 口径）、
// JWT TTL、get_current_user_jwt 的 fullUser 形态、
// _issue_auth_response、网页会话服务（account_security 的会话
// 一半）、设备服务（devices.py）与邮箱验证码/改密落地。

// ---- store.switch_env_value（DV-57 收敛：摘面板表单一事实源
// 在 bizcfg.PanelRemovedSwitches，本包只留委托） ----

// panelRemovedEnvValue 对齐 store.switch_env_value。
func panelRemovedEnvValue(key string) (string, bool) {
	return bizcfg.SwitchEnvValue(key)
}

// configWithEnv 对齐 invitation._get_config：env 接管优先；
// 否则 DB 行值（NULL → 默认；空串原样返回）。
func (s *Server) configWithEnv(ctx context.Context, q webauth.Querier, key, def string) string {
	if v, ok := panelRemovedEnvValue(key); ok {
		return v
	}
	row, err := s.configValueDirect(ctx, q, key)
	if err != nil || row == nil {
		return def
	}
	return *row
}

// boolConfigWithEnv 对齐 invitation._get_bool_config。
func (s *Server) boolConfigWithEnv(ctx context.Context, q webauth.Querier, key string, def bool) bool {
	defStr := "false"
	if def {
		defStr = "true"
	}
	return strings.ToLower(strings.TrimSpace(s.configWithEnv(ctx, q, key, defStr))) == "true"
}

// inviteEnabled 对齐 get_invite_config()["enabled"]（S2 只消费
// enabled；rebate/trial 配置快照归 S7/S4 消费面，见规格 §14）。
func (s *Server) inviteEnabled(ctx context.Context, q webauth.Querier) bool {
	return s.boolConfigWithEnv(ctx, q, "invitation_enabled", true)
}

// ---- JWT TTL（security.py 的 env_int 口径） ----

func (s *Server) accessTokenMinutes() int {
	return webauth.EnvInt(os.Getenv, "ACCESS_TOKEN_EXPIRE_MINUTES", 120)
}

func (s *Server) refreshTokenDays() int {
	return webauth.EnvInt(os.Getenv, "REFRESH_TOKEN_EXPIRE_DAYS", 30)
}

// sessionAbsoluteTTLDays 会话绝对过期天数（SESSION_ABSOLUTE_TTL_DAYS，
// 缺省 14）：refresh 家族自签发时刻起的最长寿命，不随刷新滑动；
// 到期后刷新端点拒绝续发，会话掉线须重新登录。<1 钳为 1。
func (s *Server) sessionAbsoluteTTLDays() int {
	n := webauth.EnvInt(os.Getenv, "SESSION_ABSOLUTE_TTL_DAYS", 14)
	if n < 1 {
		return 1
	}
	return n
}

// sessionAbsoluteExpiresAt 会话绝对到期 = 签发时刻 + 绝对 TTL。
func (s *Server) sessionAbsoluteExpiresAt(issuedAt time.Time) time.Time {
	return issuedAt.Add(time.Duration(s.sessionAbsoluteTTLDays()) * 24 * time.Hour)
}

// refreshTokenTTL 某次签发的 refresh JWT 有效期：不许超过
// refresh 天数与家族绝对到期两者中的较小者（绝对到期为空时只
// 取 refresh 天数）。
func (s *Server) refreshTokenTTL(absoluteExpiresAt time.Time) time.Duration {
	ttl := time.Duration(s.refreshTokenDays()) * 24 * time.Hour
	if !absoluteExpiresAt.IsZero() {
		if remain := time.Until(absoluteExpiresAt); remain < ttl {
			ttl = remain
		}
	}
	return ttl
}

// lockoutConfig 对齐 ratelimit.login_lockout_config（每请求现读）。
func (s *Server) lockoutConfig(ctx context.Context) webauth.LockoutConfig {
	return webauth.LoadLockoutConfig(ctx, s.pool, panelRemovedEnvValue)
}

// clientIPFull 是 ratelimit.client_ip（限流/锁定键用，无回退包装）。
func (s *Server) clientIPFull(r *http.Request) string {
	return webauth.ClientIP(r, s.trustedProxiesEnv())
}

// currentFullUser 对齐 emby_portal.get_current_user_jwt（与
// api/user.get_current_user 同语义），返回 fullUser。
func (s *Server) currentFullUser(ctx context.Context, r *http.Request) (*fullUser, *httpError) {
	token, ok := bearerToken(r)
	if !ok {
		return nil, &httpError{Status: 401, Detail: "未提供认证凭证"}
	}
	payload := s.jwtDecode(token, "access")
	if payload == nil {
		return nil, &httpError{Status: 401, Detail: "无效或已过期的凭证"}
	}
	uid, ok := pyIntLoose(payload["sub"])
	if !ok {
		return nil, &httpError{Status: 401, Detail: "无效或已过期的凭证"}
	}
	user, err := s.fullUserByID(ctx, nil, uid)
	if err != nil {
		return nil, &httpError{Status: 401, Detail: "用户不存在"}
	}
	if !user.IsActive {
		return nil, &httpError{Status: 403, Detail: "用户已被禁用"}
	}
	if werr := s.validator.EnforceFreshness(ctx, payload, user.TokenVersion); werr != nil {
		return nil, &httpError{Status: werr.Status, Detail: werr.Detail}
	}
	return user, nil
}

// issueAuthResponse 对齐 emby_portal._issue_auth_response：一次
// 登录一个 fid 家族；request 非 nil 时登记网页会话并淘汰超限
// 会话（失败不阻塞）。
func (s *Server) issueAuthResponse(ctx context.Context, user *fullUser, r *http.Request) *PyObj {
	fid := webauth.TokenHex(16)
	access := webauth.CreateAccessToken(s.secret, user.ID,
		map[string]any{"username": user.Username}, user.TokenVersion, fid, s.accessTokenMinutes())
	// refresh JWT 有效期不许超过家族绝对到期（签发时刻 + 绝对 TTL）。
	refresh := webauth.CreateRefreshTokenTTL(s.secret, user.ID, user.TokenVersion, fid,
		s.refreshTokenTTL(s.sessionAbsoluteExpiresAt(webauth.NowWall())))
	if r != nil {
		s.recordWebSession(ctx, user, fid, requestUserAgent(r), s.authlogClientIP(r))
		s.evictForNewSession(ctx, user, fid)
	}
	out := newPyObj()
	out.Set("access_token", access)
	out.Set("refresh_token", refresh)
	out.Set("token_type", "bearer")
	out.Set("expires_in", int64(s.accessTokenMinutes()*60))
	out.Set("user", s.userOut(ctx, nil, user))
	return out
}

// ---- 网页会话（account_security 的会话服务） ----

func (s *Server) recordWebSession(ctx context.Context, user *fullUser, fid, userAgent, ip string) {
	if fid == "" {
		return
	}
	defer func() {
		if rec := recover(); rec != nil {
			s.log.Warn("record web session panicked", "user", user.ID, "error", rec)
		}
	}()
	now := webauth.NowWall()
	var existingID int64
	var createdAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT id, created_at FROM user_web_sessions WHERE user_id = $1 AND fid = $2`,
		user.ID, fid).Scan(&existingID, &createdAt)
	if err == nil {
		// 已有行：到期按签发时刻 + 绝对 TTL（不随记录滑动）；
		// created_at 为空的旧行以当前时间为签发起算。
		issuedAt := now
		if createdAt != nil {
			issuedAt = *createdAt
		}
		if _, err := s.pool.Exec(ctx,
			`UPDATE user_web_sessions SET last_seen_at = $3, expires_at = $4 WHERE id = $1 AND user_id = $2`,
			existingID, user.ID, now, s.sessionAbsoluteExpiresAt(issuedAt)); err != nil {
			s.log.Warn("record web session refresh failed", "user", user.ID, "error", err)
		}
		return
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO user_web_sessions
			(user_id, fid, user_agent, ip, created_at, last_seen_at, expires_at, token_version, locked)
		 VALUES ($1, $2, $3, $4, $5, $5, $6, $7, false)`,
		user.ID, fid,
		emptyToNil(truncRunes(userAgent, 300)),
		emptyToNil(truncRunes(ip, 64)),
		now, s.sessionAbsoluteExpiresAt(now), user.TokenVersion); err != nil {
		s.log.Warn("record web session failed", "user", user.ID, "error", err)
	}
}

func (s *Server) touchWebSession(ctx context.Context, userID int64, fid string) {
	if fid == "" {
		return
	}
	now := webauth.NowWall()
	// 到期按签发时刻 + 绝对 TTL：只刷新 last_seen_at，不滑动 expires_at。
	// 无行不建行（hRefresh 的绝对过期检查负责建行）；
	// created_at 为空的旧行以当前时间为签发起算。
	var createdAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT created_at FROM user_web_sessions WHERE user_id = $1 AND fid = $2`,
		userID, fid).Scan(&createdAt)
	if err != nil {
		return
	}
	issuedAt := now
	if createdAt != nil {
		issuedAt = *createdAt
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE user_web_sessions SET last_seen_at = $3, expires_at = $4
		 WHERE user_id = $1 AND fid = $2`, userID, fid, now, s.sessionAbsoluteExpiresAt(issuedAt)); err != nil {
		s.log.Warn("touch web session failed", "user", userID, "error", err)
	}
}

// webSessionAbsoluteExpiry 查某 refresh 家族的绝对到期时间：
// 有行 → created_at + 绝对 TTL；无行 → 按 recordWebSession 建一行
// （签发时间未知，以当前时间为签发起算）；created_at 为空的旧行
// 回填为当前时间。DB 异常返回 ok=false（调用方按凭证校验失败
// 处理，与 IsFamilyRevoked 异常口径一致）。
func (s *Server) webSessionAbsoluteExpiry(ctx context.Context, user *fullUser, fid string, r *http.Request) (time.Time, bool) {
	now := webauth.NowWall()
	var createdAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT created_at FROM user_web_sessions WHERE user_id = $1 AND fid = $2`,
		user.ID, fid).Scan(&createdAt)
	switch {
	case err == nil:
		if createdAt == nil {
			if _, err := s.pool.Exec(ctx,
				`UPDATE user_web_sessions SET created_at = $2 WHERE user_id = $1 AND fid = $3`,
				user.ID, now, fid); err != nil {
				return time.Time{}, false
			}
			return s.sessionAbsoluteExpiresAt(now), true
		}
		return s.sessionAbsoluteExpiresAt(*createdAt), true
	case errors.Is(err, pgx.ErrNoRows):
		s.recordWebSession(ctx, user, fid, requestUserAgent(r), s.authlogClientIP(r))
		var created2 *time.Time
		if err := s.pool.QueryRow(ctx,
			`SELECT created_at FROM user_web_sessions WHERE user_id = $1 AND fid = $2`,
			user.ID, fid).Scan(&created2); err != nil || created2 == nil {
			return time.Time{}, false
		}
		return s.sessionAbsoluteExpiresAt(*created2), true
	default:
		return time.Time{}, false
	}
}

func (s *Server) clearWebSessions(ctx context.Context, userID int64) {
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM user_web_sessions WHERE user_id = $1`, userID); err != nil {
		s.log.Warn("clear web sessions failed", "user", userID, "error", err)
	}
}

// pruneStaleWebSessions 对齐 _prune_stale_web_sessions：过期 /
// token_version 不符 / 家族已吊销的行删掉；吊销查询异常不剪。
func (s *Server) pruneStaleWebSessions(ctx context.Context, user *fullUser) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, fid, expires_at, token_version FROM user_web_sessions WHERE user_id = $1`,
		user.ID)
	if err != nil {
		return
	}
	type sessRow struct {
		id      int64
		fid     string
		expires *time.Time
		tv      int64
	}
	var all []sessRow
	for rows.Next() {
		var sr sessRow
		var fid *string
		var tv *int64
		if err := rows.Scan(&sr.id, &fid, &sr.expires, &tv); err != nil {
			rows.Close()
			return
		}
		if fid != nil {
			sr.fid = *fid
		}
		if tv != nil {
			sr.tv = *tv
		}
		all = append(all, sr)
	}
	rows.Close()
	if rows.Err() != nil {
		return
	}
	now := webauth.NowWall()
	var stale []int64
	for _, sr := range all {
		staleRow := (sr.expires != nil && sr.expires.Before(now)) || sr.tv != user.TokenVersion
		if !staleRow && sr.fid != "" {
			revoked, err := s.validator.IsFamilyRevoked(ctx, sr.fid)
			if err == nil && revoked {
				staleRow = true
			}
		}
		if staleRow {
			stale = append(stale, sr.id)
		}
	}
	if len(stale) > 0 {
		if _, err := s.pool.Exec(ctx,
			`DELETE FROM user_web_sessions WHERE id = ANY($1)`, stale); err != nil {
			s.log.Warn("prune web sessions failed", "user", user.ID, "error", err)
		}
	}
}

// ---- 设备服务（devices.py） ----

type deviceRow struct {
	DeviceID    string
	Name        *string
	Client      *string
	AppVersion  *string
	IP          *string
	IsBlocked   bool
	Locked      bool
	FirstSeenAt *time.Time
	LastSeenAt  *time.Time
}

const deviceCols = `device_id, name, client, app_version, ip, is_blocked, locked, first_seen_at, last_seen_at`

func scanDevice(row interface{ Scan(dest ...any) error }) (*deviceRow, error) {
	d := &deviceRow{}
	// is_blocked/locked 可空口径：指针中转扫，NULL 按 Python
	// falsy 语义落 false，不让存量 NULL 行整行扫失败（L-056）。
	var isBlocked, locked *bool
	err := row.Scan(&d.DeviceID, &d.Name, &d.Client, &d.AppVersion, &d.IP,
		&isBlocked, &locked, &d.FirstSeenAt, &d.LastSeenAt)
	if err != nil {
		return d, err
	}
	if isBlocked != nil {
		d.IsBlocked = *isBlocked
	}
	if locked != nil {
		d.Locked = *locked
	}
	return d, nil
}

// listDevices 对齐 devices.list_devices（last_seen_at desc，
// PG DESC 默认 NULLS FIRST）。
func (s *Server) listDevices(ctx context.Context, q webauth.Querier, userID int64) ([]*deviceRow, error) {
	if q == nil {
		q = s.pool
	}
	rows, err := q.Query(ctx,
		`SELECT `+deviceCols+` FROM user_devices WHERE user_id = $1 ORDER BY last_seen_at DESC`,
		userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*deviceRow
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// deviceDTO 对齐 devices.device_dto。
func deviceDTO(d *deviceRow) *PyObj {
	out := newPyObj()
	out.Set("device_id", d.DeviceID)
	out.Set("name", strPtrOrNil(d.Name))
	out.Set("client", strPtrOrNil(d.Client))
	out.Set("app_version", strPtrOrNil(d.AppVersion))
	out.Set("ip", strPtrOrNil(d.IP))
	out.Set("is_blocked", d.IsBlocked)
	out.Set("first_seen_at", pyISOPtr(d.FirstSeenAt))
	out.Set("last_seen_at", pyISOPtr(d.LastSeenAt))
	return out
}

func strPtrOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// activeDevices 对齐 devices.active_devices（未封禁且 30 天内
// 活跃；last_seen 为空算活跃）。
func (s *Server) activeDevices(ctx context.Context, q webauth.Querier, userID int64) ([]*deviceRow, error) {
	all, err := s.listDevices(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	cutoff := webauth.NowWall().Add(-30 * 24 * time.Hour)
	var out []*deviceRow
	for _, d := range all {
		if d.IsBlocked {
			continue
		}
		if d.LastSeenAt == nil || !d.LastSeenAt.Before(cutoff) {
			out = append(out, d)
		}
	}
	return out, nil
}

// removeDevice 对齐 devices.remove_device：先（可选）吊销该
// 设备全部 emby 令牌，再删行。q 为空时自带事务并提交；传入
// 事务时不提交（调用方负责）。
func (s *Server) removeDevice(ctx context.Context, q webauth.Querier, userID int64, deviceID string, revokeTokens bool) (bool, error) {
	var tx pgx.Tx
	if q == nil {
		var err error
		tx, err = s.pool.Begin(ctx)
		if err != nil {
			return false, err
		}
		defer tx.Rollback(ctx)
		q = tx
	}
	var exists bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM user_devices WHERE user_id = $1 AND device_id = $2)`,
		userID, deviceID).Scan(&exists)
	if err != nil || !exists {
		return false, err
	}
	if revokeTokens {
		if _, err := q.Exec(ctx,
			`UPDATE emby_api_tokens SET is_revoked = true WHERE user_id = $1 AND device_id = $2`,
			userID, deviceID); err != nil {
			return false, err
		}
	}
	if _, err := q.Exec(ctx,
		`DELETE FROM user_devices WHERE user_id = $1 AND device_id = $2`,
		userID, deviceID); err != nil {
		return false, err
	}
	if tx != nil {
		if err := tx.Commit(ctx); err != nil {
			return false, err
		}
	}
	return true, nil
}

// deviceExpiresAt 对齐 account_security._device_expires_at：该
// 设备最新未吊销 emby 令牌（last_used_at desc）的 expires_at。
func (s *Server) deviceExpiresAt(ctx context.Context, q webauth.Querier, userID int64, deviceID string) *time.Time {
	if q == nil {
		q = s.pool
	}
	var expires *time.Time
	err := q.QueryRow(ctx,
		`SELECT expires_at FROM emby_api_tokens
		 WHERE user_id = $1 AND device_id = $2 AND is_revoked IS FALSE
		 ORDER BY last_used_at DESC LIMIT 1`, userID, deviceID).Scan(&expires)
	if err != nil {
		return nil
	}
	return expires
}

// ---- 活跃会话合并（account_security 会话一半） ----

type sessionItem struct {
	obj       *PyObj
	kind      string
	id        string
	lastSeen  string
	locked    bool
	isBlocked bool
}

// listActiveSessions 对齐 account_security.list_active_sessions。
func (s *Server) listActiveSessions(ctx context.Context, user *fullUser) *PyObj {
	s.pruneStaleWebSessions(ctx, user)
	limit := s.deviceLimit(ctx, nil)
	var items []*sessionItem

	rows, err := s.pool.Query(ctx,
		`SELECT fid, display_name, user_agent, ip, created_at, last_seen_at, expires_at, locked
		 FROM user_web_sessions WHERE user_id = $1 ORDER BY last_seen_at DESC`, user.ID)
	if err == nil {
		for rows.Next() {
			var fid string
			var displayName, ua, ip *string
			var created, lastSeen, expires *time.Time
			var lockedP *bool
			if err := rows.Scan(&fid, &displayName, &ua, &ip, &created, &lastSeen, &expires, &lockedP); err != nil {
				break
			}
			// user_web_sessions.locked 可空口径：NULL 按 Python
			// falsy 语义落 false（L-056 同型硬化）。
			locked := false
			if lockedP != nil {
				locked = *lockedP
			}
			o := newPyObj()
			id := "web:" + fid
			o.Set("id", id)
			o.Set("kind", "web")
			o.Set("display_name", strPtrOrNil(displayName))
			o.Set("user_agent", strPtrOrNil(ua))
			o.Set("client", nil)
			o.Set("app_version", nil)
			o.Set("ip", strPtrOrNil(ip))
			o.Set("created_at", pyISOPtr(created))
			o.Set("last_seen_at", pyISOPtr(lastSeen))
			o.Set("expires_at", pyISOPtr(expires))
			o.Set("locked", locked)
			o.Set("can_lock", true)
			ls := ""
			if lastSeen != nil {
				ls = pyISO(*lastSeen)
			}
			items = append(items, &sessionItem{obj: o, kind: "web", id: id, lastSeen: ls, locked: locked})
		}
		rows.Close()
	}

	devices, _ := s.listDevices(ctx, nil, user.ID)
	for _, d := range devices {
		o := newPyObj()
		id := "device:" + d.DeviceID
		o.Set("id", id)
		o.Set("kind", "device")
		o.Set("display_name", strPtrOrNil(d.Name))
		o.Set("user_agent", nil)
		o.Set("client", strPtrOrNil(d.Client))
		o.Set("app_version", strPtrOrNil(d.AppVersion))
		o.Set("ip", strPtrOrNil(d.IP))
		o.Set("created_at", pyISOPtr(d.FirstSeenAt))
		o.Set("last_seen_at", pyISOPtr(d.LastSeenAt))
		o.Set("expires_at", pyISOPtr(s.deviceExpiresAt(ctx, nil, user.ID, d.DeviceID)))
		o.Set("locked", d.Locked)
		o.Set("can_lock", true)
		o.Set("is_blocked", d.IsBlocked)
		ls := ""
		if d.LastSeenAt != nil {
			ls = pyISO(*d.LastSeenAt)
		}
		items = append(items, &sessionItem{obj: o, kind: "device", id: id, lastSeen: ls, locked: d.Locked, isBlocked: d.IsBlocked})
	}

	now := webauth.NowWall()
	keys, _ := s.listPlatformAPIKeys(ctx, user.ID)
	for _, k := range keys {
		if !k.IsActive {
			continue
		}
		if k.ExpiresAt != nil && k.ExpiresAt.Before(now) {
			continue
		}
		o := newPyObj()
		id := fmt.Sprintf("platform_api_key:%d", k.ID)
		o.Set("id", id)
		o.Set("kind", "platform_api_key")
		o.Set("display_name", k.Name)
		o.Set("user_agent", nil)
		o.Set("client", nil)
		o.Set("app_version", nil)
		o.Set("ip", nil)
		o.Set("created_at", pyISOPtr(k.CreatedAt))
		o.Set("last_seen_at", pyISOPtr(k.LastUsedAt))
		o.Set("expires_at", pyISOPtr(k.ExpiresAt))
		o.Set("locked", false)
		o.Set("can_lock", false)
		ls := ""
		if k.LastUsedAt != nil {
			ls = pyISO(*k.LastUsedAt)
		}
		items = append(items, &sessionItem{obj: o, kind: "platform_api_key", id: id, lastSeen: ls})
	}

	// 弹幕 Token：danmu_api_tokens 单独成行（每用户至多一行，
	// 无名称列、无使用记录；last_seen_at 为空）。旧口径把
	// user_platform_api_keys 行叫 danmaku 已拆分，danmaku
	// kind 不再出现（删除/重命名入口保留 danmaku 别名兼容）。
	danmuRows, derr := s.pool.Query(ctx,
		`SELECT id, created_at, expires_at FROM danmu_api_tokens WHERE user_id = $1`, user.ID)
	if derr == nil {
		for danmuRows.Next() {
			var rowID int64
			var created, expires *time.Time
			if err := danmuRows.Scan(&rowID, &created, &expires); err != nil {
				break
			}
			if expires != nil && expires.Before(now) {
				continue
			}
			o := newPyObj()
			id := fmt.Sprintf("danmu:%d", rowID)
			o.Set("id", id)
			o.Set("kind", "danmu")
			o.Set("display_name", "弹幕 API Token")
			o.Set("user_agent", nil)
			o.Set("client", nil)
			o.Set("app_version", nil)
			o.Set("ip", nil)
			o.Set("created_at", pyISOPtr(created))
			o.Set("last_seen_at", nil)
			o.Set("expires_at", pyISOPtr(expires))
			o.Set("locked", false)
			o.Set("can_lock", false)
			items = append(items, &sessionItem{obj: o, kind: "danmu", id: id, lastSeen: ""})
		}
		danmuRows.Close()
	}

	// Python list.sort(key=last_seen_at or "", reverse=True)：
	// 稳定排序，字符串倒序。
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].lastSeen > items[j].lastSeen
	})
	total := 0
	webCount, deviceCount, platformKeyCount, danmuCount := 0, 0, 0, 0
	itemVals := make([]any, 0, len(items))
	for _, it := range items {
		if !(it.kind == "device" && it.isBlocked) {
			total++
		}
		switch it.kind {
		case "web":
			webCount++
		case "device":
			deviceCount++
		case "platform_api_key":
			platformKeyCount++
		case "danmu":
			danmuCount++
		}
		itemVals = append(itemVals, it.obj)
	}
	counts := newPyObj()
	counts.Set("all", int64(len(items)))
	counts.Set("web", int64(webCount))
	counts.Set("device", int64(deviceCount))
	counts.Set("platform_api_key", int64(platformKeyCount))
	counts.Set("danmu", int64(danmuCount))
	out := newPyObj()
	out.Set("limit", limit)
	out.Set("total", int64(total))
	out.Set("counts", counts)
	out.Set("items", itemVals)
	return out
}

// splitSessionID 对齐 _split_session_id：格式不对 → error
// "会话不存在"。danmaku 是旧别名（列表曾把平台 Key 行叫
// danmaku），仍解析为平台 Key 行的旧 id 形态，专供已发出的
// 旧 id 撤销/重命名；新列表不再产出该 kind。
func splitSessionID(sessionID string) (string, string, error) {
	kind, raw, found := strings.Cut(sessionID, ":")
	if !found || raw == "" {
		return "", "", errSessionNotFound
	}
	switch kind {
	case "web", "device", "danmaku", "platform_api_key", "danmu":
		return kind, raw, nil
	}
	return "", "", errSessionNotFound
}

var errSessionNotFound = &pyValueError{msg: "会话不存在"}

type pyValueError struct{ msg string }

func (e *pyValueError) Error() string { return e.msg }

// setSessionLock 对齐 set_session_lock：命中回 {id, locked}；
// 未命中回 (nil, nil)；Key 类行没有锁定。
func (s *Server) setSessionLock(ctx context.Context, user *fullUser, sessionID string, locked bool) (*PyObj, error) {
	kind, raw, err := splitSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	if kind == "danmaku" || kind == "danmu" {
		return nil, &pyValueError{msg: "弹幕 Token 没有锁定"}
	}
	if kind == "platform_api_key" {
		return nil, &pyValueError{msg: "平台 API Key 没有锁定"}
	}
	var tag interface{ RowsAffected() int64 }
	var execErr error
	if kind == "web" {
		tag, execErr = s.pool.Exec(ctx,
			`UPDATE user_web_sessions SET locked = $3 WHERE user_id = $1 AND fid = $2`,
			user.ID, raw, locked)
	} else {
		tag, execErr = s.pool.Exec(ctx,
			`UPDATE user_devices SET locked = $3 WHERE user_id = $1 AND device_id = $2`,
			user.ID, raw, locked)
	}
	if execErr != nil {
		return nil, execErr
	}
	if tag.RowsAffected() == 0 {
		return nil, nil
	}
	out := newPyObj()
	out.Set("id", sessionID)
	out.Set("locked", locked)
	return out, nil
}

// renameSession 对齐 rename_session：名称校验在拆 id 之前；
// danmaku 支 int(raw) 解析失败抛 Python int() ValueError 原文案。
func (s *Server) renameSession(ctx context.Context, user *fullUser, sessionID, displayName string) (*PyObj, error) {
	name := truncRunes(strings.TrimSpace(displayName), 100)
	if name == "" {
		return nil, &pyValueError{msg: "名称不能为空"}
	}
	kind, raw, err := splitSessionID(sessionID)
	if err != nil {
		return nil, err
	}
	var tag interface{ RowsAffected() int64 }
	var execErr error
	switch kind {
	case "web":
		tag, execErr = s.pool.Exec(ctx,
			`UPDATE user_web_sessions SET display_name = $3 WHERE user_id = $1 AND fid = $2`,
			user.ID, raw, name)
	case "device":
		tag, execErr = s.pool.Exec(ctx,
			`UPDATE user_devices SET name = $3 WHERE user_id = $1 AND device_id = $2`,
			user.ID, raw, name)
	case "danmaku", "platform_api_key":
		keyID, ok := pyIntStrict(raw)
		if !ok {
			return nil, &pyValueError{msg: fmt.Sprintf("invalid literal for int() with base 10: '%s'", raw)}
		}
		tag, execErr = s.pool.Exec(ctx,
			`UPDATE user_platform_api_keys SET name = $3 WHERE user_id = $1 AND id = $2`,
			user.ID, keyID, name)
	case "danmu":
		// danmu_api_tokens 无名称列：固定显示名「弹幕 API Token」，
		// 不支持重命名（友站行虽有编辑钮，本站须先加列才可做）。
		return nil, &pyValueError{msg: "弹幕 Token 不能重命名"}
	}
	if execErr != nil {
		return nil, execErr
	}
	if tag.RowsAffected() == 0 {
		return nil, nil
	}
	out := newPyObj()
	out.Set("id", sessionID)
	out.Set("display_name", name)
	return out, nil
}

// revokeSession 对齐 revoke_session。
func (s *Server) revokeSession(ctx context.Context, user *fullUser, sessionID string) (bool, error) {
	kind, raw, err := splitSessionID(sessionID)
	if err != nil {
		return false, err
	}
	switch kind {
	case "web":
		var rowID int64
		err := s.pool.QueryRow(ctx,
			`SELECT id FROM user_web_sessions WHERE user_id = $1 AND fid = $2`,
			user.ID, raw).Scan(&rowID)
		if err != nil {
			return false, nil
		}
		webauth.RevokeFamily(ctx, s.pool, s.revokedFam, raw, user.ID, "session_revoked")
		if _, err := s.pool.Exec(ctx,
			`DELETE FROM user_web_sessions WHERE id = $1`, rowID); err != nil {
			return false, err
		}
		return true, nil
	case "device":
		return s.removeDevice(ctx, nil, user.ID, raw, true)
	case "danmaku", "platform_api_key":
		keyID, ok := pyIntStrict(raw)
		if !ok {
			return false, nil
		}
		return s.revokePlatformAPIKey(ctx, user.ID, keyID)
	case "danmu":
		keyID, ok := pyIntStrict(raw)
		if !ok {
			return false, nil
		}
		tag, err := s.pool.Exec(ctx,
			`DELETE FROM danmu_api_tokens WHERE id = $1 AND user_id = $2`,
			keyID, user.ID)
		if err != nil {
			return false, err
		}
		return tag.RowsAffected() > 0, nil
	}
	return false, nil
}

// evictForNewSession 对齐 evict_for_new_session。
func (s *Server) evictForNewSession(ctx context.Context, user *fullUser, excludeFid string) []string {
	if user.IsStaff {
		return nil
	}
	limit := s.deviceLimit(ctx, nil)
	if limit == 0 {
		return nil
	}
	var evicted []string
	excludeID := "web:" + excludeFid
	for {
		body := s.listActiveSessions(ctx, user)
		total, _ := body.Vals["total"].(int64)
		if total <= limit {
			break
		}
		oldest := s.oldestEvictable(ctx, user, excludeID)
		if oldest == nil {
			break
		}
		ok, err := s.revokeSession(ctx, user, oldest.id)
		if err != nil || !ok {
			break
		}
		evicted = append(evicted, oldest.id)
	}
	return evicted
}

// oldestEvictable 复算 list 的候选集并取 last_seen 字符串最小者
// （与 evict 的 Python min 口径一致；list 内部结构不外露时用
// 同一查询重建）。
func (s *Server) oldestEvictable(ctx context.Context, user *fullUser, excludeID string) *sessionItem {
	body := s.listActiveSessions(ctx, user)
	itemsAny, _ := body.Vals["items"].([]any)
	var best *sessionItem
	for _, v := range itemsAny {
		o, ok := v.(*PyObj)
		if !ok {
			continue
		}
		id, _ := o.Vals["id"].(string)
		kind, _ := o.Vals["kind"].(string)
		locked, _ := o.Vals["locked"].(bool)
		blocked, _ := o.Vals["is_blocked"].(bool)
		if locked || id == excludeID || (kind == "device" && blocked) {
			continue
		}
		ls, _ := o.Vals["last_seen_at"].(string)
		cand := &sessionItem{id: id, kind: kind, lastSeen: ls}
		if best == nil || ls < best.lastSeen {
			best = cand
		}
	}
	return best
}

// ---- 改密落地 / 邮箱验证码 ----

// applyPasswordChangeTx 对齐 _apply_password_change（不提交，
// 调用方同事务提交）：换哈希 + token_version+1（对象赋值触发
// updated_at onupdate）+ 吊销全部 emby 令牌。
func (s *Server) applyPasswordChangeTx(ctx context.Context, q webauth.Querier, user *fullUser, newPassword string) error {
	hash, err := webauth.HashPassword(newPassword)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx,
		`UPDATE web_users SET password_hash = $2,
			token_version = coalesce(token_version, 0) + 1, updated_at = $3
		 WHERE id = $1`, user.ID, hash, webauth.NowWall()); err != nil {
		return err
	}
	if _, err := q.Exec(ctx,
		`UPDATE emby_api_tokens SET is_revoked = true WHERE user_id = $1`, user.ID); err != nil {
		return err
	}
	user.PasswordHash = hash
	user.TokenVersion++
	return nil
}

// maskEmail 对齐 emby_portal.mask_email（码点切片）。
func maskEmail(email string) string {
	raw := strings.TrimSpace(email)
	at := strings.Index(raw, "@")
	if at < 0 {
		return ""
	}
	local := []rune(raw[:at])
	domain := raw[at+1:]
	var masked string
	if len(local) <= 2 {
		if len(local) == 0 {
			masked = "***"
		} else {
			masked = string(local[:1]) + "***"
		}
	} else {
		masked = string(local[:1]) + "***" + string(local[len(local)-1:])
	}
	return masked + "@" + domain
}

func emailCodeHash(userID int64, purpose, code string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s", userID, purpose, code)))
	return hex.EncodeToString(sum[:])
}

// issueEmailCodeTx 对齐 _issue_email_code（不提交）：作废同
// 用户同用途未用旧码 + 落新行；返回原始码。
func (s *Server) issueEmailCodeTx(ctx context.Context, q webauth.Querier, user *fullUser, purpose string, targetEmail *string, ip string) (string, error) {
	now := webauth.NowWall()
	if _, err := q.Exec(ctx,
		`UPDATE email_verification_codes SET used_at = $3
		 WHERE user_id = $1 AND purpose = $2 AND used_at IS NULL`,
		user.ID, purpose, now); err != nil {
		return "", err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return "", err
	}
	rawCode := fmt.Sprintf("%d", 100000+n.Int64())
	_, err = q.Exec(ctx,
		`INSERT INTO email_verification_codes
			(user_id, purpose, target_email, code_hash, created_at, expires_at, request_ip)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		user.ID, purpose, targetEmail, emailCodeHash(user.ID, purpose, rawCode),
		now, now.Add(10*time.Minute), emptyToNil(ip))
	if err != nil {
		return "", err
	}
	return rawCode, nil
}

// verifyEmailCodeTx 对齐 _verify_email_code（不提交）：命中即
// 在事务内标记 used_at（行对象赋值，调用方提交后生效）。
func (s *Server) verifyEmailCodeTx(ctx context.Context, q webauth.Querier, user *fullUser, purpose, code string, targetEmail *string) (bool, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return false, nil
	}
	var rowID int64
	var rowTarget *string
	var expires *time.Time
	var hash string
	err := q.QueryRow(ctx,
		`SELECT id, target_email, expires_at, code_hash FROM email_verification_codes
		 WHERE user_id = $1 AND purpose = $2 AND used_at IS NULL
		 ORDER BY id DESC LIMIT 1`, user.ID, purpose).Scan(&rowID, &rowTarget, &expires, &hash)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if targetEmail != nil {
		rowTargetStr := ""
		if rowTarget != nil {
			rowTargetStr = *rowTarget
		}
		if rowTargetStr != *targetEmail {
			return false, nil
		}
	}
	if expires != nil && expires.Before(webauth.NowWall()) {
		return false, nil
	}
	if hash != emailCodeHash(user.ID, purpose, code) {
		return false, nil
	}
	if _, err := q.Exec(ctx,
		`UPDATE email_verification_codes SET used_at = $2 WHERE id = $1`,
		rowID, webauth.NowWall()); err != nil {
		return false, err
	}
	return true, nil
}

// sendEmailCode 对齐 _send_email_code。
func (s *Server) sendEmailCode(ctx context.Context, user *fullUser, toEmail, rawCode, purpose string) bool {
	var title, scene string
	switch purpose {
	case "change_email":
		title = "Aetrix 换邮箱验证码"
		scene = "更换恢复邮箱"
	case "telegram_bind":
		title = "Aetrix Telegram 绑定验证码"
		scene = "添加 Telegram 绑定"
	default:
		title = "Aetrix 改密验证码"
		scene = "修改登录密码"
	}
	content := fmt.Sprintf("你正在%s（账号 %s）。\n\n验证码是 %s，10 分钟内有效，输对了才会继续。\n\n如果不是你本人操作，请忽略这封邮件，你的账号不会有任何变化。",
		scene, user.Username, rawCode)
	return s.deliverEmail(ctx, toEmail, title, content)
}
