package covermirror

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type fakeStore struct {
	rows     []Row
	claimErr error
	proc     map[string]string
	procErr  error
}

func (f *fakeStore) ClaimDueRows(ctx context.Context, limit int) ([]Row, error) {
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	if limit < len(f.rows) {
		return f.rows[:limit], nil
	}
	return f.rows, nil
}

func (f *fakeStore) ProcessRow(ctx context.Context, row Row) (string, error) {
	if f.procErr != nil {
		return "", f.procErr
	}
	if o, ok := f.proc[row.SourceHash]; ok {
		return o, nil
	}
	return "success", nil
}

func TestRunnerDisabled(t *testing.T) {
	s := &fakeStore{rows: []Row{{SourceHash: "a"}}}
	r := New(Config{Enabled: false}, s, nil)
	res, err := r.RunBatch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Claimed != 0 {
		t.Fatalf("disabled should claim nothing: %+v", res)
	}
}

func TestRunnerOutcomes(t *testing.T) {
	s := &fakeStore{
		rows: []Row{{SourceHash: "a"}, {SourceHash: "b"}, {SourceHash: "c"}},
		proc: map[string]string{"a": "success", "b": "failed", "c": "skipped"},
	}
	r := New(Config{Enabled: true, Concurrency: 2}, s, nil)
	res, err := r.RunBatch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Claimed != 3 || res.Success != 1 || res.Failed != 1 || res.Skipped != 1 {
		t.Fatalf("res: %+v", res)
	}
}

func TestSourceHash(t *testing.T) {
	// 远端 URL 指纹只认 URL 本身。
	h1 := SourceHash("https://example.com/a.jpg", "")
	h2 := SourceHash("https://example.com/a.jpg", "")
	h3 := SourceHash("https://example.com/b.jpg", "")
	if h1 != h2 || h1 == h3 || len(h1) != 64 {
		t.Fatalf("url hash: %q %q %q", h1, h2, h3)
	}
	// 本地文件指纹认大小+mtime。
	dir := t.TempDir()
	p := filepath.Join(dir, "c.jpg")
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	h4 := SourceHash("https://example.com/a.jpg", p)
	if h4 == h1 {
		t.Fatal("local fingerprint should differ from url fingerprint")
	}
}

func TestIsMirrorable(t *testing.T) {
	if !IsMirrorable("render", "https://x/y.jpg", false) {
		t.Fatal("render should be mirrorable")
	}
	if !IsMirrorable("collage", "/emby/Items/g/Images/Primary", false) {
		t.Fatal("collage should be mirrorable")
	}
	if IsMirrorable("borrow", "https://x/y.jpg", false) {
		t.Fatal("borrow without sub-switch should not be mirrorable")
	}
	if !IsMirrorable("borrow", "https://x/y.jpg", true) {
		t.Fatal("borrow with sub-switch should be mirrorable")
	}
	if IsMirrorable("borrow", "/emby/Items/g/Images/Primary", true) {
		t.Fatal("borrow of Images route should not be mirrorable")
	}
	if IsMirrorable("svg", "https://x/y.svg", false) || IsMirrorable("none", "https://x/y", false) {
		t.Fatal("svg/none should never be mirrorable")
	}
}

func TestSniffExt(t *testing.T) {
	cases := map[string][]byte{
		".jpg":  {0xff, 0xd8, 0xff, 0xe0},
		".png":  {0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'},
		".webp": []byte("RIFFxxxxWEBP"),
		".gif":  []byte("GIF89a"),
	}
	for want, data := range cases {
		if got := SniffExt(data); got != want {
			t.Fatalf("sniff %q: got %q", want, got)
		}
	}
	if SniffExt([]byte("hello")) != "" {
		t.Fatal("unknown header should sniff empty")
	}
}

func TestExtFor(t *testing.T) {
	if got := ExtFor([]byte("x"), "", "/a/b.PNG"); got != ".png" {
		t.Fatalf("local ext: %q", got)
	}
	if got := ExtFor([]byte("x"), "image/webp; charset=utf-8", ""); got != ".webp" {
		t.Fatalf("content-type ext: %q", got)
	}
	if got := ExtFor([]byte{0xff, 0xd8, 0xff}, "", ""); got != ".jpg" {
		t.Fatalf("sniff ext: %q", got)
	}
	if got := ExtFor([]byte("hello"), "", ""); got != "" {
		t.Fatalf("unknown ext: %q", got)
	}
}

func TestBackoffSec(t *testing.T) {
	if BackoffSec(1) != 60 || BackoffSec(2) != 120 || BackoffSec(3) != 240 {
		t.Fatalf("backoff: %d %d %d", BackoffSec(1), BackoffSec(2), BackoffSec(3))
	}
	if BackoffSec(100) != 3600 {
		t.Fatalf("backoff cap: %d", BackoffSec(100))
	}
}

func TestImagesRouteGUID(t *testing.T) {
	if g := ImagesRouteGUID("/emby/Items/abc123/Images/Primary"); g != "abc123" {
		t.Fatalf("guid: %q", g)
	}
	if g := ImagesRouteGUID("https://x/y.jpg"); g != "" {
		t.Fatalf("non-route guid: %q", g)
	}
}

var errBoom = errors.New("boom")

func TestRunnerClaimErrorSwallowed(t *testing.T) {
	s := &fakeStore{claimErr: errBoom}
	r := New(Config{Enabled: true}, s, nil)
	if _, err := r.RunBatch(t.Context()); err != nil {
		t.Fatalf("RunBatch should swallow error: %v", err)
	}
}
