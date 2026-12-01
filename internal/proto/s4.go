// S4 会话写面（规格 §2E / §15：A13 + E1–E5）。
//
// 覆盖端点（/emby 前缀与裸路径双注册）：
//
//	POST /Sessions/Playing[/Progress][/Stopped]（E1 上报、E2 节流、E3 进度与收尾）
//	POST /Sessions/Capabilities[/Full]（E1 能力空壳）
//	GET  /Sessions（E5 列表）
//	DELETE /Sessions/{key}（E5 停播）
//	POST /Sessions/Logout（E1 登出吊销）
//
// 对齐口径：backend/emby_server/compat_routes.py（_upsert_session、
// _record_playing/_record_progress/_record_stopped）、
// backend/emby_server/session_routes.py（键归一化、列表/停播包装）、
// backend/emby_server/play_session.py（一等会话预建行复用）、
// backend/share_guard.py（同播/跨城市判定）、backend/panel_feed.py
// （播放 feed）、backend/emby_server/transfer_cleanup.py
// （转存副本回写）、backend/watch_settle.py（结算触发与幂等标记）。
// watch_settle.settle_session_rewards 现为空转（三条奖励腿已下线），
// 本步只复现「触发 + rewards_settled_at 幂等标记」，不搬奖励本体
// （属第 6 步业务核心）。
//
// 事务结构逐字镜像 Python 的 db.commit() 点位，否则下面这些
// quirk 无法复现（对拍终态会差）：
//   - upsert 一个事务：守卫事件暂存其中、拦下时先提交事件再回 403；
//     节流跳过时不提交（无待写内容）；feed 是 upsert 提交后的独立事务。
//   - Progress 的 UMD 是第二个事务：get-or-create + apply + commit；
//     跳过路径回滚该事务（新建 UMD 行被丢弃——探针 P7 实证）；
//     转存回写若改了行，会在 apply 之前先提交本事务（Python 的
//     mark_variant_played 内 db.commit() 语义），随后 apply 走新事务。
//   - Stopped 的 rewards_settled_at 是第三个独立 commit；UMD 失败
//     （超大 ticks）时 500，会话已结束落库、标记不落。
//   - last_update_at / updated_at 每次写须显式置 now（Python 的
//     onupdate=datetime.now 语义，pgx 不自动补）。
//
// 500 口径：S4 内所有 500 一律纯文本 "Internal Server Error"
// （writeText），对齐 Starlette ServerErrorMiddleware；不用 S3 的
// fail500（JSON 形）。坏 JSON / 空体 / 非 dict 体在可见性之前
// 500——与 session_routes 包装器（鉴权后、handler 前解析）同序。
//
// 未移植（见规格 §15 已知未覆盖）：geoip 已配时的 travel 城市判定
// （tencent/mmdb 外部查询，城市恒按未知处理）；stream_limits.release
// （Stopped 的 Redis 租约提前释放，租约靠 TTL 收敛）；剧集预热后台
// 线程（finished 才触发，无同步终态影响）；resolve_token 的
// touch_device / last_used_at 节流写（readapi 既定口径，不写）。
//
// 强化（规格 §8）：Progress in-flight 有界合并（见 progressCoalescer）。
// 顺序行为与 Python 逐字一致；并发下非单调 pattern（同一 flight 内
// seek-back 穿插）有已知的线性化差异空间，对拍并发用例只用同体 /
// 单调负载。
package proto

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// ---- S4 进程级配置（启动时读一次，与 Python 的模块级常量同口径） ----

// defaultProgressWriteSeconds 对齐 PROGRESS_WRITE_SECONDS（默认 15.0 秒）。
const defaultProgressWriteSeconds = 15.0

// defaultProgressSeekTicks 对齐 PROGRESS_SEEK_TICKS（默认 300000000 = 30 秒）。
const defaultProgressSeekTicks = int64(300000000)

// sessionKeyRE 对齐 session_routes 的 SESSION_KEY_RE。
var sessionKeyRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

// errSessionBlocked 是守卫拦下会话的哨兵：调用方据此回 403
// （不是 500；_upsert_session 返回 None 的 Go 形态）。
var errSessionBlocked = errors.New("session blocked by share guard")

// sessionRow 是一行 emby_playback_sessions（写后 RETURNING / 列表用列）。
type sessionRow struct {
	ID                  int64
	SessionKey          string
	ServerSessionID     *string
	Variant             *string
	DeviceID            *string
	LeaseIdentity       *string
	AwaitingFirstReport bool
	UserID              int64
	ItemID              int64
	DeviceName          *string
	ClientName          *string
	ClientVersion       *string
	RemoteAddr          *string
	PlayMethod          *string
	StartTime           time.Time
	LastUpdateAt        *time.Time
	PositionTicks       *int64
	IsPaused            bool
	EndedAt             *time.Time
	RewardsSettledAt    *time.Time
}

const sessionCols = `id, session_key, server_session_id, variant, device_id,
	lease_identity, awaiting_first_report, user_id, item_id, device_name,
	client_name, client_version, remote_addr, play_method, start_time,
	last_update_at, position_ticks, is_paused, ended_at, rewards_settled_at`

func scanSessionRow(row interface{ Scan(...any) error }) (*sessionRow, error) {
	var s sessionRow
	// awaiting_first_report / is_paused / start_time 在模型里是
	// Python 侧 default（无 server_default）：原始 SQL 插的行
	// 可能留 NULL（对拍夹具的 setup_sql 即如此），Python 侧
	// 读成 None 当 falsy/零值用；Go 侧也按可空扫再取默认。
	var awaiting, paused *bool
	var start *time.Time
	if err := row.Scan(&s.ID, &s.SessionKey, &s.ServerSessionID, &s.Variant,
		&s.DeviceID, &s.LeaseIdentity, &awaiting, &s.UserID,
		&s.ItemID, &s.DeviceName, &s.ClientName, &s.ClientVersion,
		&s.RemoteAddr, &s.PlayMethod, &start, &s.LastUpdateAt,
		&s.PositionTicks, &paused, &s.EndedAt, &s.RewardsSettledAt); err != nil {
		return nil, err
	}
	if awaiting != nil {
		s.AwaitingFirstReport = *awaiting
	}
	if paused != nil {
		s.IsPaused = *paused
	}
	if start != nil {
		s.StartTime = *start
	}
	return &s, nil
}

// posOrZero 对齐 Python 的 int(session.position_ticks or 0)。
func (s *sessionRow) posOrZero() int64 {
	if s.PositionTicks == nil {
		return 0
	}
	return *s.PositionTicks
}

// authFields 是从 X-Emby-Authorization 头解析出的设备字段
// （Python parse_emby_authorization 的键，大小写敏感）。
type authFields struct {
	Device   string
	DeviceID string
	Client   string
	Version  string
}

// parseSessionAuthHeader 逐字移植 backend/emby_server/auth.py 的
// parse_emby_authorization：逗号分段；每段 key=value，key 含空格时
// 取空格后一段（如首段 MediaBrowser Client="Infuse" → Client）；
// 值去首尾空白与成对引号；key 不转小写。注意与 readapi 的
// parseEmbyAuthorization 不同：后者只剥首段 MediaBrowser 前缀且
// 转小写，边缘 case 不同，这里必须用 Python 原版。
func parseSessionAuthHeader(raw string) map[string]string {
	out := map[string]string{}
	if raw == "" {
		return out
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		if idx := strings.LastIndex(k, " "); idx >= 0 {
			k = k[idx+1:]
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out
}

func parseAuthFields(r *http.Request) authFields {
	f := parseSessionAuthHeader(r.Header.Get("X-Emby-Authorization"))
	return authFields{
		Device:   f["Device"],
		DeviceID: f["DeviceId"],
		Client:   f["Client"],
		Version:  f["Version"],
	}
}

// deviceIDOf 对齐 session_routes._device_id_of：先解析
// X-Emby-Authorization 的 DeviceId，再取 X-Device-Id 头，strip 后
// 截断 100 字符，空则 "unknown-device"。只用于会话键派生；
// 行里存的 device_id 用 auth.DeviceId 原值（见 upsertSession）。
func deviceIDOf(r *http.Request) string {
	f := parseSessionAuthHeader(r.Header.Get("X-Emby-Authorization"))
	dev := strings.TrimSpace(f["DeviceId"])
	if dev == "" {
		dev = strings.TrimSpace(r.Header.Get("X-Device-Id"))
	}
	if len(dev) > 100 {
		dev = dev[:100]
	}
	if dev == "" {
		return "unknown-device"
	}
	return dev
}

// ---- 客户端 IP（两条口径，别混） ----

// directPeerIP 是请求的直连对端 IP（r.RemoteAddr 的 host 部分）。
func directPeerIP(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSpace(host)
}

// proxyClientHost 对齐 uvicorn ProxyHeadersMiddleware 的默认行为
// （forwarded-allow-ips 默认 "127.0.0.1"）：直连对端是 127.0.0.1
// 且带 X-Forwarded-For 时，request.client.host 是 XFF 自右向左
// 首个不在信任集的主机（get_trusted_client_address，条目先剥
// 端口；全部可信时取首项；不校验是否合法 IP）；否则就是直连
// 对端。Python 的 session.remote_addr = request.client.host，
// 走的正是这条被中间件改写后的值——对拍夹具里直连对端恒为
// 127.0.0.1（单项 XFF 实测 8.8.8.8 落 remote_addr；多段口径由
// S6 对拍 a-xff-logip 实证修正，详见 readapi 的同名实现）。
// 注意与 realClientIP 的区别：后者还认 X-Real-IP 且要求
// XFF 首项合法，那是 ratelimit.get_client_ip 的口径，只用于守卫。
func proxyClientHost(r *http.Request) string {
	peer := directPeerIP(r)
	if peer != "127.0.0.1" {
		return peer
	}
	if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
		if host := uvicornTrustedClient(strings.Join(vals, ", ")); host != "" {
			return host
		}
	}
	return peer
}

// uvicornTrustedClient 与 uvicornParseHostPort 与 readapi 的同名
// 实现逐字同口径（Python 只有一个 request.client.host，Go 侧
// 两包各持一份 uvicorn 改写模型，改一处必须同步另一处）。
func uvicornTrustedClient(xff string) string {
	hosts := strings.Split(xff, ",")
	for i := range hosts {
		hosts[i] = strings.TrimSpace(hosts[i])
	}
	for i := len(hosts) - 1; i >= 0; i-- {
		if host := uvicornParseHostPort(hosts[i]); host != "127.0.0.1" {
			return host
		}
	}
	return uvicornParseHostPort(hosts[0])
}

func uvicornParseHostPort(v string) string {
	if strings.HasPrefix(v, "[") {
		if end := strings.Index(v, "]"); end >= 0 {
			return v[1:end]
		}
		return v
	}
	if strings.Count(v, ":") == 1 {
		host, port, _ := strings.Cut(v, ":")
		if _, err := strconv.Atoi(port); err == nil {
			return host
		}
	}
	return v
}

// infraPeerNets 对齐 ratelimit._INFRA_PEER_NETS（回环/RFC1918/链路本地）。
var infraPeerNets = func() []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range []string{
		"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",
		"169.254.0.0/16", "::1/128", "fc00::/7", "fe80::/10",
	} {
		_, n, err := net.ParseCIDR(cidr)
		if err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}()

func isInfraPeer(ipStr string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	for _, n := range infraPeerNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// trustedProxyNets 读 TRUSTED_PROXIES 环境变量（逗号分隔的 IP 或 CIDR）。
func (s *Server) trustedProxyNets() []*net.IPNet {
	raw := strings.TrimSpace(s.cfg.Get("TRUSTED_PROXIES", ""))
	if raw == "" {
		return nil
	}
	var nets []*net.IPNet
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if ip := net.ParseIP(part); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		if _, n, err := net.ParseCIDR(part); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}

func (s *Server) isTrustedProxy(ipStr string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	for _, n := range s.trustedProxyNets() {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// realClientIP 对齐 ratelimit.get_client_ip（守卫判定用）：直连对端是
// 自有代理层（回环/RFC1918/链路本地）或 TRUSTED_PROXIES 名单内时，
// 采信 XFF 首项（须合法 IP），否则 X-Real-IP（须合法），再回落直连 IP；
// 直连对端是公网时转发头一律不采信。
//
// 注意：Python 的 get_client_ip 读的是 request.client.host——
// 已经被 uvicorn ProxyHeadersMiddleware 改写过（直连 127.0.0.1
// 时等于 XFF 首项，不校验合法性）。所以这里的 direct 取
// proxyClientHost(r)，而不是原始对端：XFF 首项非法（如
// "unknown"）时 Python 同样原样返回它，而不是回落。
func (s *Server) realClientIP(r *http.Request) string {
	direct := proxyClientHost(r)
	if direct == "" {
		return "unknown"
	}
	if !s.isTrustedProxy(direct) && !isInfraPeer(direct) {
		return direct
	}
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		first := strings.TrimSpace(strings.SplitN(fwd, ",", 2)[0])
		if first != "" && net.ParseIP(first) != nil {
			return first
		}
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" && net.ParseIP(real) != nil {
		return real
	}
	return direct
}

// ---- 会话键归一化（session_routes.resolve_session_key） ----

// deriveSessionKey 对齐 resolve_session_key 的 HMAC 派生分支：
// HMAC-SHA256（key=SECRET_KEY，msg=playback-session-v1|{uid}|{dev}|{item}），
// hex 前 32 位，前缀 "s"。
func (s *Server) deriveSessionKey(userID int64, dev, itemRef string) string {
	mac := hmac.New(sha256.New, []byte(s.s4Secret))
	mac.Write([]byte(fmt.Sprintf("playback-session-v1|%d|%s|%s", userID, dev, itemRef)))
	return "s" + hex.EncodeToString(mac.Sum(nil))[:32]
}

// resolveSessionKey 对齐 session_routes.resolve_session_key：客户端
// 自带 PlaySessionId 满足 SESSION_KEY_RE 且未被别的用户占用时原样
// 复用；否则 HMAC 派生稳定键。itemRef = str(body ItemId or "")。
func (s *Server) resolveSessionKey(ctx context.Context, userID int64, body map[string]any, deviceID string) (string, error) {
	raw := strings.TrimSpace(pyStrOrEmpty(body["PlaySessionId"]))
	if raw != "" && sessionKeyRE.MatchString(raw) {
		var owner int64
		err := s.pool.QueryRow(ctx,
			`SELECT user_id FROM emby_playback_sessions WHERE session_key = $1`, raw).Scan(&owner)
		switch {
		case err == nil:
			if owner == userID {
				return raw, nil
			}
			s.log.Warn("session key occupied by another user, deriving fresh key",
				"session_key", raw, "owner", owner, "user_id", userID)
		case errors.Is(err, pgx.ErrNoRows):
			return raw, nil
		default:
			return "", err
		}
	}
	dev := strings.TrimSpace(deviceID)
	if dev == "" {
		dev = "unknown-device"
	}
	itemRef := strings.TrimSpace(pyStrOrEmpty(body["ItemId"]))
	return s.deriveSessionKey(userID, dev, itemRef), nil
}

// ---- 数值语义（Python int()/bool() 逐字） ----

// parsePositionTicks 对齐 int(body.get("PositionTicks") or 0)：
// falsy（None/False/0/0.0/""/[]/{}）→ 0 不调 int；其余走 pyIntBig
// （字符串 "123"/" 12 " 可转、"12.5"/"abc" 500、NaN 500、±Inf 溢出
// 500；超 int64 用大整数域算材质性/finished，写盘时才因超 bigint
// 而 500）。返回 (值, 是否溢出-inf, 错误)：溢出时值 nil、overflow
// 为 true——调用方按 Python 的 OverflowError 口径回 500。
func parsePositionTicks(v any) (*big.Int, bool, error) {
	if !pyBool(v) {
		return big.NewInt(0), false, nil
	}
	return pyIntBig(v)
}

// bigInt64 把大整数收进 int64，超限返回 ok=false（调用方按写盘
// 失败口径回 500；比较层仍用大整数，不先截断）。
func bigInt64(v *big.Int) (int64, bool) {
	if v == nil || !v.IsInt64() {
		return 0, false
	}
	return v.Int64(), true
}

// bigEqInt64 比较大整数与 int64（超限值恒不相等）。
func bigEqInt64(v *big.Int, n int64) bool {
	if v == nil || !v.IsInt64() {
		return false
	}
	return v.Int64() == n
}

// finishedFor 对齐 _record_progress/_record_stopped 的 finished 判定：
// runtime = item.duration_ticks or 0（注意：不用 _run_time_ticks 的
// series 回退口径）；pos >= runtime*0.9。整数式 10*pos >= 9*runtime
// 与 Python 的 float 比较在全部 realistic runtime 下等价（阈值非整
// 数时距整数 ≥0.1，float 舍入 <1ulp 永远跨不过整数边界）。
func finishedFor(item *readapi.Item, pos *big.Int) bool {
	var runtime int64
	if item.DurationTicks != nil {
		runtime = *item.DurationTicks
	}
	if runtime == 0 {
		return false
	}
	lhs := new(big.Int).Mul(pos, big.NewInt(10))
	rhs := new(big.Int).Mul(big.NewInt(runtime), big.NewInt(9))
	return lhs.Cmp(rhs) >= 0
}

// ---- 分享守卫（backend/share_guard.py 移植） ----

// guardSettings 是 share_guard._settings 读出的档位（进程内 60 秒
// TTL 热读经 readapi 的 ConfigString，与 Python 的 store.get_value
// 同口径；数值非法时回默认值再钳制）。
type guardSettings struct {
	travelAction string
	travelWindow int
	concAction   string
	concLimit    int
}

func guardAction(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "off", "record", "alert", "enforce":
		return strings.ToLower(strings.TrimSpace(raw))
	}
	return "off"
}

// guardInt 对齐 share_guard._int：空串回默认值；float 解析失败回
// 默认值；向零截断后钳制到 [low, high]。
func guardInt(raw string, def, low, high int) int {
	r := strings.TrimSpace(raw)
	if r == "" {
		r = strconv.Itoa(def)
	}
	n := def
	if f, err := strconv.ParseFloat(r, 64); err == nil {
		n = int(f)
	}
	if n < low {
		n = low
	}
	if n > high {
		n = high
	}
	return n
}

func (s *Server) guardSettings(ctx context.Context) guardSettings {
	get := func(key, def string) string { return s.shared.ConfigString(ctx, key, def) }
	return guardSettings{
		travelAction: guardAction(get("share_travel_action", "off")),
		travelWindow: guardInt(get("share_travel_window_minutes", "30"), 30, 1, 1440),
		concAction:   guardAction(get("share_concurrent_action", "off")),
		concLimit:    guardInt(get("share_concurrent_limit", "2"), 2, 1, 20),
	}
}

// guardActionLabel 对齐 share_guard.ACTION_LABELS。
func guardActionLabel(action string) string {
	switch action {
	case "record":
		return "只记录"
	case "alert":
		return "记录并告警"
	case "enforce":
		return "记录、告警并处置"
	}
	return "只记录"
}

// guardNotifier 是 _should_notify 的进程内 10 分钟节流
// （key=(user_id, kind)；超 1024 项时清掉过期项）。
type guardNotifier struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func newGuardNotifier() *guardNotifier {
	return &guardNotifier{last: map[string]time.Time{}}
}

func (n *guardNotifier) shouldNotify(userID int64, kind string, now time.Time) bool {
	key := strconv.FormatInt(userID, 10) + "|" + kind
	n.mu.Lock()
	defer n.mu.Unlock()
	if t, ok := n.last[key]; ok && now.Sub(t) < 10*time.Minute {
		return false
	}
	n.last[key] = now
	if len(n.last) > 1024 {
		cutoff := now.Add(-10 * time.Minute)
		for k, v := range n.last {
			if v.Before(cutoff) {
				delete(n.last, k)
			}
		}
	}
	return true
}

// addGuardEvent 对齐 share_guard._add_event（字段截断：username 64、
// ip 64、region/prev_region 100、detail 255；不提交，调用方决定）。
func (s *Server) addGuardEvent(ctx context.Context, tx pgx.Tx, user *readapi.User,
	kind, action, ip, region, prevRegion string, sessions int, detail string,
	isBaseline bool, now time.Time) error {
	trunc := func(v string, n int) *string {
		if v == "" {
			return nil
		}
		r := []rune(v)
		if len(r) > n {
			r = r[:n]
		}
		out := string(r)
		return &out
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO share_guard_events
			(user_id, username, kind, action, is_baseline, ip, region,
			 prev_region, sessions, detail, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		user.ID, trunc(user.Username, 64), kind, action, isBaseline,
		trunc(ip, 64), trunc(region, 100), trunc(prevRegion, 100),
		sessions, trunc(detail, 255), now)
	return err
}

// notifyStaff 对齐 share_guard._notify_staff：给全部启用中 staff 写
// station_messages（message_type=share_guard，is_read=False；不提交）。
func (s *Server) notifyStaff(ctx context.Context, tx pgx.Tx, user *readapi.User,
	title, content string, now time.Time) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO station_messages
			(from_user_id, to_user_id, title, content, message_type,
			 related_id, is_read, created_at)
		 SELECT NULL, id, $1, $2, 'share_guard', NULL, false, $3
		 FROM web_users WHERE is_active = true AND is_staff = true`,
		title, content, now)
	return err
}

// cityOf 对齐 share_guard.city_of：geoip 未配（provider 为 none /
// 未设 / 未知值）→ ""；provider 配成 tencent/mmdb 时的真实查询
// 未移植（HTTP 接口/本地 mmdb 文件，属外部能力），恒按未知处理
// （见规格 §15 已知未覆盖）。因此 travel 守卫在夹具与生产默认下
// 恒为 no-op；对拍仍覆盖 travel 配置开/关两态的等价性。
func (s *Server) cityOf(ctx context.Context, ip string) string {
	if ip == "" {
		return ""
	}
	provider := strings.ToLower(strings.TrimSpace(s.shared.ConfigString(ctx, "geoip_provider", "")))
	switch provider {
	case "tencent", "mmdb":
		s.log.Warn("geoip provider configured but not implemented in Go; travel guard treats city as unknown",
			"provider", provider)
		return ""
	default:
		return ""
	}
}

// effectiveConcurrentLimit 对齐 share_guard._effective_concurrent_limit：
// 取用户当前有效订阅（status=active 且 end_date>now，按 end_date DESC
// 取一份）→ 其套餐 entitlements JSON 里 concurrent_streams（须为
// [1,20] 内的整数，非法剔除）；无订阅/未声明/非法 → 回退全局值。
// 不做 realm 过滤（harness 里 _realm_resolver 为 None）。
func (s *Server) effectiveConcurrentLimit(ctx context.Context, userID int64, globalLimit int) int {
	var planID *int64
	err := s.pool.QueryRow(ctx,
		`SELECT plan_id FROM user_subscriptions
		 WHERE user_id = $1 AND status = 'active' AND end_date > $2
		 ORDER BY end_date DESC LIMIT 1`,
		userID, time.Now().UTC()).Scan(&planID)
	if err != nil || planID == nil {
		return globalLimit
	}
	var entRaw []byte
	err = s.pool.QueryRow(ctx,
		`SELECT entitlements FROM subscription_plans WHERE id = $1`, *planID).Scan(&entRaw)
	if err != nil || len(entRaw) == 0 {
		return globalLimit
	}
	dec := json.NewDecoder(strings.NewReader(string(entRaw)))
	dec.UseNumber()
	var ent map[string]any
	if err := dec.Decode(&ent); err != nil || ent == nil {
		return globalLimit
	}
	v, ok := ent["concurrent_streams"]
	if !ok {
		return globalLimit
	}
	num, ok := v.(json.Number)
	if !ok {
		return globalLimit
	}
	n, err := strconv.ParseInt(num.String(), 10, 64)
	if err != nil || n < 1 || n > 20 {
		return globalLimit
	}
	return int(n)
}

// listLiveSessions 取该用户除 excludeKey 外的全部未结束会话
// （start_time ASC；note_session 的 _other_live_sessions 口径）。
func listLiveSessions(ctx context.Context, tx pgx.Tx, userID int64, excludeKey string) ([]*sessionRow, error) {
	rows, err := tx.Query(ctx,
		`SELECT `+sessionCols+` FROM emby_playback_sessions
		 WHERE user_id = $1 AND ended_at IS NULL AND session_key != $2
		 ORDER BY start_time ASC`, userID, excludeKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionRow
	for rows.Next() {
		s, err := scanSessionRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func joinNonEmpty(sep string, parts ...*string) string {
	var vs []string
	for _, p := range parts {
		if p != nil && *p != "" {
			vs = append(vs, *p)
		}
	}
	return strings.Join(vs, sep)
}

func regionOrUnknown(region string) string {
	if region == "" {
		return "归属地未知"
	}
	return region
}

// noteSession 对齐 share_guard.note_session（在 upsert 事务内调用，
// 不提交）：off 或 staff → 不判定不写库；先锁用户行（FOR UPDATE，
// 持有到事务提交——并发两路新建会话在此串行化）；超限则写事件，
// alert/enforce 且 10 分钟节流未命中时通知 staff；enforce 档回
// blocked=true。record/alert 超限也回 dict 但 blocked=false。
func (s *Server) noteSession(ctx context.Context, tx pgx.Tx, user *readapi.User,
	sessionKey, ip string, now time.Time, gs guardSettings) (bool, error) {
	if gs.concAction == "off" || user.IsStaff {
		return false, nil
	}
	var lockedID int64
	if err := tx.QueryRow(ctx,
		`SELECT id FROM web_users WHERE id = $1 FOR UPDATE`, user.ID).Scan(&lockedID); err != nil {
		return false, err
	}
	limit := s.effectiveConcurrentLimit(ctx, user.ID, gs.concLimit)
	others, err := listLiveSessions(ctx, tx, user.ID, sessionKey)
	if err != nil {
		return false, err
	}
	if len(others) < limit {
		return false, nil
	}
	region := s.cityOf(ctx, ip)
	first := others[0]
	where := joinNonEmpty(" ", first.ClientName, first.DeviceName, first.RemoteAddr)
	if where == "" {
		where = "另一台设备"
	}
	detail := fmt.Sprintf("同时播放 %d 路（上限 %d）；已有一条来自 %s 的会话（%s）",
		len(others)+1, limit, where, regionOrUnknown(region))
	if err := s.addGuardEvent(ctx, tx, user, "concurrent", gs.concAction, ip,
		region, "", len(others)+1, detail, false, now); err != nil {
		return false, err
	}
	if (gs.concAction == "alert" || gs.concAction == "enforce") &&
		s.s4Notify.shouldNotify(user.ID, "concurrent", now) {
		title := "防共享：账号「" + user.Username + "」疑似同时多人观看"
		content := detail + "。处置档位：" + guardActionLabel(gs.concAction) +
			"。可在后台「用户与账号 → 防共享」调整。"
		if err := s.notifyStaff(ctx, tx, user, title, content, now); err != nil {
			return false, err
		}
	}
	return gs.concAction == "enforce", nil
}

// noteActivity 对齐 share_guard.note_activity（在 upsert 事务内调用，
// 不提交）：off / staff / 查不到城市 → 不判定不写库；窗口内同城市
// → 节流（不重复写基线）；窗口内换城市 → 写事件，alert/enforce
// 可能通知，enforce 停用账号并回 blocked=true。
func (s *Server) noteActivity(ctx context.Context, tx pgx.Tx, user *readapi.User,
	ip string, now time.Time, gs guardSettings) (bool, error) {
	if gs.travelAction == "off" || user.IsStaff {
		return false, nil
	}
	region := s.cityOf(ctx, ip)
	if region == "" {
		return false, nil
	}
	window := gs.travelWindow
	var prevRegion *string
	var lastSeen *time.Time
	err := tx.QueryRow(ctx,
		`SELECT region, created_at FROM share_guard_events
		 WHERE user_id = $1 AND kind = 'travel'
		 ORDER BY created_at DESC LIMIT 1`, user.ID).Scan(&prevRegion, &lastSeen)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	inWindow := lastSeen != nil && !lastSeen.Before(now.Add(-time.Duration(window)*time.Minute))
	if !inWindow || (prevRegion != nil && *prevRegion == region) {
		if lastSeen != nil && prevRegion != nil && *prevRegion == region && inWindow {
			return false, nil
		}
		if err := s.addGuardEvent(ctx, tx, user, "travel", gs.travelAction, ip,
			region, "", 0, "当前所在："+region, true, now); err != nil {
			return false, err
		}
		return false, nil
	}
	prev := ""
	if prevRegion != nil {
		prev = *prevRegion
	}
	gap := int(now.Sub(*lastSeen).Minutes())
	ipShown := ip
	if ipShown == "" {
		ipShown = "—"
	}
	detail := fmt.Sprintf("%d 分钟内出现在两个城市：%s → %s（间隔 %d 分钟，IP %s）",
		window, prev, region, gap, ipShown)
	if err := s.addGuardEvent(ctx, tx, user, "travel", gs.travelAction, ip,
		region, prev, 0, detail, false, now); err != nil {
		return false, err
	}
	if (gs.travelAction == "alert" || gs.travelAction == "enforce") &&
		s.s4Notify.shouldNotify(user.ID, "travel", now) {
		title := "防共享：账号「" + user.Username + "」疑似跨城市使用"
		content := detail + "。处置档位：" + guardActionLabel(gs.travelAction) +
			"。可在后台「用户与账号 → 防共享」调整。"
		if err := s.notifyStaff(ctx, tx, user, title, content, now); err != nil {
			return false, err
		}
	}
	if gs.travelAction == "enforce" {
		if err := s.disableUser(ctx, tx, user, detail, now); err != nil {
			return false, err
		}
	}
	return gs.travelAction == "enforce", nil
}

// disableUser 对齐 share_guard._disable_user：is_active=False；吊销
// 该用户全部 Emby 令牌（失败只记日志，不挡停用）；写登录日志
// （success=False、reason=share_guard、detail 截 255、ip/agent/
// region 均为 NULL）。
func (s *Server) disableUser(ctx context.Context, tx pgx.Tx, user *readapi.User, detail string, now time.Time) error {
	if _, err := tx.Exec(ctx,
		`UPDATE web_users SET is_active = false WHERE id = $1`, user.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE emby_api_tokens SET is_revoked = true WHERE user_id = $1`, user.ID); err != nil {
		s.log.Warn("disable user: revoke tokens failed", "user_id", user.ID, "error", err)
	}
	d := detail
	if r := []rune(d); len(r) > 255 {
		d = string(r[:255])
	}
	username := user.Username
	if r := []rune(username); len(r) > 64 {
		username = string(r[:64])
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO login_logs
			(user_id, username, ip, user_agent, success, reason, detail,
			 region, created_at)
		 VALUES ($1, $2, NULL, NULL, false, 'share_guard', $3, NULL, $4)`,
		user.ID, username, d, now)
	if err != nil {
		s.log.Warn("disable user: write login log failed", "user_id", user.ID, "error", err)
	}
	return nil
}

// ---- 播放 feed（backend/panel_feed.py 的 note_feed + _trim_realm，
// 经 compat_routes._note_play_feed 调用；失败只记日志、不挡上报） ----

// notePlayFeed 对齐 _note_play_feed：started →「开始看」，finished
// →「看完」；集数取 episode_number（0/空不带集号）；episode 且有
// series_id 时改取 series 名（查不到用条目名）。
func (s *Server) notePlayFeed(ctx context.Context, item *readapi.Item, started, finished bool) {
	if !started && !finished {
		return
	}
	name := ""
	if item.Name != nil {
		name = strings.TrimSpace(*item.Name)
	}
	if name == "" {
		name = "未知影片"
	}
	if item.ItemType == "episode" && item.SeriesID != nil {
		var sname *string
		err := s.pool.QueryRow(ctx,
			`SELECT name FROM emby_items WHERE id = $1`, *item.SeriesID).Scan(&sname)
		if err == nil && sname != nil && *sname != "" {
			name = *sname
		}
	}
	title := "《" + name + "》"
	if item.EpisodeNumber != nil && *item.EpisodeNumber != 0 {
		title += fmt.Sprintf("第 %d 集", *item.EpisodeNumber)
	}
	text := "一位影迷"
	if started {
		text += "开始看" + title
	} else {
		text += "看完" + title
	}
	s.noteFeed(ctx, text, "play", item.LibraryID)
}

// noteFeed 对齐 panel_feed.note_feed：写 panel_activity 行（text 截
// 300、event_type、library 截 200 或 NULL、realm_id），随后 _trim_realm
// （每服分区只留最新 500 条）。两个步骤各走独立事务；失败只记日志。
func (s *Server) noteFeed(ctx context.Context, text, eventType string, libraryID *int64) {
	now := time.Now().UTC()
	var libName, realmID *string
	if libraryID != nil {
		err := s.pool.QueryRow(ctx,
			`SELECT name, realm_id FROM emby_libraries WHERE id = $1`, *libraryID).Scan(&libName, &realmID)
		if err != nil {
			libName, realmID = nil, nil
		}
	}
	t := text
	if r := []rune(t); len(r) > 300 {
		t = string(r[:300])
	}
	var lib *string
	if libName != nil && *libName != "" {
		v := *libName
		if r := []rune(v); len(r) > 200 {
			v = string(r[:200])
		}
		lib = &v
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO panel_activity (text, event_type, library, realm_id, created_at)
		 VALUES ($1, $2, $3, $4, $5)`, t, eventType, lib, realmID, now); err != nil {
		s.log.Warn("note feed failed", "error", err)
		return
	}
	s.trimRealmFeed(ctx, realmID)
}

// trimRealmFeed 对齐 panel_feed._trim_realm：只留最新 500 条。
func (s *Server) trimRealmFeed(ctx context.Context, realmID *string) {
	var cutoff int64
	var err error
	if realmID == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT id FROM panel_activity WHERE realm_id IS NULL
			 ORDER BY id DESC OFFSET 500 LIMIT 1`).Scan(&cutoff)
	} else {
		err = s.pool.QueryRow(ctx,
			`SELECT id FROM panel_activity WHERE realm_id = $1
			 ORDER BY id DESC OFFSET 500 LIMIT 1`, *realmID).Scan(&cutoff)
	}
	if err != nil {
		return
	}
	if realmID == nil {
		_, _ = s.pool.Exec(ctx,
			`DELETE FROM panel_activity WHERE realm_id IS NULL AND id <= $1`, cutoff)
	} else {
		_, _ = s.pool.Exec(ctx,
			`DELETE FROM panel_activity WHERE realm_id = $1 AND id <= $2`, *realmID, cutoff)
	}
}

// ---- 转存副本回写（transfer_cleanup.mark_variant_played） ----

// markVariantPlayedTx 在给定的 UMD 事务内回写：只写 emby_transfer_variants
// 里 item_id + owner_scope='user' + owner_ref=str(user_id) +
// status='ready' 的行，1 小时内写过跳过（last_played_at=now）。
// 返回改了几行；调用方（Progress/Stopped）据此决定是否先提交本事务
// （Python 的 mark_variant_played 内 db.commit() 语义）。
// _record_playing 侧用 markVariantPlayed（独立语句，失败吞掉）。
func (s *Server) markVariantPlayedTx(ctx context.Context, tx pgx.Tx, userID, itemID int64, now time.Time) (int64, error) {
	cutoff := now.Add(-3600 * time.Second)
	tag, err := tx.Exec(ctx,
		`UPDATE emby_transfer_variants SET last_played_at = $1
		 WHERE item_id = $2 AND owner_scope = 'user' AND owner_ref = $3
		   AND status = 'ready'
		   AND (last_played_at IS NULL OR last_played_at < $4)`,
		now, itemID, strconv.FormatInt(userID, 10), cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (s *Server) markVariantPlayed(ctx context.Context, userID, itemID int64, now time.Time) {
	cutoff := now.Add(-3600 * time.Second)
	if _, err := s.pool.Exec(ctx,
		`UPDATE emby_transfer_variants SET last_played_at = $1
		 WHERE item_id = $2 AND owner_scope = 'user' AND owner_ref = $3
		   AND status = 'ready'
		   AND (last_played_at IS NULL OR last_played_at < $4)`,
		now, itemID, strconv.FormatInt(userID, 10), cutoff); err != nil {
		s.log.Warn("mark variant played failed", "user_id", userID, "item_id", itemID, "error", err)
	}
}

// ---- UMD 行读写（emby_user_media_data；复用 s3.go 的 umdRow） ----

// getOrCreateUMD 对齐 _get_or_create_umd：先查，无行则在存点内 INSERT
// 抢唯一键，撞键回滚存点后重查复用 winner 行。INSERT 只供 Python 侧
// 默认值（pos 0、max NULL、play_count 0、played/is_favorite/
// hide_from_resume false、last_played_at NULL、updated_at now）。
func (s *Server) getOrCreateUMD(ctx context.Context, tx pgx.Tx, userID, itemID int64, now time.Time) (*umdRow, error) {
	row := tx.QueryRow(ctx,
		`SELECT playback_position_ticks, max_position_ticks, play_count,
			played, is_favorite, hide_from_resume, last_played_at, updated_at
		 FROM emby_user_media_data WHERE user_id = $1 AND item_id = $2`,
		userID, itemID)
	if u, err := scanUMDRow(row); err == nil {
		return u, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SAVEPOINT s4_umd_sp`); err != nil {
		return nil, err
	}
	ins := tx.QueryRow(ctx,
		`INSERT INTO emby_user_media_data
			(user_id, item_id, playback_position_ticks, max_position_ticks,
			 play_count, played, is_favorite, hide_from_resume,
			 last_played_at, updated_at)
		 VALUES ($1, $2, 0, NULL, 0, false, false, false, NULL, $3) `+umdReturning,
		userID, itemID, now)
	u, err := scanUMDRow(ins)
	if err == nil {
		if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT s4_umd_sp`); err != nil {
			return nil, err
		}
		return u, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT s4_umd_sp`); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT s4_umd_sp`); err != nil {
			return nil, err
		}
		row := tx.QueryRow(ctx,
			`SELECT playback_position_ticks, max_position_ticks, play_count,
				played, is_favorite, hide_from_resume, last_played_at, updated_at
			 FROM emby_user_media_data WHERE user_id = $1 AND item_id = $2`,
			userID, itemID)
		winner, err := scanUMDRow(row)
		if err != nil {
			return nil, err
		}
		s.log.Info("umd concurrent insert merged to winner row",
			"user_id", userID, "item_id", itemID)
		return winner, nil
	}
	return nil, err
}

// applyPlayProgressTx 对齐 _apply_play_progress（在调用方的事务内，
// 不提交）：position 记当前位置（可变小），max 记本轮最远点只增不减；
// finished 时标已看并清零断点（played 已标时 play_count 不重复加）。
//
// 关键：max/play_count/played 的新值必须在 SQL 内由旧行值算出
// （单条原子 UPDATE），不能先在 Go 里读旧值再写回——并发 Progress
// 下两个流程各读一份旧 max 再写回会丢更新（后提交者用旧 base
// 覆盖先提交者的更大 max；200 并发 burst 实测 Go 的 umd_max
// 停在 7.6e10 而不是 8e10）。Python 侧因 upsert 的行锁串行化
// 侥幸躲过，Go 的合并写把串行化拿掉后必须用原子 SQL；
// 顺序行为与 Python 逐字一致（单请求下旧值即 base，同一算式）。
// 先算出最终值再做 int64 范围检查：finished 清零后超大 pos 也不溢出
// （Python 侧同样是内存赋值、commit 时才按最终值写盘）。
func (s *Server) applyPlayProgressTx(ctx context.Context, tx pgx.Tx, userID, itemID int64,
	pos *big.Int, finished bool, now time.Time, umd *umdRow) error {
	pos64, ok := bigInt64(pos)
	if !finished && !ok {
		// 只有非 finished 时 pos 才真正写盘；finished 时两 ticks
		// 清 0、超大 pos 不溢出（Python 侧同样是内存赋值、commit
		// 时才按最终值写盘；upsert 的 pos64 检查在先，但节流支
		// 可绕过它走到这里，见 progress-huge-pos-finished 族）。
		return errPyIntOverflow
	}
	// _ = umd：旧值只用于调用方的跳过判定，apply 本身不再读它
	// （全部由下面这条 UPDATE 的旧行值算出）。
	_ = umd
	_, err := tx.Exec(ctx,
		`UPDATE emby_user_media_data
		 SET playback_position_ticks = CASE WHEN $1 THEN 0::bigint ELSE $2 END,
		     max_position_ticks = CASE WHEN $1 THEN 0::bigint
		         ELSE GREATEST(COALESCE(max_position_ticks,
		             playback_position_ticks), $2) END,
		     play_count = play_count +
		         (CASE WHEN $1 AND NOT played THEN 1 ELSE 0 END),
		     played = played OR $1,
		     last_played_at = $3, updated_at = $3
		 WHERE user_id = $4 AND item_id = $5`,
		finished, pos64, now, userID, itemID)
	return err
}

// ---- 会话 upsert（_upsert_session 的逐字移植） ----

// progressInput 是一次上报解析后的全部输入（PositionTicks 大整数、
// IsPaused、PlayMethod、设备字段、直连 IP）。
type progressInput struct {
	pos           *big.Int
	paused        bool
	playMethod    *string // nil = falsy（保留旧值）
	playMethodBad bool    // 真值非字符串：写盘时才 500
	auth          authFields
	remoteAddr    string // uvicorn 改写后的 client host（会话行用，见 proxyClientHost）
	guardIP       string // 可信代理口径 IP（守卫判定用）
}

// parseProgressInput 解析上报 body 的数值/设备输入。PositionTicks 非法
// （int() 失败）→ 错误（调用方回 500 纯文本；注意：Python 侧解析在
// insert 之后、commit 之前——可观测结果相同：无行落库 + 500，
// 见 upsertSession 的注释）。
func parseProgressInput(body map[string]any, r *http.Request) (progressInput, error) {
	pos, overflow, err := parsePositionTicks(body["PositionTicks"])
	if err != nil || overflow {
		return progressInput{}, errors.New("invalid PositionTicks")
	}
	var playMethod *string
	playMethodBad := false
	if pm := body["PlayMethod"]; pyBool(pm) {
		// PlayMethod 是真值时才写：字符串原样；数字/布尔由
		// psycopg2 适配进 varchar 列（123 → "123"，True → "true"，
		// 1.5 → "1.5"）；dict/list 适配失败，写盘时才 500
		// （节流跳过则 200，见 upsertSession 的注释）。
		if str, bad := pyPGTextValue(pm); !bad {
			playMethod = &str
		} else {
			playMethodBad = true
		}
	}
	return progressInput{
		pos:           pos,
		paused:        pyBool(body["IsPaused"]),
		playMethod:    playMethod,
		playMethodBad: playMethodBad,
		auth:          parseAuthFields(r),
		remoteAddr:    proxyClientHost(r),
		guardIP:       "", // 由调用方在 upsert 前填（需 Server 方法）
	}, nil
}

// upsertOutcome 是 upsertSession 的返回：row=nil 且 err=nil 表示
// 被守卫拦下（调用方回 403）；wrote 表示本次是否真的写了库。
type upsertOutcome struct {
	row   *sessionRow
	wrote bool
}

// upsertSession 对齐 _upsert_session（db, request, user, item, body,
// ended）。返回 (outcome, err)：err != nil → 调用方回 500 纯文本。
//
// 结构要点（与 Python 逐行对齐）：
//   - 键已由包装器归一化（body["PlaySessionId"] 恒有值；compat 回退
//     "{user.id}-{guid[:16]}" 在生产不可达）。
//   - 已结束行 + 非 ended 上报 → 复活（清 ended_at / rewards_settled_at、
//     重置 start_time），复活即 new_session。
//   - precreated 行（awaiting_first_report）首次上报仍须过守卫；
//     被拦时置 ended + 清标志、先提交事件再回 None→403；通过后清标志。
//   - 新行 INSERT 只供三列（session_key/user_id/item_id）+ Python 侧
//     默认值；存点防撞键、撞键合并到 winner 行（存点前已 flush 的
//     守卫事件保留）。字段更新块在同一事务内随后执行。
//   - PositionTicks 解析在 insert 之后：Go 侧为简化在事务前解析，
//     可观测结果相同（解析失败时 Python 侧 insert 随事务回滚而
//     丢失，Go 侧根本不建行；守卫事件两种路径下都不会落库）。
//   - device_id 只在目前为空时补：auth DeviceId 截 100、空→NULL
//     （注意：不是 _device_id_of 的 "unknown-device"——那只用于键派生）。
//   - play_method 真值非字符串：数字/布尔按 psycopg2 口径强制
//     成文本写盘（123 → "123"）；dict/list 适配失败，写盘时
//     才 500（材质写才触发；节流跳过则 200）。Go 侧在写决策
//     后、UPDATE 前检查，等价。
//   - 节流跳过时不提交（无待写内容——复活/precreated/新行恒 material，
//     走不到这支）。
func (s *Server) upsertSession(ctx context.Context, user *readapi.User, item *readapi.Item,
	sessionKey string, in progressInput, ended bool, now time.Time) (*upsertOutcome, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	row, err := loadSessionTx(ctx, tx, sessionKey)
	if err != nil {
		return nil, err
	}
	var precreated, newSession, revived bool
	var wasEndedAtLoad bool
	if row != nil {
		wasEndedAtLoad = row.EndedAt != nil
		precreated = row.AwaitingFirstReport && !wasEndedAtLoad
		newSession = precreated
		if wasEndedAtLoad && !ended {
			row.EndedAt = nil
			row.RewardsSettledAt = nil
			row.StartTime = now
			revived = true
			newSession = true
		}
	} else {
		newSession = true
	}

	gs := s.guardSettings(ctx)
	if newSession && !ended {
		blocked, err := s.noteSession(ctx, tx, user, sessionKey, in.guardIP, now, gs)
		if err != nil {
			return nil, err
		}
		if blocked {
			if precreated && row != nil {
				if _, err := tx.Exec(ctx,
					`UPDATE emby_playback_sessions
					 SET ended_at = $1, awaiting_first_report = false, last_update_at = $1 WHERE id = $2`,
					now, row.ID); err != nil {
					return nil, err
				}
			}
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return &upsertOutcome{row: nil, wrote: false}, nil
		}
		blocked, err = s.noteActivity(ctx, tx, user, in.guardIP, now, gs)
		if err != nil {
			return nil, err
		}
		if blocked {
			if precreated && row != nil {
				if _, err := tx.Exec(ctx,
					`UPDATE emby_playback_sessions
					 SET ended_at = $1, awaiting_first_report = false, last_update_at = $1 WHERE id = $2`,
					now, row.ID); err != nil {
					return nil, err
				}
			}
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
			return &upsertOutcome{row: nil, wrote: false}, nil
		}
	}
	if precreated && row != nil {
		row.AwaitingFirstReport = false
	}
	if row == nil {
		created, err := s.insertSessionTx(ctx, tx, user, item, sessionKey, now)
		if err != nil {
			return nil, err
		}
		row = created
	}

	// 材质性判定（对齐 _upsert_session 的 material 式；position_ticks
	// 为空按 0 计）。
	material := newSession || ended || in.paused != row.IsPaused || seekJumped(in.pos, row.posOrZero(), s.s4SeekTicks)
	if !material && s.s4WriteSeconds > 0 && row.LastUpdateAt != nil &&
		now.Sub(*row.LastUpdateAt).Seconds() < s.s4WriteSeconds {
		return &upsertOutcome{row: row, wrote: false}, nil
	}
	if in.playMethodBad {
		return nil, errPyIntOverflow
	}
	pos64, ok := bigInt64(in.pos)
	if !ok {
		return nil, errPyIntOverflow
	}

	// 字段更新块（逐字对齐 _upsert_session 末段）。
	if in.auth.Device != "" {
		v := in.auth.Device
		row.DeviceName = &v
	}
	if row.DeviceID == nil {
		v := strings.TrimSpace(in.auth.DeviceID)
		if len(v) > 100 {
			v = v[:100]
		}
		if v != "" {
			row.DeviceID = &v
		}
	}
	if in.auth.Client != "" {
		v := in.auth.Client
		row.ClientName = &v
	}
	if in.auth.Version != "" {
		v := in.auth.Version
		row.ClientVersion = &v
	}
	if in.remoteAddr != "" {
		v := in.remoteAddr
		row.RemoteAddr = &v
	}
	row.PositionTicks = &pos64
	row.IsPaused = in.paused
	if in.playMethod != nil {
		row.PlayMethod = in.playMethod
	}
	wasEnded := wasEndedAtLoad && !revived
	if ended {
		row.EndedAt = &now
	}
	row.LastUpdateAt = &now
	if _, err := tx.Exec(ctx,
		`UPDATE emby_playback_sessions
		 SET device_name = $1, device_id = $2, client_name = $3,
		     client_version = $4, remote_addr = $5, position_ticks = $6,
		     is_paused = $7, play_method = $8, start_time = $9,
		     last_update_at = $10, ended_at = $11, rewards_settled_at = $12,
		     awaiting_first_report = $13
		 WHERE id = $14`,
		row.DeviceName, row.DeviceID, row.ClientName, row.ClientVersion,
		row.RemoteAddr, row.PositionTicks, row.IsPaused, row.PlayMethod,
		row.StartTime, row.LastUpdateAt, row.EndedAt, row.RewardsSettledAt,
		row.AwaitingFirstReport, row.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	// feed：upsert 提交后的独立事务（started=新会话且非 ended；
	// finished=ended 且此前未结束；复活行的 wasEnded 为 false）。
	started := newSession && !ended
	finished := ended && !wasEnded
	if started || finished {
		s.notePlayFeed(ctx, item, started, finished)
	}
	return &upsertOutcome{row: row, wrote: true}, nil
}

// seekJumped 对齐 abs(position - stored) >= PROGRESS_SEEK_TICKS。
func seekJumped(pos *big.Int, stored, threshold int64) bool {
	diff := new(big.Int).Sub(pos, big.NewInt(stored))
	diff.Abs(diff)
	return diff.Cmp(big.NewInt(threshold)) >= 0
}

// loadSessionTx 按 session_key 取会话行；无行 → (nil, nil)。
func loadSessionTx(ctx context.Context, tx pgx.Tx, sessionKey string) (*sessionRow, error) {
	row := tx.QueryRow(ctx,
		`SELECT `+sessionCols+` FROM emby_playback_sessions WHERE session_key = $1`, sessionKey)
	s, err := scanSessionRow(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return s, nil
}

// insertSessionTx 建新会话行（只供三列 + Python 侧默认值），存点防撞键、
// 撞键合并到 winner 行。返回的行是刚建的行或 winner 行。
func (s *Server) insertSessionTx(ctx context.Context, tx pgx.Tx, user *readapi.User,
	item *readapi.Item, sessionKey string, now time.Time) (*sessionRow, error) {
	if _, err := tx.Exec(ctx, `SAVEPOINT s4_sess_sp`); err != nil {
		return nil, err
	}
	ins := tx.QueryRow(ctx,
		`INSERT INTO emby_playback_sessions
			(session_key, server_session_id, variant, device_id,
			 lease_identity, awaiting_first_report, user_id, item_id,
			 device_name, client_name, client_version, remote_addr,
			 play_method, start_time, last_update_at, position_ticks,
			 is_paused, ended_at, rewards_settled_at)
		 VALUES ($1, NULL, NULL, NULL, NULL, false, $2, $3,
			 NULL, NULL, NULL, NULL, NULL, $4, $4, 0, false, NULL, NULL)
		 RETURNING `+sessionCols, sessionKey, user.ID, item.ID, now)
	created, err := scanSessionRow(ins)
	if err == nil {
		if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT s4_sess_sp`); err != nil {
			return nil, err
		}
		return created, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT s4_sess_sp`); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT s4_sess_sp`); err != nil {
			return nil, err
		}
		winner, err := loadSessionTx(ctx, tx, sessionKey)
		if err != nil {
			return nil, err
		}
		if winner == nil {
			return nil, errors.New("session insert collided but winner row missing")
		}
		s.log.Info("session concurrent insert merged to winner row",
			"user_id", user.ID, "session_key", sessionKey)
		return winner, nil
	}
	return nil, err
}

// ---- 上报端点本体（_record_playing / _record_progress / _record_stopped） ----

// sessionItemGUID 对齐 _require_visible_item 的 guid 入口：
// ItemId falsy → ""（404）；字符串原样（不 strip）；真值非字符串 →
// 500（Python 里 SQLAlchemy 拿非字符串比 guid 列会报 DB 错）。
// 返回 (guid, ok)：ok=false → 调用方回 500 纯文本。
func sessionItemGUID(body map[string]any) (string, bool) {
	v := body["ItemId"]
	if !pyBool(v) {
		return "", true
	}
	str, ok := v.(string)
	if !ok {
		return "", false
	}
	return str, true
}

// requireSessionItem 对齐 _require_visible_item：按 guid 取条目
// （软删钩子过滤已删行）+ 库可见范围；404 Item not found /
// 403 Library not accessible。
func (s *Server) requireSessionItem(ctx context.Context, user *readapi.User, body map[string]any) (*readapi.Item, int, string, error) {
	guid, ok := sessionItemGUID(body)
	if !ok {
		return nil, 0, "", errors.New("ItemId must be a string")
	}
	item, status, detail := s.shared.RequireVisibleItem(ctx, user, guid)
	if item == nil {
		return nil, status, detail, nil
	}
	return item, 0, "", nil
}

// recordPlaying 对齐 _record_playing：可见性 → upsert → 被拦 403 →
// 转存回写（尽力）→ {"success": true}。
func (s *Server) recordPlaying(w http.ResponseWriter, r *http.Request, user *readapi.User, body map[string]any, sessionKey string) {
	ctx := r.Context()
	now := time.Now().UTC()
	item, status, detail, err := s.requireSessionItem(ctx, user, body)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if item == nil {
		writeDetail(w, status, detail)
		return
	}
	in, err := parseProgressInput(body, r)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	in.guardIP = s.realClientIP(r)
	out, err := s.upsertSession(ctx, user, item, sessionKey, in, false, now)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if out.row == nil {
		writeDetail(w, http.StatusForbidden, "同时播放的会话数已达上限，本次播放请求已被拦截")
		return
	}
	s.markVariantPlayed(ctx, user.ID, item.ID, now)
	writeJSON(w, http.StatusOK, successDTO{Success: true})
}

// umdProgressFlow 是 _record_progress / _record_stopped 共用的 UMD
// 落库流程（get-or-create → 跳过判定 → 转存回写 → apply → commit）：
//   - skipCheck 为 true 时做 Progress 的节流跳过判定（Stopped 无此支）。
//   - 转存回写若改了行，先提交本事务（Python 的 mark_variant_played
//     内 db.commit() 语义：UMD insert 随之落库），apply 走新事务；
//     否则 apply 在同一事务内、末尾统一提交。
//   - 跳过时回滚本事务（新建 UMD 行被丢弃——探针 P7 实证的 quirk）。
func (s *Server) umdProgressFlow(ctx context.Context, user *readapi.User, item *readapi.Item,
	pos *big.Int, finished, skipCheck, wrote bool, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	umd, err := s.getOrCreateUMD(ctx, tx, user.ID, item.ID, now)
	if err != nil {
		return err
	}
	if skipCheck && !wrote {
		if pos64, ok := bigInt64(pos); ok && umd.PlaybackPositionTicks == pos64 &&
			!(finished && !umd.Played) {
			return nil
		}
	}
	changed, err := s.markVariantPlayedTx(ctx, tx, user.ID, item.ID, now)
	if err != nil {
		return err
	}
	applyTx := tx
	if changed > 0 {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		tx2, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx2.Rollback(ctx)
		applyTx = tx2
	}
	if err := s.applyPlayProgressTx(ctx, applyTx, user.ID, item.ID, pos, finished, now, umd); err != nil {
		return err
	}
	return applyTx.Commit(ctx)
}

// recordProgress 对齐 _record_progress：可见性 → upsert → 被拦 403 →
// （可选合并写，见 progressCoalescer）→ UMD 流程 → {"success": true}。
func (s *Server) recordProgress(w http.ResponseWriter, r *http.Request, user *readapi.User, body map[string]any, sessionKey string) {
	ctx := r.Context()
	now := time.Now().UTC()
	item, status, detail, err := s.requireSessionItem(ctx, user, body)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if item == nil {
		writeDetail(w, status, detail)
		return
	}
	in, err := parseProgressInput(body, r)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	in.guardIP = s.realClientIP(r)
	if err := s.runProgressCoalesced(ctx, user, item, sessionKey, in, now); err != nil {
		if errors.Is(err, errSessionBlocked) {
			writeDetail(w, http.StatusForbidden, "同时播放的会话数已达上限，本次播放请求已被拦截")
			return
		}
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, successDTO{Success: true})
}

// processProgress 是单次 Progress 的完整 Python 路径（upsert + UMD），
// 供合并写的 leader 与直通路径共用。
func (s *Server) processProgress(ctx context.Context, user *readapi.User, item *readapi.Item,
	sessionKey string, in progressInput, now time.Time) error {
	out, err := s.upsertSession(ctx, user, item, sessionKey, in, false, now)
	if err != nil {
		return err
	}
	if out.row == nil {
		return errSessionBlocked
	}
	finished := finishedFor(item, in.pos)
	return s.umdProgressFlow(ctx, user, item, in.pos, finished, true, out.wrote, now)
}

// recordStopped 对齐 _record_stopped：可见性 → upsert(ended) → UMD
// 流程（无节流跳过）→ 结算标记（第三个独立 commit；settled 已有则
// 跳过）→ {"success": true}。剧集预热（后台线程）与
// stream_limits.release（Redis 租约提前释放）不实现（见文件头）。
// watched_ticks 只进空转的 settle，本步不算。
func (s *Server) recordStopped(w http.ResponseWriter, r *http.Request, user *readapi.User, body map[string]any, sessionKey string) {
	ctx := r.Context()
	now := time.Now().UTC()
	item, status, detail, err := s.requireSessionItem(ctx, user, body)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if item == nil {
		writeDetail(w, status, detail)
		return
	}
	in, err := parseProgressInput(body, r)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	in.guardIP = s.realClientIP(r)
	out, err := s.upsertSession(ctx, user, item, sessionKey, in, true, now)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if out.row == nil {
		// ended 上报不走守卫，不可达；防御性 403。
		writeDetail(w, http.StatusForbidden, "同时播放的会话数已达上限，本次播放请求已被拦截")
		return
	}
	finished := finishedFor(item, in.pos)
	if err := s.umdProgressFlow(ctx, user, item, in.pos, finished, false, true, now); err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	// 结算：watch_settle.settle_session_rewards 现为空转；只复现
	// 触发 + rewards_settled_at 幂等标记（独立 commit）。
	if out.row.RewardsSettledAt == nil {
		if _, err := s.pool.Exec(ctx,
			`UPDATE emby_playback_sessions SET rewards_settled_at = $1, last_update_at = $1 WHERE id = $2`,
			now, out.row.ID); err != nil {
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
	}
	writeJSON(w, http.StatusOK, successDTO{Success: true})
}

// ---- 上报入口（session_routes 包装器的 Go 形态） ----

type sessionReportKind int

const (
	reportPlaying sessionReportKind = iota
	reportProgress
	reportStopped
)

// handleSessionReport 是三个上报端点的统一入口：先解析 body
// （坏 JSON / 空体 / 非 dict → 500 纯文本，与 request.json() 语义
// 同序——在可见性之前、鉴权之后），再归一化会话键，最后分发。
// 注意：不用 bodyParamMethods 预解析——session 端点是「鉴权先于
// body 解析」（未鉴权 + 坏 JSON → 401 而非 500），与 S3 的
// Body(...) 路由不同。
func (s *Server) handleSessionReport(kind sessionReportKind) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		user := authUser(r)
		raw, err := io.ReadAll(r.Body)
		if err != nil || len(raw) == 0 {
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		v, msg, _ := pyJSONDecode(raw)
		if msg != "" {
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		body, ok := v.(map[string]any)
		if !ok {
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		key, err := s.resolveSessionKey(r.Context(), user.ID, body, deviceIDOf(r))
		if err != nil {
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		body["PlaySessionId"] = key
		switch kind {
		case reportPlaying:
			s.recordPlaying(w, r, user, body, key)
		case reportProgress:
			s.recordProgress(w, r, user, body, key)
		case reportStopped:
			s.recordStopped(w, r, user, body, key)
		}
	}
}

// ---- Capabilities / Logout ----

// handleSessionCapabilities 对齐 compat_routes.session_capabilities：
// POST /Sessions/Capabilities 与 /Full，不读 body，恒回 success。
func (s *Server) handleSessionCapabilities(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, successDTO{Success: true})
}

// logoutTokenFromRequest 对齐 auth._token_from_request 的顺序：
// X-Emby-Token / X-MediaBrowser-Token → X-Emby-Authorization 的 Token
// 字段（大小写敏感）→ Authorization 或 X-Emby-Authorization 头的
// Bearer → api_key 查询参数。注意与 readapi.tokenCandidates 不同
// （后者 Bearer 优先）；Logout 按 Python 顺序复现。
func logoutTokenFromRequest(r *http.Request) string {
	if t := r.Header.Get("X-Emby-Token"); t != "" {
		return t
	}
	if t := r.Header.Get("X-MediaBrowser-Token"); t != "" {
		return t
	}
	if fields := parseSessionAuthHeader(r.Header.Get("X-Emby-Authorization")); fields["Token"] != "" {
		return fields["Token"]
	}
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		authHeader = r.Header.Get("X-Emby-Authorization")
	}
	if len(authHeader) >= 7 && strings.EqualFold(authHeader[:7], "bearer ") {
		return strings.TrimSpace(authHeader[7:])
	}
	return r.URL.Query().Get("api_key")
}

// handleSessionLogout 对齐 compat_routes.sessions_logout：
// resolve_token 能解析则该令牌行 is_revoked=true；恒回 success。
// （touch_device 写副作用不在对拍快照范围，不实现。）
func (s *Server) handleSessionLogout(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	raw := logoutTokenFromRequest(r)
	if raw != "" {
		sum := sha256.Sum256([]byte(raw))
		digest := hex.EncodeToString(sum[:])
		if _, err := s.pool.Exec(r.Context(),
			`UPDATE emby_api_tokens SET is_revoked = true
			 WHERE token = $1 AND is_revoked = false
			   AND (expires_at IS NULL OR expires_at > $2)
			   AND user_id IN (SELECT id FROM web_users WHERE is_active = true)`,
			digest, time.Now().UTC()); err != nil {
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
	}
	writeJSON(w, http.StatusOK, successDTO{Success: true})
}

// ---- 列表与停播（session_routes.get_sessions_scoped / stop_session_checked） ----

// s4EmbyType 对齐 api._emby_type：movie→Movie、series→Series、
// season→Season、episode→Episode，其他→Movie。
func s4EmbyType(t string) string {
	switch t {
	case "movie":
		return "Movie"
	case "series":
		return "Series"
	case "season":
		return "Season"
	case "episode":
		return "Episode"
	}
	return "Movie"
}

type nowPlayingItemDTO struct {
	ID             string  `json:"Id"`
	Name           *string `json:"Name"`
	Type           string  `json:"Type"`
	RunTimeTicks   int64   `json:"RunTimeTicks"`
	ProductionYear *int64  `json:"ProductionYear"`
	MediaType      string  `json:"MediaType"`
}

type playStateDTO struct {
	PositionTicks int64  `json:"PositionTicks"`
	IsPaused      bool   `json:"IsPaused"`
	PlayMethod    string `json:"PlayMethod"`
	CanSeek       bool   `json:"CanSeek"`
}

type transcodingInfoDTO struct {
	CompletionPercentage int `json:"CompletionPercentage"`
}

// nowPlayingDTO 对齐 api._now_playing_dto（字段序钉死）。
type nowPlayingDTO struct {
	ID                 string              `json:"Id"`
	UserID             string              `json:"UserId"`
	UserName           string              `json:"UserName"`
	Client             string              `json:"Client"`
	DeviceName         string              `json:"DeviceName"`
	ApplicationVersion string              `json:"ApplicationVersion"`
	NowPlayingItem     nowPlayingItemDTO   `json:"NowPlayingItem"`
	PlayState          playStateDTO        `json:"PlayState"`
	PlayMethod         string              `json:"PlayMethod"`
	TranscodingInfo    *transcodingInfoDTO `json:"TranscodingInfo"`
}

// buildNowPlayingDTO 组装一行会话的 DTO：条目/用户缺失时返回 nil
// （get_sessions_scoped 跳过该会话）。
func (s *Server) buildNowPlayingDTO(ctx context.Context, row *sessionRow, ownerName string) *nowPlayingDTO {
	item, err := s.shared.RelationByID(ctx, row.ItemID)
	if err != nil || item == nil {
		return nil
	}
	playMethod := "DirectStream"
	if row.PlayMethod != nil && *row.PlayMethod != "" {
		playMethod = *row.PlayMethod
	}
	dto := &nowPlayingDTO{
		ID:                 row.SessionKey,
		UserID:             strconv.FormatInt(row.UserID, 10),
		UserName:           ownerName,
		Client:             "Emby Web",
		DeviceName:         "Unknown Device",
		ApplicationVersion: "1.0",
		NowPlayingItem: nowPlayingItemDTO{
			ID:             item.GUID,
			Name:           item.Name,
			Type:           s4EmbyType(item.ItemType),
			RunTimeTicks:   s.runTimeTicks(ctx, item),
			ProductionYear: item.ProductionYear,
			MediaType:      "Video",
		},
		PlayState: playStateDTO{
			PositionTicks: row.posOrZero(),
			IsPaused:      row.IsPaused,
			PlayMethod:    playMethod,
			CanSeek:       true,
		},
		PlayMethod: playMethod,
	}
	if row.ClientName != nil && *row.ClientName != "" {
		dto.Client = *row.ClientName
	}
	if row.DeviceName != nil && *row.DeviceName != "" {
		dto.DeviceName = *row.DeviceName
	}
	if row.ClientVersion != nil && *row.ClientVersion != "" {
		dto.ApplicationVersion = *row.ClientVersion
	}
	if playMethod == "Transcode" {
		dto.TranscodingInfo = &transcodingInfoDTO{CompletionPercentage: 100}
	}
	return dto
}

// handleSessionsList 对齐 session_routes.get_sessions_scoped：
// ended_at IS NULL，非 staff 只看自己，last_update_at DESC；
// 缺条目或缺用户的会话跳过；空则回 []（不是 null）。
func (s *Server) handleSessionsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := authUser(r)
	ctx := r.Context()
	query := `SELECT ` + sessionCols + ` FROM emby_playback_sessions
		WHERE ended_at IS NULL`
	var args []any
	if !user.IsStaff {
		query += ` AND user_id = $1`
		args = append(args, user.ID)
	}
	query += ` ORDER BY last_update_at DESC`
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	var sessions []*sessionRow
	for rows.Next() {
		row, err := scanSessionRow(rows)
		if err != nil {
			rows.Close()
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		sessions = append(sessions, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	out := make([]nowPlayingDTO, 0, len(sessions))
	if len(sessions) > 0 {
		userIDs := make([]int64, 0, len(sessions))
		seen := map[int64]bool{}
		for _, row := range sessions {
			if !seen[row.UserID] {
				seen[row.UserID] = true
				userIDs = append(userIDs, row.UserID)
			}
		}
		names := map[int64]string{}
		urows, err := s.pool.Query(ctx,
			`SELECT id, username FROM web_users WHERE id = ANY($1)`, userIDs)
		if err == nil {
			for urows.Next() {
				var id int64
				var name string
				if err := urows.Scan(&id, &name); err == nil {
					names[id] = name
				}
			}
			urows.Close()
		}
		for _, row := range sessions {
			ownerName, ok := names[row.UserID]
			if !ok {
				continue
			}
			if dto := s.buildNowPlayingDTO(ctx, row, ownerName); dto != nil {
				out = append(out, *dto)
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleSessionDelete 对齐 session_routes.stop_session_checked：
// 先 server_session_id 后 session_key 查行；查不到 404
// 「播放会话不存在」；别人的且非 staff 403「只能结束自己的播放
// 会话」；staff 踢别人须过 admin_roles（viewer 只读角色 403）。
// 成功置 ended_at=now（不碰 UMD、不结算；已结束的也重新置后回成功）。
func (s *Server) handleSessionDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user := authUser(r)
	key := params["session_key"]
	ctx := r.Context()
	session, err := s.loadSessionByServerOrKey(ctx, key)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if session == nil {
		writeDetail(w, http.StatusNotFound, "播放会话不存在")
		return
	}
	if session.UserID != user.ID {
		if !user.IsStaff {
			writeDetail(w, http.StatusForbidden, "只能结束自己的播放会话")
			return
		}
		if reason := blockedReason(r, user); reason != "" {
			writeDetail(w, http.StatusForbidden, reason)
			return
		}
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE emby_playback_sessions SET ended_at = $1, last_update_at = $1 WHERE id = $2`,
		time.Now().UTC(), session.ID); err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, successDTO{Success: true})
}

// loadSessionByServerOrKey 对齐 play_session.resolve_session：
// 先 server_session_id 后 session_key。
func (s *Server) loadSessionByServerOrKey(ctx context.Context, key string) (*sessionRow, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT `+sessionCols+` FROM emby_playback_sessions WHERE server_session_id = $1 LIMIT 1`, key)
	if session, err := scanSessionRow(row); err == nil {
		return session, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	row = s.pool.QueryRow(ctx,
		`SELECT `+sessionCols+` FROM emby_playback_sessions WHERE session_key = $1`, key)
	session, err := scanSessionRow(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return session, nil
}

// ---- Progress 合并写（规格 §8 强化：in-flight 有界合并） ----
//
// 同 session_key + item 的高频 Progress 在 Go 侧有界合并：
//   - 同一 flight 内只有一个 leader 真正走 DB；后到的 Progress 登记
//     待处理值并等待；leader 在写决策前折叠最新待处理值（重算材质性 /
//     节流 / UMD 跳过）；被折叠的等待者直接回成功不再写。
//   - 折叠条件：等待者与 leader 的 finished 相同、paused 相同、
//     position 单调不减（相对 leader 的 position）。材质性强制由
//     折叠后的值 + 正常 material 判定自然保证：跳变 ≥ seek 阈值的
//     待处理值被折叠后 material 恒真；未被折叠的跳变/暂停切换等待者
//     随后自行正常处理（其写仍会发生，只是晚一个 flight）。
//   - Stopped 永不折叠；新会话/复活/precreated 行不折叠（须各自过
//     守卫——折叠只发生在行已存在且活跃时：leader 的 upsert 仍会过
//     守卫，等待者被折叠的前提是行已存在；若 leader 建了新行，
//     等待者的折叠值已包含在 leader 的写里）。
//   - 有界：每 flight 最多 64 个等待者（超了自行正常处理）、等待超时
//     5 秒则自行正常处理、leader 最多重折叠 2 轮。
//   - 终态等价性依据：位置更新是 last-writer-wins，折叠中间值不改变
//     终态；finished 门控保证 play_count 不多不少；顺序请求永不触发
//     （flight 内无并发时每个请求都是自己的 leader）。
//   - 已知线性化差异：同一 flight 内非单调 pattern（seek-back 与
//     阈值穿越乱序穿插）下，最终位置可能与逐个顺序执行差一个中间值；
//     对拍并发用例只用同体 / 单调负载（见规格 §15）。
//   - leader 失败时（500 或被守卫拦下）：已折叠的等待者不再认折叠，
//     各自正常处理（重试）；未折叠的等待者同样正常处理。

const (
	maxProgressWaiters  = 64
	progressWaitTimeout = 5 * time.Second
	maxProgressRefolds  = 2
)

type progressPending struct {
	seq uint64
	in  progressInput
}

type progressFlight struct {
	done     chan struct{}
	err      error
	pendings []progressPending
	folded   map[uint64]bool
	gone     map[uint64]bool
}

type progressCoalescer struct {
	mu      sync.Mutex
	flights map[string]*progressFlight
	next    uint64
}

func newProgressCoalescer() *progressCoalescer {
	return &progressCoalescer{flights: map[string]*progressFlight{}}
}

func (c *progressCoalescer) nextSeq() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	return c.next
}

// foldPending 按到达顺序折叠全部可折叠的待处理值：对每个未折叠、
// 未超时的等待者，若与当前值可折叠（finished 相同、paused 相同、
// position 单调不减）则标记已折叠、当前值推进到它；否则留待其
// 自行正常处理。返回本次是否折叠了至少一项。
// 注意：必须折叠全部可折叠项（不只最新一个），否则更早的可折叠
// 等待者会在 leader 写完后又把旧值写回去。
func (f *progressFlight) foldPending(cur *progressInput, item *readapi.Item) bool {
	foldedAny := false
	for i := range f.pendings {
		p := &f.pendings[i]
		if f.folded[p.seq] || f.gone[p.seq] {
			continue
		}
		if finishedFor(item, p.in.pos) != finishedFor(item, cur.pos) {
			continue
		}
		if p.in.paused != cur.paused {
			continue
		}
		if p.in.pos.Cmp(cur.pos) < 0 {
			continue
		}
		f.folded[p.seq] = true
		*cur = p.in
		foldedAny = true
	}
	return foldedAny
}

// hasUnresolved 报告是否还有未折叠、未超时的待处理值。
func (f *progressFlight) hasUnresolved() bool {
	for i := range f.pendings {
		p := &f.pendings[i]
		if !f.folded[p.seq] && !f.gone[p.seq] {
			return true
		}
	}
	return false
}

// runProgressCoalesced 是 Progress 的合并写入口：无并发时直通
// processProgress；有并发时 leader 折叠、等待者等待或超时后直通。
func (s *Server) runProgressCoalesced(ctx context.Context, user *readapi.User, item *readapi.Item,
	sessionKey string, in progressInput, now time.Time) error {
	ckey := sessionKey + "|" + strconv.FormatInt(item.ID, 10)
	seq := s.s4Coalescer.nextSeq()
	s.s4Coalescer.mu.Lock()
	fl, ok := s.s4Coalescer.flights[ckey]
	if !ok {
		fl = &progressFlight{
			done:   make(chan struct{}),
			folded: map[uint64]bool{},
			gone:   map[uint64]bool{},
		}
		s.s4Coalescer.flights[ckey] = fl
		s.s4Coalescer.mu.Unlock()
		err := s.processProgressLeader(ctx, user, item, sessionKey, in, now, fl)
		s.s4Coalescer.mu.Lock()
		if s.s4Coalescer.flights[ckey] == fl {
			delete(s.s4Coalescer.flights, ckey)
		}
		s.s4Coalescer.mu.Unlock()
		fl.err = err
		close(fl.done)
		return err
	}
	if len(fl.pendings) >= maxProgressWaiters {
		s.s4Coalescer.mu.Unlock()
		return s.processProgress(ctx, user, item, sessionKey, in, now)
	}
	fl.pendings = append(fl.pendings, progressPending{seq: seq, in: in})
	s.s4Coalescer.mu.Unlock()
	select {
	case <-fl.done:
		if fl.err == nil && fl.folded[seq] {
			return nil
		}
		return s.processProgress(ctx, user, item, sessionKey, in, now)
	case <-time.After(progressWaitTimeout):
		s.s4Coalescer.mu.Lock()
		if fl.folded[seq] {
			s.s4Coalescer.mu.Unlock()
			return nil
		}
		fl.gone[seq] = true
		s.s4Coalescer.mu.Unlock()
		return s.processProgress(ctx, user, item, sessionKey, in, now)
	}
}

// processProgressLeader 是 leader 的处理循环：每轮先折叠当前全部
// 可折叠待处理值、再按折叠后的值处理一次；处理完若有新到的未决
// 待处理值，再折叠处理一轮，最多重折叠 maxProgressRefolds 轮，
// 余下的等待者在 flight 结束时自行正常处理。
func (s *Server) processProgressLeader(ctx context.Context, user *readapi.User, item *readapi.Item,
	sessionKey string, in progressInput, now time.Time, fl *progressFlight) error {
	cur := in
	rounds := 0
	for {
		s.s4Coalescer.mu.Lock()
		fl.foldPending(&cur, item)
		s.s4Coalescer.mu.Unlock()
		if err := s.processProgress(ctx, user, item, sessionKey, cur, now); err != nil {
			return err
		}
		s.s4Coalescer.mu.Lock()
		more := fl.hasUnresolved()
		s.s4Coalescer.mu.Unlock()
		if !more {
			return nil
		}
		rounds++
		if rounds > maxProgressRefolds {
			return nil
		}
	}
}

// ---- S4 进程级字段初始化（proto.go 的 New 调用） ----

// parseS4Float 读 env 浮点键，非法/缺失回默认值
// （Python 的 env_float 同口径：非法值不报错、回默认）。
func parseS4Float(raw string, def float64) float64 {
	if strings.TrimSpace(raw) == "" {
		return def
	}
	if f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
		return f
	}
	return def
}

// parseS4Int 读 env 整数键，非法/缺失回默认值。
func parseS4Int(raw string, def int64) int64 {
	if strings.TrimSpace(raw) == "" {
		return def
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
		return n
	}
	return def
}

// initS4Fields 初始化 Server 的 S4 进程级字段（New 内调用一次）。
func (s *Server) initS4Fields() {
	s.s4Secret = s.cfg.Get("SECRET_KEY", "")
	s.s4WriteSeconds = parseS4Float(s.cfg.Get("EMBY_PROGRESS_WRITE_SECONDS", ""), defaultProgressWriteSeconds)
	s.s4SeekTicks = parseS4Int(s.cfg.Get("EMBY_PROGRESS_SEEK_TICKS", ""), defaultProgressSeekTicks)
	s.s4Notify = newGuardNotifier()
	s.s4Coalescer = newProgressCoalescer()
}
