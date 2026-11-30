package janitor

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFacetValues(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"动作,冒险", []string{"动作", "冒险"}},
		{"剧情, 剧情 ,悬疑", []string{"剧情", "悬疑"}},
		{"", nil},
		{" , ,", nil},
		{"A,,B,A", []string{"A", "B"}},
	}
	for _, c := range cases {
		got := facetValues(c.in)
		if len(got) != len(c.want) {
			t.Fatalf("facetValues(%q) = %v, want %v", c.in, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("facetValues(%q) = %v, want %v", c.in, got, c.want)
			}
		}
	}
	// 截断 200 字符（按 rune）
	long := ""
	for i := 0; i < 250; i++ {
		long += "x"
	}
	got := facetValues(long)
	if len([]rune(got[0])) != 200 {
		t.Fatalf("truncate: got %d runes", len([]rune(got[0])))
	}
}

func TestThumbDigest(t *testing.T) {
	if d := thumbDigest("abcdef0123456789_w320.jpg"); d != "abcdef0123456789" {
		t.Fatalf("got %q", d)
	}
	if d := thumbDigest("abcdef0123456789_w320_h640.jpg"); d != "abcdef0123456789" {
		t.Fatalf("got %q", d)
	}
	if d := thumbDigest("poster.jpg"); d != "" {
		t.Fatalf("got %q", d)
	}
	if d := thumbDigest("abcdef01_h100.png"); d != "abcdef01" {
		t.Fatalf("got %q", d)
	}
	if d := thumbDigest("abcdef01_x100.png"); d != "" {
		t.Fatalf("got %q", d)
	}
	if d := thumbDigest("abcdef01_w320"); d != "" {
		// 无扩展名（无点）→ 非缩略图
		t.Fatalf("got %q", d)
	}
}

func TestStripExtLast(t *testing.T) {
	if got := stripExtLast("a.b.jpg"); got != "a.b" {
		t.Fatalf("got %q", got)
	}
	if got := stripExtLast("noext"); got != "noext" {
		t.Fatalf("got %q", got)
	}
	if got := stripExtLast(".webp"); got != "" {
		t.Fatalf("got %q", got)
	}
}

func writeFile(t *testing.T, path string, size int, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if size > 0 {
		if _, err := f.Write(make([]byte, size)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestPruneSubtitleCache(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	// 过期（10 天前，上限 7 天）
	writeFile(t, filepath.Join(dir, "old.vtt"), 10, now.Add(-10*24*time.Hour))
	// 近期 4 个 + 子目录 1 个 = 5 个，上限 4 → 再删最旧 1 个
	for i, name := range []string{"a.vtt", "b.vtt", "c.vtt", "d.vtt"} {
		writeFile(t, filepath.Join(dir, name), 10,
			now.Add(-time.Duration(4-i)*time.Hour))
	}
	writeFile(t, filepath.Join(dir, "sub", "e.vtt"), 10, now.Add(-30*time.Minute))
	removed := pruneSubtitleCache(dir, 4, 7, now)
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	if _, err := os.Stat(filepath.Join(dir, "old.vtt")); !os.IsNotExist(err) {
		t.Fatal("old.vtt should be gone")
	}
	if _, err := os.Stat(filepath.Join(dir, "a.vtt")); !os.IsNotExist(err) {
		t.Fatal("a.vtt (oldest kept candidate) should be evicted by count")
	}
	if _, err := os.Stat(filepath.Join(dir, "sub", "e.vtt")); err != nil {
		t.Fatal("e.vtt should survive")
	}
}

func TestPruneTmdbCache(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	writeFile(t, filepath.Join(dir, "expired.json"), 100, now.Add(-40*24*time.Hour))
	writeFile(t, filepath.Join(dir, "fresh.json"), 100, now.Add(-time.Hour))
	writeFile(t, filepath.Join(dir, "orphan.tmp"), 100, now.Add(-2*time.Hour))
	writeFile(t, filepath.Join(dir, "young.tmp"), 100, now.Add(-10*time.Minute))
	expired, evicted := pruneTmdbCache(dir, true, 0, 30*86400, now)
	if expired != 1 || evicted != 0 {
		t.Fatalf("expired=%d evicted=%d, want 1/0", expired, evicted)
	}
	if _, err := os.Stat(filepath.Join(dir, "orphan.tmp")); !os.IsNotExist(err) {
		t.Fatal("orphan.tmp should be gone")
	}
	if _, err := os.Stat(filepath.Join(dir, "young.tmp")); err != nil {
		t.Fatal("young.tmp should survive")
	}
	// 容量淘汰：cap 1000，总量 1600（4 个 400），淘汰到 800 → 删 2 个最旧
	dir2 := t.TempDir()
	for i, name := range []string{"k1.json", "k2.json", "k3.json", "k4.json"} {
		writeFile(t, filepath.Join(dir2, name), 400,
			now.Add(-time.Duration(4-i)*time.Hour))
	}
	expired, evicted = pruneTmdbCache(dir2, true, 1000, 30*86400, now)
	if expired != 0 || evicted != 2 {
		t.Fatalf("expired=%d evicted=%d, want 0/2", expired, evicted)
	}
}

func TestURLDigestExt(t *testing.T) {
	digest, ext := urlDigestExt("https://example.com/a/b.JPG?x=1")
	if ext != ".jpg" || len(digest) != 24 {
		t.Fatalf("digest=%q ext=%q", digest, ext)
	}
	_, ext = urlDigestExt("https://example.com/a/b.tiff")
	if ext != ".jpg" {
		t.Fatalf("ext=%q, want .jpg fallback", ext)
	}
	_, ext = urlDigestExt("https://example.com/a/b.webp")
	if ext != ".webp" {
		t.Fatalf("ext=%q", ext)
	}
}

func TestIsCachedPath(t *testing.T) {
	root := "/data/images"
	if !isCachedPath("/data/images/ab/x.jpg", root) {
		t.Fatal("inside should be cached")
	}
	if isCachedPath("/data/images2/x.jpg", root) {
		t.Fatal("sibling prefix must not match")
	}
	if isCachedPath("https://example.com/x.jpg", root) {
		t.Fatal("http must not be cached")
	}
	if isCachedPath("", root) {
		t.Fatal("empty must not be cached")
	}
}
