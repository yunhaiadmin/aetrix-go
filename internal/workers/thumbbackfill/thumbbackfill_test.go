package thumbbackfill

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// fakeStore 是 Store 的内存实现。
type fakeStore struct {
	items     map[int64]*ItemRow
	watermark int64
	scanning  bool
	fetches   int
	saves     int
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

func (f *fakeStore) SaveWatermark(ctx context.Context, watermark int64) error {
	f.saves++
	f.watermark = watermark
	return nil
}

func testCfg(dir string) Config {
	return Config{
		LocalizeEnabled: true,
		ImageDir:        dir,
		Widths:          []int{160, 320, 600, 640, 1280},
		MaxDim:          4096,
		MaxPixels:       25_000_000,
		Concurrency:     4,
		BatchSize:       200,
		MaxSeconds:      240,
		PollSeconds:     600,
		ForegroundSec:   0, // 单测关前台闸（无 Redis）
	}
}

func TestRunBatchGates(t *testing.T) {
	dir := t.TempDir()
	st := newFakeStore()
	st.add(1, filepath.Join(dir, "a.jpg"), "")
	writeFile(t, filepath.Join(dir, "a.jpg"), photoJPEG(t, 120, 90))

	cfg := testCfg(dir)
	cfg.LocalizeEnabled = false
	r := New(cfg, st, nil, nil)
	res, err := r.RunBatch(context.Background())
	if err != nil || res.Processed != 0 || st.fetches != 0 {
		t.Fatalf("gate off should be no-op: %+v err=%v fetches=%d", res, err, st.fetches)
	}

	cfg = testCfg(dir)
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
	outside := filepath.Join(os.TempDir(), "thumb-outside-test-y.jpg")
	writeFile(t, jpgA, photoJPEG(t, 480, 320))
	writeFile(t, jpgB, photoJPEG(t, 640, 360))
	// WebP 源：用 Go 的 webp 编码器现场编一份
	writeFile(t, webpP, encodeWebP(t, 300, 200))
	writeFile(t, outside, photoJPEG(t, 320, 200))
	defer os.Remove(outside)

	st := newFakeStore()
	st.add(1, jpgA, "")              // 可转（w160/320）
	st.add(2, jpgA, "")              // 与 1 共用同图 → 同样 generated
	st.add(3, "", jpgB)              // backdrop 可转（w160/320/600）
	st.add(4, missing, "")           // 文件缺失 → skipped
	st.add(5, webpP, "")             // WebP 源 → 可转 w160
	st.add(6, "https://x/y.jpg", "") // 远程路径 → skipped
	st.add(7, outside, "")           // 图床外 → skipped
	st.add(8, "", "")                // 无图 → skipped

	r := New(testCfg(dir), st, nil, nil)
	res, err := r.RunBatch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Processed != 8 || res.Generated != 4 || res.Skipped != 4 || !res.Done {
		t.Fatalf("result = %+v, want processed=8 generated=4 skipped=4 done", res)
	}
	if st.watermark != 8 {
		t.Fatalf("watermark = %d, want 8", st.watermark)
	}
	// 变体文件集：a → w160/w320；b → w160/w320/w600；d → w160
	for _, want := range []string{"a_w160.jpg", "a_w320.jpg", "b_w160.jpg", "b_w320.jpg", "b_w600.jpg", "d_w160.jpg"} {
		if fi, err := os.Stat(filepath.Join(dir, want)); err != nil || fi.Size() == 0 {
			t.Fatalf("missing variant %s: %v", want, err)
		}
	}
	// 不该出现的变体：已够小档位不生成
	for _, no := range []string{"a_w600.jpg", "a_w640.jpg", "a_w1280.jpg", "d_w320.jpg"} {
		if _, err := os.Stat(filepath.Join(dir, no)); err == nil {
			t.Fatalf("unexpected variant %s", no)
		}
	}
	// 幂等：第二轮 done 且零改写（变体已存在即复用，不重编）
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
		writeFile(t, p, photoJPEG(t, 200, 150))
		st.add(i, p, "")
	}
	cfg := testCfg(dir)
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

func TestConfigFromEnv(t *testing.T) {
	// 仅验默认档位与钳制；环境变量注入走 config 包已有测试覆盖
	cfg := ConfigFromEnv(mustConfig(t, map[string]string{
		"EMBY_LOCALIZE_IMAGES": "1",
		"EMBY_IMAGE_DIR":       "/data/images",
		"EMBY_THUMB_WIDTHS":    "100,abc,0,99999,100",
	}))
	if !cfg.LocalizeEnabled {
		t.Fatal("LocalizeEnabled should be true")
	}
	if cfg.ImageDir != "/data/images" {
		t.Fatalf("ImageDir = %q", cfg.ImageDir)
	}
	if len(cfg.Widths) != 1 || cfg.Widths[0] != 100 {
		t.Fatalf("Widths = %v, want [100]", cfg.Widths)
	}
	if cfg.BatchSize != 200 || cfg.MaxSeconds != 240 || cfg.PollSeconds != 600 || cfg.Concurrency != 4 {
		t.Fatalf("defaults wrong: %+v", cfg)
	}
}
