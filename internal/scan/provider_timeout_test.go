package scan

// provider_timeout_test.go —— 大目录 rclone 列举超时修复（2026-12-19）回归：
//
//   - 固定 60s 单次预算超时后按分级重试放大预算（翻倍、封顶），不再一次超时判死
//   - 非超时错误（500/404 等）不重试，父 ctx 取消立即收束
//   - 慢/大目录学到的起始预算在同进程下一轮直接生效（不白等基础超时）
//   - 子目录来源预检走 /operations/stat 单条 stat，不整表列举；老 rclone
//     无该接口（404）时回落 ListDir 兼容旧行为

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// scriptedRCD 按 remote / endpoint 脚本行为；delay 为单次列举延迟（到点
// 或 ctx 取消早退），fail 为 500，hang 为挂到 ctx 结束。
type scriptedRCD struct {
	mu      sync.Mutex
	delays  map[string]time.Duration
	lens    map[string]int
	fail    map[string]bool
	hang    map[string]bool
	stat    map[string]*rcListEntry // 存在则 /operations/stat 应答
	noStat  bool                    // true = /operations/stat 回 404（老 rclone）
	listCnt atomic.Int64
	statCnt atomic.Int64
}

func (f *scriptedRCD) reset() {
	f.listCnt.Store(0)
	f.statCnt.Store(0)
}

func (f *scriptedRCD) handler(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/operations/stat") {
		f.statCnt.Add(1)
		var body struct {
			Remote string `json:"remote"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if f.noStat {
			http.Error(w, `{"error":"couldn't find method operations/stat"}`, http.StatusNotFound)
			return
		}
		f.mu.Lock()
		item := f.stat[body.Remote]
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"item": item})
		return
	}
	if !strings.HasSuffix(r.URL.Path, "/operations/list") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	f.listCnt.Add(1)
	var body struct {
		Remote string `json:"remote"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	d := f.delays[body.Remote]
	fail := f.fail[body.Remote]
	hang := f.hang[body.Remote]
	n := f.lens[body.Remote]
	f.mu.Unlock()
	if hang {
		<-r.Context().Done()
		return
	}
	if d > 0 {
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return
		}
	}
	if fail {
		http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
		return
	}
	ents := make([]rcListEntry, 0, n)
	for i := 0; i < n; i++ {
		ents = append(ents, fileEntry(fmt.Sprintf("e%04d.mkv", i), 1))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"list": ents})
}

func newScriptedProvider(t *testing.T, f *scriptedRCD) *RcloneProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	m := &StorageMount{
		ID: 9, Name: "fake", MountType: "rclone", Path: "rclone:fake:",
		Config: fmt.Sprintf(`{"rc_url":%q,"fs":"fake:"}`, srv.URL),
	}
	return NewRcloneProvider(m)
}

func testTimeoutProvider(t *testing.T, f *scriptedRCD, base time.Duration, retries int, max time.Duration) *RcloneProvider {
	t.Helper()
	p := newScriptedProvider(t, f)
	p.listBase = base
	p.listRetries = retries
	p.listMaxTimeout = max
	return p
}

// 首轮 100ms 预算超时、预算翻倍后 200ms 内成功（模拟 9,389 条大目录）。
func TestListDirTimeoutRetriesWithEscalatedBudget(t *testing.T) {
	clearListBudgets()
	f := &scriptedRCD{
		delays: map[string]time.Duration{"video/影库": 160 * time.Millisecond},
		lens:   map[string]int{"video/影库": 5},
	}
	p := testTimeoutProvider(t, f, 100*time.Millisecond, 2, time.Second)

	start := time.Now()
	ents, err := p.ListDir(context.Background(), "video/影库")
	if err != nil {
		t.Fatalf("大目录重试后应成功: %v", err)
	}
	if len(ents) != 5 {
		t.Fatalf("条目数 = %d, want 5", len(ents))
	}
	if got := f.listCnt.Load(); got != 2 {
		t.Fatalf("列举次数 = %d, want 2（首超时 + 一次重试成功）", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("重试耗时过长: %v", elapsed)
	}
}

// 学到的起始预算在同进程下一轮（新 provider，模拟下一轮扫描）直接生效，
// 不再先等一轮基础超时。
func TestListDirLearnsSlowDirBudget(t *testing.T) {
	clearListBudgets()
	f := &scriptedRCD{
		delays: map[string]time.Duration{"video/影库": 160 * time.Millisecond},
		lens:   map[string]int{"video/影库": 9},
	}
	p1 := testTimeoutProvider(t, f, 100*time.Millisecond, 2, time.Second)
	if _, err := p1.ListDir(context.Background(), "video/影库"); err != nil {
		t.Fatalf("首轮列举失败: %v", err)
	}
	firstCalls := f.listCnt.Load()
	if firstCalls != 2 {
		t.Fatalf("首轮应超时一次后重试成功，calls=%d", firstCalls)
	}

	// 第二轮：同一 rcd 地址的新 provider（模拟下一轮扫描），预算从学到的 ~2×耗时起步。
	f.reset()
	p2 := NewRcloneProvider(p1.Mount)
	p2.listBase = 100 * time.Millisecond
	p2.listRetries = 2
	p2.listMaxTimeout = time.Second
	start := time.Now()
	if _, err := p2.ListDir(context.Background(), "video/影库"); err != nil {
		t.Fatalf("次轮列举失败: %v", err)
	}
	if got := f.listCnt.Load(); got != 1 {
		t.Fatalf("次轮应一次成功（复用学到预算），calls=%d", got)
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("次轮耗时异常（服务端延迟没生效？）: %v", elapsed)
	}
}

// 每次尝试只超时不返回时：按预算翻倍重试到上限，次数有界。
func TestListDirRetryBoundedAndCapped(t *testing.T) {
	clearListBudgets()
	f := &scriptedRCD{hang: map[string]bool{"hang": true}}
	p := testTimeoutProvider(t, f, 40*time.Millisecond, 3, 70*time.Millisecond)

	start := time.Now()
	_, err := p.ListDir(context.Background(), "hang")
	if err == nil {
		t.Fatal("持续挂起应最终超时报错")
	}
	if !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("错误应保留 deadline exceeded 语义: %v", err)
	}
	if got := f.listCnt.Load(); got != 4 {
		t.Fatalf("尝试次数 = %d, want 4（1 次 + 3 次重试）", got)
	}
	// 40+70+70+70=250ms 加上退避（3×20ms）远小于 2s。
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("重试预算失控: %v", elapsed)
	}
}

// 非超时错误（500）不重试，保持原错误语义。
func TestListDirNoRetryOnServerError(t *testing.T) {
	clearListBudgets()
	f := &scriptedRCD{fail: map[string]bool{"bad": true}}
	p := testTimeoutProvider(t, f, 500*time.Millisecond, 3, time.Second)
	_, err := p.ListDir(context.Background(), "bad")
	if err == nil || !strings.Contains(err.Error(), "返回 500") {
		t.Fatalf("应直接返回 500 错误，got: %v", err)
	}
	if got := f.listCnt.Load(); got != 1 {
		t.Fatalf("非超时错误不应重试，calls=%d", got)
	}
}

// 父 ctx 取消立即收束，不进入重试。
func TestListDirRetryStopsOnContextCancel(t *testing.T) {
	clearListBudgets()
	f := &scriptedRCD{hang: map[string]bool{"hang": true}}
	p := testTimeoutProvider(t, f, 5*time.Second, 3, 30*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := p.ListDir(ctx, "hang")
	if err == nil {
		t.Fatal("ctx 取消应返回错误")
	}
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
		t.Fatalf("ctx 取消后未立即收束: %v", elapsed)
	}
	if got := f.listCnt.Load(); got != 1 {
		t.Fatalf("ctx 取消后不应再发重试，calls=%d", got)
	}
}

// 子目录来源预检走 /operations/stat，不列举 9k 条目录（0 次 /operations/list）。
func TestDirReadableUsesStatNotList(t *testing.T) {
	clearListBudgets()
	f := &scriptedRCD{
		stat: map[string]*rcListEntry{
			"video/影库": {Path: "video/影库", Name: "影库", IsDir: true},
		},
	}
	p := testTimeoutProvider(t, f, time.Second, 2, 5*time.Second)
	if err := p.DirReadable(context.Background(), "/video/影库/"); err != nil {
		t.Fatalf("stat 可读应返回 nil: %v", err)
	}
	if f.statCnt.Load() != 1 {
		t.Fatalf("应发 1 次 /operations/stat，got %d", f.statCnt.Load())
	}
	if f.listCnt.Load() != 0 {
		t.Fatalf("预检不应发 /operations/list，got %d", f.listCnt.Load())
	}
}

// stat 返回 item=null / 非目录时必须报错（不静默当成可读）。
func TestDirReadableStatErrors(t *testing.T) {
	f := &scriptedRCD{stat: map[string]*rcListEntry{
		"notdir": {Path: "notdir", Name: "notdir", IsDir: false},
	}}
	p := testTimeoutProvider(t, f, time.Second, 0, time.Second)
	if err := p.DirReadable(context.Background(), "missing"); err == nil {
		t.Fatal("item=null 应报错（目录不存在）")
	}
	if err := p.DirReadable(context.Background(), "notdir"); err == nil {
		t.Fatal("非目录应报错")
	}
}

// 老版 rclone 没有 /operations/stat（404）时回落 ListDir，行为等价。
func TestDirReadableFallsBackToListOn404(t *testing.T) {
	clearListBudgets()
	f := &scriptedRCD{
		noStat: true,
		lens:   map[string]int{"video/影库": 3},
	}
	p := testTimeoutProvider(t, f, time.Second, 0, time.Second)
	if err := p.DirReadable(context.Background(), "video/影库"); err != nil {
		t.Fatalf("404 应回落 ListDir 成功: %v", err)
	}
	if f.statCnt.Load() != 1 || f.listCnt.Load() != 1 {
		t.Fatalf("应 stat 1 次 + list 1 次，got stat=%d list=%d", f.statCnt.Load(), f.listCnt.Load())
	}
}

// mountSource 子目录来源预检端到端：大目录只 stat 不 list，来源不再因
// 预检整表列举超时被记「不可用（来源不完整）」。
func TestMountSourceSubpathPrecheckUsesStat(t *testing.T) {
	clearListBudgets()
	f := &scriptedRCD{
		stat: map[string]*rcListEntry{
			"video/影库": {Path: "video/影库", Name: "影库", IsDir: true},
		},
	}
	p := testTimeoutProvider(t, f, 100*time.Millisecond, 0, time.Second)
	// 让 newFakeProvider 之外的 mountSource 走同一 fake rcd：用 p 的 Mount
	// 配置建 mounts 表（buildProvider 会新建 provider，指向同一 srv）。
	m := p.Mount
	m.IsEnabled = true
	mounts := map[int64]*StorageMount{2: m}
	src, failed := mountSource(context.Background(), mounts, 2, "/video/影库", true)
	if failed != nil {
		t.Fatalf("预检不应失败: %+v", failed)
	}
	if src == nil || src.SubPath != "/video/影库" {
		t.Fatalf("source 不符: %+v", src)
	}
	if f.listCnt.Load() != 0 {
		t.Fatalf("mountSource 预检不应列举目录内容，got list calls=%d", f.listCnt.Load())
	}
	if f.statCnt.Load() != 1 {
		t.Fatalf("mountSource 预检应 stat 1 次，got %d", f.statCnt.Load())
	}
}
