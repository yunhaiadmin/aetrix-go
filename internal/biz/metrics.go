package biz

// GET /api/admin/metrics（工程攻坚批 12b）：Prometheus 文本格式
// 指标出口，管理员鉴权（与其它 /api/admin/* 同口径），不对公网
// 裸奔。内容：biz 进程请求直方图（httpx timing，写而不读的
// 存量直方图自此有出口）、DB 连接池、慢查询计数、各队列深度
// （enrich/probe/scan，FYMS 借鉴② Metrics Snapshot）、readapi
// dedup 缓存命中面、Go 运行时、告警引擎状态。指标不带用户
// 隐私与令牌；路径已归一（{id}）。
//
// 口径说明：请求直方图是 biz 进程口径，proto/readapi/relay
// 各进程的 timing 不在此汇总（各自进程内），需要全站口径时
// 再给各角色加同形端点。

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/dbtrace"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

var metricsStartedAt = time.Now()

// SetDBTracer 注入慢查询 tracer（cmd/biz 装配时与连接池同源）。
func (s *Server) SetDBTracer(tr *dbtrace.Tracer) { s.dbTracer = tr }

func (s *Server) hAdminMetrics(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(s.renderMetrics(r.Context())))
}

func promLabel(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return r.Replace(v)
}

func (s *Server) renderMetrics(ctx context.Context) string {
	var b strings.Builder
	gauge := func(name, help string, value float64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %s\n",
			name, help, name, name, strconv.FormatFloat(value, 'g', -1, 64))
	}
	counter := func(name, help string, value int64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n",
			name, help, name, name, value)
	}

	gauge("aetrix_process_uptime_seconds", "biz 进程运行时长（秒）",
		time.Since(metricsStartedAt).Seconds())

	// 请求直方图（httpx timing 累计）。
	snap := httpx.TimingSnapshotNow()
	keys := make([]string, 0, len(snap.Routes))
	for k := range snap.Routes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString("# HELP aetrix_http_requests_total biz 请求累计（方法/归一路径/状态）\n")
	b.WriteString("# TYPE aetrix_http_requests_total counter\n")
	for _, k := range keys {
		method, path, status := splitTimingKey(k)
		fmt.Fprintf(&b, "aetrix_http_requests_total{method=%q,path=%q,status=%q} %d\n",
			promLabel(method), promLabel(path), promLabel(status), snap.Routes[k].Count)
	}
	b.WriteString("# HELP aetrix_http_request_duration_ms_sum biz 请求耗时累计毫秒\n")
	b.WriteString("# TYPE aetrix_http_request_duration_ms_sum counter\n")
	for _, k := range keys {
		method, path, status := splitTimingKey(k)
		fmt.Fprintf(&b, "aetrix_http_request_duration_ms_sum{method=%q,path=%q,status=%q} %s\n",
			promLabel(method), promLabel(path), promLabel(status),
			strconv.FormatFloat(snap.Routes[k].TotalMs, 'g', -1, 64))
	}
	b.WriteString("# HELP aetrix_http_request_duration_ms_max biz 请求耗时最大值毫秒\n")
	b.WriteString("# TYPE aetrix_http_request_duration_ms_max gauge\n")
	for _, k := range keys {
		method, path, status := splitTimingKey(k)
		fmt.Fprintf(&b, "aetrix_http_request_duration_ms_max{method=%q,path=%q,status=%q} %s\n",
			promLabel(method), promLabel(path), promLabel(status),
			strconv.FormatFloat(snap.Routes[k].MaxMs, 'g', -1, 64))
	}

	// DB 连接池。
	if s.pool != nil {
		st := s.pool.Stat()
		gauge("aetrix_db_pool_acquired_conns", "已借出连接数", float64(st.AcquiredConns()))
		gauge("aetrix_db_pool_idle_conns", "空闲连接数", float64(st.IdleConns()))
		gauge("aetrix_db_pool_total_conns", "连接总数", float64(st.TotalConns()))
		gauge("aetrix_db_pool_max_conns", "连接上限", float64(st.MaxConns()))
		counter("aetrix_db_pool_acquire_total", "累计借连接次数", st.AcquireCount())
		counter("aetrix_db_pool_empty_acquire_total", "累计等连接次数（池满信号）", st.EmptyAcquireCount())
		gauge("aetrix_db_pool_acquire_duration_seconds_total", "累计等连接秒数",
			st.AcquireDuration().Seconds())
	}

	// 慢查询计数。
	if s.dbTracer != nil {
		st := s.dbTracer.Stats()
		counter("aetrix_db_queries_total", "累计查询数（biz 池）", st.Queries)
		counter("aetrix_db_slow_queries_total", "累计慢查询数（biz 池）", st.Slow)
		counter("aetrix_db_query_errors_total", "累计查询错误数（biz 池）", st.Errors)
	}

	// readapi DatePlayed 头部快路径统计（readapi 进程计数经 Redis 汇总，
	// 键 items:list:stats:played_head_{hits,misses}，与 items_cache 探针同源；
	// Redis 不可用时不输出该组指标）。
	if rc := svcRedis(); rc != nil {
		hits := redisItemsStatInt(rc, "played_head_hits")
		misses := redisItemsStatInt(rc, "played_head_misses")
		counter("aetrix_readapi_items_dateplayed_head_hits_total", "readapi DatePlayed 快路径接管次数（命中）", hits)
		counter("aetrix_readapi_items_dateplayed_head_misses_total", "readapi DatePlayed 快路径门控内回落原分支次数", misses)
		ratio := 0.0
		if total := hits + misses; total > 0 {
			ratio = float64(hits) / float64(total)
		}
		gauge("aetrix_readapi_items_dateplayed_head_hit_ratio", "readapi DatePlayed 快路径命中率 hits/(hits+misses)（无请求为 0）", ratio)
	}

	// readapi dedup 结果缓存命中面（Redis items:list:stats:{hit,
	// miss,coalesced,recompute}，与 admindash items_cache 探针同源；
	// Redis 不可用时不输出该组指标）。
	if rc := svcRedis(); rc != nil {
		b.WriteString(dedupCacheMetrics(
			redisItemsStatInt(rc, "hit"),
			redisItemsStatInt(rc, "miss"),
			redisItemsStatInt(rc, "coalesced"),
			redisItemsStatInt(rc, "recompute")))
	}

	// 各队列深度（FYMS 借鉴② snapshot 面）：enrich/probe 走既有
	// 状态分布计数（短 TTL SWR 缓存 + 部分索引，不为指标扫大表），
	// scan 数 emby_libraries 在扫库数（小表）。任一查询失败只省略
	// 该组，不伪造 0；整体 5 秒有界，指标端点不许被冷缓存拖住。
	if s.pool != nil {
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		enrich, enrichErr := s.enrichStatusCounts(qctx)
		probe, probeErr := s.probeStatusCounts(qctx, probeItemTypes())
		var scanRunning int64
		scanErr := s.pool.QueryRow(qctx,
			`SELECT count(*) FROM emby_libraries
			 WHERE COALESCE(is_scanning, false) OR scan_status = 'running'`).Scan(&scanRunning)
		cancel()
		if enrichErr != nil {
			enrich = nil
		}
		if probeErr != nil {
			probe = nil
		}
		if enrich != nil || probe != nil || scanErr == nil {
			b.WriteString(queueDepthMetrics(enrich, probe, scanRunning, scanErr == nil))
		}
	}

	// 告警引擎状态。
	counter("aetrix_alert_eval_rounds_total", "告警求值轮次", s.alertState.rounds.Load())
	counter("aetrix_alert_fired_total", "告警触发次数（本进程）", s.alertState.fired.Load())
	gauge("aetrix_alert_last_eval_unix", "上次告警求值时刻（unix 秒，0=未跑）",
		float64(s.alertState.lastEvalUnix.Load()))

	// Go 运行时。
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	gauge("aetrix_go_goroutines", "goroutine 数", float64(runtime.NumGoroutine()))
	gauge("aetrix_go_heap_alloc_bytes", "堆已用字节", float64(ms.HeapAlloc))
	gauge("aetrix_go_heap_sys_bytes", "堆系统字节", float64(ms.HeapSys))
	counter("aetrix_go_gc_total", "GC 次数", int64(ms.NumGC))

	return b.String()
}

// redisItemsStatInt 读 readapi 写到 Redis 的 items:list:stats:* 整数计数
// （同 admindash 的 items_cache 探针口径）；缺失/非整数/读失败回 0。
func redisItemsStatInt(rc *redisClient, field string) int64 {
	v, err := rc.do("GET", "items:list:stats:"+field)
	if err != nil {
		return 0
	}
	s, ok := v.(string)
	if !ok {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

// splitTimingKey 拆 "METHOD path status"（path 内无空格，归一后）。
func splitTimingKey(k string) (string, string, string) {
	first := strings.IndexByte(k, ' ')
	last := strings.LastIndexByte(k, ' ')
	if first < 0 || last <= first {
		return k, "", ""
	}
	return k[:first], k[first+1 : last], k[last+1:]
}

// queueDepthMetrics 渲染队列深度 gauge 组。enrich/probe 为状态
// 分布（nil=该组无数据，记 0 只在调用方确认查询成功时传入
// 非 nil 分布；scan 无数据时 haveScan=false 省略 scan 行）。
func queueDepthMetrics(enrich, probe map[string]int64, scanRunning int64, haveScan bool) string {
	var b strings.Builder
	b.WriteString("# HELP aetrix_queue_depth 各队列深度（enrich/probe 待处理与在跑、scan 在扫库数）\n")
	b.WriteString("# TYPE aetrix_queue_depth gauge\n")
	if enrich != nil {
		fmt.Fprintf(&b, "aetrix_queue_depth{queue=%q} %d\n", "enrich_pending", enrich["pending"])
		fmt.Fprintf(&b, "aetrix_queue_depth{queue=%q} %d\n", "enrich_running", enrich["enriching"])
	}
	if probe != nil {
		fmt.Fprintf(&b, "aetrix_queue_depth{queue=%q} %d\n", "probe_pending", probe["pending"])
		fmt.Fprintf(&b, "aetrix_queue_depth{queue=%q} %d\n", "probe_running", probe["probing"])
	}
	if haveScan {
		fmt.Fprintf(&b, "aetrix_queue_depth{queue=%q} %d\n", "scan_running", scanRunning)
	}
	return b.String()
}

// dedupCacheMetrics 渲染 readapi dedup 缓存命中面；hit_ratio
// 口径与 admindash items_cache 探针一致：
// (hit+coalesced)/(hit+coalesced+miss)，无样本为 0。
func dedupCacheMetrics(hit, miss, coalesced, recompute int64) string {
	var b strings.Builder
	counter := func(name, help string, value int64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, value)
	}
	counter("aetrix_readapi_dedup_cache_hits_total", "readapi dedup 缓存命中次数", hit)
	counter("aetrix_readapi_dedup_cache_misses_total", "readapi dedup 缓存未命中次数", miss)
	counter("aetrix_readapi_dedup_cache_coalesced_total", "readapi dedup 缓存并发合并次数", coalesced)
	counter("aetrix_readapi_dedup_cache_recomputes_total", "readapi dedup 缓存重算次数", recompute)
	ratio := 0.0
	if total := hit + coalesced + miss; total > 0 {
		ratio = float64(hit+coalesced) / float64(total)
	}
	fmt.Fprintf(&b, "# HELP aetrix_readapi_dedup_cache_hit_ratio readapi dedup 缓存命中率 (hit+coalesced)/(hit+coalesced+miss)（无样本为 0）\n")
	fmt.Fprintf(&b, "# TYPE aetrix_readapi_dedup_cache_hit_ratio gauge\n")
	fmt.Fprintf(&b, "aetrix_readapi_dedup_cache_hit_ratio %s\n",
		strconv.FormatFloat(ratio, 'g', -1, 64))
	return b.String()
}
