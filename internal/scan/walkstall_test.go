package scan

// walkstall_test.go —— 2026-12-02 扫描二次卡死（run 1604）回归：
// 消费端 flush 出错提前退出时，enumerate/walk 必须被收束，绝不
// 允许遗弃还在往 filesCh 里塞文件的 walk goroutine。
//
// 事故形态（生产 goroutine 转储实证）：scanSource 在 flush 出错
// 后直接 return，enumerate goroutine 无人排空 filesCh、任务 ctx
// 又从未被取消 → 3 个来源的 walk worker 全部永久停泊在枚举回调
// 的发送 select 上（scanner.go:513），最长 372 分钟。
//
// 本用例用不可达的 PG 让首个批次 flush 必然失败，walk 树大到
// 缓冲必满：旧实现下 scanSource 照样返回，但 walk 永不返回
// （用例红）；修复后 scanSource 返回前 walk 必须已收束（绿）。

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// walkTrackProvider 包一层 RcloneProvider，记录 WalkMediaStream
// 是否真正返回（walk goroutine 全部退出的充要信号）。
type walkTrackProvider struct {
	inner    *RcloneProvider
	returned chan struct{}
	once     sync.Once
}

func (w *walkTrackProvider) LocalRoot() string { return w.inner.LocalRoot() }

func (w *walkTrackProvider) ListDir(ctx context.Context, rel string) ([]MountEntry, error) {
	return w.inner.ListDir(ctx, rel)
}

func (w *walkTrackProvider) WalkMedia(rel string) ([]MountFile, error) {
	return w.inner.WalkMedia(rel)
}

func (w *walkTrackProvider) ResolveFinal(rel string) (PlayTarget, error) {
	return w.inner.ResolveFinal(rel)
}

func (w *walkTrackProvider) ReadText(rel string) (string, error) {
	return w.inner.ReadText(rel)
}

func (w *walkTrackProvider) WalkMediaStream(ctx context.Context, rel string, emit func(MountFile) error) error {
	err := w.inner.WalkMediaStream(ctx, rel, emit)
	w.once.Do(func() { close(w.returned) })
	return err
}

func TestScanSourceFlushErrorUnwindsWalk(t *testing.T) {
	// 大树：30 目录 × 25 文件 = 750 文件，远超 filesCh 缓冲
	// （256）+ 首批（10）：消费端退出后 walk 必然堵在发送上。
	dirs := map[string]*fakeDir{}
	var rootEnts []rcListEntry
	for d := 0; d < 30; d++ {
		name := fmt.Sprintf("d%02d", d)
		rootEnts = append(rootEnts, dirEntry(name))
		var files []rcListEntry
		for i := 0; i < 25; i++ {
			files = append(files, fileEntry(fmt.Sprintf("e%02d.mkv", i), 1))
		}
		dirs["root/"+name] = &fakeDir{entries: files, delay: time.Millisecond}
	}
	dirs["root"] = &fakeDir{entries: rootEnts, delay: time.Millisecond}
	f := &fakeRCD{dirs: dirs}
	tracker := &walkTrackProvider{inner: newFakeProvider(t, f), returned: make(chan struct{})}

	// 不可达 PG：pgxpool 惰性建池，首个查询必然连接失败 →
	// prepareBatch 报错 → flush 失败（事故里消费端的退出路径）。
	deadPool, err := pgxpool.New(context.Background(), "postgres://postgres@127.0.0.1:1/aetrix?connect_timeout=2")
	if err != nil {
		t.Fatalf("建死池失败: %v", err)
	}
	defer deadPool.Close()

	cfg := Config{BatchSize: 10}
	scanner := &Scanner{Store: &Store{}, Pool: deadPool, Cfg: cfg}
	lib := &Library{ID: 2}
	snap := &Snapshot{LibraryID: 2}
	sc := NewScanContext(context.Background(), &Store{}, deadPool, lib, snap, NewScanStats(), cfg, nil)
	src := Source{Kind: "mount", MountID: 9, SubPath: "root", Provider: tracker}

	type scanRes struct {
		n   int
		err error
	}
	resCh := make(chan scanRes, 1)
	go func() {
		n, err := scanner.scanSource(context.Background(), sc, src)
		resCh <- scanRes{n, err}
	}()
	select {
	case r := <-resCh:
		if r.err == nil {
			t.Fatal("死池下 flush 应报错，scanSource 不应无错返回")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("scanSource 20 秒未返回（消费端自身被拖死）")
	}

	// 核心断言：scanSource 返回时 walk 必须已经收束——旧实现
	// 这里永远等不到（walk 被遗弃、ctx 无人取消），用例红。
	select {
	case <-tracker.returned:
	case <-time.After(5 * time.Second):
		t.Fatal("scanSource 已返回但 walk 仍未收束：enumerate 被遗弃（孤儿 walk 复发）")
	}
	// 附带 sanity：列举并发没越过 worker 上限（fakeRCD.stats 的
	// 第二返回值是历史峰值 maxInFlight，不是当前在途数）。
	if _, maxIn := f.stats(); maxIn > 6 {
		t.Fatalf("列举并发越界: maxInFlight=%d > 6", maxIn)
	}
}
