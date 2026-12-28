package biz

// GET /api/admin/metrics（工程攻坚批 12b）：Prometheus 文本格式
// 指标出口，管理员鉴权（与其它 /api/admin/* 同口径），不对公网
// 裸奔。内容：biz 进程请求直方图（httpx timing，写而不读的
// 存量直方图自此有出口）、DB 连接池、慢查询计数、Go 运行时、
// 告警引擎状态。指标不带用户隐私与令牌；路径已归一（{id}）。
//
// 口径说明：请求直方图是 biz 进程口径，proto/readapi/relay
// 各进程的 timing 不在此汇总（各自进程内），需要全站口径时
// 再给各角色加同形端点。

import (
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
	_, _ = w.Write([]byte(s.renderMetrics()))
}

func promLabel(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return r.Replace(v)
}

func (s *Server) renderMetrics() string {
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
