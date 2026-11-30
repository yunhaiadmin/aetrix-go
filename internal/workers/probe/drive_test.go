package probe

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeDriveAuth 脚本化假凭据层：按 folder id 返回固定目录树。
type fakeDriveAuth struct {
	tree         map[string][]map[string]any
	refreshCalls int
	failFirst401 bool
	apiCalls     int
}

func fileEntry(id, name string, dir bool) map[string]any {
	mime := "video/x-matroska"
	if dir {
		mime = driveFolderMIME
	}
	return map[string]any{
		"id": id, "name": name, "mimeType": mime,
		"size": "123", "modifiedTime": "2024-01-01T00:00:00.000Z",
		"md5Checksum": "abc", "trashed": false,
	}
}

func newFakeDriveAuth() *fakeDriveAuth {
	return &fakeDriveAuth{tree: map[string][]map[string]any{
		"D1": {
			fileEntry("F1", "Season 1", true),
			fileEntry("M1", "movie.mkv", false),
			fileEntry("DUP1", "Dup", true),
			fileEntry("DUP2", "Dup", true),
		},
		"F1":   {fileEntry("E1", "ep1.mkv", false)},
		"DUP1": {},
		"DUP2": {fileEntry("T1", "target.mkv", false)},
	}}
}

func (f *fakeDriveAuth) TokenForDrive(context.Context, string, bool) (string, error) {
	return "tok-personal", nil
}
func (f *fakeDriveAuth) NextSharedSA(context.Context) (DriveSA, bool) {
	return DriveSA{Email: "sa@example.com", Ref: "sa1"}, true
}
func (f *fakeDriveAuth) SAToken(context.Context, DriveSA, float64) string { return "tok1" }
func (f *fakeDriveAuth) RefreshSAToken(context.Context, DriveSA, float64) string {
	f.refreshCalls++
	return "tok2"
}
func (f *fakeDriveAuth) BearerToken(context.Context, string) string { return "tok1" }
func (f *fakeDriveAuth) Headers(context.Context, string, string) map[string]string {
	return map[string]string{"Authorization": "Bearer tok1"}
}
func (f *fakeDriveAuth) APIGet(_ context.Context, token, rawURL string, params map[string]string) (map[string]any, int, error) {
	f.apiCalls++
	if f.failFirst401 && f.apiCalls == 1 {
		return nil, 401, &DrivePermissionError{Msg: "unauthorized"}
	}
	q := params["q"]
	folderID := strings.TrimSuffix(strings.TrimPrefix(q, "'"), "' in parents and trashed = false")
	files := f.tree[folderID]
	out := make([]any, len(files))
	for i, fe := range files {
		out[i] = fe
	}
	return map[string]any{"files": out}, 200, nil
}

func newDriveTestProvider(t *testing.T, auth DriveAuth) *driveProvider {
	t.Helper()
	cfg := Config{DriveAuth: auth, HTTPTimeoutSec: 5}
	p, err := newDriveProvider(&MountRow{Path: "drive:D1"}, cfg)
	if err != nil {
		t.Fatalf("newDriveProvider: %v", err)
	}
	dp, ok := p.(*driveProvider)
	if !ok {
		t.Fatalf("provider type %T", p)
	}
	return dp
}

func TestDriveProviderDeferredWithoutAuth(t *testing.T) {
	_, err := newDriveProvider(&MountRow{Path: "drive:D1"}, Config{})
	if !errors.Is(err, ErrProviderDeferred) {
		t.Fatalf("err = %v", err)
	}
}

func TestDriveListDirAndPlayTarget(t *testing.T) {
	ctx := context.Background()
	p := newDriveTestProvider(t, newFakeDriveAuth())
	entries, err := p.listDir(ctx, "/")
	if err != nil {
		t.Fatalf("listDir: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("entries = %+v", entries)
	}
	// 目录在前、同名按返回序、文件在后
	if entries[0].Name != "Dup" || entries[0].EntryID != "DUP1" || entries[0].FileID != "" {
		t.Fatalf("entry0 = %+v", entries[0])
	}
	if entries[3].Name != "movie.mkv" || entries[3].FileID != "M1" || entries[3].EntryID != "" {
		t.Fatalf("entry3 = %+v", entries[3])
	}
	target, err := p.ResolvePlayTarget(ctx, "/movie.mkv")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	wantURL := "https://drive.usercontent.google.com/download?id=M1&export=download&confirm=t"
	if target.Value != wantURL {
		t.Fatalf("url = %q", target.Value)
	}
	if target.Headers["Authorization"] != "Bearer tok1" {
		t.Fatalf("headers = %v", target.Headers)
	}
	// 嵌套路径
	target2, err := p.ResolvePlayTarget(ctx, "/Season 1/ep1.mkv")
	if err != nil || !strings.Contains(target2.Value, "id=E1") {
		t.Fatalf("nested = %v %v", target2, err)
	}
}

func TestDriveFindFileBacktracksSameNameFolders(t *testing.T) {
	ctx := context.Background()
	p := newDriveTestProvider(t, newFakeDriveAuth())
	target, err := p.ResolvePlayTarget(ctx, "/Dup/target.mkv")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !strings.Contains(target.Value, "id=T1") {
		t.Fatalf("url = %q (must backtrack from empty DUP1 to DUP2)", target.Value)
	}
}

func TestDriveMissingFile(t *testing.T) {
	ctx := context.Background()
	p := newDriveTestProvider(t, newFakeDriveAuth())
	_, err := p.ResolvePlayTarget(ctx, "/nope.mkv")
	var mErr *MountError
	if !errors.As(err, &mErr) || !strings.Contains(mErr.Msg, "找不到文件") {
		t.Fatalf("err = %v", err)
	}
}

func TestDriveList401RefreshSameSA(t *testing.T) {
	ctx := context.Background()
	fake := newFakeDriveAuth()
	fake.failFirst401 = true
	p := newDriveTestProvider(t, fake)
	entries, err := p.listDir(ctx, "/")
	if err != nil {
		t.Fatalf("listDir after 401 refresh: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("entries = %d", len(entries))
	}
	if fake.refreshCalls != 1 {
		t.Fatalf("refreshCalls = %d, want 1 (same-SA refresh)", fake.refreshCalls)
	}
}

func TestAttachDriveAuthD3(t *testing.T) {
	cfg := Config{DriveAuth: newFakeDriveAuth()}
	ctx := context.Background()
	t1 := attachDriveAuth(ctx, cfg, &PlayTarget{Kind: "url", Value: "https://drive.usercontent.google.com/download?id=X&export=download&confirm=t"})
	if t1.Headers["Authorization"] != "Bearer tok1" {
		t.Fatalf("drive strm target must carry auth headers: %v", t1.Headers)
	}
	t2 := attachDriveAuth(ctx, cfg, &PlayTarget{Kind: "url", Value: "https://example.com/video.mp4"})
	if len(t2.Headers) != 0 {
		t.Fatalf("non-drive target must stay clean: %v", t2.Headers)
	}
	t3 := attachDriveAuth(ctx, Config{}, &PlayTarget{Kind: "url", Value: "https://drive.usercontent.google.com/download?id=X"})
	if len(t3.Headers) != 0 {
		t.Fatalf("no auth layer must stay clean: %v", t3.Headers)
	}
}
