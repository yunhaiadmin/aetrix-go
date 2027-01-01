package coverrotation

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sp(s string) *string { return &s }
func bp(b bool) *bool     { return &b }

func TestCoverSourceOf(t *testing.T) {
	cases := []struct {
		name string
		lib  Library
		want string
	}{
		{"explicit upload", Library{CoverSource: sp("upload"), CoverPath: sp("library-covers/a.webp")}, SourceUpload},
		{"explicit generated wins over no template", Library{CoverSource: sp("generated"), CoverPath: sp("x")}, SourceGenerated},
		{"explicit trimmed", Library{CoverSource: sp(" upload "), CoverPath: sp("x")}, SourceUpload},
		{"unknown explicit falls through to inference", Library{CoverSource: sp("weird"), CoverPath: sp("x"), CoverTemplate: sp("poster")}, SourceGenerated},
		{"null + no cover", Library{}, ""},
		{"null + cover + template", Library{CoverPath: sp("x"), CoverTemplate: sp("poster")}, SourceGenerated},
		{"null + cover + no template", Library{CoverPath: sp("x")}, SourceUpload},
		{"null + empty cover path + template", Library{CoverPath: sp(""), CoverTemplate: sp("poster")}, ""},
	}
	for _, c := range cases {
		if got := CoverSourceOf(c.lib); got != c.want {
			t.Errorf("%s: CoverSourceOf = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestHasManualCover(t *testing.T) {
	if !HasManualCover(Library{CoverSource: sp("upload"), CoverPath: sp("x")}) {
		t.Error("explicit upload with cover should be manual")
	}
	if HasManualCover(Library{CoverSource: sp("upload")}) {
		t.Error("upload source but no cover file should not be manual")
	}
	if HasManualCover(Library{CoverPath: sp("x"), CoverTemplate: sp("poster")}) {
		t.Error("inferred generated should not be manual")
	}
}

func TestCoverRefreshModeOf(t *testing.T) {
	cases := []struct {
		name string
		lib  Library
		want string
	}{
		{"explicit daily", Library{CoverRefreshMode: sp("daily")}, ModeDaily},
		{"explicit off beats auto_regen", Library{CoverRefreshMode: sp("off"), CoverAutoRegen: true}, ModeOff},
		{"null + auto_regen", Library{CoverAutoRegen: true}, ModeOnNew},
		{"null + no auto_regen", Library{}, ModeOff},
		{"unknown + auto_regen", Library{CoverRefreshMode: sp("weekly"), CoverAutoRegen: true}, ModeOnNew},
	}
	for _, c := range cases {
		if got := CoverRefreshModeOf(c.lib); got != c.want {
			t.Errorf("%s: CoverRefreshModeOf = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRotationDue(t *testing.T) {
	now := time.Date(2026, 12, 1, 6, 30, 0, 0, time.Local)
	if !rotationDue("2026-11-30", now, 5) {
		t.Error("after hour + yesterday marker should be due")
	}
	if rotationDue("2026-12-01", now, 5) {
		t.Error("already ran today should not be due")
	}
	if rotationDue("", time.Date(2026, 12, 1, 4, 0, 0, 0, time.Local), 5) {
		t.Error("before hour should not be due")
	}
	if !rotationDue("", now, 5) {
		t.Error("no marker + after hour should be due")
	}
	if !rotationDue(" 2026-11-30 ", now, 5) {
		t.Error("marker with spaces should be trimmed (Python .strip via _last_run_date)")
	}
}

func TestSelectLibraries(t *testing.T) {
	libs := []Library{
		{ID: 1, CoverRefreshMode: sp("daily"), CoverTemplate: sp("poster")},
		{ID: 2, CoverRefreshMode: sp("daily"), CoverTemplate: sp("poster"), CoverSource: sp("upload"), CoverPath: sp("x")},
		{ID: 3, CoverRefreshMode: sp("daily")},
		{ID: 4, CoverRefreshMode: sp("on_new"), CoverTemplate: sp("poster")},
		{ID: 5, CoverRefreshMode: sp("daily"), CoverTemplate: sp("visual")},
		{ID: 6, CoverRefreshMode: sp("daily"), CoverTemplate: sp("filmstrip")},
	}
	got := selectLibraries(libs, 200)
	if len(got) != 3 || got[0].ID != 1 || got[1].ID != 5 || got[2].ID != 6 {
		t.Fatalf("selected = %v, want ids [1 5 6]", got)
	}
	got = selectLibraries(libs, 2)
	if len(got) != 2 || got[0].ID != 1 || got[1].ID != 5 {
		t.Fatalf("capped selected = %v, want ids [1 5]", got)
	}
}

// fakeStore 是内存 Store：libs 按 id 升序返回，SaveCover 记录写回。
// heroes 可显式指定每库的 hero 候选（同轮去重/指纹用例）；未设时
// 由 backdrop/posters 推导（与 PgStore.PickHeroCandidates 同口径：
// 有横图取横图，否则海报）。
type fakeStore struct {
	lastRun  string
	libs     []Library
	saved    map[int64]string
	savedFP  map[int64]string
	posters  map[int64][]string
	backdrop map[int64]string
	heroes   map[int64][]HeroCandidate
	// posterCandidates 非 nil 时 PickPosterCandidates 直接返回它（带
	// 真实 ItemID）；否则由 posters 推导（ItemID=0）。
	posterCandidates map[int64][]HeroCandidate
}

func (f *fakeStore) LastRunDate(context.Context) (string, error) { return f.lastRun, nil }
func (f *fakeStore) SetLastRunDate(_ context.Context, day string) error {
	f.lastRun = day
	return nil
}
func (f *fakeStore) ListLibraries(context.Context) ([]Library, error) { return f.libs, nil }
func (f *fakeStore) GetLibrary(_ context.Context, id int64) (*Library, error) {
	for _, lib := range f.libs {
		if lib.ID == id {
			l := lib
			return &l, nil
		}
	}
	return nil, nil
}
func (f *fakeStore) PickPosters(_ context.Context, lib Library, limit int) ([]string, error) {
	p := f.posters[lib.ID]
	if len(p) > limit {
		p = p[:limit]
	}
	return p, nil
}
func (f *fakeStore) PickPosterCandidates(_ context.Context, lib Library, limit int) ([]HeroCandidate, error) {
	if cs, ok := f.posterCandidates[lib.ID]; ok {
		if len(cs) > limit {
			cs = cs[:limit]
		}
		return cs, nil
	}
	var out []HeroCandidate
	for _, p := range f.posters[lib.ID] {
		if p != "" {
			out = append(out, HeroCandidate{Kind: HeroKindPoster, Source: p})
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (f *fakeStore) PickBackdrop(_ context.Context, lib Library) (string, error) {
	return f.backdrop[lib.ID], nil
}
func (f *fakeStore) PickHeroCandidates(_ context.Context, lib Library, limit int) ([]HeroCandidate, error) {
	if hs, ok := f.heroes[lib.ID]; ok {
		if len(hs) > limit {
			hs = hs[:limit]
		}
		return hs, nil
	}
	if bd := f.backdrop[lib.ID]; bd != "" {
		return []HeroCandidate{{Kind: HeroKindBackdrop, Source: bd}}, nil
	}
	var out []HeroCandidate
	for _, p := range f.posters[lib.ID] {
		if p != "" {
			out = append(out, HeroCandidate{Kind: HeroKindPoster, Source: p})
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (f *fakeStore) SaveCover(_ context.Context, id int64, rel, fp string, expectedOld *string) (string, bool, error) {
	if f.saved == nil {
		f.saved = map[int64]string{}
	}
	if f.savedFP == nil {
		f.savedFP = map[int64]string{}
	}
	for i, lib := range f.libs {
		if lib.ID != id {
			continue
		}
		// 与 PgStore 同口径：现值 != 期望旧值、或来源已是手传
		// upload → 0 行不写，saved=false。
		sameOld := (lib.CoverPath == nil && expectedOld == nil) ||
			(lib.CoverPath != nil && expectedOld != nil && *lib.CoverPath == *expectedOld)
		if !sameOld || strings.TrimSpace(strVal(lib.CoverSource)) == SourceUpload {
			return "", false, nil
		}
		old := strVal(lib.CoverPath)
		f.libs[i].CoverPath = sp(rel)
		src := SourceGenerated
		f.libs[i].CoverSource = &src
		if fp == "" {
			f.libs[i].CoverHeroFingerprint = nil
		} else {
			f.libs[i].CoverHeroFingerprint = sp(fp)
		}
		f.saved[id] = rel
		f.savedFP[id] = fp
		return old, true, nil
	}
	return "", false, nil
}

type fakeRenderer struct{ nilFor map[int64]bool }

func (f fakeRenderer) RenderCover(_ context.Context, _ Store, lib Library) ([]byte, error) {
	if f.nilFor[lib.ID] {
		return nil, nil
	}
	return []byte("webp-bytes"), nil
}

func (f fakeRenderer) RenderCoverWithHero(_ context.Context, _ Store, lib Library, hero HeroCandidate) ([]byte, HeroCandidate, error) {
	if f.nilFor[lib.ID] {
		return nil, HeroCandidate{}, nil
	}
	return []byte("webp-bytes"), hero, nil
}

func (f fakeRenderer) HeroFingerprint(lib Library, hero HeroCandidate) string {
	return "fp|" + lib.GUID + "|" + strVal(lib.CoverTemplate) + "|" + hero.Kind + "|" + hero.Source
}

func testConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		CheckInterval:  time.Minute,
		RotationHour:   5,
		MaxLibsPerRun:  200,
		MinIntervalSec: 0,
		Concurrency:    1,
		ImageDir:       t.TempDir(),
	}
}

func TestRunBatchFlow(t *testing.T) {
	store := &fakeStore{
		lastRun: "2026-11-30",
		libs: []Library{
			{ID: 1, GUID: "g1", Name: "A", CoverRefreshMode: sp("daily"), CoverTemplate: sp("poster")},
			{ID: 2, GUID: "g2", Name: "B", CoverRefreshMode: sp("daily"), CoverTemplate: sp("poster")},
			{ID: 3, GUID: "g3", Name: "C", CoverRefreshMode: sp("daily"), CoverTemplate: sp("poster"), CoverSource: sp("upload"), CoverPath: sp("x")},
			{ID: 4, GUID: "g4", Name: "D", CoverRefreshMode: sp("off"), CoverTemplate: sp("poster")},
		},
	}
	r := New(testConfig(t), store, fakeRenderer{nilFor: map[int64]bool{2: true}}, slog.Default())
	now := time.Date(2026, 12, 1, 6, 0, 0, 0, time.Local)
	res, err := r.RunBatch(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Due || res.Selected != 2 || res.Rendered != 1 || res.Failed != 1 {
		t.Fatalf("res = %+v, want due selected=2 rendered=1 failed=1", res)
	}
	if store.lastRun != "2026-12-01" {
		t.Fatalf("marker = %q, want 2026-12-01 (marked even with a failed render)", store.lastRun)
	}
	if store.saved[1] == "" {
		t.Error("library 1 should have been saved")
	}
	if store.saved[2] != "" {
		t.Error("library 2 (render nil) must not be saved")
	}
	// 同一天第二轮：不再到期。
	res, err = r.RunBatch(context.Background(), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if res.Due {
		t.Error("second run same day should not be due")
	}
}

func TestRunBatchNotDueBeforeHour(t *testing.T) {
	store := &fakeStore{lastRun: "2026-11-30"}
	r := New(testConfig(t), store, fakeRenderer{}, slog.Default())
	res, err := r.RunBatch(context.Background(), time.Date(2026, 12, 1, 4, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatal(err)
	}
	if res.Due {
		t.Error("before rotation hour should not be due")
	}
	if store.lastRun != "2026-11-30" {
		t.Error("marker must not move when not due")
	}
}

// uploadDuringRenderRenderer 模拟渲染窗口内管理员手传封面：渲染
// 进行中把库上 cover_path/cover_source 改成手传图（文件已落盘）。
type uploadDuringRenderRenderer struct {
	store     *fakeStore
	uploadRel string
}

func (u uploadDuringRenderRenderer) RenderCover(_ context.Context, _ Store, lib Library) ([]byte, error) {
	return []byte("webp-bytes"), nil
}

func (u uploadDuringRenderRenderer) RenderCoverWithHero(_ context.Context, _ Store, lib Library, hero HeroCandidate) ([]byte, HeroCandidate, error) {
	for i := range u.store.libs {
		if u.store.libs[i].ID == lib.ID {
			u.store.libs[i].CoverPath = sp(u.uploadRel)
			u.store.libs[i].CoverSource = sp(SourceUpload)
		}
	}
	return []byte("webp-bytes"), hero, nil
}

func (u uploadDuringRenderRenderer) HeroFingerprint(lib Library, hero HeroCandidate) string {
	return "fp|" + lib.GUID
}

// 渲染窗口竞态回归：轮换渲染期间管理员手传封面，SaveCover 条件
// 更新必须 0 行——手传图不被覆盖、不被真删，轮换新文件被回删，
// 本库计 skipped。旧实现无条件覆盖＋cleanupOldCover 真删手传图，
// 且手传图不可再生。
func TestProcessLibraryCoverChangedDuringRender(t *testing.T) {
	cfg := testConfig(t)
	uploadRel := "library-covers/g1.webp"
	uploadAbs := filepath.Join(cfg.ImageDir, filepath.FromSlash(uploadRel))
	if err := os.MkdirAll(filepath.Dir(uploadAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uploadAbs, []byte("manual-upload"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := &fakeStore{
		libs: []Library{{
			ID: 1, GUID: "g1", Name: "A",
			CoverRefreshMode: sp("daily"), CoverTemplate: sp("collage"),
			CoverPath: sp("library-covers/g1.old.webp"), CoverSource: sp(SourceGenerated),
		}},
	}
	r := New(cfg, store, uploadDuringRenderRenderer{store: store, uploadRel: uploadRel}, slog.Default())
	if got := r.processLibrary(context.Background(), 1, HeroCandidate{}); got != "skipped" {
		t.Fatalf("processLibrary = %q, want skipped", got)
	}
	if strVal(store.libs[0].CoverPath) != uploadRel ||
		strVal(store.libs[0].CoverSource) != SourceUpload {
		t.Fatalf("manual cover clobbered: path=%q source=%q",
			strVal(store.libs[0].CoverPath), strVal(store.libs[0].CoverSource))
	}
	data, err := os.ReadFile(uploadAbs)
	if err != nil || string(data) != "manual-upload" {
		t.Fatalf("manual upload file damaged: data=%q err=%v", data, err)
	}
	// 轮换新文件已回删：目录里只剩手传图一张。
	ents, err := os.ReadDir(filepath.Dir(uploadAbs))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 || ents[0].Name() != "g1.webp" {
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("cover dir = %v, want only [g1.webp] (new render rolled back)", names)
	}
	if store.saved[1] != "" {
		t.Fatalf("saved[1] = %q, want empty (conditional update must not record a save)", store.saved[1])
	}
}
