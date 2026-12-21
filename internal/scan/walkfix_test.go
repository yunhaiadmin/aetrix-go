package scan

// walkfix_test.go —— 2026-12-01 扫描吞吐修复的回归：
//   - 流式 walk 增量产出（不等整树枚举完）
//   - 并发列举结果与串行一致（集合相等、无重复）
//   - 单目录卡死靠单次超时隔离，不拖住整轮
//   - 并发上限真实生效且确有并行
//   - ctx 取消有界收束、根目录失败零产出报错
//   - next_due_at 抖动：确定性、有界、铺开
//
// fake rcd：httptest 起一个 /operations/list 服务端，目录树与
// 每目录延迟/故障都由用例脚本控制。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeDir struct {
	entries []rcListEntry
	delay   time.Duration
	hang    bool // 挂到请求 ctx 结束才返回
	fail    bool // 回 500
}

type fakeRCD struct {
	mu          sync.Mutex
	dirs        map[string]*fakeDir
	inFlight    int
	maxInFlight int
	calls       int
}

func (f *fakeRCD) handler(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/operations/list") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	var body struct {
		FS     string `json:"fs"`
		Remote string `json:"remote"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.calls++
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
	d := f.dirs[body.Remote]
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()
	if d == nil {
		http.Error(w, `{"error":"directory not found"}`, http.StatusNotFound)
		return
	}
	if d.hang {
		<-r.Context().Done()
		return
	}
	if d.delay > 0 {
		select {
		case <-time.After(d.delay):
		case <-r.Context().Done():
			return
		}
	}
	if d.fail {
		http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
		return
	}
	list := d.entries
	if list == nil {
		list = []rcListEntry{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"list": list})
}

func (f *fakeRCD) stats() (calls, maxInFlight int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.maxInFlight
}

func dirEntry(name string) rcListEntry {
	return rcListEntry{Path: name, Name: name, IsDir: true, MimeType: "inode/directory"}
}

func fileEntry(name string, size int64) rcListEntry {
	return rcListEntry{Path: name, Name: name, Size: size, MimeType: "video/x-matroska"}
}

func newFakeProvider(t *testing.T, f *fakeRCD) *RcloneProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	m := &StorageMount{
		ID: 9, Name: "fake", MountType: "rclone", Path: "rclone:fake:",
		Config: fmt.Sprintf(`{"rc_url":%q,"fs":"fake:"}`, srv.URL),
	}
	return NewRcloneProvider(m)
}

func relSet(files []MountFile) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, f.Rel)
	}
	sort.Strings(out)
	return out
}

// 标准测试树：
//
//	root/
//	├── fast/  a.mkv b.mkv （无延迟）
//	├── slow/  c.mkv       （列举延迟 slowDelay）
//	└── nest/  inner/ d.mkv e.mkv
func standardTree(slowDelay time.Duration) map[string]*fakeDir {
	return map[string]*fakeDir{
		"root":            {entries: []rcListEntry{dirEntry("fast"), dirEntry("slow"), dirEntry("nest")}},
		"root/fast":       {entries: []rcListEntry{fileEntry("a.mkv", 10), fileEntry("b.mkv", 20), fileEntry("note.txt", 1)}},
		"root/slow":       {entries: []rcListEntry{fileEntry("c.mkv", 30)}, delay: slowDelay},
		"root/nest":       {entries: []rcListEntry{dirEntry("inner")}},
		"root/nest/inner": {entries: []rcListEntry{fileEntry("d.mkv", 40), fileEntry("e.mkv", 50)}},
	}
}

var standardFiles = []string{
	"root/fast/a.mkv", "root/fast/b.mkv", "root/nest/inner/d.mkv",
	"root/nest/inner/e.mkv", "root/slow/c.mkv",
}

func TestWalkStreamIncrementalAndConsistent(t *testing.T) {
	f := &fakeRCD{dirs: standardTree(1500 * time.Millisecond)}
	p := newFakeProvider(t, f)

	start := time.Now()
	var mu sync.Mutex
	var got []MountFile
	var firstAt time.Duration
	err := p.WalkMediaStream(context.Background(), "root", func(mf MountFile) error {
		mu.Lock()
		if len(got) == 0 {
			firstAt = time.Since(start)
		}
		got = append(got, mf)
		mu.Unlock()
		return nil
	})
	total := time.Since(start)
	if err != nil {
		t.Fatalf("walk 不应报错: %v", err)
	}
	// 增量性：慢目录要 1.5s，首个文件必须在此之前就产出。
	if firstAt > 1200*time.Millisecond {
		t.Fatalf("首个文件产出太晚 (%v)，不是流式", firstAt)
	}
	if total < 1500*time.Millisecond {
		t.Fatalf("总耗时 %v 小于慢目录延迟，延迟没生效？", total)
	}
	if fmt.Sprint(relSet(got)) != fmt.Sprint(standardFiles) {
		t.Fatalf("流式结果集合不符: %v", relSet(got))
	}

	// 收集形态（WalkMedia）结果一致且排序。
	all, err := p.WalkMedia("root")
	if err != nil {
		t.Fatalf("WalkMedia 报错: %v", err)
	}
	if fmt.Sprint(relSet(all)) != fmt.Sprint(standardFiles) {
		t.Fatalf("WalkMedia 集合不符: %v", relSet(all))
	}
	rels := make([]string, 0, len(all))
	for _, f := range all {
		rels = append(rels, f.Rel)
	}
	if !sort.IsSorted(sort.StringSlice(rels)) {
		t.Fatal("WalkMedia 应按 Rel 排序")
	}
}

func TestWalkStreamSerialEqualsConcurrent(t *testing.T) {
	// 同一棵树：workers=1（串行）与 workers=6（并发）结果集合一致。
	tree := standardTree(5 * time.Millisecond)
	collect := func(workers string) []string {
		t.Setenv("SCAN_WALK_WORKERS", workers)
		f := &fakeRCD{dirs: tree}
		p := newFakeProvider(t, f)
		var mu sync.Mutex
		var got []MountFile
		err := p.WalkMediaStream(context.Background(), "root", func(mf MountFile) error {
			mu.Lock()
			got = append(got, mf)
			mu.Unlock()
			return nil
		})
		if err != nil {
			t.Fatalf("workers=%s walk 报错: %v", workers, err)
		}
		return relSet(got)
	}
	serial := collect("1")
	conc := collect("6")
	if fmt.Sprint(serial) != fmt.Sprint(conc) {
		t.Fatalf("串行 %v 与并发 %v 结果不一致", serial, conc)
	}
	if fmt.Sprint(serial) != fmt.Sprint(standardFiles) {
		t.Fatalf("结果集合不符: %v", serial)
	}
}

func TestWalkStreamHungDirTimeoutIsolation(t *testing.T) {
	t.Setenv("SCAN_LIST_TIMEOUT_SEC", "1")
	// 关掉分级重试（默认 2 次，会把单目录超时上限从 5s 拉长到 35s）；
	// 本用例钉的是「单目录卡死只隔离成一条子目录错误、不拖住整轮」，
	// 重试预算由 provider_timeout_test.go 单独覆盖。
	t.Setenv("SCAN_LIST_RETRIES", "0")
	tree := standardTree(0)
	tree["root/hang"] = &fakeDir{hang: true}
	tree["root"] = &fakeDir{entries: []rcListEntry{dirEntry("fast"), dirEntry("slow"), dirEntry("nest"), dirEntry("hang")}}
	f := &fakeRCD{dirs: tree}
	p := newFakeProvider(t, f)

	start := time.Now()
	var mu sync.Mutex
	var got []MountFile
	err := p.WalkMediaStream(context.Background(), "root", func(mf MountFile) error {
		mu.Lock()
		got = append(got, mf)
		mu.Unlock()
		return nil
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("卡死目录应让 walk 以错误收束")
	}
	if !strings.Contains(err.Error(), "hang") {
		t.Fatalf("错误应点名卡死目录, got: %v", err)
	}
	if elapsed > 8*time.Second {
		t.Fatalf("单目录卡死拖住了整轮: %v", elapsed)
	}
	// 其余目录的文件在报错前已照常产出（不因一个目录全丢）。
	if fmt.Sprint(relSet(got)) != fmt.Sprint(standardFiles) {
		t.Fatalf("其余目录文件应已产出, got: %v", relSet(got))
	}
}

func TestWalkStreamConcurrencyBounded(t *testing.T) {
	t.Setenv("SCAN_WALK_WORKERS", "3")
	dirs := map[string]*fakeDir{}
	var rootEnts []rcListEntry
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("d%02d", i)
		rootEnts = append(rootEnts, dirEntry(name))
		dirs["root/"+name] = &fakeDir{
			entries: []rcListEntry{fileEntry("x.mkv", 1)},
			delay:   120 * time.Millisecond,
		}
	}
	dirs["root"] = &fakeDir{entries: rootEnts}
	f := &fakeRCD{dirs: dirs}
	p := newFakeProvider(t, f)

	start := time.Now()
	var count atomic.Int64
	err := p.WalkMediaStream(context.Background(), "root", func(mf MountFile) error {
		count.Add(1)
		return nil
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("walk 报错: %v", err)
	}
	if count.Load() != 12 {
		t.Fatalf("文件数不符: %d", count.Load())
	}
	_, maxIn := f.stats()
	if maxIn > 3 {
		t.Fatalf("并发越界: maxInFlight=%d > 3", maxIn)
	}
	if maxIn < 2 {
		t.Fatalf("没有真实并行: maxInFlight=%d", maxIn)
	}
	// 串行需 12×120ms=1.44s；3 并发应显著更快。
	if elapsed > 1100*time.Millisecond {
		t.Fatalf("并发未提速: %v", elapsed)
	}
}

func TestWalkStreamContextCancel(t *testing.T) {
	f := &fakeRCD{dirs: standardTree(5 * time.Second)}
	p := newFakeProvider(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := p.WalkMediaStream(ctx, "root", func(mf MountFile) error { return nil })
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("ctx 取消应让 walk 以错误返回")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("ctx 取消后未有界收束: %v", elapsed)
	}
}

func TestWalkStreamRootFailure(t *testing.T) {
	f := &fakeRCD{dirs: map[string]*fakeDir{"root": {fail: true}}}
	p := newFakeProvider(t, f)
	var count atomic.Int64
	err := p.WalkMediaStream(context.Background(), "root", func(mf MountFile) error {
		count.Add(1)
		return nil
	})
	if err == nil {
		t.Fatal("根目录失败应报错")
	}
	if count.Load() != 0 {
		t.Fatalf("根失败不应产出文件, got %d", count.Load())
	}
}

// TestWalkStreamWideTreeNoDeadlock 宽树回归：40 剧 × 5 季的树形
// 在旧实现（errgroup 递归派生）下真死锁（基线探针实证 20 秒零
// 返回）；队列池实现必须有界完成且文件数 exact。
func TestWalkStreamWideTreeNoDeadlock(t *testing.T) {
	dirs := map[string]*fakeDir{}
	var rootEnts []rcListEntry
	for s := 0; s < 40; s++ {
		show := fmt.Sprintf("show%02d", s)
		rootEnts = append(rootEnts, dirEntry(show))
		var seasonEnts []rcListEntry
		for q := 1; q <= 5; q++ {
			season := fmt.Sprintf("Season %d", q)
			seasonEnts = append(seasonEnts, dirEntry(season))
			dirs["root/"+show+"/"+season] = &fakeDir{
				entries: []rcListEntry{fileEntry("e1.mkv", 1)},
				delay:   5 * time.Millisecond,
			}
		}
		dirs["root/"+show] = &fakeDir{entries: seasonEnts, delay: 5 * time.Millisecond}
	}
	dirs["root"] = &fakeDir{entries: rootEnts, delay: 5 * time.Millisecond}
	f := &fakeRCD{dirs: dirs}
	p := newFakeProvider(t, f)

	done := make(chan error, 1)
	var count atomic.Int64
	go func() {
		done <- p.WalkMediaStream(context.Background(), "root", func(mf MountFile) error {
			count.Add(1)
			return nil
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("walk 报错: %v", err)
		}
		if count.Load() != 200 {
			t.Fatalf("文件数不符: %d", count.Load())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("宽树 walk 20 秒未返回（死锁回归）")
	}
}

func TestDirJitterDeterministicBoundedSpread(t *testing.T) {
	interval := 24 * time.Hour
	window := interval / 4
	seen := map[time.Duration]bool{}
	for i := 0; i < 2000; i++ {
		key := fmt.Sprintf("mount://2/video/剧集/日韩剧/剧名%04d/Season 1", i)
		j1 := dirJitter(key, interval)
		j2 := dirJitter(key, interval)
		if j1 != j2 {
			t.Fatalf("同 key 抖动不稳定: %v vs %v", j1, j2)
		}
		if j1 < 0 || j1 >= window {
			t.Fatalf("抖动越界: %v 不在 [0,%v)", j1, window)
		}
		seen[j1] = true
	}
	// 2000 个目录的到期偏移应大面积铺开，而不是挤在同一时刻。
	if len(seen) < 1900 {
		t.Fatalf("抖动铺开不足: 2000 个 key 只产生 %d 个不同偏移", len(seen))
	}
	// 间隔封顶：30 天间隔的窗口封顶 24h。
	if j := dirJitter("mount://1/x", 30*24*time.Hour); j >= 24*time.Hour {
		t.Fatalf("窗口封顶失效: %v", j)
	}
}

// emit panic 不得被 safego recover 洗成成功：WalkMediaStream 必须报错。
func TestWalkStreamEmitPanicIsError(t *testing.T) {
	p := newFakeProvider(t, &fakeRCD{dirs: standardTree(0)})
	err := p.WalkMediaStream(context.Background(), "root", func(MountFile) error {
		panic("emit boom")
	})
	if err == nil {
		t.Fatal("emit panic swallowed: WalkMediaStream returned nil")
	}
}
