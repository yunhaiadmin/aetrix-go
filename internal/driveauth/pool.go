package driveauth

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"
)

// ------------------------------------------------------------- 令牌缓存
// （drive_auth 的单套缓存：全站 SA 令牌唯一存储）

// GetCachedToken 对应 drive_auth.get_cached_sa_token：剩余寿命大于
// minRemainingSeconds 才命中；email 为空或未命中回 ("", false)，
// 永不抛。
func (p *Pool) GetCachedToken(email string, minRemainingSeconds float64) (string, bool) {
	if email == "" {
		return "", false
	}
	now := p.cfg.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	cached, ok := p.tokens[email]
	if ok && now.Add(time.Duration(minRemainingSeconds*float64(time.Second))).Before(cached.expire) {
		return cached.token, true
	}
	return "", false
}

// StoreToken 对应 drive_auth.store_sa_token：到期按 Now 基准计
// （ttl 为 token 的剩余寿命秒数）。email/token 为空或 ttl 非法
// 不写、回 false。
func (p *Pool) StoreToken(email, token string, ttlSeconds float64) bool {
	if email == "" || token == "" || ttlSeconds <= 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokens[email] = tokenEntry{token: token, expire: p.cfg.Now().Add(time.Duration(ttlSeconds * float64(time.Second)))}
	return true
}

// InvalidateTokenByEmail 对应 drive_auth.invalidate_sa_token_by_email。
func (p *Pool) InvalidateTokenByEmail(email string) bool {
	if email == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.tokens[email]; ok {
		delete(p.tokens, email)
		return true
	}
	return false
}

// InvalidateTokenByValue 对应 drive_auth.invalidate_drive_bearer_token：
// 按值精确失效（401 毒化修复），只删值相等的条目，不按 email 误删
// 刚换到的新 token。
func (p *Pool) InvalidateTokenByValue(token string) bool {
	if token == "" {
		return false
	}
	p.mu.Lock()
	var emails []string
	for email, cached := range p.tokens {
		if cached.token == token {
			emails = append(emails, email)
		}
	}
	for _, email := range emails {
		delete(p.tokens, email)
	}
	p.mu.Unlock()
	if len(emails) == 0 {
		return false
	}
	p.log.Info("driveauth: bearer token invalidated by value", "count", len(emails))
	return true
}

// EmailForToken 对应 drive_auth.sa_email_for_token（drive_changes
// .sa_email_for_token 委托同一实现）：按令牌值反查缓存里的
// client_email；查不到回空串。
func (p *Pool) EmailForToken(token string) string {
	if token == "" {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for email, cached := range p.tokens {
		if cached.token == token {
			return email
		}
	}
	return ""
}

// NoteUnauthorized 对应 drive_auth.note_drive_unauthorized：url 须为
// Drive 域名、authHeader 须为 Bearer 形态，才按值失效缓存。
func (p *Pool) NoteUnauthorized(rawURL, authHeader string) bool {
	if !IsDriveURL(rawURL) {
		return false
	}
	parts := strings.Fields(strings.TrimSpace(authHeader))
	if len(parts) != 2 {
		return false
	}
	scheme, token := parts[0], strings.TrimSpace(parts[1])
	if !strings.EqualFold(scheme, "bearer") || token == "" {
		return false
	}
	return p.InvalidateTokenByValue(token)
}

// ------------------------------------------------------------- 配额冷却

// quotaErrorMarkers 对应 drive_auth._QUOTA_ERROR_MARKERS。
var quotaErrorMarkers = []string{
	"downloadQuotaExceeded",
	"userRateLimitExceeded",
	"quotaExceeded",
	"rateLimitExceeded",
}

// IsQuotaFailure 对应 drive_auth._is_quota_failure：429 恒算；带文本
// 时含配额标记即算；无文本可查的 403 按可换号失败口径算。
// status 为 nil 表示无状态。
func IsQuotaFailure(status *int, detail string) bool {
	if status != nil && *status == 429 {
		return true
	}
	if detail != "" {
		for _, m := range quotaErrorMarkers {
			if strings.Contains(detail, m) {
				return true
			}
		}
		return false
	}
	return status != nil && *status == 403
}

// cooldownSpan 对应 drive_auth._sa_cooldown_span：基础值 + [0, 抖动)。
func (p *Pool) cooldownSpan() time.Duration {
	span := p.cfg.CooldownBaseSec
	if p.cfg.CooldownJitterSec > 0 {
		span += p.cfg.RandFloat() * p.cfg.CooldownJitterSec
	}
	return time.Duration(span * float64(time.Second))
}

// NoteCooldown 对应 drive_auth.note_sa_cooldown：只对配额类失败登记，
// 重复登记刷新到期；返回是否登记。永不抛。
func (p *Pool) NoteCooldown(email string, status *int, detail string) bool {
	if email == "" || !IsQuotaFailure(status, detail) {
		return false
	}
	span := p.cooldownSpan()
	p.mu.Lock()
	p.cooldownTill[email] = p.cfg.Now().Add(span)
	p.mu.Unlock()
	st := -1
	if status != nil {
		st = *status
	}
	p.log.Info("drive_sa_cooldown", "sa", SALogID(email), "status", st, "span_sec", int(span.Seconds()))
	return true
}

// coolingEmailsLocked 须已持 p.mu：当前冷却集（顺手清过期）。
func (p *Pool) coolingEmailsLocked(now time.Time) map[string]bool {
	for e, until := range p.cooldownTill {
		if !until.After(now) {
			delete(p.cooldownTill, e)
		}
	}
	out := make(map[string]bool, len(p.cooldownTill))
	for e := range p.cooldownTill {
		out[e] = true
	}
	return out
}

// coolingEmails 对应 drive_auth._cooling_sa_emails（短锁快照）。
func (p *Pool) coolingEmails(now time.Time) map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.coolingEmailsLocked(now)
}

// InCooldown 对应 drive_auth.sa_in_cooldown。
func (p *Pool) InCooldown(email string) bool {
	if email == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	until, ok := p.cooldownTill[email]
	return ok && until.After(p.cfg.Now())
}

// ------------------------------------------------------------- 轮换与选号

// RotationStart 对应 drive_changes._sa_rotation_start：取当前轮换
// 起点，并以 1..n 的随机步长推进计数器（反风控：打破固定循环）。
func (p *Pool) RotationStart(n int) int {
	if n <= 0 {
		return 0
	}
	p.rotMu.Lock()
	defer p.rotMu.Unlock()
	start := p.rotIndex % n
	step := 1 + p.cfg.RandIntN(n)
	p.rotIndex += step
	return start
}

// NextSA 对应 drive_changes._next_sa：轮换取下一个 SA 的凭据内容
// （每次现读文件）；无 SA/读取失败回 nil。
func (p *Pool) NextSA() *SA {
	files := p.DiscoverSAFiles()
	if len(files) == 0 {
		return nil
	}
	path := files[p.RotationStart(len(files))]
	sa := readSAFile(path)
	if sa == nil {
		p.log.Warn("driveauth: read SA file failed", "path", path)
		return nil
	}
	return sa
}

// NextSharedSA 对应 drive_changes.next_shared_sa（推进一次轮换，
// 供单次列举钉住用）。
func (p *Pool) NextSharedSA() *SA { return p.NextSA() }

// pickSA 对应 drive_auth._pick_sa：从发现的 SA 文件按抖动轮换起点
// 逐个试，跳过冷却中的 SA；全部可用 SA 都在冷却时回落第一个可用
// SA（不许因冷却表把全站打到无号可用）。
func (p *Pool) pickSA() *SA {
	files := p.DiscoverSAFiles()
	if len(files) == 0 {
		return nil
	}
	start := p.RotationStart(len(files))
	cooling := p.coolingEmails(p.cfg.Now())
	var first *SA
	for offset := 0; offset < len(files); offset++ {
		sa := readSAFile(files[(start+offset)%len(files)])
		if !isSAValid(sa) {
			continue
		}
		if first == nil {
			first = sa
		}
		if cooling[sa.ClientEmail] {
			continue
		}
		return sa
	}
	return first
}

// affinityTTL 对应 _SA_AFFINITY_TTL_BASE + U(0, _SA_AFFINITY_TTL_JITTER)。
const (
	affinityTTLBaseSec   = 90.0
	affinityTTLJitterSec = 30.0
	affinityMaxEntries   = 4096
)

// affinityPick 对应 drive_auth._affinity_pick：key 命中且未过期、
// 且该 SA 不在冷却中 → 返回原 SA；否则走 pickSA 并写入/刷新亲和
// 条目。key 为空与无亲和行为完全一致。
func (p *Pool) affinityPick(key string) *SA {
	if key == "" {
		return p.pickSA()
	}
	now := p.cfg.Now()
	p.mu.Lock()
	if entry, ok := p.affinity[key]; ok {
		if now.Before(entry.expire) && isSAValid(&entry.sa) {
			email := entry.sa.ClientEmail
			if email == "" || !p.coolingEmailsLocked(now)[email] {
				sa := entry.sa
				p.affinityHits.Add(1)
				p.mu.Unlock()
				return &sa
			}
		}
		delete(p.affinity, key)
	}
	p.affinityMisses.Add(1)
	if len(p.affinity) >= affinityMaxEntries {
		p.affinity = map[string]affinityEntry{}
	}
	p.mu.Unlock()

	sa := p.pickSA()
	if sa != nil {
		ttl := affinityTTLBaseSec + p.uniform(0, affinityTTLJitterSec)
		p.mu.Lock()
		p.affinity[key] = affinityEntry{sa: *sa, expire: now.Add(time.Duration(ttl * float64(time.Second)))}
		p.mu.Unlock()
		p.log.Info("drive_sa_affinity new", "key_prefix", keyPrefix(key), "sa", SALogID(sa.ClientEmail), "ttl_sec", int(ttl))
	}
	return sa
}

// keyPrefix 对应 Python 日志的 key=%.32s（亲和键只记前 32 字符）。
func keyPrefix(key string) string {
	if len(key) > 32 {
		return key[:32]
	}
	return key
}

// mintLockFor 取该 SA 的换取串行锁（须已持 p.mu；锁对象永不删除，
// SA 数量有界）。
func (p *Pool) mintLockFor(email string) *sync.Mutex {
	lk, ok := p.mintLocks[email]
	if !ok {
		lk = &sync.Mutex{}
		p.mintLocks[email] = lk
	}
	return lk
}

// GetBearerToken 对应 drive_auth.get_drive_bearer_token：亲和选 SA →
// 分账号缓存快路径（剩余 >120s 命中）→ per-SA 锁内复查 → 经
// MintSAToken 换取（要求内层剩余 ≥ 3300+120 秒）→ 写回外层缓存
// （3300 秒，写回前复查不覆盖更新的）。失败回空串，永不抛。
func (p *Pool) GetBearerToken(ctx context.Context, affinityKey string) string {
	sa := p.affinityPick(affinityKey)
	if sa == nil {
		return ""
	}
	return p.bearerTokenForSA(ctx, sa)
}

// BearerTokenForEmail 对应 drive_auth.get_drive_bearer_token_for_email
// （持久亲和用：按邮箱指定 SA）。
func (p *Pool) BearerTokenForEmail(ctx context.Context, email string) string {
	sa := p.FindSAByEmail(email)
	if sa == nil {
		return ""
	}
	return p.bearerTokenForSA(ctx, sa)
}

// FindSAByEmail 对应 drive_auth.find_sa_by_email。
func (p *Pool) FindSAByEmail(email string) *SA {
	if email == "" {
		return nil
	}
	for _, path := range p.DiscoverSAFiles() {
		sa := readSAFile(path)
		if isSAValid(sa) && sa.ClientEmail == email {
			return sa
		}
	}
	return nil
}

// bearerTokenForSA 是 get_drive_bearer_token 在 SA 已定时的主体。
func (p *Pool) bearerTokenForSA(ctx context.Context, sa *SA) string {
	email := sa.ClientEmail
	if email == "" {
		return ""
	}
	now := p.cfg.Now()
	p.mu.Lock()
	if cached, ok := p.tokens[email]; ok &&
		now.Add(tokenMinRemainSeconds*time.Second).Before(cached.expire) {
		token := cached.token
		p.mu.Unlock()
		return token
	}
	mintLock := p.mintLockFor(email)
	p.mu.Unlock()

	mintLock.Lock()
	defer mintLock.Unlock()
	p.mu.Lock()
	if cached, ok := p.tokens[email]; ok &&
		p.cfg.Now().Add(tokenMinRemainSeconds*time.Second).Before(cached.expire) {
		token := cached.token
		p.mu.Unlock()
		return token
	}
	p.mu.Unlock()

	token := p.MintSAToken(ctx, sa, tokenTTLSeconds+tokenMinRemainSeconds)
	if token == "" {
		return ""
	}
	mintedAt := p.cfg.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if cached, ok := p.tokens[email]; ok &&
		mintedAt.Add(tokenMinRemainSeconds*time.Second).Before(cached.expire) {
		return cached.token
	}
	p.tokens[email] = tokenEntry{token: token, expire: mintedAt.Add(tokenTTLSeconds * time.Second)}
	return token
}

// RefreshSAToken 对应 drive_changes.refresh_sa_token：清掉该 SA 的
// 缓存（key = client_email 或 private_key_id）再强制换新，不推进
// 轮换（供分页钉住同一 SA 的 401 续跑）。
func (p *Pool) RefreshSAToken(ctx context.Context, sa *SA, minRemaining float64) string {
	if sa == nil {
		return ""
	}
	cacheKey := sa.ClientEmail
	if cacheKey == "" {
		cacheKey = sa.PrivateKeyID
	}
	if cacheKey != "" {
		p.InvalidateTokenByEmail(cacheKey)
	}
	return p.MintSAToken(ctx, sa, minRemaining)
}

// Headers 对应 drive_auth.drive_auth_headers：非 Drive 域名或无
// token 回空 map；affinityKey 为空时默认用 url 本身作亲和键。
func (p *Pool) Headers(ctx context.Context, rawURL, affinityKey string) map[string]string {
	if !IsDriveURL(rawURL) {
		return map[string]string{}
	}
	key := affinityKey
	if key == "" {
		key = rawURL
	}
	token := p.GetBearerToken(ctx, key)
	if token == "" {
		return map[string]string{}
	}
	return map[string]string{"Authorization": "Bearer " + token}
}

// ------------------------------------------------------------- 预铸（E2）

// PremintResult 对应 premint_tokens 的返回 {"total","ok","failed"}。
type PremintResult struct {
	Total  int
	OK     int
	Failed int
}

// Premint 对应 drive_auth.premint_tokens：为所有 SA 预铸 token 写进
// 分账号缓存。有界并发（maxWorkers 钳 [1,16]）；每 SA 先随机睡
// [0, stagger)（stagger<=0 时 [0,0.5)）打散请求；缓存仍有效则跳过
// 记 ok（幂等）；单 SA 失败不影响其他。永不抛。
func (p *Pool) Premint(ctx context.Context, maxWorkers int, staggerSeconds float64) PremintResult {
	sas := p.AllSAs()
	res := PremintResult{Total: len(sas)}
	if len(sas) == 0 {
		return res
	}
	workers := maxWorkers
	if workers < 1 {
		workers = 1
	}
	if workers > 16 {
		workers = 16
	}
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)
	for i := range sas {
		sa := sas[i]
		g.Go(func() error {
			ok := p.premintOne(gctx, &sa, staggerSeconds)
			mu.Lock()
			if ok {
				res.OK++
			} else {
				res.Failed++
			}
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()
	p.log.Info("driveauth: SA token premint done", "total", res.Total, "ok", res.OK, "failed", res.Failed)
	return res
}

// premintOne 是 premint_tokens 的 _mint_one。
func (p *Pool) premintOne(ctx context.Context, sa *SA, staggerSeconds float64) bool {
	span := staggerSeconds
	if span <= 0 {
		span = 0.5
	}
	timer := time.NewTimer(time.Duration(p.cfg.RandFloat() * span * float64(time.Second)))
	select {
	case <-ctx.Done():
		timer.Stop()
		return false
	case <-timer.C:
	}
	email := sa.ClientEmail
	if email == "" {
		return false
	}
	if _, ok := p.GetCachedToken(email, tokenMinRemainSeconds); ok {
		return true
	}
	token := p.MintSAToken(ctx, sa, tokenTTLSeconds+tokenMinRemainSeconds)
	if token == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if cached, ok := p.tokens[email]; ok &&
		p.cfg.Now().Add(tokenMinRemainSeconds*time.Second).Before(cached.expire) {
		return true
	}
	p.tokens[email] = tokenEntry{token: token, expire: p.cfg.Now().Add(tokenTTLSeconds * time.Second)}
	return true
}

// PremintEnv 是启动钩子的 env 口径（background_tasks
// ._start_sa_premint）：延迟 SA_PREMINT_STARTUP_DELAY_SECONDS
// （默认 60、lo 0）、错峰 SA_PREMINT_STAGGER_SECONDS（默认 180、
// lo 0）、并发写死 2。
type PremintEnv struct {
	DelaySeconds   float64
	StaggerSeconds float64
	MaxWorkers     int
}

// PremintEnvFromEnv 组装启动钩子参数。
func PremintEnvFromEnv(getenv func(string) string) PremintEnv {
	return PremintEnv{
		DelaySeconds:   envFloatLo(getenv, "SA_PREMINT_STARTUP_DELAY_SECONDS", 60, 0),
		StaggerSeconds: envFloatLo(getenv, "SA_PREMINT_STAGGER_SECONDS", 180, 0),
		MaxWorkers:     2,
	}
}

// envFloatLo 复刻 env_util.env_float(name, default, lo)（无上限钳）。
func envFloatLo(getenv func(string) string, name string, def, lo float64) float64 {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return def
	}
	v, err := parseFloat64(raw)
	if err != nil {
		return def
	}
	if v < lo {
		v = lo
	}
	return v
}

// StartPremintHook 对应 background_tasks._start_sa_premint 的后台
// 线程形态：延迟后跑一轮 Premint；失败只记日志不挡启动。返回的
// cancel 函数供进程停机时取消等待。
func (p *Pool) StartPremintHook(ctx context.Context, env PremintEnv) {
	go func() {
		if env.DelaySeconds > 0 {
			timer := time.NewTimer(time.Duration(env.DelaySeconds * float64(time.Second)))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					p.log.Warn("driveauth: premint hook panicked", "panic", rec)
				}
			}()
			p.Premint(ctx, env.MaxWorkers, env.StaggerSeconds)
		}()
	}()
}

// AffinityStats 导出亲和命中率指标（S0 挂账 2）：hits/misses 为进程
// 累计计数，rate = hits/(hits+misses)，无样本时 rate=0。
func (p *Pool) AffinityStats() (hits, misses int64, rate float64) {
	hits = p.affinityHits.Load()
	misses = p.affinityMisses.Load()
	if hits+misses > 0 {
		rate = float64(hits) / float64(hits+misses)
	}
	return hits, misses, rate
}
