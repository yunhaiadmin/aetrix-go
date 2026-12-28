package biz

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/errlex"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是第 7 步第 0 批补缺口：main.py 的 /api/health/detailed
// （删 Python 前 Go 侧无实现）。与 /api/health 同口径：未授权只回
// 最小存活体，详情仅对可信来源（本机/内网，或携带有效管理员
// 凭证）。HTTP 状态恒 200（FastAPI 返回 dict 无状态覆盖，
// unhealthy 也是 200）。
//
// 聚合本体对齐 health_report.collect（经 main._collect_health 的
// collect_cached 短 TTL 缓存入口）：段落顺序、阈值、issue 文案
// 逐条照搬，段内异常各自吞掉、整表不 500。两处进程边界差异
// （与 adminpanel.healthLevel 的既有子集移植同口径）：
//   - workers 段（worker_registry 线程名单）是 Python 进程内状态，
//     biz 进程无对应物，不产出该 metrics 键与 issue；
//   - enrich 本进程吞吐（scan_progress 计数）在 biz 恒为零态——
//     与 Python 分离部署时 API 进程的取值一致（done_per_min=0、
//     idle_sec=null、阶段统计走 Redis 快照回退）。

// ---------- 详细体 ----------

func (s *Server) handleHealthDetailed(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	agg := s.collectHealthAgg(ctx)
	if !s.healthDetailAllowed(ctx, r) {
		writeJSON(w, http.StatusOK, healthMinimalBody(agg))
		return
	}

	// 单一口径（2026-12-28 生产证据修）：services 与 status 只认
	// agg 这一份快照。旧实现详细体又现 ping 一遍 DB/Redis 与
	// 60 秒缓存的 agg 按严重度合并——瞬时抖动在两套口径间竞态，
	// 出现 agg healthy 而 detailed degraded（或反之）的假
	// degraded，管理端与探针看到互相矛盾的状态。
	services := newPyObj()
	issueMsg := func(key string) string {
		for _, iss := range agg.Issues {
			if k, _ := iss.Vals["key"].(string); k == key {
				msg, _ := iss.Vals["message"].(string)
				return msg
			}
		}
		return ""
	}
	dbObj := newPyObj()
	if v, _ := agg.Metrics.Vals["database"].(string); v == "error" {
		dbObj.Set("status", "unhealthy")
		if msg := issueMsg("database"); msg != "" {
			dbObj.Set("error", msg)
		}
	} else {
		dbObj.Set("status", "healthy")
	}
	services.Set("database", dbObj)
	redisObj := newPyObj()
	switch v, _ := agg.Metrics.Vals["redis"].(string); v {
	case "error":
		redisObj.Set("status", "unhealthy")
		if msg := issueMsg("redis"); msg != "" {
			redisObj.Set("error", msg)
		}
	case "not_configured":
		redisObj.Set("status", "disabled")
	default:
		redisObj.Set("status", "healthy")
	}
	services.Set("redis", redisObj)
	// WebSocket 在线数
	wsObj := newPyObj()
	wsObj.Set("status", "healthy")
	wsObj.Set("online_users", PyNum{Raw: strconv.Itoa(s.wsManager().onlineCount())})
	services.Set("websocket", wsObj)

	body := newPyObj()
	body.Set("status", agg.Status)
	body.Set("timestamp", pyISO(nowNaive()))
	body.Set("services", services)
	body.Set("level", agg.Level)
	body.Set("issues", agg.Issues)
	body.Set("metrics", agg.Metrics)
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) dbPing1(ctx context.Context) error {
	if s.pool == nil {
		return errors.New("database pool not configured")
	}
	var one int
	return s.pool.QueryRow(ctx, "SELECT 1").Scan(&one)
}

// healthRedisClient 对齐 database.py 的 redis_client 构造口径
// （REDIS_URL、缺省 redis://localhost:6379/0，懒连接、ping 定生死），
// 不是 admin_services._get_redis 的多地址探测（svcRedis）——
// health_report 与 detailed 读的都是 database.redis_client。
// 构造复用 adminplay 的 riskRedis（同口径唯一实现）；URL 解析
// 失败（client 为 nil）对应 Python redis_client=None。
func healthRedisClient() *redisClient {
	return riskRedis()
}

// ---------- /api/health 最小体与全量体（main.health_check） ----------

// healthMinimalBody 对齐 main._health_minimal：只有状态本身。
// status 是 health_report 的真实判定（healthy/degraded/unhealthy），
// 部署自检与漂移守卫按 "status":"healthy" 字面判读，绝不硬编码。
func healthMinimalBody(agg *healthAgg) *PyObj {
	body := newPyObj()
	body.Set("status", agg.Status)
	body.Set("service", "em")
	body.Set("timestamp", pyISO(nowNaive()))
	return body
}

// databaseType 对齐 database.DATABASE_TYPE：env，缺省 postgresql。
func databaseType() string {
	if v, ok := os.LookupEnv("DATABASE_TYPE"); ok {
		return v
	}
	return "postgresql"
}

// embyGatewayEnabled 对齐 main._ENABLE_EMBY_GATEWAY：
// env ENABLE_EMBY_GATEWAY 缺省 "true"，falsy 集 {"0","false","no","off"}。
func embyGatewayEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("ENABLE_EMBY_GATEWAY")))
	if v == "" {
		v = "true"
	}
	switch v {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// healthObservability 对齐 health_check 的可观测分支：开关关 →
// {"enabled": false}；开时跑 snapshot；快照本身抛错 →
// {"enabled": false, "error": "snapshot_failed"}（绝不让健康检查 500）。
func (s *Server) healthObservability(ctx context.Context) (out *PyObj) {
	if !observabilityEnabled() {
		body := newPyObj()
		body.Set("enabled", false)
		return body
	}
	defer func() {
		if rec := recover(); rec != nil {
			body := newPyObj()
			body.Set("enabled", false)
			body.Set("error", "snapshot_failed")
			out = body
		}
	}()
	return s.obsSnapshot(ctx)
}

// obsSnapshot 对齐 observability.snapshot：开关开时返回各子系统
// 状态。子系统本体复用 obsProbes（与 ops 健康同一套实现，不另立
// 第二套）；level 取最差子系统；thresholds 与 Python THRESHOLDS
// 同键同默认值。
func (s *Server) obsSnapshot(ctx context.Context) *PyObj {
	probes := s.obsProbes(ctx)
	subs := newPyObj()
	worst := "ok"
	order := map[string]int{"ok": 0, "warn": 1, "down": 2}
	for _, p := range probes {
		if order[p.status] > order[worst] {
			worst = p.status
		}
		sub := newPyObj()
		sub.Set("key", p.key)
		sub.Set("status", p.status)
		sub.Set("message", p.message)
		if p.metrics != nil {
			sub.Set("metrics", p.metrics)
		} else {
			sub.Set("metrics", newPyObj())
		}
		subs.Set(p.key, sub)
	}
	th := newPyObj()
	th.Set("probe_queue_warn", pyNumInt(envx.Int64Plain(os.Getenv("OBS_PROBE_QUEUE_WARN"), 1000)))
	th.Set("enrich_backlog_warn", pyNumInt(envx.Int64Plain(os.Getenv("OBS_ENRICH_BACKLOG_WARN"), 500)))
	th.Set("api_p99_ms_warn", pyNumOfFloat(envx.Float(os.Getenv("OBS_API_P99_MS_WARN"), 2000.0)))
	th.Set("api_error_ratio_warn", pyNumOfFloat(envx.Float(os.Getenv("OBS_API_ERROR_RATIO_WARN"), 0.05)))
	th.Set("disk_free_warn", pyNumOfFloat(envx.Float(os.Getenv("OBS_DISK_FREE_WARN"), 15.0)))
	body := newPyObj()
	body.Set("enabled", true)
	body.Set("level", worst)
	body.Set("subsystems", subs)
	body.Set("thresholds", th)
	return body
}

// healthRuntimeReport 对齐 main._runtime_report：
// maintenance.resource_report() + 本进程正在扫描的库数。
// biz 无扫描进程内状态，active_scans 恒 0——与 Python 分离部署时
// API 进程的取值一致（扫描只在 worker 进程跑）。
func (s *Server) healthRuntimeReport(ctx context.Context) *PyObj {
	report := newPyObj()
	report.Set("subtitle_cache_files", pyNumInt(subtitleCacheFileCount()))
	free, pct := diskFreeBytes()
	if free < 0 {
		report.Set("disk_free_bytes", nil)
		report.Set("disk_free_percent", nil)
	} else {
		report.Set("disk_free_bytes", pyNumInt(free))
		report.Set("disk_free_percent", pyNumOfFloat(pct))
	}
	report.Set("active_scans", pyNumInt(0))
	return report
}

// subtitleCacheFileCount 对齐 maintenance.resource_report 的字幕
// 缓存计数：数 EMBY_SUBTITLE_DIR（缺省 EMBY_CACHE_DIR/subs，
// 再缺省 /tmp/aetrix_cache/subs）下的文件数，到 5000 封顶；
// 目录不存在/不可读按 0（Python 同口径：OSError 时保持 0）。
func subtitleCacheFileCount() int64 {
	dir := os.Getenv("EMBY_SUBTITLE_DIR")
	if dir == "" {
		base := os.Getenv("EMBY_CACHE_DIR")
		if base == "" {
			base = "/tmp/aetrix_cache"
		}
		dir = filepath.Join(base, "subs")
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var n int64
	for _, e := range ents {
		if e.Type().IsRegular() {
			n++
			if n >= 5000 {
				break
			}
		}
	}
	return n
}

// healthRedisStatus 对齐 main._redis_status：ping 通 → {"ok": true}；
// 客户端未配 → {"ok": false, "reason": "not_configured"}；
// ping 失败 → {"ok": false, "reason": <错误前 100 码点>}。
func (s *Server) healthRedisStatus(ctx context.Context) *PyObj {
	body := newPyObj()
	rc := healthRedisClient()
	if rc == nil {
		body.Set("ok", false)
		body.Set("reason", "not_configured")
		return body
	}
	if _, err := rc.do("PING"); err != nil {
		body.Set("ok", false)
		body.Set("reason", truncRunes(err.Error(), 100))
		return body
	}
	body.Set("ok", true)
	return body
}

// ---------- 可信来源门（_health_detail_allowed） ----------

func (s *Server) healthDetailAllowed(ctx context.Context, r *http.Request) bool {
	ip := webauth.ClientIP(r, os.Getenv("TRUSTED_PROXIES"))
	if isLocalHost(ip) {
		return true
	}
	return s.healthStaffAuthorized(ctx, r)
}

// isLocalHost 对齐 metrics_guard.is_local_host：具名本机名，或
// IP 解析成功且 is_loopback / is_private（Python ipaddress 口径）。
func isLocalHost(host string) bool {
	if host == "" {
		return false
	}
	switch host {
	case "localhost", "testclient", "::1":
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	// Python ipaddress 按地址族判网段：IPv4 地址只比 IPv4 网段
	// （Go 的 16 字节表示会让 ::ffff:0:0/96 误吞全部 IPv4，先分流）。
	nets := pyPrivateNets6
	if ip.To4() != nil {
		nets = pyPrivateNets4
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// pyPrivateNets4/6 是 Python ipaddress 的 is_private 网段表
// （IPv6 的 2001::/23 例外簇未逐项展开——该段地址不作客户端
// 来源出现）。
var pyPrivateNets4 = parseCIDRs([]string{
	"0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/29", "192.0.0.170/31",
	"192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
	"255.255.255.255/32",
})

var pyPrivateNets6 = parseCIDRs([]string{
	"::/128", "::1/128", "::ffff:0:0/96", "100::/64",
	"2001:db8::/32", "fc00::/7", "fe80::/10",
})

func parseCIDRs(cidrs []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}

// healthStaffAuthorized 对齐 main._health_staff_authorized：
// Bearer access 令牌验签 → 用户存在且 is_staff 且 is_active →
// 新鲜度（jti 吊销 + token_version）。任何失败（含校验链自身
// 异常）一律 false（fail-closed 回最小体，对齐 Python 的整段
// try/except），复用 currentUser 同一套原语。
func (s *Server) healthStaffAuthorized(ctx context.Context, r *http.Request) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	token, ok := bearerToken(r)
	if !ok {
		return false
	}
	payload := s.jwtDecode(token, "access")
	if payload == nil {
		return false
	}
	uid, ok := pyIntLoose(payload["sub"])
	if !ok {
		return false
	}
	user, err := s.userByID(ctx, uid)
	if err != nil || user == nil {
		return false
	}
	if !user.IsStaff || !user.IsActive {
		return false
	}
	return s.enforceTokenFreshness(ctx, payload, user) == nil
}

// ---------- 健康聚合（health_report.collect + collect_cached） ----------

type healthAgg struct {
	Level   string
	Status  string
	Issues  []*PyObj
	Metrics *PyObj
}

var healthAggCache struct {
	mu         sync.Mutex
	collectMu  sync.Mutex // 串行化真正的 collect（冷启动单飞 + 后台刷新互斥）
	at         time.Time
	result     *healthAgg
	refreshing bool
}

// healthCollect 是 collectHealth 的可替换接缝（单测注入计数/阻塞实现）。
var healthCollect = func(s *Server, ctx context.Context) *healthAgg {
	return s.collectHealth(ctx)
}

// collectHealthAgg 对齐 main._collect_health：走 collect_cached
// 短 TTL 缓存（HEALTH_REPORT_TTL_SECONDS，默认 60，<=0 关缓存）；
// 聚合本身抛错时有旧快照回旧快照、无旧快照回 warn 兜底体
// （兜底 issue 不带 hint，对齐 Python 兜底构造路径）。
//
// 并发口径（2026-12-28 审查）：TTL 过期瞬间容器探针/管理端/公网
// 健康检查会并发到达，旧实现每个调用方都同步全量 collect（生产刷新
// 0.5–1.7s），DB 扫描被成倍放大、探针还要等满一次刷新。改为：
//   - 有旧快照：过期也先回旧快照，后台单飞刷新
//     （stale-while-revalidate），刷新失败保留旧快照、下次再试；
//   - 无快照（冷启动）：collectMu 单飞合并，并发调用共享同一次结果。
func (s *Server) collectHealthAgg(ctx context.Context) *healthAgg {
	ttl := envx.Float(os.Getenv("HEALTH_REPORT_TTL_SECONDS"), 60)
	if ttl <= 0 {
		return s.collectAndCacheHealth(ctx, ttl)
	}
	healthAggCache.mu.Lock()
	if healthAggCache.result != nil &&
		time.Since(healthAggCache.at) < time.Duration(ttl*float64(time.Second)) {
		r := healthAggCache.result
		healthAggCache.mu.Unlock()
		return r
	}
	if healthAggCache.result != nil {
		// 有旧快照：先回旧的，后台单飞刷新。
		if !healthAggCache.refreshing {
			healthAggCache.refreshing = true
			go s.refreshHealthAgg(ttl)
		}
		r := healthAggCache.result
		healthAggCache.mu.Unlock()
		return r
	}
	healthAggCache.mu.Unlock()

	// 冷启动无快照：单飞合并，leader collect，其余等结果。
	healthAggCache.collectMu.Lock()
	defer healthAggCache.collectMu.Unlock()
	healthAggCache.mu.Lock()
	if healthAggCache.result != nil {
		r := healthAggCache.result
		healthAggCache.mu.Unlock()
		return r
	}
	healthAggCache.mu.Unlock()
	return s.collectAndCacheHealth(ctx, ttl)
}

// refreshHealthAgg 后台刷新过期快照：与请求 ctx 解耦、总时长有界；
// collect 抛错时保留旧快照（collectAndCacheHealth 只在成功时写缓存）。
func (s *Server) refreshHealthAgg(ttl float64) {
	defer func() {
		healthAggCache.mu.Lock()
		healthAggCache.refreshing = false
		healthAggCache.mu.Unlock()
	}()
	healthAggCache.collectMu.Lock()
	defer healthAggCache.collectMu.Unlock()
	// 等锁期间可能已被别的路径刷新成新鲜快照，不重复 collect。
	healthAggCache.mu.Lock()
	fresh := healthAggCache.result != nil &&
		time.Since(healthAggCache.at) < time.Duration(ttl*float64(time.Second))
	healthAggCache.mu.Unlock()
	if fresh {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s.collectAndCacheHealth(ctx, ttl)
}

// collectAndCacheHealth 真正 collect 一次并在成功时写缓存；
// panic 时有旧快照回旧快照、无旧快照回 warn 兜底体，且不写缓存
// （旧快照保留原时间戳，下次调用还会重试刷新）。
func (s *Server) collectAndCacheHealth(ctx context.Context, ttl float64) (agg *healthAgg) {
	defer func() {
		if rec := recover(); rec != nil {
			healthAggCache.mu.Lock()
			old := healthAggCache.result
			healthAggCache.mu.Unlock()
			if old != nil {
				agg = old
				return
			}
			iss := newPyObj()
			iss.Set("level", "warn")
			iss.Set("key", "health")
			iss.Set("message", "健康检查无法完成："+truncRunes(fmt.Sprint(rec), 120))
			agg = &healthAgg{
				Level: "warn", Status: "degraded",
				Issues: []*PyObj{iss}, Metrics: newPyObj(),
			}
		}
	}()
	agg = healthCollect(s, ctx)
	if ttl > 0 {
		healthAggCache.mu.Lock()
		healthAggCache.at = time.Now()
		healthAggCache.result = agg
		healthAggCache.mu.Unlock()
	}
	return agg
}

// probeHealthCounts 一次聚合读四类探测状态计数。原实现逐状态发 4 条
// 独立 count(*)（每条对 41.8 万行 emby_items 各扫一遍，生产实测
// 250–285ms × 4），叠加 probeStatusSnapshot 的再一次 GROUP BY 后，
// /api/health 缓存失效刷新耗时 1.5–2.0s，把 15 秒一次、2 秒超时的
// 容器健康探针逼到 context canceled（启动日日志实证）。改成单条
// FILTER 聚合，配合 idx_item_probe_counts 部分索引走 Index Only Scan。
// 失败时保留原告警文案口径（返回全 0，不拖垮健康检查）。
func (s *Server) probeHealthCounts(ctx context.Context) (done, degraded, noDur, failed int64) {
	if s.pool == nil {
		return 0, 0, 0, 0
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE probe_status = 'done'),
		       count(*) FILTER (WHERE probe_status = 'degraded'),
		       count(*) FILTER (WHERE probe_status = 'probed_no_duration'),
		       count(*) FILTER (WHERE probe_status = 'failed')
		FROM emby_items
		WHERE item_type IN ('movie','episode') AND deleted_at IS NULL AND merged_into_id IS NULL`).
		Scan(&done, &degraded, &noDur, &failed); err != nil {
		s.log.Warn("health probe count read failed", "error", err)
		return 0, 0, 0, 0
	}
	return done, degraded, noDur, failed
}

// probeCountsIndexDDL 是 /api/health 探针计数聚合的部分覆盖索引。
// 谓词与两条读路径的 WHERE 条件逐字一致（本文件的 probeHealthCounts
// 与 admindash.go 的 probeStatusSnapshot GROUP BY），planner 可证明
// 盤含并用 Index Only Scan。存档见 deploy/migrations/
// 20261226_probe_counts_index.sql，两处须同步。
const probeCountsIndexDDL = `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_probe_counts
  ON emby_items (item_type, probe_status)
  WHERE deleted_at IS NULL AND merged_into_id IS NULL`

// ensureProbeCountsIndex 幂等建探针计数部分索引（biz 启动时建一次；
// 索引已存在时由 dbx.EnsureIndex 预检跳过；失败只记日志不挡启动）。
func (s *Server) ensureProbeCountsIndex(ctx context.Context) error {
	_, err := dbx.EnsureIndex(ctx, s.pool, "idx_item_probe_counts", probeCountsIndexDDL)
	return err
}

func healthIssue(level, key, message string) *PyObj {
	o := newPyObj()
	o.Set("level", level)
	o.Set("key", key)
	o.Set("message", message)
	return o
}

func pyNumInt(n int64) PyNum { return PyNum{Raw: itoa64(n)} }

// pyPercent0 对齐 Python f"{ratio:.0%}"。
func pyPercent0(ratio float64) string {
	return strconv.FormatFloat(ratio*100, 'f', 0, 64) + "%"
}

// collectHealth 对齐 health_report.collect：{level, status,
// issues[], metrics{}}。每段独立吞异常（seg 内的 panic 只丢本段，
// 已写入的 metrics 与 Python 一样保留）。
func (s *Server) collectHealth(ctx context.Context) *healthAgg {
	issues := []*PyObj{}
	metrics := newPyObj()
	level := "ok"
	bump := func(l string) {
		order := map[string]int{"ok": 0, "warn": 1, "down": 2}
		if order[l] > order[level] {
			level = l
		}
	}
	seg := func(f func()) {
		defer func() { _ = recover() }()
		f()
	}

	// ---- 数据库 ----
	seg(func() {
		if err := s.dbPing1(ctx); err != nil {
			metrics.Set("database", "error")
			bump("down")
			issues = append(issues, healthIssue("down", "database",
				"数据库不可用："+truncRunes(err.Error(), 120)))
		} else {
			metrics.Set("database", "ok")
		}
	})

	// ---- Redis ----
	seg(func() {
		rc := healthRedisClient()
		if rc == nil {
			metrics.Set("redis", "not_configured")
			return
		}
		if _, err := rc.do("PING"); err != nil {
			metrics.Set("redis", "error")
			bump("warn")
			issues = append(issues, healthIssue("warn", "redis",
				"Redis 不可用："+truncRunes(err.Error(), 120)))
			return
		}
		metrics.Set("redis", "ok")
	})

	// ---- 磁盘余量 ----
	seg(func() {
		free, pct := diskFreeBytes()
		if free < 0 {
			return // resource_report 异常口径：整段跳过
		}
		metrics.Set("disk_free_percent", pyNumOfFloat(pct))
		if pct < 15.0 {
			bump("warn")
			issues = append(issues, healthIssue("warn", "disk",
				fmt.Sprintf("磁盘余量偏低（%.0f%% 剩余）", pct)))
		}
	})

	// ---- 后台 worker 存活 ---- 进程内状态，biz 无对应物，整段不产出
	// （见文件头注）。

	// ---- 媒体探测失败率 ----
	seg(func() {
		done, degraded, noDur, failed := s.probeHealthCounts(ctx)
		total := done + degraded + noDur + failed
		var ratio float64
		if total > 0 {
			ratio = float64(failed) / float64(total)
		}
		metrics.Set("probe_degraded", pyNumInt(degraded))
		metrics.Set("probe_no_duration", pyNumInt(noDur))
		metrics.Set("probe_failed", pyNumInt(failed))
		metrics.Set("probe_ratio", pyNumOfFloat(pyRoundN(ratio, 4)))
		if total >= 20 && ratio >= 0.30 {
			bump("warn")
			issues = append(issues, healthIssue("warn", "probe",
				fmt.Sprintf("媒体探测失败率 %s（%d/%d），通常是存储源读不到或云盘异常",
					pyPercent0(ratio), failed, total)))
		}
	})

	// ---- 探测 worker 是否真的在干活 ----
	seg(func() {
		snap := s.probeStatusSnapshot(ctx, false)
		var rt *PyObj
		if v, ok := snap.Vals["runtime"].(*PyObj); ok {
			rt = v
		}
		rtGet := func(k string) any {
			if rt == nil {
				return nil
			}
			return rt.Vals[k]
		}
		pw := newPyObj()
		pw.Set("pending_ready", snap.Vals["pending_ready"])
		pw.Set("retrying", snap.Vals["retrying"])
		pw.Set("stale_probing", snap.Vals["stale_probing"])
		pw.Set("paused", snap.Vals["paused"])
		pw.Set("eta_hours", snap.Vals["eta_hours"])
		pw.Set("rate_per_min", rtGet("rate_per_min"))
		pw.Set("running", rtGet("running"))
		pw.Set("breakers", rtGet("breakers"))
		pw.Set("last_error", rtGet("last_error"))
		metrics.Set("probe_worker", pw)

		enabled, _ := snap.Vals["enabled"].(bool)
		paused, _ := snap.Vals["paused"].(bool)
		pendingReady := pyIntOf(snap.Vals["pending_ready"])
		stale := pyIntOf(snap.Vals["stale_probing"])
		running, _ := rtGet("running").(bool)
		if enabled && !paused && pendingReady > 0 && !running {
			bump("warn")
			issues = append(issues, healthIssue("warn", "probe_worker",
				fmt.Sprintf("%d 条待探测，但探测 worker 没有在运行", pendingReady)))
		}
		if stale > 0 {
			bump("warn")
			issues = append(issues, healthIssue("warn", "probe_stale",
				fmt.Sprintf("%d 条探测抢单已过期（worker 卡死或崩溃），会自动回收；也可在后台手动重置", stale)))
		}
		if br, ok := rtGet("breakers").(*PyObj); ok && br != nil {
			names := []string{}
			for _, k := range br.Keys {
				if bo, ok2 := br.Vals[k].(*PyObj); ok2 && bo != nil &&
					pyFloatOf(bo.Vals["open_for_sec"]) != 0 {
					names = append(names, k)
				}
			}
			if len(names) > 0 {
				bump("warn")
				issues = append(issues, healthIssue("warn", "probe_breaker",
					"探测熔断中的挂载："+strings.Join(names, "、")+"（连续超时，挂载可能挂死）"))
			}
		}
	})

	// ---- 补全/刮削失败率与堆积 ----
	seg(func() {
		// _enrich_count 段内吞错回 0：查询失败/无池一律零计数继续，
		// 不整段丢弃（metrics 照常产出）。
		counts := map[string]int64{}
		if s.pool != nil {
			if c, err := s.enrichStatusCounts(ctx); err == nil {
				counts = c
			}
		}
		edone := counts["done"]
		efailed := counts["failed"]
		epending := counts["pending"]
		eenriching := counts["enriching"]
		etotal := edone + efailed
		var eratio float64
		if etotal > 0 {
			eratio = float64(efailed) / float64(etotal)
		}
		metrics.Set("enrich_done", pyNumInt(edone))
		metrics.Set("enrich_failed", pyNumInt(efailed))
		metrics.Set("enrich_pending", pyNumInt(epending))
		metrics.Set("enriching", pyNumInt(eenriching))
		metrics.Set("enrich_fail_ratio", pyNumOfFloat(pyRoundN(eratio, 4)))
		if etotal >= 20 && eratio >= 0.30 {
			bump("warn")
			issues = append(issues, healthIssue("warn", "enrich",
				fmt.Sprintf("元数据补全失败率 %s（%d/%d），检查 TMDB Key 与网络",
					pyPercent0(eratio), efailed, etotal)))
		}
		backlog := epending + eenriching
		metrics.Set("enrich_backlog", pyNumInt(backlog))

		// 进展/停滞判定（Python 内层 try 段）：本进程吞吐恒零态，
		// 证据只取近窗口完成数与 worker Redis 快照。
		seg(func() {
			windowMin := envx.Int64Plain(os.Getenv("HEALTH_ENRICH_PROGRESS_MIN"), 10)
			floor := envx.Int64Plain(os.Getenv("HEALTH_ENRICH_BACKLOG_FLOOR"), 500)
			metrics.Set("enrich_done_per_min", pyNumOfFloat(0))
			metrics.Set("enrich_idle_sec", nil)
			var recentDone int64
			if s.pool != nil {
				recentDone = s.enrichRecentDone(ctx, int(windowMin))
			}
			metrics.Set("enrich_recent_done", pyNumInt(recentDone))
			metrics.Set("enrich_progress_window_min", pyNumInt(windowMin))
			snap := s.enrichWorkerSnapshot(ctx)
			stages := newPyObj()
			var snapTp *PyObj
			snapState := "unknown"
			if snap != nil {
				if st, ok := snap.Vals["stages"].(*PyObj); ok && st != nil {
					stages = st
				}
				if tp, ok := snap.Vals["throughput"].(*PyObj); ok {
					snapTp = tp
				}
				snapState = enrichSnapshotProgress(snap, int(windowMin))
			}
			metrics.Set("enrich_stages", stages)
			var snapRate float64
			if snapTp != nil {
				snapRate = pyFloatOf(snapTp.Vals["done_per_min"])
				metrics.Set("enrich_worker_done_per_min", snapTp.Vals["done_per_min"])
				metrics.Set("enrich_worker_last_done_at", snapTp.Vals["last_done_at"])
			} else {
				metrics.Set("enrich_worker_done_per_min", nil)
				metrics.Set("enrich_worker_last_done_at", nil)
			}
			metrics.Set("enrich_worker_progress", snapState)
			progressing := recentDone > 0 || snapState == "progressing"
			stalled := snapState == "stalled"
			if backlog >= floor {
				switch {
				case progressing:
					bits := []string{}
					if recentDone > 0 {
						bits = append(bits, fmt.Sprintf("近 %d 分钟完成 %d 条", windowMin, recentDone))
					}
					if snapState == "progressing" {
						if snapRate > 0 {
							bits = append(bits, fmt.Sprintf("worker %.1f 条/分", snapRate))
						} else {
							bits = append(bits, fmt.Sprintf("worker 近 %d 分钟有完成", windowMin))
						}
					}
					bump("warn")
					issues = append(issues, healthIssue("warn", "enrich_backlog",
						fmt.Sprintf("补全队列堆积 %d 条，%s，仍在消化",
							backlog, strings.Join(bits, "，"))))
				case stalled:
					bump("down")
					issues = append(issues, healthIssue("down", "enrich_backlog",
						fmt.Sprintf("补全队列堆积 %d 条，近 %d 分钟没有完成条目，已经处理不过来",
							backlog, windowMin)))
				default:
					bump("warn")
					issues = append(issues, healthIssue("warn", "enrich_backlog",
						fmt.Sprintf("补全队列堆积 %d 条，暂未观察到完成条目（进展证据不可得），先观察再排查",
							backlog)))
				}
			}
			if !progressing && enrichEnabledEnv() && backlog >= floor {
				if stalled {
					bump("down")
					issues = append(issues, healthIssue("down", "enrich_stalled",
						fmt.Sprintf("补全队列堆积 %d 条，有动作但近 %d 分钟没有任何成功 —— 是卡住了，不是跑得慢",
							backlog, windowMin)))
				} else {
					bump("warn")
					issues = append(issues, healthIssue("warn", "enrich_no_progress",
						fmt.Sprintf("补全队列堆积 %d 条，尚未观察到完成条目 —— worker 可能刚启动或没在跑，先观察再排查",
							backlog)))
				}
			}
		})
	})

	// ---- enrich done→pending 批量翻转监控 ----
	seg(func() {
		if s.pool == nil {
			return
		}
		var sum *int64
		err := s.pool.QueryRow(ctx,
			`SELECT sum(flip_count) FROM enrich_flip_events
			 WHERE created_at >= $1 AND trigger NOT IN ('retry_unmatched')`,
			nowNaive().Add(-time.Hour)).Scan(&sum)
		if err != nil {
			return
		}
		var n int64
		if sum != nil {
			n = *sum
		}
		metrics.Set("enrich_flip_last_hour", pyNumInt(n))
		if n > 0 {
			bump("warn")
			issues = append(issues, healthIssue("warn", "enrich_flip",
				fmt.Sprintf("近 1 小时 enrich done→pending 翻转 %d 条 —— 检查翻转告警日志与 EnrichFlipEvent 记录，确认触发源", n)))
		}
	})

	// ---- 扫描（库级别的真实故障） ----
	seg(func() {
		summary := s.libraryScanSummary(ctx)
		metrics.Set("scans", summary)
		if failed := pyIntOf(summary.Vals["failed"]); failed > 0 {
			names := []string{}
			if lf, ok := summary.Vals["last_failed"].([]any); ok {
				for _, ent := range lf {
					if eo, ok2 := ent.(*PyObj); ok2 {
						if nm, ok3 := eo.Vals["name"].(string); ok3 {
							names = append(names, nm)
						}
					}
					if len(names) >= 3 {
						break
					}
				}
			}
			bump("warn")
			issues = append(issues, healthIssue("warn", "scan",
				fmt.Sprintf("%d 个媒体库最近一次扫描失败：%s",
					failed, strings.Join(names, "、"))))
		}
	})

	// ---- 媒体库列表投影新鲜度 ----
	seg(func() {
		ph := s.projectionHealth(ctx)
		m := newPyObj()
		m.Set("targets", pyNumInt(ph.targets))
		m.Set("rows", pyNumInt(ph.rows))
		if ph.newest != nil {
			m.Set("newest_computed_at", pyISO(*ph.newest))
		} else {
			m.Set("newest_computed_at", nil)
		}
		if ph.ageSec != nil {
			m.Set("age_sec", pyNumOfFloat(pyRoundN(*ph.ageSec, 1)))
		} else {
			m.Set("age_sec", nil)
		}
		m.Set("stale", ph.stale)
		metrics.Set("list_projection", m)
		if ph.stale {
			bump("warn")
			var msg string
			if ph.reason == "no_rows" {
				msg = fmt.Sprintf("媒体库列表投影无任何投影行（目标库 %d 个），重建工人可能从未成功；客户端库列表在走现算慢路，检查 worker 的列表投影重建日志",
					ph.targets)
			} else {
				var age int64
				if ph.ageSec != nil {
					age = int64(*ph.ageSec)
				}
				msg = fmt.Sprintf("媒体库列表投影已冻结：最近一次成功重建在 %s（%d 秒前），重建工人在连续失败；客户端库列表已回落现算（数字仍准、只是变慢），检查 worker 的列表投影重建日志",
					pyDateTimeStr(ph.newest), age)
			}
			issues = append(issues, healthIssue("warn", "list_projection", msg))
		}
	})

	// ---- 错误码大白话：每条 issue 挂 hint（无命中为 null） ----
	for _, iss := range issues {
		msg, _ := iss.Vals["message"].(string)
		iss.Set("hint", errlex.Translate(msg))
	}

	status := map[string]string{
		"ok": "healthy", "warn": "degraded", "down": "unhealthy",
	}[level]
	return &healthAgg{Level: level, Status: status, Issues: issues, Metrics: metrics}
}

// libraryScanSummary 对齐 health_report.library_scan_summary。
func (s *Server) libraryScanSummary(ctx context.Context) *PyObj {
	out := newPyObj()
	var total, scanning, failed, interrupted, never int64
	lastFailed := []any{}
	if s.pool != nil {
		rows, err := s.pool.Query(ctx,
			`SELECT id, COALESCE(name,''), COALESCE(scan_status,''),
				COALESCE(is_scanning,false), scan_error, last_scan_at
			 FROM emby_libraries`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id int64
				var name, status string
				var isScanning bool
				var scanErr *string
				var lastScan *time.Time
				if err := rows.Scan(&id, &name, &status, &isScanning, &scanErr, &lastScan); err != nil {
					continue
				}
				total++
				st := strings.TrimSpace(status)
				switch {
				case isScanning || st == "running":
					scanning++
				case st == "failed":
					failed++
					if len(lastFailed) < 5 {
						e := ""
						if scanErr != nil {
							e = *scanErr
						}
						e = truncRunes(e, 200)
						ent := newPyObj()
						ent.Set("id", pyNumInt(id))
						ent.Set("name", name)
						ent.Set("error", e)
						ent.Set("hint", errlex.Translate(e))
						at := ""
						if lastScan != nil {
							at = pyDateTimeStr(lastScan)
						}
						ent.Set("at", at)
						lastFailed = append(lastFailed, ent)
					}
				case st == "interrupted":
					interrupted++
				case lastScan == nil:
					never++
				}
			}
		}
	}
	out.Set("libraries_total", pyNumInt(total))
	out.Set("scanning", pyNumInt(scanning))
	out.Set("failed", pyNumInt(failed))
	out.Set("interrupted", pyNumInt(interrupted))
	out.Set("never_scanned", pyNumInt(never))
	out.Set("last_failed", lastFailed)
	return out
}

// pyDateTimeStr 对齐 Python str(datetime)：空格分隔、微秒非零才带。
func pyDateTimeStr(t *time.Time) string {
	if t == nil {
		return ""
	}
	return strings.Replace(pyISO(*t), "T", " ", 1)
}

// ---------- 列表投影新鲜度（list_projection.projection_health） ----------

type projHealth struct {
	targets int64
	rows    int64
	newest  *time.Time
	ageSec  *float64
	stale   bool
	reason  string
}

func (s *Server) projectionHealth(ctx context.Context) projHealth {
	res := projHealth{}
	if envx.Int64Plain(os.Getenv("LIST_PROJECTION_ENABLED"), 1) != 1 {
		return res
	}
	if s.pool == nil {
		return res
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_libraries
		 WHERE is_enabled IS TRUE AND COALESCE(is_virtual,false) IS FALSE`,
	).Scan(&res.targets); err != nil {
		s.log.Warn("projection targets read failed", "error", err)
	}
	if res.targets == 0 {
		return res
	}
	var newest *time.Time
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*), max(computed_at) FROM emby_library_list_projection
		 WHERE library_id IN (
			SELECT id FROM emby_libraries
			WHERE is_enabled IS TRUE AND COALESCE(is_virtual,false) IS FALSE)`,
	).Scan(&res.rows, &newest); err != nil {
		s.log.Warn("projection rows read failed", "error", err)
	}
	if newest == nil {
		res.stale = true
		res.reason = "no_rows"
		return res
	}
	res.newest = newest
	age := time.Since(*newest).Seconds()
	res.ageSec = &age
	if age > float64(envx.Int64Plain(os.Getenv("LIST_PROJECTION_MAX_STALE_SEC"), 900)) {
		res.stale = true
		res.reason = "expired"
	}
	return res
}
