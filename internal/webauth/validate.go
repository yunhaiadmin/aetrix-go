package webauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// Querier 是 pgx 池/事务的公共面（吊销写入既要独立提交、也要能
// 随业务事务走）。
// Querier 是 dbx.Querier 的别名（批 13a 合一）。
type Querier = dbx.Querier

// Error 是鉴权失败的载体（对齐 FastAPI HTTPException 的
// status/detail 两元组）。与 httpx.HTTPError 同形但不合一
// （批 13c 核查）：httpx 依赖本包（ratelimit 取 ClientIP），
// 本包反向依赖 httpx 成环；本包在分层上低于 httpx，保留。
type Error struct {
	Status int
	Detail string
}

func (e *Error) Error() string { return e.Detail }

// RevokedSet 是吊销肯定结论的进程内缓存（对齐 security 的
// _revoked_cache 口径：只记肯定、上限 10000 满时整体清空）。
type RevokedSet struct {
	mu  sync.Mutex
	set map[string]bool
}

func NewRevokedSet() *RevokedSet { return &RevokedSet{set: map[string]bool{}} }

func (c *RevokedSet) Has(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.set[key]
}

func (c *RevokedSet) Add(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.set) >= 10000 {
		c.set = map[string]bool{}
	}
	c.set[key] = true
}

// ---- 解码缓存（强化：JWKS 式进程内缓存） ----

// decodeCache 缓存「签名已验」的载荷（键 = 令牌 SHA256）：命中
// 时跳过 HMAC 与 JSON 解析，时间声明仍逐次重查（checkTimeClaims
// 在 Validator.Decode 内每次执行），无陈旧窗口。
type decodeCache struct {
	mu sync.Mutex
	m  map[string]map[string]any
}

func newDecodeCache() *decodeCache { return &decodeCache{m: map[string]map[string]any{}} }

func (c *decodeCache) get(token string) (map[string]any, bool) {
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.m[key]
	return p, ok
}

func (c *decodeCache) put(token string, payload map[string]any) {
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:])
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= 10000 {
		c.m = map[string]map[string]any{}
	}
	c.m[key] = payload
}

// ---- Validator：校验 + 新鲜度执法 + 吊销增量同步 ----

// Validator 是一个进程一份的 JWT 校验器。Pool 为 nil 时吊销检查
// 走 fail-closed（查库不可用 = 拒绝），与 Python 的查库异常口径
// 一致。StartRevocationSync 是可选强化：不起同步时吊销检查逐次
// 查库（Python 即时口径）；起了同步且健康时内存负结论权威，
// 吊销可见延迟上界 = 同步健康窗口（1 秒，标称轮询 200ms）。
type Validator struct {
	Secret     []byte
	Pool       *pgxpool.Pool
	Log        *slog.Logger
	RevokedJTI *RevokedSet
	RevokedFam *RevokedSet

	cache     *decodeCache
	cacheOnce sync.Once

	syncMu      sync.Mutex
	syncStarted bool
	syncLastOK  time.Time
	wmJTI       time.Time
	wmFam       time.Time
}

// Decode 与包级 Decode 同语义，走进程内解码缓存。
func (v *Validator) Decode(token, expectedType string) map[string]any {
	v.cacheOnce.Do(func() {
		if v.cache == nil {
			v.cache = newDecodeCache()
		}
	})
	payload, ok := v.cache.get(token)
	if !ok {
		p, valid := verifyAndParse(v.Secret, token)
		if !valid {
			return nil
		}
		v.cache.put(token, p)
		payload = p
	}
	if !checkTimeClaims(payload, time.Now().Unix()) {
		return nil
	}
	if expectedType != "" {
		if typ, _ := payload["type"].(string); typ != expectedType {
			return nil
		}
	}
	return payload
}

// ResolveUserID 对齐 security.resolve_jwt_user_id（走缓存解码）。
func (v *Validator) ResolveUserID(token string) (int64, bool) {
	payload := v.Decode(token, "access")
	if payload == nil {
		return 0, false
	}
	return PyIntLoose(payload["sub"])
}

// syncHealthy 报告增量同步是否在健康窗口内（最近一次成功轮询
// 距今 < 1 秒）。健康时内存里的「未吊销」负结论权威（吊销行只
// 增不删、且都经水位轮询入集，漏检只可能来自最近 1 秒内的新行）。
func (v *Validator) syncHealthy() bool {
	v.syncMu.Lock()
	defer v.syncMu.Unlock()
	return v.syncStarted && time.Since(v.syncLastOK) < time.Second
}

// IsRevoked 对齐 security.is_jti_revoked / is_family_revoked 的
// 查法：缓存命中直接判；同步健康时负结论免查库；否则查库；
// **查库出错 fail-closed**（返回 error，调用方回 401「凭证校验
// 失败，请重新登录」）。table/column 只许内部常量调用。
func (v *Validator) isRevoked(ctx context.Context, cache *RevokedSet, table, column, key string) (bool, error) {
	if key == "" {
		return false, nil
	}
	if cache.Has(key) {
		return true, nil
	}
	if v.syncHealthy() {
		return false, nil
	}
	if v.Pool == nil {
		return false, errNoPool
	}
	var found bool
	err := v.Pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE `+column+` = $1)`, key).Scan(&found)
	if err != nil {
		return false, err
	}
	if found {
		cache.Add(key)
	}
	return found, nil
}

var errNoPool = &Error{Status: 401, Detail: "凭证校验失败，请重新登录"}

// IsJTIRevoked / IsFamilyRevoked 是 isRevoked 的两个定型入口。
func (v *Validator) IsJTIRevoked(ctx context.Context, jti string) (bool, error) {
	return v.isRevoked(ctx, v.RevokedJTI, "revoked_jwt", "jti", jti)
}

func (v *Validator) IsFamilyRevoked(ctx context.Context, fid string) (bool, error) {
	return v.isRevoked(ctx, v.RevokedFam, "revoked_token_families", "fid", fid)
}

// EnforceFreshness 对齐 security.enforce_token_freshness：
// 载荷为空 → 401「无效或已过期的凭证」；jti 吊销 → 401「凭证已
// 吊销，请重新登录」；家族吊销 → 401「会话已吊销，请重新登录」；
// tv 与用户 token_version 不符 → 401「密码已变更，请重新登录」。
// 吊销查库失败 fail-closed → 401「凭证校验失败，请重新登录」。
// tv 真值不可转 int → Python 未捕获 ValueError = 500，此处回 500。
func (v *Validator) EnforceFreshness(ctx context.Context, payload map[string]any, userTV int64) *Error {
	if payload == nil {
		return &Error{Status: 401, Detail: "无效或已过期的凭证"}
	}
	if jti, _ := payload["jti"].(string); jti != "" {
		revoked, err := v.IsJTIRevoked(ctx, jti)
		if err != nil {
			v.Log.Error("revoked_jwt lookup failed, fail-closed", "error", err)
			return &Error{Status: 401, Detail: "凭证校验失败，请重新登录"}
		}
		if revoked {
			return &Error{Status: 401, Detail: "凭证已吊销，请重新登录"}
		}
	}
	if fid, _ := payload["fid"].(string); fid != "" {
		revoked, err := v.IsFamilyRevoked(ctx, fid)
		if err != nil {
			v.Log.Error("revoked_token_families lookup failed, fail-closed", "error", err)
			return &Error{Status: 401, Detail: "凭证校验失败，请重新登录"}
		}
		if revoked {
			return &Error{Status: 401, Detail: "会话已吊销，请重新登录"}
		}
	}
	tvRaw := payload["tv"]
	var tv int64
	if Falsy(tvRaw) {
		tv = 0
	} else if n, ok := PyIntLoose(tvRaw); ok {
		tv = n
	} else {
		return &Error{Status: 500, Detail: "Internal Server Error"}
	}
	if tv != userTV {
		return &Error{Status: 401, Detail: "密码已变更，请重新登录"}
	}
	return nil
}

// ---- 吊销增量同步（强化） ----

// StartRevocationSync 启动吊销表增量同步协程：首轮全量装入未
// 过期吊销行，之后每 200ms 按 revoked_at 水位增量拉新行入集。
// 同步只增不减（吊销行过期清理后集内残留只会让已过期令牌继续
// 被拒——令牌本身已过期、解码层先拒，无可观察差异；集满 10000
// 整体清空的口径与 Python 缓存一致）。ctx 取消即退出。
func (v *Validator) StartRevocationSync(ctx context.Context) {
	if v.Pool == nil {
		return
	}
	safego.Go(v.Log, "webauth-revocation-sync", func() {
		failures := 0
		for {
			ok := false
			safego.Run(v.Log, "webauth-revocation-sync", func() { ok = v.syncOnce(ctx) })
			if ok {
				failures = 0
			} else {
				failures++
			}
			// 失败退避：DB 故障时原 200ms 定频重试会以 5 轮/秒
			// 打 Warn（每轮至多 2 条）并持续锤 DB；指数退避封顶
			// 5s，成功即回 200ms，吊销传播延迟上界仍为秒级。
			timer := time.NewTimer(revocationSyncDelay(failures))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	})
}

func (v *Validator) syncOnce(ctx context.Context) bool {
	ok := true
	if err := v.syncTable(ctx, "revoked_jwt", "jti", v.RevokedJTI, &v.wmJTI); err != nil {
		v.Log.Warn("revocation sync jti failed", "error", err)
		ok = false
	}
	if err := v.syncTable(ctx, "revoked_token_families", "fid", v.RevokedFam, &v.wmFam); err != nil {
		v.Log.Warn("revocation sync family failed", "error", err)
		ok = false
	}
	if ok {
		v.syncMu.Lock()
		v.syncStarted = true
		v.syncLastOK = time.Now()
		v.syncMu.Unlock()
	}
	return ok
}

// revocationSyncDelay 是吊销同步轮间隔：成功 200ms；连续失败
// 200ms 起指数退避、封顶 5s。
func revocationSyncDelay(consecutiveFailures int) time.Duration {
	delay := 200 * time.Millisecond
	for i := 0; i < consecutiveFailures && delay < 5*time.Second; i++ {
		delay *= 2
	}
	if delay > 5*time.Second {
		delay = 5 * time.Second
	}
	return delay
}

func (v *Validator) syncTable(ctx context.Context, table, column string, set *RevokedSet, wm *time.Time) error {
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := v.Pool.Query(qctx,
		`SELECT `+column+`, revoked_at FROM `+table+
			` WHERE revoked_at >= $1 AND expires_at > $2`, *wm, NowWall())
	if err != nil {
		return err
	}
	defer rows.Close()
	maxWM := *wm
	for rows.Next() {
		var key string
		var revokedAt time.Time
		if err := rows.Scan(&key, &revokedAt); err != nil {
			return err
		}
		set.Add(key)
		if revokedAt.After(maxWM) {
			maxWM = revokedAt
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	*wm = maxWM
	return nil
}

// ---- 吊销写入（security.revoke_jti / revoke_token_family /
// revoke_all_user_tokens） ----

// RevokeJTI 对齐 security.revoke_jti：merge 落库（已存在行更新
// user_id/reason/expires_at、revoked_at 保留首写值）、提交成功
// 后才加进程内缓存；异常静默（Python 吞异常回滚返回）。
// q 由调用方给（独立执行 = Python 的内部 commit；随业务事务时
// 缓存添加点位与 Python 的 commit 后添加有细差，见 §14）。
func RevokeJTI(ctx context.Context, q Querier, set *RevokedSet, jti string, userID int64, reason string) {
	if jti == "" {
		return
	}
	now := NowWall()
	_, err := q.Exec(ctx,
		`INSERT INTO revoked_jwt (jti, user_id, reason, revoked_at, expires_at)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (jti) DO UPDATE
		 SET user_id = EXCLUDED.user_id, reason = EXCLUDED.reason,
		     expires_at = EXCLUDED.expires_at`,
		jti, userID, reason, now, now.Add(31*24*time.Hour))
	if err != nil {
		return
	}
	if set != nil {
		set.Add(jti)
	}
}

// RevokeFamily 对齐 security.revoke_token_family（同 RevokeJTI
// 口径，表换 revoked_token_families）。
func RevokeFamily(ctx context.Context, q Querier, set *RevokedSet, fid string, userID int64, reason string) {
	if fid == "" {
		return
	}
	now := NowWall()
	_, err := q.Exec(ctx,
		`INSERT INTO revoked_token_families (fid, user_id, reason, revoked_at, expires_at)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (fid) DO UPDATE
		 SET user_id = EXCLUDED.user_id, reason = EXCLUDED.reason,
		     expires_at = EXCLUDED.expires_at`,
		fid, userID, reason, now, now.Add(31*24*time.Hour))
	if err != nil {
		return
	}
	if set != nil {
		set.Add(fid)
	}
}

// BumpTokenVersion 对齐 security.revoke_all_user_tokens 的原子
// 自增（coalesce 兜 NULL）；错误返回给调用方（Python 本函数吞
// 异常——吞与不吞由调用方按各自原文决定）。
func BumpTokenVersion(ctx context.Context, q Querier, userID int64) error {
	_, err := q.Exec(ctx,
		`UPDATE web_users SET token_version = coalesce(token_version, 0) + 1
		 WHERE id = $1`, userID)
	return err
}

// RevokeAllUserTokens 是 BumpTokenVersion 的吞异常形态（对齐
// security.revoke_all_user_tokens 本体）。
func RevokeAllUserTokens(ctx context.Context, q Querier, log *slog.Logger, userID int64) {
	if err := BumpTokenVersion(ctx, q, userID); err != nil && log != nil {
		log.Error("revoke_all_user_tokens failed", "user_id", userID, "error", err)
	}
}
