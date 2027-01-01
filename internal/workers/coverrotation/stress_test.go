package coverrotation

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// safeStore 给 fakeStore 加锁（生产 Store 是 pgx 连接池、天然
// 并发安全；内存假实现需要这层包装才能用于并发压力测试）。
type safeStore struct {
	mu    sync.Mutex
	inner *fakeStore
}

func (s *safeStore) LastRunDate(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.LastRunDate(ctx)
}

func (s *safeStore) SetLastRunDate(ctx context.Context, day string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.SetLastRunDate(ctx, day)
}

func (s *safeStore) ListLibraries(ctx context.Context) ([]Library, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.ListLibraries(ctx)
}

func (s *safeStore) GetLibrary(ctx context.Context, id int64) (*Library, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.GetLibrary(ctx, id)
}

func (s *safeStore) PickPosters(ctx context.Context, lib Library, limit int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.PickPosters(ctx, lib, limit)
}

func (s *safeStore) PickPosterCandidates(ctx context.Context, lib Library, limit int) ([]HeroCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.PickPosterCandidates(ctx, lib, limit)
}

func (s *safeStore) PickBackdrop(ctx context.Context, lib Library) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.PickBackdrop(ctx, lib)
}

func (s *safeStore) PickHeroCandidates(ctx context.Context, lib Library, limit int) ([]HeroCandidate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.PickHeroCandidates(ctx, lib, limit)
}

func (s *safeStore) SaveCover(ctx context.Context, id int64, rel, fp string, expectedOld *string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.SaveCover(ctx, id, rel, fp, expectedOld)
}

// 并发压力回归：多个库共享同一批来源图、并发 4 渲染多轮，每轮
// 必须全部 rendered。曾在并发下偶发丢一个库（opentype.Face 不
// 支持并发排字，任务 panic 被 FanOut 的 errs 吞掉、结果位落
// 空）——本测试用真实渲染器压满全路径；字体默认用仓库内
// assets/fonts（排字路径全覆盖），CR_TEST_FONT_DIR 可覆盖。
func TestRunnerConcurrentRenderStress(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test skipped in -short mode")
	}
	dir := t.TempDir()
	mk := func(name string, c color.NRGBA, w, h int) string {
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.SetNRGBA(x, y, c)
			}
		}
		p := filepath.Join(dir, name)
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := png.Encode(f, img); err != nil {
			t.Fatal(err)
		}
		return p
	}
	posters := []string{
		mk("p1.png", color.NRGBA{200, 120, 60, 255}, 500, 750),
		mk("p2.png", color.NRGBA{60, 160, 90, 255}, 500, 750),
		mk("p3.png", color.NRGBA{90, 90, 200, 255}, 500, 750),
	}
	bd := mk("bd.png", color.NRGBA{40, 60, 120, 255}, 1280, 720)

	cfg := testConfig(t)
	cfg.Concurrency = 4
	cfg.FontDir = os.Getenv("CR_TEST_FONT_DIR")
	if cfg.FontDir == "" {
		cfg.FontDir = repoFontDir(t)
	}
	cfg.ImageDir = t.TempDir()

	store := &fakeStore{}
	for i := 1; i <= 16; i++ {
		store.libs = append(store.libs, Library{
			ID:               int64(i),
			GUID:             fmt.Sprintf("stress-%02d", i),
			Name:             fmt.Sprintf("压力库%d", i),
			CollectionType:   sp("movies"),
			CoverTemplate:    sp("poster"),
			CoverTitle:       sp("{library}"),
			CoverSubtitle:    sp("副标题"),
			CoverRefreshMode: sp("daily"),
			CoverSource:      sp("generated"),
		})
	}
	if store.posters == nil {
		store.posters = map[int64][]string{}
		store.backdrop = map[int64]string{}
	}
	for i := 1; i <= 16; i++ {
		store.posters[int64(i)] = posters
		store.backdrop[int64(i)] = bd
	}

	r := New(cfg, &safeStore{inner: store}, NewFileRenderer(cfg), slog.Default())
	now := time.Date(2026, 12, 1, 6, 30, 0, 0, time.Local)
	for round := 0; round < 3; round++ {
		store.lastRun = ""
		// 每轮清掉指纹模拟 hero 变了：三轮都要真走渲染（框架缓存第二轮
		// 起全命中，正好也压到缓存并发读）。
		for i := range store.libs {
			store.libs[i].CoverHeroFingerprint = nil
		}
		stats, err := r.RunBatch(context.Background(), now)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if stats.Selected != 16 || stats.Rendered != 16 {
			t.Fatalf("round %d: stats=%+v, want selected=16 rendered=16",
				round, stats)
		}
	}
}
