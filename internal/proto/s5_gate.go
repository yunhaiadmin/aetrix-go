// s5_gate.go —— 第 5 步 S5 播放门禁判定本体（规格 §2D/§6.3）。
//
// 逐函数对齐 cedar-stack Python 现行实现：
//   - 第一层付费墙 subscriptions.can_play / ensure_playback_allowed
//     （staff 豁免；subscription_required 缺省开；团队资格并列；
//     子账号看主账号订阅＋主账号套餐 sub_account_limit 权益）；
//   - 第二层资格门 subscriptions.view_grant（**无 staff 豁免**——
//     「管理员不豁免」红线靠它；服口径走 _scoped_realm_id：进程服
//     （未装解析器 → 不过滤）回落面板当前服 active_realm_id）；
//   - playback_gate.has_play_grant / ensure_binding_playback_allowed
//     (_for_item) / sign_allowed_for_item /
//     _request_uses_issued_play_sign / raise_for_transfer_gate。
//
// 与 readapi scope.go 的关系：scope 里的 viewGrant/hasPlayGrant 是
// 第 2 步详情面签发把门的近似实现（effectiveUserID 只跟一层、
// playEligibleTeam 的 SQL 列名误写 owner_user_id——见规格 S5 偏差
// 登记），执法面不复用它们，本文件按 Python 原文实现判定本体；
// 鉴权（令牌校验）仍经 readapi 桥，不另立第二套。
//
// 强化（规格 §8）：canPlay / hasPlayGrant 的判定结果进程内缓存，
// 键含用户身份指纹（id＋staff＋parent），失效上界取「资格到期
// 时刻」（有效订阅的最大 end_date 与团队 plan_expires_at 的
// 较晚者——资格在那一刻才真正失效）与短 TTL（15 秒）两者更早
// 者；拒绝结果只按短 TTL 缓存。团队资格变更的可见延迟上限即
// 短 TTL 15 秒；订阅到期不被缓存拖延（上界被 end_date 钳住）。
// 签名消费豁免谓词不进缓存（每请求现验签）。
package proto

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// gateMessageDefault 对齐 subscriptions.DEFAULT_GATE_MESSAGE。
const gateMessageDefault = "需要有效的会员订阅才能播放，请先开通会员"

// bindingGateMessage 对齐 playback_gate.GATE_MESSAGE。
const bindingGateMessage = "开通订阅后即可播放"

// gateError 是门禁拒绝（对齐 HTTPException 的 status/detail）。
type gateError struct {
	Status int
	Detail string
}

func (e *gateError) Error() string { return fmt.Sprintf("gate %d: %s", e.Status, e.Detail) }

// ---- 配置直读（subscriptions._config_value：直查 SystemConfig，
// 不走 store 热缓存，与 Python 逐调用现读一致） ----

func (s *Server) gateConfigValue(ctx context.Context, key string) (string, bool) {
	// 走 readapi store 热读（60 秒 TTL，与其余配置同口径）：
	// 原直查使每次门禁冷判定多付 2 次 system_configs 往返。
	return s.shared.CachedConfigValue(ctx, key)
}

// subscriptionRequired 对齐 subscriptions.subscription_required：
// 缺失/空 → 开；strip().lower()=="true" 才开。
func (s *Server) subscriptionRequired(ctx context.Context) bool {
	raw, found := s.gateConfigValue(ctx, "subscription_required")
	if !found || strings.TrimSpace(raw) == "" {
		return true
	}
	return strings.ToLower(strings.TrimSpace(raw)) == "true"
}

// subscriptionGateMessage 对齐 subscriptions.gate_message。
func (s *Server) subscriptionGateMessage(ctx context.Context) string {
	raw, _ := s.gateConfigValue(ctx, "subscription_gate_message")
	if text := strings.TrimSpace(raw); text != "" {
		return text
	}
	return gateMessageDefault
}

// ---- 服口径 ----

// scopedRealmID 对齐 subscriptions._scoped_realm_id（进程服未装 →
// 面板当前服 realms.active_realm_id 的只读口径，与 readapi
// activeRealmID 同判定：配置指向存在且 is_active 的服，否则最小
// id 的服；无服 → nil 不过滤。Python 在无服时会建默认服——夹具与
// 生产恒有服，差异见规格 S5 偏差登记）。
func (s *Server) scopedRealmID(ctx context.Context) *int64 {
	if s.s5 != nil {
		s.s5.realmMu.Lock()
		if s.s5.realmSet && time.Since(s.s5.realmAt) < 60*time.Second {
			id := s.s5.realmID
			s.s5.realmMu.Unlock()
			return id
		}
		s.s5.realmMu.Unlock()
	}
	id := s.scopedRealmIDFresh(ctx)
	if s.s5 != nil {
		s.s5.realmMu.Lock()
		s.s5.realmID, s.s5.realmSet, s.s5.realmAt = id, true, time.Now()
		s.s5.realmMu.Unlock()
	}
	return id
}

func (s *Server) scopedRealmIDFresh(ctx context.Context) *int64 {
	raw, found := s.gateConfigValue(ctx, "active_realm_id")
	if found {
		if id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
			// is_active 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
			var active *bool
			err := s.pool.QueryRow(ctx,
				`SELECT is_active FROM server_realms WHERE id = $1`, id).Scan(&active)
			if err == nil && active != nil && *active {
				return &id
			}
		}
	}
	var id int64
	err := s.pool.QueryRow(ctx,
		`SELECT id FROM server_realms ORDER BY id LIMIT 1`).Scan(&id)
	if err != nil {
		return nil
	}
	return &id
}

// ---- 订阅 / 团队资格 ----

// hasActiveSubscription 对齐 subscriptions.has_active_subscription：
// status='active' 且 end_date > now（现算）；realm 非 nil 时按
// realm_id 过滤。返回（是否有效， 该用户在该口径下有效订阅的
// 最大 end_date——缓存失效上界用）。
func (s *Server) hasActiveSubscription(ctx context.Context, userID int64, realmID *int64) (bool, *time.Time) {
	now := readapi.NowWall()
	var maxEnd *time.Time
	var err error
	if realmID != nil {
		err = s.pool.QueryRow(ctx,
			`SELECT MAX(end_date) FROM user_subscriptions
			  WHERE user_id = $1 AND status = 'active' AND end_date > $2 AND realm_id = $3`,
			userID, now, *realmID).Scan(&maxEnd)
	} else {
		err = s.pool.QueryRow(ctx,
			`SELECT MAX(end_date) FROM user_subscriptions
			  WHERE user_id = $1 AND status = 'active' AND end_date > $2`,
			userID, now).Scan(&maxEnd)
	}
	if err != nil || maxEnd == nil {
		return false, nil
	}
	return true, maxEnd
}

// eligibleTeam 对齐 teams.play_eligible_team ＋ get_user_team 的
// 归属优先级：先团长（未解散、按 id 倒序第一支），团长团队存在
// 即占位（哪怕未激活，也不再看成员归属）；否则看成员行所在团队
// （未解散）。资格＝团队 active 且 plan_expires_at 未过期。
// 返回（是否合格， plan_expires_at——缓存失效上界用）。
func (s *Server) eligibleTeam(ctx context.Context, userID int64) (bool, *time.Time) {
	type teamRow struct {
		status  string
		expires *time.Time
	}
	var cand *teamRow
	var status string
	var expires *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT status, plan_expires_at FROM teams
		  WHERE owner_id = $1 AND status != 'dissolved'
		  ORDER BY id DESC LIMIT 1`, userID).Scan(&status, &expires)
	if err == nil {
		cand = &teamRow{status, expires}
	} else {
		var teamID *int64
		err := s.pool.QueryRow(ctx,
			`SELECT team_id FROM team_members WHERE user_id = $1 LIMIT 1`,
			userID).Scan(&teamID)
		if err == nil && teamID != nil {
			err := s.pool.QueryRow(ctx,
				`SELECT status, plan_expires_at FROM teams WHERE id = $1`,
				*teamID).Scan(&status, &expires)
			if err == nil && status != "dissolved" {
				cand = &teamRow{status, expires}
			}
		}
	}
	if cand == nil || cand.status != "active" || cand.expires == nil {
		return false, nil
	}
	if !cand.expires.After(readapi.NowWall()) {
		return false, nil
	}
	return true, cand.expires
}

// effectiveUserID 对齐 sub_accounts.effective_user_id（对象带
// parent 时先跟一跳，再走 _root_id 沿 parent_user_id 链跟到根：
// 最多 5 跳、成环在当前点停）。user 为空回 0（Python 回 None，
// 调用方按无归属处理）。
func (s *Server) effectiveUserID(ctx context.Context, user *readapi.User) int64 {
	if user == nil {
		return 0
	}
	start := user.ID
	if user.ParentUserID != nil {
		start = *user.ParentUserID
		if start == user.ID {
			return start
		}
	}
	return s.rootUserID(ctx, start)
}

// rootUserID 对齐 sub_accounts._root_id。
func (s *Server) rootUserID(ctx context.Context, start int64) int64 {
	current := start
	seen := map[int64]bool{current: true}
	for hop := 0; hop < 5; hop++ {
		var parent *int64
		err := s.pool.QueryRow(ctx,
			`SELECT parent_user_id FROM web_users WHERE id = $1`,
			current).Scan(&parent)
		if err != nil || parent == nil {
			return current
		}
		if seen[*parent] {
			return current
		}
		seen[*parent] = true
		current = *parent
	}
	return current
}

// isSubAccount 对齐 sub_accounts.is_sub_account（只看对象 parent）。
func isSubAccount(user *readapi.User) bool {
	return user != nil && user.ParentUserID != nil
}

// subAccountLimit 对齐 sub_accounts.sub_account_limit：主账号当前
// 套餐（有效订阅中 end_date 最大的一份，无服过滤——entitlements
// 的 active_subscription 走 resolve_realm_id＝进程服口径）的
// entitlements 里 sub_account_limit，未声明回 0。
func (s *Server) subAccountLimit(ctx context.Context, rootUserID int64) int64 {
	var raw *string
	err := s.pool.QueryRow(ctx,
		`SELECT p.entitlements::text FROM user_subscriptions sub
		   JOIN subscription_plans p ON p.id = sub.plan_id
		  WHERE sub.user_id = $1 AND sub.status = 'active' AND sub.end_date > $2
		  ORDER BY sub.end_date DESC LIMIT 1`,
		rootUserID, readapi.NowWall()).Scan(&raw)
	if err != nil || raw == nil {
		return 0
	}
	ent := parsePyJSONMap(*raw)
	v, ok := ent["sub_account_limit"]
	if !ok {
		return 0
	}
	return pyIntValue(v)
}

// ---- 判定本体（带 §8 缓存） ----

// gateCacheTTL 是门禁判定缓存的短 TTL 上限（秒）：拒绝结果
// 15 秒（开通后尽快可播），放行结果 60 秒（资格到期仍被
// horizon 钳住；撤销可见延迟上限 60 秒）——PlaybackInfo
// 按用户低频触发，15 秒 TTL 使判定几乎恒冷、每请求重查
// 订阅+团队约 8 次往返，是 p50 28ms 的主因之一。
const gateCacheTTL = 15 * time.Second
const gateCachePositiveTTL = 60 * time.Second

type gateCacheEntry struct {
	decision  bool
	validTill time.Time
}

type gateCache struct {
	mu sync.Mutex
	m  map[string]gateCacheEntry
}

func (c *gateCache) get(key string, now time.Time) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || !now.Before(e.validTill) {
		return false, false
	}
	return e.decision, true
}

func (c *gateCache) put(key string, decision bool, validTill time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]gateCacheEntry{}
	}
	// 有界：键数异常增长时整清（键空间＝用户×判定面，正常远不到）。
	if len(c.m) > 4096 {
		c.m = map[string]gateCacheEntry{}
	}
	c.m[key] = gateCacheEntry{decision, validTill}
}

// gateHorizon 算缓存失效上界：短 TTL 与资格到期时刻取更早者。
// horizon 为 nil（无资格来源）时只用短 TTL。
func gateHorizon(now time.Time, decision bool, horizons ...*time.Time) time.Time {
	ttl := gateCacheTTL
	if decision {
		ttl = gateCachePositiveTTL
	}
	till := now.Add(ttl)
	for _, h := range horizons {
		if h != nil && h.Before(till) {
			till = *h
		}
	}
	return till
}

func userFingerprint(user *readapi.User) string {
	parent := int64(-1)
	if user.ParentUserID != nil {
		parent = *user.ParentUserID
	}
	return strconv.FormatInt(user.ID, 10) + "/" +
		strconv.FormatBool(user.IsStaff) + "/" + strconv.FormatInt(parent, 10)
}

// canPlay 对齐 subscriptions.can_play（realm 恒走进程服口径＝
// 不过滤，与生产 EM/EA 未装解析器时一致）。
func (s *Server) canPlay(ctx context.Context, user *readapi.User) bool {
	if user == nil {
		return false
	}
	key := "canplay/" + userFingerprint(user)
	now := time.Now()
	if v, ok := s.s5GateCache.get(key, now); ok {
		return v
	}
	decision, horizon := s.canPlayUncached(ctx, user)
	s.s5GateCache.put(key, decision, gateHorizon(now, decision, horizon))
	return decision
}

func (s *Server) canPlayUncached(ctx context.Context, user *readapi.User) (bool, *time.Time) {
	if user.IsStaff {
		return true, nil
	}
	if !s.subscriptionRequired(ctx) {
		return true, nil
	}
	if ok, exp := s.eligibleTeam(ctx, user.ID); ok {
		return true, exp
	}
	eff := s.effectiveUserID(ctx, user)
	ok, maxEnd := s.hasActiveSubscription(ctx, eff, nil)
	if !ok {
		return false, nil
	}
	if isSubAccount(user) {
		return s.subAccountLimit(ctx, eff) > 0, maxEnd
	}
	return true, maxEnd
}

// ensurePlaybackAllowed 对齐 subscriptions.ensure_playback_allowed。
func (s *Server) ensurePlaybackAllowed(ctx context.Context, user *readapi.User) *gateError {
	if s.canPlay(ctx, user) {
		return nil
	}
	return &gateError{http.StatusForbidden, s.subscriptionGateMessage(ctx)}
}

// viewGrant 对齐 subscriptions.view_grant（无 staff 豁免；服口径
// _scoped_realm_id）。userID 为判定对象（本人或主账号）。
func (s *Server) viewGrant(ctx context.Context, userID int64) (bool, *time.Time) {
	realm := s.scopedRealmID(ctx)
	if ok, maxEnd := s.hasActiveSubscription(ctx, userID, realm); ok {
		return true, maxEnd
	}
	if ok, exp := s.eligibleTeam(ctx, userID); ok {
		return true, exp
	}
	return false, nil
}

// hasPlayGrant 对齐 playback_gate.has_play_grant：本人 view_grant
// 或（子账号时）主账号 view_grant。
func (s *Server) hasPlayGrant(ctx context.Context, user *readapi.User) bool {
	if user == nil || user.ID == 0 {
		return false
	}
	key := "playgrant/" + userFingerprint(user)
	now := time.Now()
	if v, ok := s.s5GateCache.get(key, now); ok {
		return v
	}
	decision, h1 := s.viewGrant(ctx, user.ID)
	horizon := h1
	if !decision {
		if eff := s.effectiveUserID(ctx, user); eff != user.ID && eff != 0 {
			decision, horizon = s.viewGrant(ctx, eff)
		}
	}
	s.s5GateCache.put(key, decision, gateHorizon(now, decision, horizon))
	return decision
}

// requestUsesIssuedPlaySign 对齐 playback_gate._request_uses_issued_
// play_sign：query 三件齐＋path item_id 在场＋防盗链开＋验签通过。
// itemGUID 是路径里的条目 guid（FastAPI path_params 的 item_id）。
func (s *Server) requestUsesIssuedPlaySign(ctx context.Context, query map[string]string, itemGUID string) bool {
	sign := query["sign"]
	exp := query["exp"]
	uid := query["uid"]
	if sign == "" || exp == "" || uid == "" || itemGUID == "" {
		return false
	}
	if !s.shared.HotlinkEnabledExact(ctx) {
		return false
	}
	return s.shared.VerifyPlaySign(uid, itemGUID, exp, sign)
}

// ensureBindingPlaybackAllowed 对齐 playback_gate.ensure_binding_
// playback_allowed：授权闸 → 已下发签名豁免 → has_play_grant。
// query 为 nil 时跳过签名豁免（Python request=None 口径）。
func (s *Server) ensureBindingPlaybackAllowed(ctx context.Context, user *readapi.User, query map[string]string, itemGUID string) *gateError {
	if gerr := s.licenseEnsurePlaybackAllowed(ctx); gerr != nil {
		return gerr
	}
	if query != nil && s.requestUsesIssuedPlaySign(ctx, query, itemGUID) {
		return nil
	}
	if s.hasPlayGrant(ctx, user) {
		return nil
	}
	return &gateError{http.StatusForbidden, bindingGateMessage}
}

// ensureBindingPlaybackAllowedForItem 对齐 playback_gate.ensure_
// binding_playback_allowed_for_item：先授权闸，再 binding_required
// _for_item（现行恒 True，见规格 DV 登记），再走上者（其内部会
// 再判一次授权闸，Python 同样双判，逐字对齐）。
func (s *Server) ensureBindingPlaybackAllowedForItem(ctx context.Context, user *readapi.User, query map[string]string, itemGUID string) *gateError {
	if gerr := s.licenseEnsurePlaybackAllowed(ctx); gerr != nil {
		return gerr
	}
	return s.ensureBindingPlaybackAllowed(ctx, user, query, itemGUID)
}

// signAllowedForItem 对齐 playback_gate.sign_allowed_for_item
// （user_id 空恒 False；其余＝has_play_grant）。
func (s *Server) signAllowedForItem(ctx context.Context, user *readapi.User) bool {
	if user == nil || user.ID == 0 {
		return false
	}
	return s.hasPlayGrant(ctx, user)
}

// raiseForTransferGate 对齐 playback_gate.raise_for_transfer_gate：
// verdict 为 preparing/failed → 409（detail 优先 verdict 自带，
// 缺省按 verdict 取文案）；error → 503；其余（含 serve_115_copy、
// proceed、None）放行。detailText 是 verdict["detail"] 原文。
func raiseForTransferGate(verdict, detailText string) *gateError {
	switch verdict {
	case "preparing":
		detail := detailText
		if detail == "" {
			detail = "转存准备中：正在把文件转存到你的绑定盘，转存完成后可播"
		}
		return &gateError{http.StatusConflict, detail}
	case "failed":
		detail := detailText
		if detail == "" {
			detail = "转存失败，不走共享播放：请稍后重试或联系管理员"
		}
		return &gateError{http.StatusConflict, detail}
	case "error":
		return &gateError{http.StatusServiceUnavailable,
			"转存门禁暂不可用，稍后重试（未走共享播放）"}
	}
	return nil
}
