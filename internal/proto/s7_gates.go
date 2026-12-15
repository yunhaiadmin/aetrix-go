package proto

// S7 · 流面门禁与观测：HTTP 错误形、防盗链 Referer、三层路径授权、
// stream_limits 租约、shared_quota_pace、起播/取用/活动事件、
// 流量计量。对齐 play_sign.py / path_auth.py / stream_limits.py /
// shared_quota_pace.py / play_events.py / play_access_events.py /
// watch_activity.py / traffic_meter.py。

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/period"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// s7HTTPError 是 S7 链内的错误形（gateError 的超集：带响应头，
// pace 的 X-Error-Code / Retry-After 要用）。
type s7HTTPError struct {
	Status  int
	Detail  string
	Headers map[string]string
}

func (e *s7HTTPError) Error() string { return e.Detail }

func s7Err(status int, detail string) *s7HTTPError {
	return &s7HTTPError{Status: status, Detail: detail}
}

// isNoRows 对齐 SQLAlchemy .first() 的空结果判定。
func isNoRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows)
}

func gateToS7(ge *gateError) *s7HTTPError {
	if ge == nil {
		return nil
	}
	return &s7HTTPError{Status: ge.Status, Detail: ge.Detail}
}

// ---- 防盗链 Referer（play_sign.check_referer） -------------------------------

func normalizeRefererHost(raw string) string {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" {
		return ""
	}
	host := raw
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		host = u.Hostname()
	} else {
		host = strings.Split(raw, "/")[0]
		host = strings.Split(host, ":")[0]
	}
	host = strings.TrimRight(strings.TrimSpace(host), ".")
	if host == "" || strings.ContainsAny(host, " \t\r\n") {
		return ""
	}
	return host
}

// allowedReferers 对齐 get_allowed_referers（直读 system_configs 行）。
func (s *Server) allowedReferers(ctx context.Context) ([]string, error) {
	var val string
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(value,'') FROM system_configs WHERE key='play_allowed_referers'`).
		Scan(&val)
	if err != nil {
		return nil, err
	}
	var hosts []string
	seen := map[string]bool{}
	for _, part := range strings.Split(val, ",") {
		h := normalizeRefererHost(part)
		if h != "" && !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	return hosts, nil
}

// checkReferer 对齐 check_referer：读失败 fail-open。
func (s *Server) checkReferer(ctx context.Context, r *http.Request) *s7HTTPError {
	whitelist, err := s.allowedReferers(ctx)
	if err != nil {
		return nil
	}
	if len(whitelist) == 0 {
		return nil
	}
	referer := r.Header.Get("Referer")
	if referer == "" {
		return nil
	}
	host := ""
	if u, perr := url.Parse(referer); perr == nil {
		host = strings.TrimRight(strings.ToLower(u.Hostname()), ".")
	}
	for _, h := range whitelist {
		if host == h {
			return nil
		}
	}
	return s7Err(403, "Referer 不在白名单")
}

// ---- 三层路径授权（path_auth.check_path_access） ------------------------------

func underPrefix(prefix, rel string) bool {
	if prefix == "/" {
		return true
	}
	return rel == prefix || strings.HasPrefix(rel, prefix+"/")
}

func (s *Server) pathPrefixes(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// checkPathAccess 对齐 check_path_access：放行回 ""；拒绝回原因；
// DB 异常 fail-closed 回「授权判定异常，无法确认播放权限」。
func (s *Server) checkPathAccess(ctx context.Context, userID *int64, it *readapi.Item) string {
	mountID, rel, ok := parseMountPath(derefStr(it.FilePath))
	if !ok {
		return ""
	}
	type layer struct {
		name     string
		prefixes []string
	}
	var layers []layer
	fail := func() string { return "授权判定异常，无法确认播放权限" }
	if userID != nil {
		var templateID *int64
		err := s.pool.QueryRow(ctx,
			`SELECT role_template_id FROM user_role_templates WHERE user_id=$1 LIMIT 1`,
			*userID).Scan(&templateID)
		if err != nil && !isNoRows(err) {
			return fail()
		}
		if templateID != nil {
			prefixes, err := s.pathPrefixes(ctx,
				`SELECT path_prefix FROM role_template_source_path_grants
				 WHERE role_template_id=$1 AND mount_id=$2`, *templateID, mountID)
			if err != nil {
				return fail()
			}
			if len(prefixes) > 0 {
				layers = append(layers, layer{"角色模板", prefixes})
			}
		}
		prefixes, err := s.pathPrefixes(ctx,
			`SELECT path_prefix FROM user_source_path_grants
			 WHERE user_id=$1 AND mount_id=$2`, *userID, mountID)
		if err != nil {
			return fail()
		}
		if len(prefixes) > 0 {
			layers = append(layers, layer{"用户", prefixes})
		}
	}
	if it.LibraryID != nil {
		prefixes, err := s.pathPrefixes(ctx,
			`SELECT path_prefix FROM library_access_grants
			 WHERE library_id=$1 AND mount_id=$2`, *it.LibraryID, mountID)
		if err != nil {
			return fail()
		}
		if len(prefixes) > 0 {
			layers = append(layers, layer{"库", prefixes})
		}
	}
	if len(layers) == 0 {
		return ""
	}
	for _, l := range layers {
		okAny := false
		for _, p := range l.prefixes {
			if underPrefix(p, rel) {
				okAny = true
				break
			}
		}
		if !okAny {
			return fmt.Sprintf("该路径未获%s授权，无法播放", l.name)
		}
	}
	return ""
}

// ---- stream_limits（stream_limits.py） ----------------------------------------

type streamPolicy struct {
	MountID    int64
	Prefix     string
	MaxStreams int
}

func normalizePolicyPrefix(raw any) (string, bool) {
	str, ok := raw.(string)
	if !ok {
		return "", false
	}
	prefix := strings.TrimSpace(str)
	if prefix == "" {
		return "", false
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	if len(prefix) > 1 {
		prefix = strings.TrimRight(prefix, "/")
	}
	if prefix == "" {
		prefix = "/"
	}
	return prefix, true
}

func parseStreamPolicies(raw string) []streamPolicy {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var data []map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil
	}
	var out []streamPolicy
	for _, row := range data {
		mid, ok1 := jsonNumber(row["mount_id"])
		maxS, ok2 := jsonNumber(row["max_streams"])
		prefix, ok3 := normalizePolicyPrefix(row["prefix"])
		if !ok1 || !ok2 || !ok3 || maxS < 1 {
			continue
		}
		out = append(out, streamPolicy{MountID: mid, Prefix: prefix, MaxStreams: int(maxS)})
	}
	return out
}

func jsonNumber(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return i, err == nil
	}
	return 0, false
}

// loadStreamPolicies 对齐 load_policies：表优先（60 秒进程缓存）、
// 表空/读失败回落配置 JSON。
func (s *Server) loadStreamPolicies(ctx context.Context) []streamPolicy {
	st := &s.s7.streamPol
	now := time.Now()
	st.mu.Lock()
	if !st.at.IsZero() && now.Sub(st.at) < 60*time.Second {
		rows := st.rows
		st.mu.Unlock()
		return rows
	}
	st.mu.Unlock()
	var tableRows []streamPolicy
	rows, err := s.pool.Query(ctx,
		`SELECT mount_id, path_prefix, max_concurrent_streams
		 FROM source_path_policies ORDER BY priority DESC, path_prefix`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var mid, maxS int64
			var prefixRaw string
			if err := rows.Scan(&mid, &prefixRaw, &maxS); err != nil {
				continue
			}
			prefix, ok := normalizePolicyPrefix(prefixRaw)
			if !ok || maxS < 1 {
				continue
			}
			tableRows = append(tableRows, streamPolicy{mid, prefix, int(maxS)})
		}
		_ = rows.Err()
	}
	if len(tableRows) > 0 {
		st.mu.Lock()
		st.at, st.rows = now, tableRows
		st.mu.Unlock()
		return tableRows
	}
	raw := s.shared.ConfigString(ctx, "stream_path_limits", "")
	return parseStreamPolicies(raw)
}

const streamLimitAcquireLua = `
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', ARGV[1])
if redis.call('ZSCORE', KEYS[1], ARGV[3]) then
  redis.call('ZADD', KEYS[1], tonumber(ARGV[1]) + tonumber(ARGV[2]), ARGV[3])
  return 1
end
if redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[4]) then
  return 0
end
redis.call('ZADD', KEYS[1], tonumber(ARGV[1]) + tonumber(ARGV[2]), ARGV[3])
return 1
`

func streamLimitLeaseTTL() int {
	return envx.Int(os.Getenv("STREAM_LIMIT_LEASE_TTL_SEC"), 600, 30, 3600)
}

func streamScopeKey(p streamPolicy) string {
	sum := sha1.Sum([]byte(p.Prefix))
	return fmt.Sprintf("aetrix:streamlim:%d:%s", p.MountID, hex.EncodeToString(sum[:])[:12])
}

func streamLeaseID(identity, itemKey string) string {
	sum := sha256.Sum256([]byte(identity + "\x1f" + itemKey))
	return hex.EncodeToString(sum[:])[:32]
}

// enforceStreamLimit 对齐 _enforce_stream_limit + stream_limits.acquire：
// 放行回 nil；超限回 429 错误形；一切异常 fail-open。
func (s *Server) enforceStreamLimit(ctx context.Context, r *http.Request, user *readapi.User, it *readapi.Item, itemGUID string) *s7HTTPError {
	mountID, rel, ok := parseMountPath(derefStr(it.FilePath))
	if !ok {
		return nil
	}
	var matched []streamPolicy
	func() {
		defer func() { _ = recover() }()
		for _, p := range s.loadStreamPolicies(ctx) {
			if p.MountID == mountID && underPrefix(p.Prefix, rel) {
				matched = append(matched, p)
			}
		}
	}()
	if len(matched) == 0 || s.s5Redis == nil {
		return nil
	}
	identity := streamClientIdentity(r, user)
	leaseID := streamLeaseID(identity, itemGUID)
	ttl := streamLimitLeaseTTL()
	now := float64(time.Now().UnixNano()) / 1e9
	var acquired []streamPolicy
	for _, p := range matched {
		res, err := s.s5Redis.Eval(ctx, streamLimitAcquireLua,
			[]string{streamScopeKey(p)},
			strconv.FormatFloat(now, 'f', 6, 64),
			strconv.Itoa(ttl), leaseID, strconv.Itoa(p.MaxStreams))
		if err != nil {
			return nil // fail-open
		}
		n, _ := res.(int64)
		if n == 1 {
			acquired = append(acquired, p)
			continue
		}
		// 回滚已占（ZREM 尽力而为，靠 DEL 不行——用 EVAL 做 ZREM）。
		for _, done := range acquired {
			_, _ = s.s5Redis.Eval(ctx, `return redis.call('ZREM', KEYS[1], ARGV[1])`,
				[]string{streamScopeKey(done)}, leaseID)
		}
		return s7Err(429, fmt.Sprintf("目录「%s」的同时播放已达上限（%d 路），请稍后再试",
			p.Prefix, p.MaxStreams))
	}
	return nil
}

// ---- shared_quota_pace（shared_quota_pace.py） --------------------------------

type paceConfig struct {
	Enabled     bool
	GlobalCap   int
	CooldownSec float64
	PerFileCap  int
	LeaseSec    float64
}

var paceDefaults = paceConfig{Enabled: false, GlobalCap: 8, CooldownSec: 3, PerFileCap: 2, LeaseSec: 120}

var paceEnvByKey = map[string]string{
	"shared_quota_pace_enabled":              "SHARED_QUOTA_PACE_ENABLED",
	"shared_quota_pace_global_concurrency":   "SHARED_QUOTA_PACE_GLOBAL_CONCURRENCY",
	"shared_quota_pace_user_cooldown_sec":    "SHARED_QUOTA_PACE_USER_COOLDOWN_SEC",
	"shared_quota_pace_per_file_concurrency": "SHARED_QUOTA_PACE_PER_FILE_CONCURRENCY",
	"shared_quota_pace_lease_sec":            "SHARED_QUOTA_PACE_LEASE_SEC",
}

var paceDefaultStr = map[string]string{
	"shared_quota_pace_enabled":              "0",
	"shared_quota_pace_global_concurrency":   "8",
	"shared_quota_pace_user_cooldown_sec":    "3",
	"shared_quota_pace_per_file_concurrency": "2",
	"shared_quota_pace_lease_sec":            "120",
}

func (s *Server) pacePick(ctx context.Context, key string) string {
	if v, ok := os.LookupEnv(paceEnvByKey[key]); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if v := s.shared.ConfigString(ctx, key, ""); strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return paceDefaultStr[key]
}

func paceAsBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func paceAsInt(raw string, def, lo, hi int) int {
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return def
	}
	v := int(f)
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func (s *Server) loadPaceConfig(ctx context.Context) paceConfig {
	defer func() { _ = recover() }()
	if !paceAsBool(s.pacePick(ctx, "shared_quota_pace_enabled")) {
		return paceDefaults
	}
	return paceConfig{
		Enabled:     true,
		GlobalCap:   paceAsInt(s.pacePick(ctx, "shared_quota_pace_global_concurrency"), 8, 0, 100000),
		CooldownSec: float64(paceAsInt(s.pacePick(ctx, "shared_quota_pace_user_cooldown_sec"), 3, 0, 3600)),
		PerFileCap:  paceAsInt(s.pacePick(ctx, "shared_quota_pace_per_file_concurrency"), 2, 0, 100000),
		LeaseSec:    float64(paceAsInt(s.pacePick(ctx, "shared_quota_pace_lease_sec"), 120, 30, 3600)),
	}
}

const (
	paceCodeGlobal          = "shared_quota_pace_global"
	paceCodeUserCooldown    = "shared_quota_pace_user_cooldown"
	paceCodePerFile         = "shared_quota_pace_per_file"
	paceCodeTransferRequire = "shared_quota_transfer_required"
)

var paceMessages = map[string]string{
	paceCodeGlobal:          "共享播放同时起播过多，请稍后再试",
	paceCodeUserCooldown:    "共享源起播过于频繁，请稍后再试",
	paceCodePerFile:         "该共享文件同时播放已达上限，请稍后再试",
	paceCodeTransferRequire: "共享源额度已耗尽，请先转存到自己的盘后再播",
}

var paceStatus = map[string]int{
	paceCodeGlobal: 429, paceCodeUserCooldown: 429,
	paceCodePerFile: 429, paceCodeTransferRequire: 409,
}

func paceHTTP(code string, retryAfter *int) *s7HTTPError {
	e := &s7HTTPError{
		Status:  paceStatus[code],
		Detail:  code + ": " + paceMessages[code],
		Headers: map[string]string{"X-Error-Code": code},
	}
	if retryAfter != nil {
		e.Headers["Retry-After"] = strconv.Itoa(*retryAfter)
	}
	return e
}

// containsStandalone429 对齐 Python 正则 (?<!\d)429(?!\d)（RE2 无
// 前后视，手工判定数字边界）。
func containsStandalone429(s string) bool {
	for i := 0; i+3 <= len(s); i++ {
		if s[i] == '4' && s[i+1] == '2' && s[i+2] == '9' {
			if i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
				continue
			}
			if i+3 < len(s) && s[i+3] >= '0' && s[i+3] <= '9' {
				continue
			}
			return true
		}
	}
	return false
}

// isKnownDriveQuotaHTTP 对齐 is_known_drive_quota_http。
func isKnownDriveQuotaHTTP(status int, detail string) bool {
	if status == 429 {
		return true
	}
	if status == 503 && containsStandalone429(detail) {
		return true
	}
	return false
}

// paceTransferRequired 对齐 transfer_required_http。
func (s *Server) paceTransferRequired(ctx context.Context, personalCopy bool) *s7HTTPError {
	if personalCopy {
		return nil
	}
	cfg := s.loadPaceConfig(ctx)
	if !cfg.Enabled {
		return nil
	}
	return paceHTTP(paceCodeTransferRequire, nil)
}

func paceDigest(text string, n int) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:n]
}

func paceMember(userKey, fileID string) string {
	return paceDigest(userKey+"\x1f"+fileID, 32)
}

const paceAdmitLua = `
local now = tonumber(ARGV[1])
local ttl = tonumber(ARGV[2])
local cooldown = tonumber(ARGV[3])
local global_cap = tonumber(ARGV[4])
local file_cap = tonumber(ARGV[5])
local member = ARGV[6]

local function wait_from(key)
  local head = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
  local wait = ttl
  if head[2] ~= nil then
    wait = tonumber(head[2]) - now
  end
  if wait < 1 then
    wait = 1
  end
  return math.ceil(wait)
end

redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now)
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', now)
if redis.call('ZSCORE', KEYS[1], member) then
  local exp = now + ttl
  redis.call('ZADD', KEYS[1], exp, member)
  redis.call('ZADD', KEYS[2], exp, member)
  redis.call('EXPIRE', KEYS[1], math.ceil(ttl) + 30)
  redis.call('EXPIRE', KEYS[2], math.ceil(ttl) + 30)
  return {1, 'refresh', 0}
end
if cooldown > 0 then
  local left = redis.call('TTL', KEYS[3])
  if left and left > 0 then
    return {0, 'shared_quota_pace_user_cooldown', left}
  end
end
if global_cap > 0 and redis.call('ZCARD', KEYS[1]) >= global_cap then
  return {0, 'shared_quota_pace_global', wait_from(KEYS[1])}
end
if file_cap > 0 and redis.call('ZCARD', KEYS[2]) >= file_cap then
  return {0, 'shared_quota_pace_per_file', wait_from(KEYS[2])}
end
local exp = now + ttl
redis.call('ZADD', KEYS[1], exp, member)
redis.call('ZADD', KEYS[2], exp, member)
redis.call('EXPIRE', KEYS[1], math.ceil(ttl) + 30)
redis.call('EXPIRE', KEYS[2], math.ceil(ttl) + 30)
if cooldown > 0 then
  redis.call('SET', KEYS[3], '1', 'EX', math.ceil(cooldown))
end
return {1, 'ok', 0}
`

// paceMemoryStore 对齐 _MemoryStore（同序：刷新 → 冷却 → 全局 → 单文件）。
type paceMemoryStore struct {
	mu        sync.Mutex
	leases    map[string]float64
	fileOf    map[string]string
	files     map[string]map[string]bool
	userUntil map[string]float64
}

func newPaceMemoryStore() *paceMemoryStore {
	return &paceMemoryStore{
		leases:    map[string]float64{},
		fileOf:    map[string]string{},
		files:     map[string]map[string]bool{},
		userUntil: map[string]float64{},
	}
}

func (m *paceMemoryStore) expire(now float64) {
	for member, exp := range m.leases {
		if exp <= now {
			delete(m.leases, member)
			fk := m.fileOf[member]
			delete(m.fileOf, member)
			if bucket, ok := m.files[fk]; ok {
				delete(bucket, member)
				if len(bucket) == 0 {
					delete(m.files, fk)
				}
			}
		}
	}
}

func (m *paceMemoryStore) soonest(now float64, members map[string]bool, leaseSec float64) int {
	var times []float64
	if members == nil {
		for _, exp := range m.leases {
			times = append(times, exp)
		}
	} else {
		for member := range members {
			if exp, ok := m.leases[member]; ok {
				times = append(times, exp)
			}
		}
	}
	wait := leaseSec
	if len(times) > 0 {
		min := times[0]
		for _, t := range times {
			if t < min {
				min = t
			}
		}
		wait = min - now
	}
	if wait < 1 {
		wait = 1
	}
	return int(math.Ceil(wait))
}

func (m *paceMemoryStore) admit(cfg paceConfig, userKey, fileID string, now float64) *s7HTTPError {
	member := paceMember(userKey, fileID)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire(now)
	if _, ok := m.leases[member]; ok {
		m.leases[member] = now + cfg.LeaseSec
		return nil
	}
	if cfg.CooldownSec > 0 {
		if until, ok := m.userUntil[userKey]; ok && until > now {
			retry := int(math.Ceil(until - now))
			if retry < 1 {
				retry = 1
			}
			return paceHTTP(paceCodeUserCooldown, &retry)
		}
	}
	if cfg.GlobalCap > 0 && len(m.leases) >= cfg.GlobalCap {
		retry := m.soonest(now, nil, cfg.LeaseSec)
		return paceHTTP(paceCodeGlobal, &retry)
	}
	bucket := m.files[fileID]
	if cfg.PerFileCap > 0 && len(bucket) >= cfg.PerFileCap {
		retry := m.soonest(now, bucket, cfg.LeaseSec)
		return paceHTTP(paceCodePerFile, &retry)
	}
	m.leases[member] = now + cfg.LeaseSec
	m.fileOf[member] = fileID
	if m.files[fileID] == nil {
		m.files[fileID] = map[string]bool{}
	}
	m.files[fileID][member] = true
	if cfg.CooldownSec > 0 {
		m.userUntil[userKey] = now + cfg.CooldownSec
	}
	return nil
}

// admitSharedStart 对齐 admit_shared_start。
func (s *Server) admitSharedStart(ctx context.Context, user *readapi.User, fileID string) *s7HTTPError {
	cfg := s.loadPaceConfig(ctx)
	if !cfg.Enabled {
		return nil
	}
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return nil
	}
	userKey := "anon"
	if user != nil {
		userKey = strconv.FormatInt(user.ID, 10)
	}
	now := float64(time.Now().UnixNano()) / 1e9
	if s.s5Redis != nil {
		if denied, ok := s.paceAdmitRedis(ctx, cfg, userKey, fileID, now); ok {
			return denied
		}
	}
	defer func() { _ = recover() }()
	return s.s7.paceMem.admit(cfg, userKey, fileID, now)
}

// paceAdmitRedis 回 (denied, true) 表示 Redis 路有结论；(_, false) 回落内存。
func (s *Server) paceAdmitRedis(ctx context.Context, cfg paceConfig, userKey, fileID string, now float64) (*s7HTTPError, bool) {
	member := paceMember(userKey, fileID)
	fileKey := "aetrix:sqpace:f:" + paceDigest(fileID, 16)
	userKeyRedis := "aetrix:sqpace:u:" + paceDigest(userKey, 16)
	res, err := s.s5Redis.Eval(ctx, paceAdmitLua,
		[]string{"aetrix:sqpace:g", fileKey, userKeyRedis},
		strconv.FormatFloat(now, 'f', 6, 64),
		strconv.FormatFloat(cfg.LeaseSec, 'f', 3, 64),
		strconv.FormatFloat(cfg.CooldownSec, 'f', 3, 64),
		strconv.Itoa(cfg.GlobalCap), strconv.Itoa(cfg.PerFileCap), member)
	if err != nil {
		return nil, false
	}
	arr, ok := res.([]any)
	if !ok || len(arr) < 3 {
		return nil, false
	}
	okN, _ := arr[0].(int64)
	if okN == 1 {
		return nil, true
	}
	code, _ := arr[1].(string)
	retry, _ := arr[2].(int64)
	if _, known := paceStatus[code]; !known || code == paceCodeTransferRequire {
		return nil, false
	}
	if retry < 1 {
		retry = 1
	}
	ri := int(retry)
	return paceHTTP(code, &ri), true
}

// isSharedDriveStart 对齐 is_shared_drive_start。
func isSharedDriveStart(it *readapi.Item, requestedVariant string, playVariant *readyVariant) bool {
	if strings.TrimSpace(derefStr(it.DriveFileID)) == "" {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(derefStr(it.FilePath)), "byos://") {
		return false
	}
	switch requestedVariant {
	case variantByosDriveRelay, variantByos115Direct, variantByosDriveDirect:
		return false
	}
	if playVariant != nil && playVariant.OwnerScope == "user" {
		return false
	}
	return true
}

// ---- 起播事件（play_events.note_play_start + api._note_play_start_safe） ------

type playStartEvent struct {
	Provider  string
	MountID   *int64
	UserID    *int64
	ItemID    *int64
	Method    string
	Variant   string
	Result    string
	ErrorKind string
	ResolveMs *int
	TotalMs   *int
}

// playStartThrottleWindow 起播事件去重窗口（L-088）：分段取流
// 客户端约 2 秒一个 Range 请求、一场播放数千行。60 秒同键只记
// 一次后，一场 2 小时电影约 120 行；消费方口径：census 计数
// 回到「起播」语义，RecentPlayStarts 闲置闸（5 分钟计数）
// 单会话贡献 5、预存闸阈值 5 仍触发，缺集闸阈值 30 需约
// 6 路并发会话才触发（单人观看不再长期挡住缺集核算）。
const playStartThrottleWindow = 60 * time.Second

// notePlayStartSafe 对齐 _note_play_start_safe：从条目推导源维度后入队。
// L-088 起加节流：键 (user,item,method,variant,result,error_kind)
// 窗口内只记一次，流量计量走独立链路不受影响。
func (s *Server) notePlayStartSafe(it *readapi.Item, ev playStartEvent) {
	defer func() { _ = recover() }()
	if !s.s7.playEventsOn {
		return
	}
	key := "|"
	if ev.UserID != nil {
		key = strconv.FormatInt(*ev.UserID, 10) + key
	}
	key += strconv.FormatInt(it.ID, 10) + "|" + ev.Method + "|" +
		ev.Variant + "|" + ev.Result + "|" + ev.ErrorKind
	now := time.Now()
	st := s.s7
	st.playMu.Lock()
	if st.playLast == nil {
		st.playLast = map[string]time.Time{}
	}
	if last, ok := st.playLast[key]; ok && now.Sub(last) < playStartThrottleWindow {
		st.playMu.Unlock()
		return
	}
	st.playLast[key] = now
	if len(st.playLast) > 8192 {
		cutoff := now.Add(-playStartThrottleWindow)
		for k, v := range st.playLast {
			if v.Before(cutoff) {
				delete(st.playLast, k)
			}
		}
	}
	st.playMu.Unlock()
	provider := "local"
	var mountID *int64
	if mid, _, ok := parseMountPath(derefStr(it.FilePath)); ok {
		provider = "mount"
		m := mid
		mountID = &m
	} else if strings.TrimSpace(derefStr(it.DriveFileID)) != "" {
		provider = "drive"
	}
	ev.Provider = provider
	ev.MountID = mountID
	id := it.ID
	ev.ItemID = &id
	select {
	case s.s7.playEvents <- ev:
	default: // 队列满静默丢弃（play_events 铁律）
	}
}

// playEventsFlusher 对齐 play_events 后台批量落库（50 条/1 秒）。
func (s *Server) playEventsFlusher() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var batch []playStartEvent
	flush := func() {
		if len(batch) == 0 {
			return
		}
		events := batch
		batch = nil
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, ev := range events {
			result := "ok"
			if ev.Result == "error" {
				result = "error"
			}
			_, _ = s.pool.Exec(ctx, `INSERT INTO emby_play_start_events
				(created_at, user_id, item_id, provider, mount_id, method,
				 variant, result, error_kind, resolve_ms, total_ms)
				VALUES (now(),$1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
				ev.UserID, ev.ItemID, truncStr(ev.Provider, 30), ev.MountID,
				nullableTrunc(ev.Method, 30), nullableTrunc(ev.Variant, 30),
				result, nullableTrunc(ev.ErrorKind, 40), ev.ResolveMs, ev.TotalMs)
		}
	}
	for {
		select {
		case ev := <-s.s7.playEvents:
			batch = append(batch, ev)
			if len(batch) >= 50 {
				flush()
			}
		case <-tick.C:
			flush()
		}
	}
}

func truncStr(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func nullableTrunc(s string, n int) any {
	if s == "" {
		return nil
	}
	return truncStr(s, n)
}

// notePlayAccessFull 对齐 note_play_access（带 detail 版；S5 的
// notePlayAccess 无 detail 参数，video_stream 的 copy_resolve 事件
// 需要 detail）。节流键与 Python 一致：(user, item, action, result,
// reason)。
func (s *Server) notePlayAccessFull(ctx context.Context, userID, itemID *int64, entry, action, result, reason string, detail map[string]any) {
	defer func() { _ = recover() }()
	key := ""
	if userID != nil {
		key += strconv.FormatInt(*userID, 10)
	}
	key += "|"
	if itemID != nil {
		key += strconv.FormatInt(*itemID, 10)
	}
	key += "|" + action + "|" + result + "|" + truncStr(reason, 200)
	f := s.s5
	f.accessMu.Lock()
	if last, ok := f.accessLast[key]; ok && time.Since(last) < 10*time.Second {
		f.accessMu.Unlock()
		return
	}
	f.accessLast[key] = time.Now()
	f.accessMu.Unlock()
	var bindingID *int64
	if userID != nil {
		if b := s.activeBinding(ctx, *userID, "drive"); b != nil {
			bindingID = &b.ID
		}
	}
	var detailJSON *string
	if detail != nil {
		if b, err := json.Marshal(detail); err == nil {
			str := string(b)
			detailJSON = &str
		}
	}
	// Python 侧 reason/detail 缺省落 NULL（copy_resolve 等事件实测）。
	var reasonPtr *string
	if reason != "" {
		rs := truncStr(reason, 200)
		reasonPtr = &rs
	}
	_, _ = s.pool.Exec(ctx, `INSERT INTO drive_play_access_events
		(user_id, binding_id, item_id, entry, action, result, reason, detail, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,now())`,
		userID, bindingID, itemID, truncStr(entry, 20), truncStr(action, 40),
		truncStr(result, 40), reasonPtr, detailJSON)
}

// ---- 观看活动（watch_activity.note_stream_activity） ---------------------------

// noteWatchActivity 对齐 _note_watch_activity：只记 200/206。
func (s *Server) noteWatchActivity(r *http.Request, user *readapi.User, it *readapi.Item, statusCode int) {
	defer func() { _ = recover() }()
	if statusCode != 200 && statusCode != 206 {
		return
	}
	if user == nil || it == nil {
		return
	}
	if !s.s7.watchEventsOn {
		return
	}
	deviceKey := streamClientIdentity(r, user)
	key := fmt.Sprintf("%d|%d|%s", user.ID, it.ID, truncStr(deviceKey, 128))
	st := s.s7
	st.watchMu.Lock()
	if last, ok := st.watchLast[key]; ok && time.Since(last) < 20*time.Second {
		st.watchMu.Unlock()
		return
	}
	st.watchLast[key] = time.Now()
	if len(st.watchLast) > 8192 {
		cutoff := time.Now().Add(-20 * time.Second)
		for k, v := range st.watchLast {
			if v.Before(cutoff) {
				delete(st.watchLast, k)
			}
		}
	}
	st.watchMu.Unlock()
	ev := watchEvent{UserID: user.ID, ItemID: it.ID, DeviceKey: truncStr(deviceKey, 128)}
	select {
	case st.watchEvents <- ev:
	default:
	}
}

type watchEvent struct {
	UserID    int64
	ItemID    int64
	DeviceKey string
}

// watchActivityFlusher 对齐 watch_activity 的批量落库（apply_touch
// 语义：无行建行开段；乱序忽略；间隔超 10 分钟旧段滚入
// pending_segments 后开新段；否则只滚末时间）。
func (s *Server) watchActivityFlusher() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var batch []watchEvent
	flush := func() {
		if len(batch) == 0 {
			return
		}
		events := batch
		batch = nil
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, ev := range events {
			s.applyWatchTouch(ctx, ev)
		}
	}
	for {
		select {
		case ev := <-s.s7.watchEvents:
			batch = append(batch, ev)
			if len(batch) >= 100 {
				flush()
			}
		case <-tick.C:
			flush()
		}
	}
}

// applyWatchTouch 对齐 watch_activity.apply_touch。
func (s *Server) applyWatchTouch(ctx context.Context, ev watchEvent) {
	at := time.Now()
	var firstAt, lastAt *time.Time
	var pending string
	err := s.pool.QueryRow(ctx, `SELECT first_activity_at, last_activity_at,
		COALESCE(pending_segments,'[]') FROM emby_watch_stream_activity
		WHERE user_id=$1 AND item_id=$2 AND device_key=$3`,
		ev.UserID, ev.ItemID, ev.DeviceKey).Scan(&firstAt, &lastAt, &pending)
	if err != nil {
		_, _ = s.pool.Exec(ctx, `INSERT INTO emby_watch_stream_activity
			(user_id, item_id, device_key, first_activity_at, last_activity_at,
			 pending_segments, updated_at)
			VALUES ($1,$2,$3,$4,$4,'[]',now())
			ON CONFLICT (user_id, item_id, device_key) DO NOTHING`,
			ev.UserID, ev.ItemID, ev.DeviceKey, at)
		return
	}
	if firstAt == nil || lastAt == nil {
		_, _ = s.pool.Exec(ctx, `UPDATE emby_watch_stream_activity
			SET first_activity_at=$4, last_activity_at=$4, updated_at=now()
			WHERE user_id=$1 AND item_id=$2 AND device_key=$3`,
			ev.UserID, ev.ItemID, ev.DeviceKey, at)
		return
	}
	if !at.After(*lastAt) {
		return // 乱序/重复触点
	}
	if at.Sub(*lastAt) > 10*time.Minute {
		var pairs [][2]string
		_ = json.Unmarshal([]byte(pending), &pairs)
		pairs = append(pairs, [2]string{
			firstAt.Format("2006-01-02T15:04:05.999999"),
			lastAt.Format("2006-01-02T15:04:05.999999")})
		raw, _ := json.Marshal(pairs)
		_, _ = s.pool.Exec(ctx, `UPDATE emby_watch_stream_activity
			SET pending_segments=$4, first_activity_at=$5, last_activity_at=$5,
				updated_at=now()
			WHERE user_id=$1 AND item_id=$2 AND device_key=$3`,
			ev.UserID, ev.ItemID, ev.DeviceKey, string(raw), at)
		return
	}
	_, _ = s.pool.Exec(ctx, `UPDATE emby_watch_stream_activity
		SET last_activity_at=$4, updated_at=now()
		WHERE user_id=$1 AND item_id=$2 AND device_key=$3`,
		ev.UserID, ev.ItemID, ev.DeviceKey, at)
}

// ---- 流量计量（traffic_meter） --------------------------------------------------

type trafficCell struct {
	Relay int64
	Local int64
	Plays int64
}

// add 把另一格的计数累加进来（失败行保留回待刷 map 时，与期间
// 新记的账合并）。
func (c *trafficCell) add(o *trafficCell) {
	c.Relay += o.Relay
	c.Local += o.Local
	c.Plays += o.Plays
}

type trafficKey struct {
	UserID int64
	Day    string // YYYY-MM-DD（上海日期，与 period.Bounds 的周期口径一致；批 10 前是容器本地日期，旧 UTC 日键行由读侧 dayWindowForPeriod 兼容）
}

type lineTrafficKey struct {
	Host string
	Day  string
}

// trafficNoteBytes 对齐 note_bytes（source 只许 relay/local）。
func (s *Server) trafficNoteBytes(userID int64, entryHost string, count int64, source string) {
	if !s.s7.trafficOn || count <= 0 {
		return
	}
	if source != "relay" && source != "local" {
		return
	}
	if userID <= 0 {
		return
	}
	host := normalizeEntryHost(entryHost)
	// 日键按上海日期：与 period.Bounds 的周期口径一致；容器 TZ=UTC
	// 时旧写法 time.Now().Format 会把北京时间 00:00–08:00 的播放
	// 记到前一日键，与周期边界错开一日（批 10 #239 第 7 项）。
	day := time.Now().In(period.Location()).Format("2006-01-02")
	st := s.s7
	st.trafficMu.Lock()
	key := trafficKey{UserID: userID, Day: day}
	cell := st.trafficPending[key]
	if cell == nil {
		cell = &trafficCell{}
		st.trafficPending[key] = cell
	}
	if source == "relay" {
		cell.Relay += count
	} else {
		cell.Local += count
	}
	if host != "" {
		lk := lineTrafficKey{Host: host, Day: day}
		lc := st.trafficLinePending[lk]
		if lc == nil {
			lc = &trafficCell{}
			st.trafficLinePending[lk] = lc
		}
		if source == "relay" {
			lc.Relay += count
		} else {
			lc.Local += count
		}
	}
	over := len(st.trafficPending) > 10000
	st.trafficMu.Unlock()
	st.trafficStartOnce.Do(func() { go s.trafficFlusher() })
	if over {
		s.trafficFlushNow()
	}
}

// trafficNoteDirectPlay 对齐 note_direct_play（只记次）。
func (s *Server) trafficNoteDirectPlay(userID int64) {
	if !s.s7.trafficOn || userID <= 0 {
		return
	}
	// 日键口径同 trafficNoteBytes：上海日期（批 10 第 7 项）。
	day := time.Now().In(period.Location()).Format("2006-01-02")
	st := s.s7
	st.trafficMu.Lock()
	key := trafficKey{UserID: userID, Day: day}
	cell := st.trafficPending[key]
	if cell == nil {
		cell = &trafficCell{}
		st.trafficPending[key] = cell
	}
	cell.Plays++
	st.trafficMu.Unlock()
	st.trafficStartOnce.Do(func() { go s.trafficFlusher() })
}

func (s *Server) trafficFlusher() {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for range tick.C {
		s.trafficFlushNow()
	}
}

// 流量刷盘重试与失败保留（批 8a，PLAN §4 H1）：旧代码两个 Exec 全是
// `_, _`，且刷盘前内存 map 已清空，DB 一抖动就丢全站 30 秒计量。
// 新口径：
//   - 有界重试：单行最多 trafficFlushMaxAttempts 次（含首次），
//     重试间隔 100ms 起指数退避（100ms、200ms），上下文取消即停。
//   - 失败保留：只有刷盘成功才算清空；重试耗尽仍失败的行合并回
//     待刷 map（与期间新记的账相加），等下次刷盘重试，不得丢失。
//   - 失败可发现：trafficFlushFailedRows 累计最终失败的行数，
//     每行失败记一条 Error 级结构化日志（含批次大小与失败原因）。
const (
	trafficFlushMaxAttempts = 3
	trafficFlushRetryBase   = 100 * time.Millisecond
)

// trafficFlushFailedRows 累计刷盘最终失败的行数（重试耗尽后仍失败、
// 已保留回待刷 map 等下次重试的行）。进程级累计，不重置。
var trafficFlushFailedRows atomic.Int64

// trafficFlushExec 是刷盘的 Exec 入口，生产走 s.pool.Exec；测试可
// 替换为注入失败的桩以验证重试/保留逻辑（用后恢复）。
var trafficFlushExec = func(ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) error {
	_, err := pool.Exec(ctx, sql, args...)
	return err
}

func (s *Server) trafficFlushNow() {
	st := s.s7
	st.trafficMu.Lock()
	userBatch := st.trafficPending
	lineBatch := st.trafficLinePending
	st.trafficPending = map[trafficKey]*trafficCell{}
	st.trafficLinePending = map[lineTrafficKey]*trafficCell{}
	st.trafficMu.Unlock()
	if len(userBatch) == 0 && len(lineBatch) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	batchRows := len(userBatch) + len(lineBatch)
	// 失败行保留回待刷 map：只有刷盘成功才算清空；失败行合并回
	// 内存 map（与期间新记的账相加），等下次刷盘重试，不得丢失。
	retainUsers := map[trafficKey]*trafficCell{}
	retainLines := map[lineTrafficKey]*trafficCell{}
	for key, cell := range userBatch {
		if err := s.trafficFlushUserRow(ctx, key, cell, batchRows); err != nil {
			retainUsers[key] = cell
		}
	}
	// 线路账：host → line_id 匹配（stream_lines 的 host 键映射）。
	for key, cell := range lineBatch {
		lineID := s.matchLineID(ctx, key.Host)
		if lineID == nil {
			// 无对应线路的行无法归属，直接丢弃（与旧行为一致）：
			// 它没有可重试的目的地，保留只会无限积压。
			// 只有 Exec 失败才保留重试。
			continue
		}
		if err := s.trafficFlushLineRow(ctx, key, *lineID, cell, batchRows); err != nil {
			retainLines[key] = cell
		}
	}
	if len(retainUsers) == 0 && len(retainLines) == 0 {
		return
	}
	st.trafficMu.Lock()
	for key, cell := range retainUsers {
		if cur := st.trafficPending[key]; cur != nil {
			cur.add(cell)
		} else {
			st.trafficPending[key] = cell
		}
	}
	for key, cell := range retainLines {
		if cur := st.trafficLinePending[key]; cur != nil {
			cur.add(cell)
		} else {
			st.trafficLinePending[key] = cell
		}
	}
	st.trafficMu.Unlock()
}

// trafficFlushWithRetry 执行一次带重试的刷盘写：attempt 做单次 Exec；
// 成功返回 nil；全部尝试失败返回最后一次错误。重试间隔指数退避
// （100ms、200ms），上下文取消即停、不再重试。
func trafficFlushWithRetry(ctx context.Context, attempt func() error) error {
	var err error
	for i := 0; i < trafficFlushMaxAttempts; i++ {
		if err = attempt(); err == nil {
			return nil
		}
		if i == trafficFlushMaxAttempts-1 {
			break
		}
		if !trafficFlushSleep(ctx, trafficFlushRetryBase*time.Duration(1<<uint(i))) {
			break
		}
	}
	return err
}

// trafficFlushSleep 等 d 或等上下文取消；取消返回 false。
func trafficFlushSleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// trafficFlushUserRow 把一行用户流量账刷盘：重试耗尽仍失败时计失败
// 数、记 Error 日志，返回错误由调用方把该行保留回待刷 map。
func (s *Server) trafficFlushUserRow(ctx context.Context, key trafficKey, cell *trafficCell, batchRows int) error {
	err := trafficFlushWithRetry(ctx, func() error {
		return trafficFlushExec(ctx, s.pool, `INSERT INTO user_traffic_usage_daily
			(user_id, day, relay_bytes, local_bytes, direct_plays, updated_at)
			VALUES ($1,$2,$3,$4,$5,now())
			ON CONFLICT (user_id, day) DO UPDATE SET
				relay_bytes = user_traffic_usage_daily.relay_bytes + EXCLUDED.relay_bytes,
				local_bytes = user_traffic_usage_daily.local_bytes + EXCLUDED.local_bytes,
				direct_plays = user_traffic_usage_daily.direct_plays + EXCLUDED.direct_plays,
				updated_at = now()`,
			key.UserID, key.Day, cell.Relay, cell.Local, cell.Plays)
	})
	if err == nil {
		return nil
	}
	trafficFlushFailedRows.Add(1)
	s.log.Error("traffic flush failed, batch retained for retry",
		"kind", "user",
		"user_id", key.UserID, "day", key.Day,
		"relay_bytes", cell.Relay, "local_bytes", cell.Local, "direct_plays", cell.Plays,
		"batch_rows", batchRows, "attempts", trafficFlushMaxAttempts, "error", err)
	return err
}

// trafficFlushLineRow 把一行线路流量账刷盘：失败口径同
// trafficFlushUserRow（计数＋Error 日志＋返回错误保留重试）。
func (s *Server) trafficFlushLineRow(ctx context.Context, key lineTrafficKey, lineID int64, cell *trafficCell, batchRows int) error {
	err := trafficFlushWithRetry(ctx, func() error {
		return trafficFlushExec(ctx, s.pool, `INSERT INTO line_traffic_usage_daily
			(line_id, day, relay_bytes, local_bytes, updated_at)
			VALUES ($1,$2,$3,$4,now())
			ON CONFLICT (line_id, day) DO UPDATE SET
				relay_bytes = line_traffic_usage_daily.relay_bytes + EXCLUDED.relay_bytes,
				local_bytes = line_traffic_usage_daily.local_bytes + EXCLUDED.local_bytes,
				updated_at = now()`,
			lineID, key.Day, cell.Relay, cell.Local)
	})
	if err == nil {
		return nil
	}
	trafficFlushFailedRows.Add(1)
	s.log.Error("traffic flush failed, batch retained for retry",
		"kind", "line",
		"line_id", lineID, "host", key.Host, "day", key.Day,
		"relay_bytes", cell.Relay, "local_bytes", cell.Local,
		"batch_rows", batchRows, "attempts", trafficFlushMaxAttempts, "error", err)
	return err
}

// matchLineID 对齐 line_quota.match_line_id / hostmap：启用服的
// 启用线路按 (服序, 线路序, id) 先到先得建 host 键 → line_id。
// （realms.ensure_realm_lines 的自动主线路补齐副作用不在计量侧
// 复制：线路行由账号卡/管理页路径维护，计量只读现行行。）
func (s *Server) matchLineID(ctx context.Context, entryHost string) *int64 {
	key := normalizeEntryHost(entryHost)
	if key == "" {
		return nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT l.id, COALESCE(l.url,'') FROM server_realm_lines l
		 JOIN server_realms r ON r.id = l.realm_id
		 WHERE r.is_active AND l.is_active
		 ORDER BY r.sort_order, r.id, l.sort_order, l.id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var id int64
		var rawURL string
		if err := rows.Scan(&id, &rawURL); err != nil {
			continue
		}
		hk := hostKeyOfURL(rawURL)
		if hk == "" || seen[hk] {
			continue
		}
		seen[hk] = true
		if hk == key {
			return &id
		}
	}
	return nil
}

// hostKeyOfURL 对齐 line_quota.host_key_of_url：无 scheme 时按
// https 解析；键 = 小写主机名 + 非默认端口。
func hostKeyOfURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	port := u.Port()
	if port != "" {
		scheme := strings.ToLower(u.Scheme)
		if !((scheme == "https" && port == "443") || (scheme == "http" && port == "80")) {
			return host + ":" + port
		}
	}
	return host
}

// normalizeEntryHost 对齐 line_quota.normalize_entry_host。
func normalizeEntryHost(raw string) string {
	host := strings.ToLower(strings.TrimSpace(strings.Split(raw, ",")[0]))
	if host == "" || len(host) > 255 {
		return ""
	}
	if strings.ContainsAny(host, " \t\r\n/@\\?#") {
		return ""
	}
	if strings.HasPrefix(host, "[") {
		end := strings.Index(host, "]")
		if end == -1 {
			return ""
		}
		rest := host[end+1:]
		if rest == "" {
			return host[:end+1]
		}
		if strings.HasPrefix(rest, ":") && isAllDigits(rest[1:]) {
			port := rest[1:]
			if port == "80" || port == "443" {
				return host[:end+1]
			}
			return host[:end+1] + ":" + port
		}
		return ""
	}
	if i := strings.LastIndex(host, ":"); i >= 0 {
		port := host[i+1:]
		if isAllDigits(port) {
			if port == "80" || port == "443" {
				return host[:i]
			}
			return host
		}
		if port == "" {
			return host[:i]
		}
		return ""
	}
	return host
}

// requestEntryHost 对齐 public_url.request_entry_host。
func (s *Server) requestEntryHost(r *http.Request) string {
	hostOK := func(h string) bool {
		return h != "" && !strings.ContainsAny(h, " \t\r\n/\\@?#")
	}
	direct := r.RemoteAddr
	if i := strings.LastIndex(direct, ":"); i >= 0 {
		direct = direct[:i]
	}
	direct = strings.Trim(direct, "[]")
	if s.isTrustedProxy(direct) || isInfraPeer(direct) {
		fwd := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
		if hostOK(fwd) {
			return fwd
		}
	}
	host := strings.TrimSpace(strings.Split(r.Host, ",")[0])
	if hostOK(host) {
		return host
	}
	return ""
}

// usageAttributionUserID 对齐 teams.usage_attribution_user_id：
// active 团队成员记本人，否则 effective_user_id（子账号归主账号）。
func (s *Server) usageAttributionUserID(ctx context.Context, user *readapi.User) int64 {
	if user == nil {
		return 0
	}
	var teamStatus string
	var expires *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT t.status, t.plan_expires_at FROM team_members tm
		 JOIN teams t ON t.id = tm.team_id WHERE tm.user_id=$1 LIMIT 1`,
		user.ID).Scan(&teamStatus, &expires)
	if err == nil && teamStatus == "active" &&
		(expires == nil || expires.After(time.Now())) {
		return user.ID
	}
	return s.effectiveUserID(ctx, user)
}
