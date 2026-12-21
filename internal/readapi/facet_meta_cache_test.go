package readapi

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestNewSyntheticMapMemo 单请求内 memoize（M-6）：Genre/Studio/Year/
// ParentId 多次取 syntheticMap 只回源一次，错误同样只查一次。
func TestNewSyntheticMapMemo(t *testing.T) {
	calls := 0
	want := map[string][2]string{"k": {"Genre", "剧情"}}
	get := newSyntheticMapMemo(context.Background(), func(context.Context) (map[string][2]string, error) {
		calls++
		return want, nil
	})
	for i := 0; i < 3; i++ {
		got, err := get()
		if err != nil || got["k"] != want["k"] {
			t.Fatalf("call %d: got=%v err=%v", i, got, err)
		}
	}
	if calls != 1 {
		t.Fatalf("load calls = %d, want 1", calls)
	}

	ecalls := 0
	wantErr := errors.New("boom")
	getErr := newSyntheticMapMemo(context.Background(), func(context.Context) (map[string][2]string, error) {
		ecalls++
		return nil, wantErr
	})
	for i := 0; i < 2; i++ {
		if _, err := getErr(); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	}
	if ecalls != 1 {
		t.Fatalf("error load calls = %d, want 1", ecalls)
	}
}

// TestFacetMetaCacheHitNoDB：缓存命中时 facetsReady / syntheticMap 不得
// 触达 store（测试用 store.pool=nil：一旦回源即 panic），验证 30s 短
// TTL 缓存确实生效且并发安全。
func TestFacetMetaCacheHitNoDB(t *testing.T) {
	st := &store{}
	s := &Server{store: st}
	c := s.facetMetaCache()
	if c == nil {
		t.Fatal("facetMetaCache() = nil")
	}

	// 种入 facetsReady 缓存：ready=true。
	c.facetsReady.mu.Lock()
	c.facetsReady.val = true
	c.facetsReady.at = time.Now()
	c.facetsReady.has = true
	c.facetsReady.mu.Unlock()
	if !s.facetsReady(context.Background()) {
		t.Fatal("facetsReady should serve cached true without DB")
	}

	// 种入 syntheticMap 缓存：命中同一份内容。
	want := map[string][2]string{md5hex("Genre:动作"): {"Genre", "动作"}}
	c.synthetic.mu.Lock()
	c.synthetic.val = want
	c.synthetic.at = time.Now()
	c.synthetic.has = true
	c.synthetic.mu.Unlock()
	got, err := s.syntheticMap(context.Background())
	if err != nil {
		t.Fatalf("syntheticMap: %v", err)
	}
	if len(got) != 1 || got[md5hex("Genre:动作")] != want[md5hex("Genre:动作")] {
		t.Fatalf("syntheticMap = %v, want %v", got, want)
	}

	// 并发命中必须安全（-race 下验证）。
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			_ = s.facetsReady(context.Background())
			_, _ = s.syntheticMap(context.Background())
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}

// TestFacetMetaCacheTTL：TTL 常量 30 秒；ttlValue 过期后重新回源。
func TestFacetMetaCacheTTL(t *testing.T) {
	if readapiFacetMetaTTL != 30*time.Second {
		t.Fatalf("readapiFacetMetaTTL = %v, want 30s", readapiFacetMetaTTL)
	}
	calls := 0
	c := newTTLValue[int](readapiFacetMetaTTL)
	load := func() (int, error) { calls++; return calls, nil }
	if v, _ := c.get(load); v != 1 {
		t.Fatalf("v = %d, want 1", v)
	}
	if v, _ := c.get(load); v != 1 || calls != 1 {
		t.Fatalf("cached v=%d calls=%d, want 1/1", v, calls)
	}
	c.mu.Lock()
	c.at = time.Now().Add(-31 * time.Second)
	c.mu.Unlock()
	if v, _ := c.get(load); v != 2 || calls != 2 {
		t.Fatalf("expired v=%d calls=%d, want 2/2", v, calls)
	}
}
