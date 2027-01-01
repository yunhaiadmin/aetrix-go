package tmdb

// 回源单飞并发计数回归：同键并发只发一次 HTTP，等待者共享同一
// 结果/同一错误；包级 fetchSF 跨 Client 实例合并（旧
// diskCache.singleFlight 按实例隔离、leader 失败后等待者群发）。

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// concurrentCalls 并发跑 n 次 fn（起跑线对齐），收集错误。
func concurrentCalls(n int, fn func(i int) error) []error {
	start := make(chan struct{})
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = fn(i)
		}(i)
	}
	close(start)
	wg.Wait()
	return errs
}

func TestDetailsSingleFlightAcrossClients(t *testing.T) {
	var calls atomic.Int32
	c1, srv := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":777001,"title":"T","credits":{"cast":[]}}`)
	})
	// 第二个 Client 实例：独立 L1 与磁盘缓存目录，只共享包级单飞组。
	cfg2 := testCfg(t, map[string]string{
		"TMDB_API_BASE":       srv.URL,
		"TMDB_API_KEYS":       "key1,key2",
		"EMBY_TMDB_CACHE_DIR": t.TempDir(),
		"EMBY_CACHE_DIR":      t.TempDir(),
	})
	c2 := New(cfg2, nil, nil)
	ctx := t.Context()
	titles := make([]string, 8)
	errs := concurrentCalls(8, func(i int) error {
		c := c1
		if i%2 == 1 {
			c = c2
		}
		d, err := c.Details(ctx, "777001", "movie")
		if err == nil && d != nil {
			titles[i], _ = d["title"].(string)
		}
		return err
	})
	for i, err := range errs {
		if err != nil || titles[i] != "T" {
			t.Fatalf("caller %d: title=%q err=%v", i, titles[i], err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("跨实例同键并发应只回源 1 次，实际 %d 次", got)
	}
}

func TestDetailsSingleFlightSharedError(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(200 * time.Millisecond)
		if fail.Load() {
			w.WriteHeader(500)
			fmt.Fprint(w, `{"success":false}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":777002,"title":"OK","credits":{"cast":[]}}`)
	})
	ctx := t.Context()
	errs := concurrentCalls(8, func(i int) error {
		_, err := c.Details(ctx, "777002", "movie")
		return err
	})
	for i, err := range errs {
		if !IsTransient(err) {
			t.Fatalf("caller %d: 应共享 leader 的瞬态错误，实际 %v", i, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("leader 失败时等待者不许群发重试：应只回源 1 次，实际 %d 次", got)
	}
	// 共享错误不落缓存：下一轮调用重新回源并成功。
	fail.Store(false)
	d, err := c.Details(ctx, "777002", "movie")
	if err != nil || d["title"] != "OK" {
		t.Fatalf("失败后重试: %v %v", d, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("失败后应重新回源 1 次（累计 2），实际 %d 次", got)
	}
}

// 其余回源端点冷并发同样只发一次：SeasonPoster /
// ImagesWithLanguage / FindByImdb / RawGet(episode_groups) /
// AggregateCredits / SeasonEpisodes。
func TestFetchEndpointsSingleFlight(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/aggregate_credits"):
			fmt.Fprint(w, `{"id":11,"cast":[]}`)
		case strings.HasSuffix(r.URL.Path, "/episode_groups"):
			fmt.Fprint(w, `{"results":[{"id":"g1"}]}`)
		case strings.HasSuffix(r.URL.Path, "/images"):
			fmt.Fprint(w, `{"id":11,"posters":[]}`)
		case strings.Contains(r.URL.Path, "/find/"):
			fmt.Fprint(w, `{"movie_results":[{"id":11}]}`)
		case strings.Contains(r.URL.Path, "/season/"):
			fmt.Fprint(w, `{"id":11,"poster_path":"/p.jpg","episodes":[{"episode_number":1}]}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"success":false}`)
		}
	})
	ctx := t.Context()
	lang := "en,null"
	cases := []struct {
		name string
		fn   func() error
	}{
		{"SeasonPoster", func() error {
			url, err := c.SeasonPoster(ctx, "777101", 1)
			if err == nil && !strings.HasSuffix(url, "/w500/p.jpg") {
				return fmt.Errorf("url=%q", url)
			}
			return err
		}},
		{"ImagesWithLanguage", func() error {
			m, err := c.ImagesWithLanguage(ctx, "777102", "series", &lang, "", false)
			if err == nil && m == nil {
				return fmt.Errorf("nil images")
			}
			return err
		}},
		{"FindByImdb", func() error {
			m, err := c.FindByImdb(ctx, "tt7770103", "")
			if err == nil && m == nil {
				return fmt.Errorf("nil find")
			}
			return err
		}},
		{"RawGetEpisodeGroups", func() error {
			m, err := c.RawGet(ctx, "/tv/777104/episode_groups", map[string]string{"language": "en-US"})
			if err == nil && m == nil {
				return fmt.Errorf("nil episode_groups")
			}
			return err
		}},
		{"AggregateCredits", func() error {
			m, err := c.AggregateCredits(ctx, "777105")
			if err == nil && m == nil {
				return fmt.Errorf("nil aggregate_credits")
			}
			return err
		}},
		{"SeasonEpisodes", func() error {
			eps, err := c.SeasonEpisodes(ctx, "777106", 1)
			if err == nil && len(eps) != 1 {
				return fmt.Errorf("eps=%v", eps)
			}
			return err
		}},
	}
	for _, tc := range cases {
		before := calls.Load()
		errs := concurrentCalls(6, func(i int) error { return tc.fn() })
		for i, err := range errs {
			if err != nil {
				t.Fatalf("%s caller %d: %v", tc.name, i, err)
			}
		}
		if got := calls.Load() - before; got != 1 {
			t.Fatalf("%s 冷并发应只回源 1 次，实际 %d 次", tc.name, got)
		}
	}
}

// TestFlightCtxDetachesLeaderCancel flightCtx 剥离父取消且带
// 120 秒总上限（A 单 P2①：leader 取消不连累等待者）。
func TestFlightCtxDetachesLeaderCancel(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	cancelParent()
	ctx, cancel := flightCtx(parent)
	defer cancel()
	if err := ctx.Err(); err != nil {
		t.Fatalf("flightCtx 不应继承 leader 取消: %v", err)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("flightCtx 必须带总时长上限")
	}
	if remain := time.Until(deadline); remain <= 0 || remain > tmdbFlightTimeout {
		t.Fatalf("flightCtx 上限应为 %v，实际剩余 %v", tmdbFlightTimeout, remain)
	}
	if tmdbFlightTimeout != 120*time.Second {
		t.Fatalf("单飞总上限口径 120s，实际 %v", tmdbFlightTimeout)
	}
}

// TestDetailsLeaderCancelDoesNotPoisonWaiters leader 在回源
// 中途取消，等待者仍拿到同一成功结果且只回源一次。
func TestDetailsLeaderCancelDoesNotPoisonWaiters(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	var once sync.Once
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		once.Do(func() { close(started) })
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":777201,"title":"T","credits":{"cast":[]}}`)
	})
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	type result struct {
		title string
		err   error
	}
	leaderCh := make(chan result, 1)
	go func() {
		d, err := c.Details(leaderCtx, "777201", "movie")
		title, _ := d["title"].(string)
		leaderCh <- result{title, err}
	}()
	<-started // leader 已进回源，单飞键已占
	waiterCh := make(chan result, 1)
	go func() {
		d, err := c.Details(context.Background(), "777201", "movie")
		title, _ := d["title"].(string)
		waiterCh <- result{title, err}
	}()
	time.Sleep(50 * time.Millisecond) // 等待者挂上单飞
	cancelLeader()                    // leader 断开
	waiter := <-waiterCh
	if waiter.err != nil || waiter.title != "T" {
		t.Fatalf("leader 取消连累等待者: %+v", waiter)
	}
	leader := <-leaderCh
	if leader.err != nil || leader.title != "T" {
		t.Fatalf("leader 本人应共享同一成功结果: %+v", leader)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("同键应只回源 1 次，实际 %d 次", got)
	}
}

// TestAllFlightClosuresDetachCancel 静态守卫：包内每个
// fetchSF/searchSF 闭包第一行必须是 flightCtx 派生，防新增
// 单飞点漏剥离 leader 取消（回归兜底）。
func TestAllFlightClosuresDetachCancel(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(raw), "\n")
		for i, line := range lines {
			if !strings.Contains(line, "fetchSF.Do(") && !strings.Contains(line, "searchSF.Do(") {
				continue
			}
			found++
			next := ""
			if i+1 < len(lines) {
				next = strings.TrimSpace(lines[i+1])
			}
			if !strings.Contains(next, "flightCtx(ctx)") {
				t.Fatalf("%s:%d 单飞闭包首行未剥离 leader 取消: %q", name, i+1, next)
			}
		}
	}
	if found == 0 {
		t.Fatal("未扫到任何单飞闭包，守卫失效")
	}
}
