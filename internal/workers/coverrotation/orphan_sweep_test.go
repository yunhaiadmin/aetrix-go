package coverrotation

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSweepOrphanLibraryCovers 孤儿清扫口径：被 cover_path 引用的
// 保留、未引用且 mtime 超过 1 小时的删除、未引用但新近落盘的保留
// （防与手动生成竞态）、子目录不动。
func TestSweepOrphanLibraryCovers(t *testing.T) {
	dir := t.TempDir()
	covers := filepath.Join(dir, "library-covers")
	if err := os.MkdirAll(filepath.Join(covers, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.Local)
	old := now.Add(-2 * time.Hour)
	write := func(name string, mtime time.Time) string {
		p := filepath.Join(covers, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	referenced := write("guid-a.aaa11111.webp", old)
	orphanOld := write("guid-a.old22222.webp", old)
	orphanFresh := write("guid-b.new33333.webp", now.Add(-10*time.Minute))
	uploaded := write("guid-c.jpg", old)
	subFile := filepath.Join(covers, "sub", "keep.webp")
	if err := os.WriteFile(subFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(subFile, old, old); err != nil {
		t.Fatal(err)
	}

	libs := []Library{
		{ID: 1, GUID: "guid-a", CoverPath: sp("library-covers/guid-a.aaa11111.webp")},
		{ID: 2, GUID: "guid-c", CoverPath: sp("library-covers/guid-c.jpg")},
		{ID: 3, GUID: "guid-d"}, // 无封面
	}
	removed, err := sweepOrphanLibraryCovers(dir, libs, now)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (only the old orphan)", removed)
	}
	for _, p := range []string{referenced, orphanFresh, uploaded, subFile} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("file %s must be kept: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(orphanOld); !os.IsNotExist(err) {
		t.Errorf("old orphan must be deleted, stat err = %v", err)
	}

	// 目录不存在视为无事可做，不报错。
	if removed, err := sweepOrphanLibraryCovers(filepath.Join(dir, "nope"), libs, now); err != nil || removed != 0 {
		t.Errorf("missing dir: removed=%d err=%v, want 0/nil", removed, err)
	}
}
