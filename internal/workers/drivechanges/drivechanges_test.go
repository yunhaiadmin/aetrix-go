package drivechanges

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
)

// ---- 假依赖 ----

type fakeStore struct {
	tokens    map[string]string
	prefixes  []DrivePrefix
	fsMap     map[LibSub]string
	items     []VisibleItem
	markedIDs []int64
	chaseRows []ChaseRunRow
	heartbeat string
}

func (s *fakeStore) GetPageToken(_ context.Context, driveID string) (string, error) {
	return s.tokens[driveID], nil
}

func (s *fakeStore) SavePageToken(_ context.Context, driveID, token string) error {
	s.tokens[driveID] = token
	return nil
}

func (s *fakeStore) WriteHeartbeat(_ context.Context, payload string) error {
	s.heartbeat = payload
	return nil
}

func (s *fakeStore) LibraryDrivePrefixes(context.Context, []driveauth.DriveRemote) []DrivePrefix {
	return s.prefixes
}

func (s *fakeStore) LibraryFSPrefixes(context.Context) map[LibSub]string { return s.fsMap }

func (s *fakeStore) VisibleItems(_ context.Context, fileIDs []string, libIDs []int64) ([]VisibleItem, error) {
	want := map[string]bool{}
	for _, id := range fileIDs {
		want[id] = true
	}
	libOK := map[int64]bool{}
	for _, id := range libIDs {
		libOK[id] = true
	}
	var out []VisibleItem
	for _, it := range s.items {
		if want[it.DriveFileID] && libOK[it.LibraryID] {
			out = append(out, it)
		}
	}
	return out, nil
}

func (s *fakeStore) MarkItemsDeleted(_ context.Context, ids []int64, _ time.Time) (int, error) {
	s.markedIDs = append(s.markedIDs, ids...)
	return len(ids), nil
}

func (s *fakeStore) LibraryExists(_ context.Context, libID int64) (bool, error) {
	return libID > 0, nil
}

func (s *fakeStore) InsertChaseRun(_ context.Context, row ChaseRunRow) error {
	s.chaseRows = append(s.chaseRows, row)
	return nil
}

type fakeDrive struct {
	token    string
	handlers map[string]func(params map[string]string) (map[string]any, error)
	mu       sync.Mutex
	calls    []string
}

func (d *fakeDrive) TokenForDrive(_ context.Context, driveID string, _ bool) (string, error) {
	return d.token, nil
}

func (d *fakeDrive) SACount() int { return 3 }

func (d *fakeDrive) APIGet(_ context.Context, _ string, rawURL string, params map[string]string) (map[string]any, int, error) {
	key := rawURL
	if strings.Contains(rawURL, "/changes/startPageToken") {
		key = "start:" + params["driveId"] + params["spaces"]
	} else if strings.Contains(rawURL, "/changes") {
		key = "list:" + params["driveId"] + params["spaces"] + ":" + params["pageToken"]
	} else if strings.Contains(rawURL, "/files/") {
		key = "file:" + rawURL[strings.LastIndex(rawURL, "/")+1:]
	}
	d.mu.Lock()
	d.calls = append(d.calls, key)
	d.mu.Unlock()
	h, ok := d.handlers[key]
	if !ok {
		return nil, 0, errors.New("unexpected call: " + key)
	}
	body, err := h(params)
	return body, 0, err
}

type fakeEnq struct {
	pushed []pushedReq
}

type pushedReq struct {
	libID    int64
	trigger  string
	prefixes []string
}

func (e *fakeEnq) PushScanRequest(_ context.Context, libID int64, trigger string, prefixes []string) (bool, error) {
	e.pushed = append(e.pushed, pushedReq{libID, trigger, prefixes})
	return true, nil
}

func newTestRunner(store Store, drive DriveClient, enq Enqueuer, drives []driveauth.DriveRemote) *Runner {
	cfg := Config{
		IntervalSec: 300, JitterRatio: 0, DeadRetrySec: 86400,
		RcloneConf: "/nonexistent/rclone.conf", ParentConcurrency: 4,
		RandFloat: func() float64 { return 0.5 },
		Now:       func() time.Time { return time.Unix(1700000000, 0) },
	}
	r := New(cfg, store, drive, enq, slog.Default())
	r.discoverFn = func(string) ([]driveauth.DriveRemote, error) { return drives, nil }
	return r
}

func changesBody(changes []any, next, newStart string) map[string]any {
	body := map[string]any{"changes": changes}
	if next != "" {
		body["nextPageToken"] = next
	}
	if newStart != "" {
		body["newStartPageToken"] = newStart
	}
	return body
}

func videoChange(fileID, name, parent string) any {
	return map[string]any{
		"fileId": fileID,
		"file": map[string]any{
			"id": fileID, "name": name, "parents": []any{parent},
			"mimeType": "video/mp4",
		},
	}
}

// TestPollOnceFullRound 覆盖：多页列表 / 文件夹 / 删除软删 / 初始化 /
// 404 标 dead（次轮跳过）/ 410 恢复不计 errors。
func TestPollOnceFullRound(t *testing.T) {
	// VisibleItem 需要 DriveFileID 才能按 fileId 命中（假 Store 内部用）。
	store := &fakeStore{
		tokens: map[string]string{"DA": "tokA0", "DD": "tokD0", "DE": "tokE0"},
		prefixes: []DrivePrefix{
			{LibraryID: 1, DriveID: "DA", Sub: "/剧集"},
			{LibraryID: 2, DriveID: "DA", Sub: "/合集"},
			{LibraryID: 3, DriveID: "DE", Sub: "/剧集"},
		},
		fsMap: map[LibSub]string{
			{LibraryID: 1, Sub: "/剧集"}: "/mnt/mp/剧集",
			{LibraryID: 2, Sub: "/合集"}: "mount://9/合集",
		},
	}
	drive := &fakeDrive{token: "tok"}
	drive.handlers = map[string]func(map[string]string) (map[string]any, error){
		"list:DA:tokA0": func(map[string]string) (map[string]any, error) {
			return changesBody([]any{
				videoChange("f1", "新片.mkv", "dirA"),
				map[string]any{"fileId": "d2", "file": map[string]any{
					"id": "d2", "name": "国产剧", "parents": []any{"rootA"},
					"mimeType": FolderMimeType}},
				map[string]any{"fileId": "f3", "removed": true},
				map[string]any{"fileId": "f4", "file": map[string]any{
					"id": "f4", "name": "废片.mkv", "trashed": true}},
				videoChange("f9", "笔记.txt", "dirA"),
			}, "tokA1", ""), nil
		},
		"list:DA:tokA1": func(map[string]string) (map[string]any, error) {
			return changesBody([]any{
				videoChange("f5", "x.mp4", "dirMissing"),
			}, "", "tokA2"), nil
		},
		"list:DA:tokA2": func(map[string]string) (map[string]any, error) {
			return changesBody(nil, "", "tokA2"), nil
		},
		"file:dirA": func(map[string]string) (map[string]any, error) {
			return map[string]any{"id": "dirA", "name": "剧集", "parents": []any{"DA"}}, nil
		},
		"file:rootA": func(map[string]string) (map[string]any, error) {
			return map[string]any{"id": "rootA", "name": "合集", "parents": []any{"root"}}, nil
		},
		"file:dirMissing": func(map[string]string) (map[string]any, error) {
			return nil, errors.New("404 from fake")
		},
		"start:DB": func(map[string]string) (map[string]any, error) {
			return map[string]any{"startPageToken": "tokB0"}, nil
		},
		"list:DB:tokB0": func(map[string]string) (map[string]any, error) {
			return changesBody(nil, "", "tokB0"), nil
		},
		"list:DD:tokD0": func(map[string]string) (map[string]any, error) {
			return nil, &driveauth.NotFoundError{Msg: "drive not found", DriveID: "DD"}
		},
		"list:DE:tokE0": func(map[string]string) (map[string]any, error) {
			return nil, &driveauth.PageTokenExpiredError{Msg: "410"}
		},
		"start:DE": func(map[string]string) (map[string]any, error) {
			return map[string]any{"startPageToken": "tokE1"}, nil
		},
		"list:DE:tokE1": func(map[string]string) (map[string]any, error) {
			return changesBody(nil, "", "tokE1"), nil
		},
	}
	enq := &fakeEnq{}
	drives := []driveauth.DriveRemote{
		{DriveID: "DA", Remotes: []string{"ra"}},
		{DriveID: "DB", Remotes: []string{"rb"}},
		{DriveID: "DD", Remotes: []string{"rd"}},
		{DriveID: "DE", Remotes: []string{"re"}},
	}
	r := newTestRunner(store, drive, enq, drives)

	stats := r.PollOnce(context.Background())
	if stats.Drives != 4 || stats.Changes != 6 || stats.Libraries != 2 ||
		stats.Errors != 1 || stats.RemovedMarked != 0 {
		t.Fatalf("round1 stats = %+v, want drives=4 changes=6 libs=2 errors=1 removed=0", stats)
	}
	if store.tokens["DA"] != "tokA2" || store.tokens["DB"] != "tokB0" ||
		store.tokens["DE"] != "tokE1" || store.tokens["DD"] != "tokD0" {
		t.Fatalf("tokens after round1 = %v", store.tokens)
	}
	if len(enq.pushed) != 2 {
		t.Fatalf("pushed = %+v, want 2", enq.pushed)
	}
	byLib := map[int64][]string{}
	for _, p := range enq.pushed {
		if p.trigger != "drive-changes" {
			t.Fatalf("trigger = %q", p.trigger)
		}
		byLib[p.libID] = p.prefixes
	}
	if got := byLib[1]; len(got) != 1 || got[0] != "/mnt/mp/剧集" {
		t.Fatalf("lib1 prefixes = %v", got)
	}
	if got := byLib[2]; len(got) != 1 || got[0] != "mount://9/合集/国产剧" {
		t.Fatalf("lib2 prefixes = %v", got)
	}
	if len(store.chaseRows) != 1 || store.chaseRows[0].Status != "partial" ||
		store.chaseRows[0].FilesListed != 6 || store.chaseRows[0].ScansTriggered != 2 {
		t.Fatalf("chase rows = %+v", store.chaseRows)
	}
	if !strings.Contains(store.heartbeat, `"run_status":"partial"`) {
		t.Fatalf("heartbeat = %s", store.heartbeat)
	}

	// 第二轮：DD 在退避期内跳过（不得再调它的 list），其余盘空转。
	drive.calls = nil
	stats = r.PollOnce(context.Background())
	if stats.Errors != 0 || stats.Changes != 0 {
		t.Fatalf("round2 stats = %+v", stats)
	}
	for _, c := range drive.calls {
		if strings.HasPrefix(c, "list:DD") {
			t.Fatalf("dead drive polled in round2: %v", drive.calls)
		}
	}
	if len(store.chaseRows) != 2 || store.chaseRows[1].Status != "ok" {
		t.Fatalf("chase rows after round2 = %+v", store.chaseRows)
	}
}

// TestPollOnceSoftDelete 单独验删除软删与删除父目录前缀。
func TestPollOnceSoftDelete(t *testing.T) {
	store := &fakeStore{
		tokens:   map[string]string{"DA": "tokA0"},
		prefixes: []DrivePrefix{{LibraryID: 1, DriveID: "DA", Sub: "/剧集"}},
		fsMap:    map[LibSub]string{{LibraryID: 1, Sub: "/剧集"}: "/mnt/mp/剧集"},
		items: []VisibleItem{
			{ID: 101, LibraryID: 1, ItemType: "movie", FilePath: "/mnt/mp/剧集/旧片.mkv", DriveFileID: "f3"},
			{ID: 102, LibraryID: 1, ItemType: "series", FilePath: "/mnt/mp/剧集/剧", DriveFileID: "f4"},
			{ID: 103, LibraryID: 1, ItemType: "episode", FilePath: "/mnt/mp/剧集/e01.mkv", DriveFileID: "f4"},
		},
	}
	drive := &fakeDrive{token: "tok", handlers: map[string]func(map[string]string) (map[string]any, error){
		"list:DA:tokA0": func(map[string]string) (map[string]any, error) {
			return changesBody([]any{
				map[string]any{"fileId": "f3", "removed": true},
				map[string]any{"fileId": "f4", "file": map[string]any{
					"id": "f4", "name": "e01.mkv", "trashed": true}},
			}, "", "tokA1"), nil
		},
	}}
	enq := &fakeEnq{}
	r := newTestRunner(store, drive, enq, []driveauth.DriveRemote{{DriveID: "DA", Remotes: []string{"ra"}}})
	stats := r.PollOnce(context.Background())
	if stats.RemovedMarked != 2 {
		t.Fatalf("removed marked = %d, want 2 (movie+episode, series skipped)", stats.RemovedMarked)
	}
	sort.Slice(store.markedIDs, func(i, j int) bool { return store.markedIDs[i] < store.markedIDs[j] })
	if len(store.markedIDs) != 2 || store.markedIDs[0] != 101 || store.markedIDs[1] != 103 {
		t.Fatalf("marked ids = %v", store.markedIDs)
	}
	// 删除父目录也要触发定向入队（/mnt/mp/剧集 来自条目 file_path 父目录）。
	if len(enq.pushed) != 1 || len(enq.pushed[0].prefixes) != 1 || enq.pushed[0].prefixes[0] != "/mnt/mp/剧集" {
		t.Fatalf("pushed = %+v", enq.pushed)
	}
	if store.tokens["DA"] != "tokA1" {
		t.Fatalf("token = %q", store.tokens["DA"])
	}
}

// TestListChangesGuardStuck 护栏：nextPageToken 与请求 token 相同 →
// 报错、token 不推进。
func TestListChangesGuardStuck(t *testing.T) {
	store := &fakeStore{tokens: map[string]string{"DA": "tokA0"}}
	drive := &fakeDrive{token: "tok", handlers: map[string]func(map[string]string) (map[string]any, error){
		"list:DA:tokA0": func(map[string]string) (map[string]any, error) {
			return changesBody([]any{videoChange("f1", "a.mkv", "DA")}, "tokA0", ""), nil
		},
	}}
	r := newTestRunner(store, drive, &fakeEnq{}, []driveauth.DriveRemote{{DriveID: "DA"}})
	stats := r.PollOnce(context.Background())
	if stats.Errors != 1 {
		t.Fatalf("errors = %d, want 1", stats.Errors)
	}
	if store.tokens["DA"] != "tokA0" {
		t.Fatalf("token advanced to %q", store.tokens["DA"])
	}
}

// TestPersonalDriveParams 个人盘：start/list 都传 spaces=drive、不传
// driveId。
func TestPersonalDriveParams(t *testing.T) {
	store := &fakeStore{tokens: map[string]string{}}
	drive := &fakeDrive{token: "tok", handlers: map[string]func(map[string]string) (map[string]any, error){}}
	var sawSpaces bool
	drive.handlers["start:drive"] = func(params map[string]string) (map[string]any, error) {
		if params["spaces"] == "drive" {
			sawSpaces = true
		}
		if _, has := params["driveId"]; has {
			t.Error("personal drive must not pass driveId")
		}
		return map[string]any{"startPageToken": "tokP0"}, nil
	}
	r := newTestRunner(store, drive, &fakeEnq{}, []driveauth.DriveRemote{{DriveID: "myDrive:pers", Remotes: []string{"pers"}}})
	r.PollOnce(context.Background())
	if !sawSpaces {
		t.Fatal("spaces=drive not passed for personal drive")
	}
	if store.tokens["myDrive:pers"] != "tokP0" {
		t.Fatalf("token = %v", store.tokens)
	}
}

func TestIsVideoName(t *testing.T) {
	cases := map[string]bool{
		"a.mkv": true, "a.MP4": true, ".mp4": false, "a.txt": false,
		"noext": false, "..mkv": false, "a.tar.mkv": true, "a.": false,
		"/dir/b.webm": true, "片名.M2TS": true,
	}
	for name, want := range cases {
		if got := IsVideoName(name); got != want {
			t.Errorf("IsVideoName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestPageGuardReason(t *testing.T) {
	if r := pageGuardReason(1, 10, "t1", "t1"); r == "" {
		t.Error("stuck token should trip guard")
	}
	if r := pageGuardReason(GuardMaxPages, 10, "t1", "t2"); r == "" {
		t.Error("max pages should trip guard")
	}
	if r := pageGuardReason(1, GuardMaxItems, "t1", "t2"); r == "" {
		t.Error("max items should trip guard")
	}
	if r := pageGuardReason(1, 10, "t1", "t2"); r != "" {
		t.Errorf("normal page should not trip guard, got %q", r)
	}
}

func TestJitteredInterval(t *testing.T) {
	cfg := Config{IntervalSec: 300, JitterRatio: 0, RandFloat: func() float64 { return 0.9 }}
	r := &Runner{cfg: cfg}
	if got := r.jitteredInterval(); got != 300*time.Second {
		t.Fatalf("ratio=0 → %v, want 300s", got)
	}
	r.cfg.JitterRatio = 0.2
	r.cfg.RandFloat = func() float64 { return 0.5 }
	if got := r.jitteredInterval(); got != 300*time.Second {
		t.Fatalf("midpoint jitter → %v, want 300s", got)
	}
	r.cfg.RandFloat = func() float64 { return 0 }
	if got := r.jitteredInterval(); got != 240*time.Second {
		t.Fatalf("min jitter → %v, want 240s", got)
	}
}

func TestDrivePathOf(t *testing.T) {
	metas := map[string]*fileMeta{
		"d1": {ID: "d1", Name: "剧集", Parents: []string{"DA"}},
		"d2": {ID: "d2", Name: "国产剧", Parents: []string{"d1"}},
		"c1": {ID: "c1", Name: "环", Parents: []string{"c1"}},
	}
	cache := newParentCache(func(_ context.Context, id string) (*fileMeta, error) {
		return metas[id], nil
	})
	ctx := context.Background()
	p, ok, err := drivePathOf(ctx, cache, "f1", "片.mkv", []string{"d2"}, "DA")
	if err != nil || !ok || p != "/剧集/国产剧/片.mkv" {
		t.Fatalf("path = %q ok=%v err=%v", p, ok, err)
	}
	// 环：c1 自引用 → 在 c1 处停（seen 命中），路径只含自身名+环名。
	p, ok, _ = drivePathOf(ctx, cache, "f2", "x.mkv", []string{"c1"}, "DA")
	if !ok || p != "/环/x.mkv" {
		t.Fatalf("cycle path = %q ok=%v", p, ok)
	}
	// 祖先缺失 → ok=false。
	_, ok, _ = drivePathOf(ctx, cache, "f3", "y.mkv", []string{"nope"}, "DA")
	if ok {
		t.Fatal("missing ancestor should give ok=false")
	}
	// parents 直接是 root → 停在根。
	p, ok, _ = drivePathOf(ctx, cache, "f4", "z.mkv", []string{"root"}, "DA")
	if !ok || p != "/z.mkv" {
		t.Fatalf("root path = %q ok=%v", p, ok)
	}
}

func TestRemovedFileIDs(t *testing.T) {
	changes := []change{
		{FileID: "a", Removed: true},
		{FileID: "b", File: &fileMeta{Trashed: true}},
		{FileID: "a", Removed: true},
		{FileID: "c", File: &fileMeta{}},
		{FileID: "", Removed: true},
	}
	got := removedFileIDs(changes)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("removedFileIDs = %v", got)
	}
}

func TestDeriveSourceRows(t *testing.T) {
	rows := deriveSourceRows("mount://1/剧集, /mnt/mp/电影 ,mount://1/剧集", "1,2")
	if len(rows) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].mountID == nil || *rows[0].mountID != 1 || rows[0].subPath != "/剧集" {
		t.Fatalf("row0 = %+v", rows[0])
	}
	// mount 1 已有子目录行 → mount_ids 的整挂载行被过滤；mount 2 → 根行。
	if rows[1].mountID == nil || *rows[1].mountID != 2 || rows[1].subPath != "/" {
		t.Fatalf("row1 = %+v", rows[1])
	}
	if rows[2].mountID != nil || rows[2].subPath != "/mnt/mp/电影" {
		t.Fatalf("row2 = %+v", rows[2])
	}
}

func TestParseIDListAndMountPath(t *testing.T) {
	got := parseIDList("1, 2，2,abc,0,-3,9999999999999999999999, 3")
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Fatalf("parseIDList = %v", got)
	}
	id, sub, ok := parseMountPath("mount://3/Movies/a.mkv")
	if !ok || id != 3 || sub != "/Movies/a.mkv" {
		t.Fatalf("parseMountPath = %d %q %v", id, sub, ok)
	}
	id, sub, ok = parseMountPath("mount://3")
	if !ok || id != 3 || sub != "/" {
		t.Fatalf("parseMountPath root = %d %q %v", id, sub, ok)
	}
	if _, _, ok := parseMountPath("/mnt/mp"); ok {
		t.Fatal("local path must not parse as mount path")
	}
	if _, _, ok := parseMountPath("mount://x/y"); ok {
		t.Fatal("non-numeric mount id must fail")
	}
}
