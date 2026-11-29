package relay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testHotCache(t *testing.T, mutate func(*Config)) *HotCache {
	t.Helper()
	cfg := Config{
		HotCacheEnabled:        true,
		HotCacheDir:            t.TempDir(),
		HotCacheMinFreeBytes:   0,
		HotCachePartialEnabled: true,
		PrefetchBytes:          0, // 预读关掉，命中行为只由写穿决定
		PrefetchFetchBytes:     SegmentSize,
		PrefetchConcurrency:    2,
		WarmupBytes:            0,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return NewHotCache(cfg, MapStore{hotCacheMaxBytesConfigKey: "1073741824"})
}

func TestParseRangeTable(t *testing.T) {
	const total = 3670016
	cases := []struct {
		header     string
		start, end int64
		ok         bool
	}{
		{"", 0, total - 1, true},
		{"bytes=0-1048575", 0, 1048575, true},
		{"bytes=1048576-", 1048576, total - 1, true},
		{"bytes=-1000", total - 1000, total - 1, true},
		{"bytes=-99999999", 0, total - 1, true},  // 后缀超总长钳到 0
		{"bytes=0-99999999", 0, total - 1, true}, // end 钳到 total-1
		{"bytes=3670016-", 0, 0, false},          // start >= total
		{"bytes=100-50", 0, 0, false},            // end < start
		{"bytes=0-100,200-300", 0, 0, false},     // 多段不认
		{"bytes=abc-def", 0, 0, false},           // 非数字
		{"bytes=-0", 0, 0, false},                // 后缀 0
		{"bytes=-", 0, 0, false},                 // 两边都空
		{"items=0-100", 0, 0, false},             // 非 bytes 单位
		{"BYTES=10-20", 10, 20, true},            // 单位大小写不敏感
		{"bytes= 10 - 20 ", 10, 20, true},        // 空白容忍（Python strip/int）
		{"bytes=10-20-30", 0, 0, false},          // 横杠数 != 1
	}
	for _, c := range cases {
		start, end, ok := ParseRange(c.header, total)
		if ok != c.ok || (ok && (start != c.start || end != c.end)) {
			t.Errorf("ParseRange(%q) = (%d,%d,%v), want (%d,%d,%v)",
				c.header, start, end, ok, c.start, c.end, c.ok)
		}
	}
	if _, _, ok := ParseRange("bytes=0-1", 0); ok {
		t.Error("total<=0 must fail")
	}
}

func TestRangeIsSuffix(t *testing.T) {
	cases := map[string]bool{
		"bytes=-100":   true,
		"bytes=0-100":  false,
		"bytes=100-":   false,
		"":             false,
		"bytes=-100,5": false,
		"items=-5":     false,
		"bytes=-":      false,
	}
	for in, want := range cases {
		if got := RangeIsSuffix(in); got != want {
			t.Errorf("RangeIsSuffix(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestSegmentExpectedLen(t *testing.T) {
	const total = 3670016
	want := []int64{1048576, 1048576, 1048576, 524288, 0}
	for idx, w := range want {
		if got := SegmentExpectedLen(total, int64(idx)); got != w {
			t.Errorf("SegmentExpectedLen(%d) = %d, want %d", idx, got, w)
		}
	}
}

func TestHotCacheWriteReadRoundtrip(t *testing.T) {
	h := testHotCache(t, nil)
	const identity = "mount:file-1"
	total := int64(2*SegmentSize + 100)
	meta := h.NoteValidators(identity, total, "etag-1", "", "video/mp4")
	if meta == nil {
		t.Fatal("NoteValidators returned nil")
	}
	seg0 := make([]byte, SegmentSize)
	seg1 := make([]byte, SegmentSize)
	for i := range seg0 {
		seg0[i] = byte(i % 251)
		seg1[i] = byte((i + 7) % 251)
	}
	gen := h.CurrentGeneration(identity)
	if !h.SubmitSegment(identity, 0, seg0, total, gen) {
		t.Fatal("submit seg0 rejected")
	}
	if !h.SubmitSegment(identity, 1, seg1, total, gen) {
		t.Fatal("submit seg1 rejected")
	}
	h.FlushWrites()
	if !h.SegmentPresent(identity, meta, 0) || !h.SegmentPresent(identity, meta, 1) {
		t.Fatal("segments not present after flush")
	}
	// 长度不符的段不许投递。
	if h.SubmitSegment(identity, 2, make([]byte, 50), total, gen) {
		t.Error("short segment accepted")
	}
	// 整段打开读回校验。
	reader := h.OpenSegments(identity, meta, 10, SegmentSize+20)
	if reader == nil {
		t.Fatal("OpenSegments nil")
	}
	buf := make([]byte, SegmentSize+11)
	n := 0
	for n < len(buf) {
		m, err := reader.Read(buf[n:])
		n += m
		if err != nil {
			break
		}
	}
	_ = reader.Close()
	if n != len(buf) || buf[0] != seg0[10] || buf[SegmentSize-10] != seg1[0] {
		t.Errorf("readback mismatch n=%d", n)
	}
	// 缺尾段时整段打开失败。
	if r := h.OpenSegments(identity, meta, 0, total-1); r != nil {
		t.Error("OpenSegments should fail when tail segment missing")
		_ = r.Close()
	}
}

func TestHotCacheValidatorsInvalidate(t *testing.T) {
	h := testHotCache(t, nil)
	const identity = "drive:1:f"
	total := int64(SegmentSize)
	h.NoteValidators(identity, total, "etag-a", "", "")
	gen := h.CurrentGeneration(identity)
	data := make([]byte, SegmentSize)
	if !h.SubmitSegment(identity, 0, data, total, gen) {
		t.Fatal("submit rejected")
	}
	h.FlushWrites()
	// 同校验器：原样返回、段保留。
	meta := h.NoteValidators(identity, total, "etag-a", "", "")
	if meta == nil || !h.SegmentPresent(identity, meta, 0) {
		t.Fatal("same validators should keep segment")
	}
	// etag 变了：整身份失效。
	h.NoteValidators(identity, total, "etag-b", "", "")
	if h.SegmentPresent(identity, &Meta{TotalSize: total}, 0) {
		t.Error("etag change must invalidate segments")
	}
	// 总长变了：同样失效。
	h.NoteValidators(identity, total, "etag-b", "", "")
	gen = h.CurrentGeneration(identity)
	_ = h.SubmitSegment(identity, 0, data, total, gen)
	h.FlushWrites()
	h.NoteValidators(identity, total*2, "etag-b", "", "")
	if h.SegmentPresent(identity, &Meta{TotalSize: total}, 0) {
		t.Error("size change must invalidate segments")
	}
	// 旧代际的迟到写入必须被丢弃。
	h.NoteValidators(identity, total, "etag-c", "", "")
	oldGen := h.CurrentGeneration(identity)
	h.Invalidate(identity)
	if h.SubmitSegment(identity, 0, data, total, oldGen) {
		h.FlushWrites()
		if h.SegmentPresent(identity, &Meta{TotalSize: total}, 0) {
			t.Error("stale-generation segment was written")
		}
	}
}

func TestHotCachePartialPrefix(t *testing.T) {
	h := testHotCache(t, nil)
	const identity = "mount:partial"
	total := int64(3 * SegmentSize)
	meta := h.NoteValidators(identity, total, "", "", "")
	gen := h.CurrentGeneration(identity)
	seg := make([]byte, SegmentSize)
	_ = h.SubmitSegment(identity, 0, seg, total, gen)
	h.FlushWrites()
	reader, coveredEnd := h.OpenCoveredPrefix(identity, meta, 0, total-1)
	if reader == nil {
		t.Fatal("prefix should open with first segment present")
	}
	_ = reader.Close()
	if coveredEnd != SegmentSize-1 {
		t.Errorf("coveredEnd = %d, want %d", coveredEnd, SegmentSize-1)
	}
	// 起始段缺失 → nil。
	reader2, _ := h.OpenCoveredPrefix(identity, meta, SegmentSize, total-1)
	if reader2 != nil {
		t.Error("prefix must fail when first segment missing")
		_ = reader2.Close()
	}
}

func TestHotCacheEviction(t *testing.T) {
	// 容量 2.5 段：写满 4 段后应淘汰到 95% 以下、最旧先走。
	h := NewHotCache(Config{
		HotCacheEnabled: true, HotCacheDir: t.TempDir(),
		HotCachePartialEnabled: true, PrefetchFetchBytes: SegmentSize, PrefetchConcurrency: 1,
	}, MapStore{hotCacheMaxBytesConfigKey: "2621440"}) // 2.5MiB
	const identity = "mount:evict"
	total := int64(4 * SegmentSize)
	meta := h.NoteValidators(identity, total, "", "", "")
	gen := h.CurrentGeneration(identity)
	data := make([]byte, SegmentSize)
	for idx := int64(0); idx < 4; idx++ {
		if !h.SubmitSegment(identity, idx, data, total, gen) {
			t.Fatalf("submit %d rejected", idx)
		}
		h.FlushWrites()
		// 拉开 mtime 顺序，保证淘汰顺序确定。
		p := h.segmentPath(identity, idx)
		old := time.Now().Add(time.Duration(idx-10) * time.Minute)
		_ = os.Chtimes(p, old, old)
	}
	st := h.Stats()
	if st.SegmentsEvicted == 0 {
		t.Fatal("no eviction happened")
	}
	if h.currentTotalBytes() > 2621440*95/100 {
		t.Errorf("total after evict = %d, want <= %d", h.currentTotalBytes(), 2621440*95/100)
	}
	if h.SegmentPresent(identity, meta, 0) {
		t.Error("oldest segment should be evicted first")
	}
	if !h.SegmentPresent(identity, meta, 3) {
		t.Error("newest segment should survive")
	}
}

func TestHotCacheMinFreeGuard(t *testing.T) {
	h := testHotCache(t, func(c *Config) {
		c.HotCacheMinFreeBytes = 1 << 62 // 不可能满足的护栏
	})
	const identity = "mount:guard"
	total := int64(SegmentSize)
	h.NoteValidators(identity, total, "", "", "")
	gen := h.CurrentGeneration(identity)
	if h.SubmitSegment(identity, 0, make([]byte, SegmentSize), total, gen) {
		t.Error("submit must be dropped by min-free guard")
	}
	if h.Stats().SegmentsDropped != 1 {
		t.Errorf("dropped = %d, want 1", h.Stats().SegmentsDropped)
	}
}

func TestHotCacheMaxBytesZeroDisables(t *testing.T) {
	h := NewHotCache(Config{
		HotCacheEnabled: true, HotCacheDir: t.TempDir(),
		PrefetchFetchBytes: SegmentSize, PrefetchConcurrency: 1,
	}, MapStore{hotCacheMaxBytesConfigKey: "0"})
	if h.MaxBytes() != 0 {
		t.Fatal("max bytes should be 0")
	}
	if meta := h.NoteValidators("mount:x", SegmentSize, "", "", ""); meta != nil {
		t.Error("NoteValidators must be nil when capacity is 0")
	}
	if h.SubmitSegment("mount:x", 0, make([]byte, SegmentSize), SegmentSize, 0) {
		t.Error("submit must fail when capacity is 0")
	}
}

func TestMetaJSONShape(t *testing.T) {
	h := testHotCache(t, nil)
	h.NoteValidators("mount:shape", 12345, "e1", "lm1", "video/mp4")
	raw, err := os.ReadFile(filepath.Join(h.identityDir("mount:shape"), "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"identity"`, `"total_size"`, `"etag"`, `"last_modified"`, `"content_type"`, `"updated_at"`} {
		if !strings.Contains(string(raw), key) {
			t.Errorf("meta.json missing key %s: %s", key, raw)
		}
	}
	meta := h.GetMeta("mount:shape")
	if meta == nil || meta.TotalSize != 12345 || meta.ETag == nil || *meta.ETag != "e1" {
		t.Errorf("meta roundtrip: %+v", meta)
	}
}
