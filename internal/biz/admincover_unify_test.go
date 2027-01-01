package biz

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// TestValidateCoverTemplateUnify 封面版式一致化（2027-01-01）：
// collage 与旧三样式名都归一为 collage；空/未知仍 400。
func TestValidateCoverTemplateUnify(t *testing.T) {
	for _, in := range []string{"collage", "poster", "visual", "filmstrip", " poster "} {
		got, herr := validateCoverTemplate(&in)
		if herr != nil || got != "collage" {
			t.Errorf("validateCoverTemplate(%q) = %q, %v; want collage, nil", in, got, herr)
		}
	}
	for _, in := range []string{"", "  ", "bogus"} {
		got, herr := validateCoverTemplate(&in)
		if herr == nil || herr.Status != http.StatusBadRequest || got != "" {
			t.Errorf("validateCoverTemplate(%q) = %q, %+v; want 400", in, got, herr)
		}
	}
	if _, herr := validateCoverTemplate(nil); herr == nil || herr.Status != http.StatusBadRequest {
		t.Errorf("validateCoverTemplate(nil) herr = %+v; want 400", herr)
	}
	if len(coverTemplates) != 1 || coverTemplates[0] != "collage" {
		t.Errorf("coverTemplates = %v, want [collage]", coverTemplates)
	}
}

// TestParseLibraryWriteCoverTemplateNormalize 库保存路径（create /
// update 共用 parseLibraryWrite）写入时旧三名归一 collage、空保持空。
func TestParseLibraryWriteCoverTemplateNormalize(t *testing.T) {
	parse := func(v any) *libraryWriteInput {
		obj := newPyObj()
		obj.Set("cover_template", v)
		in, ok := parseLibraryWrite(httptest.NewRecorder(), obj, false)
		if !ok {
			t.Fatalf("parseLibraryWrite(%v) not ok", v)
		}
		return in
	}
	for _, old := range []string{"poster", "visual", "filmstrip", "collage"} {
		in := parse(old)
		if in.coverTemplate == nil || *in.coverTemplate != "collage" {
			t.Errorf("cover_template=%q parsed as %v, want collage", old, in.coverTemplate)
		}
	}
	if in := parse(""); in.coverTemplate == nil || *in.coverTemplate != "" {
		t.Errorf("empty cover_template parsed as %v, want empty (disabled)", in.coverTemplate)
	}
}

// TestCleanupOldCoverDeletesRealFile cleanupOldCover 必须真删
// library-covers 下的旧文件（旧 enrich.LocalPath 哈希口径几乎永不
// 命中，旧图只堆不删）。
func TestCleanupOldCoverDeletesRealFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EMBY_IMAGE_DIR", dir)
	rel := "library-covers/guid-a.old12345.webp"
	abs := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	cleanupOldCover(&rel)
	if _, err := os.Stat(abs); !os.IsNotExist(err) {
		t.Errorf("old cover file must be deleted, stat err = %v", err)
	}
	// nil / 空 / 不存在不 panic。
	cleanupOldCover(nil)
	empty := ""
	cleanupOldCover(&empty)
	missing := "library-covers/nope.webp"
	cleanupOldCover(&missing)
}
