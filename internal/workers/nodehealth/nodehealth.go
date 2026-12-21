// Package nodehealth 是 cedar-stack backend/emby_server/
// node_health.py 健康守护的 Go 移植（第 7 步后审计补迁）：每 30 秒
// GET 各流媒体节点 /api/health（超时 5 秒、并发上限 10），不健康
// 自动摘除、恢复自动加回。Python 的状态是 EA 进程内字典；Go 侧
// 探活在 worker 进程、消费在 biz/proto 进程——状态经 Redis 发布
// 跨进程对齐：整表 JSON SETEX 到 workers.StreamNodeHealthKey
// （TTL 90 秒，工人停跑后键过期、读方回落默认健康＝fail-open）。
package nodehealth

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// 口径常量（对齐 node_health.py）。
const (
	healthCheckInterval = 30 * time.Second // HEALTH_CHECK_INTERVAL
	healthTimeout       = 5 * time.Second  // HEALTH_TIMEOUT
	healthPublishTTL    = 90                 // 发布键 TTL 秒（3 个探活周期）
	maxProbeConcurrency = 10                 // ThreadPoolExecutor 上限
	defaultNodeURL      = "http://127.0.0.1:8000" // get_nodes 缺省本机节点
)

// NodeState 是一个节点的探活状态（对齐 _node_health 的值形状）。
type NodeState struct {
	Healthy   bool  `json:"healthy"`
	LastCheck int64 `json:"last_check"`
	FailCount int64 `json:"fail_count"`
}

// Runner 是节点探活工人。
type Runner struct {
	pool   *pgxpool.Pool
	redis  *workers.RedisMini
	log    *slog.Logger
	client *http.Client

	mu    sync.Mutex
	state map[string]*NodeState

	// loadNodes / probe / now 是测试注入口（同包测试替换）。
	loadNodes func(ctx context.Context) []string
	probe     func(ctx context.Context, url string) bool
	now       func() time.Time
}

// New 建工人。redis 为 nil 时探活照跑但不发布（读方回落默认健康）。
func New(pool *pgxpool.Pool, redis *workers.RedisMini, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	r := &Runner{
		pool:   pool,
		redis:  redis,
		log:    log.With("runner", "node_health"),
		client: &http.Client{Timeout: healthTimeout},
		state:  map[string]*NodeState{},
		now:    time.Now,
	}
	r.loadNodes = r.loadNodesFromDB
	r.probe = r.probeHTTP
	return r
}

func (r *Runner) Name() string { return "node_health" }

// loadNodesFromDB 对齐 node_health.get_nodes：读 system_configs 的
// stream_nodes JSON 列表取 url；无配置/坏 JSON/空列表回默认本机。
func (r *Runner) loadNodesFromDB(ctx context.Context) []string {
	if r.pool == nil {
		return []string{defaultNodeURL}
	}
	var raw *string
	err := r.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = 'stream_nodes'`).Scan(&raw)
	if err != nil || raw == nil || strings.TrimSpace(*raw) == "" {
		return []string{defaultNodeURL}
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(*raw), &list); err != nil || len(list) == 0 {
		r.log.Warn("stream_nodes 配置解析失败，使用默认节点")
		return []string{defaultNodeURL}
	}
	urls := []string{}
	for _, n := range list {
		if u, ok := n["url"].(string); ok && strings.TrimSpace(u) != "" {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return []string{defaultNodeURL}
	}
	return urls
}

// probeHTTP 对齐 _check_one：GET <url>/api/health，200 才算健康。
func (r *Runner) probeHTTP(ctx context.Context, rawURL string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(rawURL, "/")+"/api/health", nil)
	if err != nil {
		return false
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// ProbeOnce 跑一轮探活并发布（对齐 _health_loop 的单轮）。
func (r *Runner) ProbeOnce(ctx context.Context) {
	urls := r.loadNodes(ctx)
	results := make(map[string]bool, len(urls))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxProbeConcurrency)
	for _, u := range urls {
		wg.Add(1)
		u := u
		safego.Go(r.log, "nodehealth-probe", func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ok := r.probe(ctx, u)
			mu.Lock()
			results[u] = ok
			mu.Unlock()
		})
	}
	wg.Wait()

	nowUnix := r.now().Unix()
	r.mu.Lock()
	for url, healthy := range results {
		prev := r.state[url]
		was := true
		var failCount int64
		if prev != nil {
			was = prev.Healthy
			failCount = prev.FailCount
		}
		if healthy {
			failCount = 0
		} else {
			failCount++
		}
		r.state[url] = &NodeState{Healthy: healthy, LastCheck: nowUnix, FailCount: failCount}
		if was && !healthy {
			r.log.Warn("节点不健康，已摘除", "url", url)
		} else if !was && healthy {
			r.log.Info("节点恢复，已加回", "url", url)
		}
	}
	snapshot := make(map[string]*NodeState, len(r.state))
	for k, v := range r.state {
		cp := *v
		snapshot[k] = &cp
	}
	r.mu.Unlock()

	if r.redis == nil {
		return
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	if err := r.redis.SetEX(ctx, workers.StreamNodeHealthKey, string(raw), healthPublishTTL); err != nil {
		r.log.Warn("节点健康状态发布失败", "error", err)
	}
}

// Run 是守护循环：立即探一轮，之后每 30 秒一轮（对齐
// _health_loop 的 sleep(HEALTH_CHECK_INTERVAL) 节奏）。
func (r *Runner) Run(ctx context.Context) error {
	for {
		r.ProbeOnce(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(healthCheckInterval):
		}
	}
}

// RunOnce 跑一轮就退出（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	r.ProbeOnce(ctx)
	return nil
}
