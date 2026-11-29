package webpbackfill

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// fakeStore 是 Store 的内存实现：ApplyChunk 按 PG 的 CAS 语义改写
// （poster/backdrop 等于旧路径的全部行改成新路径）并推进水位。
type fakeStore struct {
	items     map[int64]*ItemRow
	watermark int64
	scanning  bool
	fetches   int
	applies   int
}

func newFakeStore() *fakeStore { return &fakeStore{items: make(map[int64]*ItemRow)} }

func (f *fakeStore) add(id int64, poster, backdrop string) {
	f.items[id] = &ItemRow{ID: id, Poster: poster, Backdrop: backdrop}
}

func (f *fakeStore) Watermark(ctx context.Context) (int64, error) { return f.watermark, nil }

func (f *fakeStore) FetchBatch(ctx context.Context, after int64, limit int) ([]ItemRow, error) {
	f.fetches++
	var ids []int64
	for id := range f.items {
		if id > after {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if len(ids) > limit {
		ids = ids[:limit]
	}
	out := make([]ItemRow, 0, len(ids))
	for _, id := range ids {
		out = append(out, *f.items[id])
	}
	return out, nil
}

func (f *fakeStore) AnyScanning(ctx context.Context) (bool, error) { return f.scanning, nil }

func (f *fakeStore) ApplyChunk(ctx context.Context, rewrites map[string]string, watermark int64) error {
	f.applies++
	for _, it := range f.items {
		if nw, ok := rewrites[it.Poster]; ok {
			it.Poster = nw
		}
		if nw, ok := rewrites[it.Backdrop]; ok {
			it.Backdrop = nw
		}
	}
	f.watermark = watermark
	return nil
}

func baseCfg(dir string) Config {
	return Config{
		LocalizeEnabled: true,
		BackfillEnabled: true,
		ImageDir:        dir,
		Quality:         85,
		BatchSize:       100,
		MaxSeconds:      240,
		Concurrency:     4,
		PollSeconds:     600,
		ForegroundSec:   0, // 单测关前台闸（无 Redis）
	}
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunBatchGates(t *testing.T) {
	dir := t.TempDir()
	st := newFakeStore()
	st.add(1, filepath.Join(dir, "a.jpg"), "")
	writeFile(t, filepath.Join(dir, "a.jpg"), photoJPEG(t, 120, 90))

	cfg := baseCfg(dir)
	cfg.BackfillEnabled = false
	r := New(cfg, st, nil, nil)
	res, err := r.RunBatch(context.Background())
	if err != nil || res.Processed != 0 || st.fetches != 0 {
		t.Fatalf("gate off should be no-op: %+v err=%v fetches=%d", res, err, st.fetches)
	}

	cfg = baseCfg(dir)
	st.scanning = true
	r = New(cfg, st, nil, nil)
	res, err = r.RunBatch(context.Background())
	if err != nil || res.Processed != 0 || st.fetches != 0 {
		t.Fatalf("scanning should yield: %+v err=%v", res, err)
	}
	if got := r.Counters().Snapshot()["yielded_scan"]; got != 1 {
		t.Fatalf("yielded_scan counter = %d", got)
	}
}

func TestRunBatchFullFlowAndIdempotency(t *testing.T) {
	dir := t.TempDir()
	jpgA := filepath.Join(dir, "aa", "a.jpg")
	jpgB := filepath.Join(dir, "bb", "b.jpg")
	missing := filepath.Join(dir, "cc", "gone.jpg")
	webpP := filepath.Join(dir, "dd", "d.webp")
	outside := filepath.Join(os.TempDir(), "outside-test-x.jpg")
	writeFile(t, jpgA, photoJPEG(t, 160, 120))
	writeFile(t, jpgB, photoJPEG(t, 160, 120))
	writeFile(t, webpP, toWebpBytes(photoJPEG(t, 160, 120), 85))
	writeFile(t, outside, photoJPEG(t, 160, 120))
	defer os.Remove(outside)

	st := newFakeStore()
	st.add(1, jpgA, "")              // 可转
	st.add(2, jpgA, "")              // 与 1 共用同图 → 一并改写
	st.add(3, "", jpgB)              // backdrop 可转
	st.add(4, missing, "")           // 文件缺失 → skipped
	st.add(5, webpP, "")             // 已 webp → skipped
	st.add(6, "https://x/y.jpg", "") // 远程路径 → skipped
	st.add(7, outside, "")           // 图床外 → skipped
	st.add(8, "", "")                // 无图 → skipped

	r := New(baseCfg(dir), st, nil, nil)
	res, err := r.RunBatch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Processed != 8 || res.Converted != 3 || res.Skipped != 5 || !res.Done {
		t.Fatalf("result = %+v, want processed=8 converted=3 skipped=5 done", res)
	}
	if st.watermark != 8 {
		t.Fatalf("watermark = %d, want 8", st.watermark)
	}
	webpA := filepath.Join(dir, "aa", "a.webp")
	if st.items[1].Poster != webpA || st.items[2].Poster != webpA {
		t.Fatalf("shared rewrite wrong: %q %q", st.items[1].Poster, st.items[2].Poster)
	}
	if st.items[3].Backdrop != filepath.Join(dir, "bb", "b.webp") {
		t.Fatalf("backdrop rewrite wrong: %q", st.items[3].Backdrop)
	}
	// 旧文件保留（prune 负责回收，与 Python 一致）
	if _, err := os.Stat(jpgA); err != nil {
		t.Fatal("old file must be kept")
	}
	// 幂等：第二轮 done 且零改写
	res2, err := r.RunBatch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res2.Processed != 0 || !res2.Done {
		t.Fatalf("second run = %+v, want empty done", res2)
	}
}

func TestRunBatchLimitAndResume(t *testing.T) {
	dir := t.TempDir()
	st := newFakeStore()
	for i := int64(1); i <= 5; i++ {
		p := filepath.Join(dir, "x", string(rune(96+i))+".jpg")
		writeFile(t, p, photoJPEG(t, 100, 80))
		st.add(i, p, "")
	}
	cfg := baseCfg(dir)
	cfg.BatchSize = 2
	r := New(cfg, st, nil, nil)
	res, err := r.RunBatch(context.Background())
	if err != nil || res.Processed != 2 || res.Done {
		t.Fatalf("first batch = %+v err=%v", res, err)
	}
	if st.watermark != 2 {
		t.Fatalf("watermark = %d, want 2", st.watermark)
	}
	res, err = r.RunBatch(context.Background())
	if err != nil || res.Processed != 2 || st.watermark != 4 {
		t.Fatalf("second batch = %+v wm=%d err=%v", res, st.watermark, err)
	}
	res, err = r.RunBatch(context.Background())
	if err != nil || res.Processed != 1 || !res.Done || st.watermark != 5 {
		t.Fatalf("third batch = %+v wm=%d err=%v", res, st.watermark, err)
	}
}
