package refreshperson

import (
	"context"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/douban"
)

type fakeStore struct {
	persons   []Person
	deduped   int
	dedupErr  error
	updates   map[int64]PersonUpdate
	items     []DoubanItem
	byItem    map[int64][]Person
	updateErr error
}

func strp(s string) *string { return &s }

func (f *fakeStore) Deduplicate(ctx context.Context) (int, error) { return f.deduped, f.dedupErr }
func (f *fakeStore) PersonsMissingImage(ctx context.Context, limit int) ([]Person, error) {
	var out []Person
	for _, p := range f.persons {
		if p.PersonTmdbID != nil && *p.PersonTmdbID != "" && *p.PersonTmdbID != NoTmdbMark &&
			(p.Image == nil || *p.Image == "") {
			out = append(out, p)
		}
	}
	return out, nil
}
func (f *fakeStore) PersonsWithoutTmdbID(ctx context.Context, limit int) ([]Person, error) {
	var out []Person
	for _, p := range f.persons {
		if (p.PersonTmdbID == nil || *p.PersonTmdbID == "") &&
			(p.Image == nil || *p.Image == "") {
			out = append(out, p)
		}
	}
	return out, nil
}
func (f *fakeStore) UpdatePerson(ctx context.Context, id int64, upd PersonUpdate) error {
	if f.updateErr != nil {
		return f.updateErr
	}
	if f.updates == nil {
		f.updates = map[int64]PersonUpdate{}
	}
	f.updates[id] = upd
	return nil
}
func (f *fakeStore) ItemsNeedingDouban(ctx context.Context, limit int) ([]DoubanItem, error) {
	return f.items, nil
}
func (f *fakeStore) PersonsForItem(ctx context.Context, itemID int64) ([]Person, error) {
	return f.byItem[itemID], nil
}

type fakeTMDB struct {
	configured bool
	person     map[string]any
	personErr  error
	search     map[string]any
	searchErr  error
}

func (f *fakeTMDB) Configured(ctx context.Context) bool { return f.configured }
func (f *fakeTMDB) ImageBase(ctx context.Context) string {
	return "https://image.tmdb.org/t/p"
}
func (f *fakeTMDB) Person(ctx context.Context, personID string) (map[string]any, error) {
	return f.person, f.personErr
}
func (f *fakeTMDB) SearchPerson(ctx context.Context, name string) (map[string]any, error) {
	return f.search, f.searchErr
}

type fakeDouban struct {
	enabled   bool
	searchHit *douban.SearchResult
	searchErr error
	celebs    []douban.Celebrity
	celebsErr error
}

func (f *fakeDouban) Enabled(ctx context.Context) bool              { return f.enabled }
func (f *fakeDouban) MinInterval(ctx context.Context) time.Duration { return time.Second }
func (f *fakeDouban) SetInterval(d time.Duration)                   {}
func (f *fakeDouban) Search(ctx context.Context, title string, year *int, kind string) (*douban.SearchResult, error) {
	return f.searchHit, f.searchErr
}
func (f *fakeDouban) GetCelebrities(ctx context.Context, doubanID string) ([]douban.Celebrity, error) {
	return f.celebs, f.celebsErr
}

func testCfg() Config {
	return Config{
		RefreshIntervalSec: 86400, FillIntervalSec: 1800,
		RetryAfterSec: 86400, FillBatch: 50, DoubanItemsPerRun: 10,
	}
}

func TestRunFullDedupAndTMDB(t *testing.T) {
	store := &fakeStore{
		deduped: 2,
		persons: []Person{
			{ID: 1, Name: "张三", PersonTmdbID: strp("123")},
			{ID: 2, Name: "李四"},
		},
	}
	tmdbClient := &fakeTMDB{
		configured: true,
		person:     map[string]any{"profile_path": "/abc.jpg"},
		search: map[string]any{"results": []any{
			map[string]any{"id": float64(456), "name": "李四", "profile_path": "/def.jpg"},
		}},
	}
	r := New(testCfg(), store, tmdbClient, &fakeDouban{}, nil)
	st, err := r.RunFull(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.Deduplicated != 2 || st.ImagesFixed != 2 {
		t.Fatalf("stats: %+v", st)
	}
	if got := *store.updates[1].Image; got != "https://image.tmdb.org/t/p/w185/abc.jpg" {
		t.Fatalf("person 1 image: %q", got)
	}
	if got := *store.updates[2].PersonTmdbID; got != "456" {
		t.Fatalf("person 2 tmdb id: %q", got)
	}
	if got := *store.updates[2].Image; got != "https://image.tmdb.org/t/p/w185/def.jpg" {
		t.Fatalf("person 2 image: %q", got)
	}
}

func TestSearchNoHitMarksNone(t *testing.T) {
	store := &fakeStore{
		persons: []Person{{ID: 2, Name: "无人"}},
	}
	tmdbClient := &fakeTMDB{
		configured: true,
		search:     map[string]any{"results": []any{}},
	}
	r := New(testCfg(), store, tmdbClient, &fakeDouban{}, nil)
	if _, err := r.RunFull(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := *store.updates[2].PersonTmdbID; got != NoTmdbMark {
		t.Fatalf("should mark none: %q", got)
	}
}

func TestSearchExactNameOnly(t *testing.T) {
	store := &fakeStore{
		persons: []Person{{ID: 2, Name: "李四"}},
	}
	tmdbClient := &fakeTMDB{
		configured: true,
		search: map[string]any{"results": []any{
			// 名字不一致的热门结果不能被接受。
			map[string]any{"id": float64(1), "name": "李四光", "profile_path": "/x.jpg"},
			map[string]any{"id": float64(2), "name": "李四", "profile_path": ""},
			map[string]any{"id": float64(3), "name": "李四", "profile_path": "/y.jpg"},
		}},
	}
	r := New(testCfg(), store, tmdbClient, &fakeDouban{}, nil)
	if _, err := r.RunFull(t.Context()); err != nil {
		t.Fatal(err)
	}
	// 多同名优先有头像的 → id 3。
	if got := *store.updates[2].PersonTmdbID; got != "3" {
		t.Fatalf("should pick exact with image: %q", got)
	}
}

func TestDoubanFill(t *testing.T) {
	y := 2020
	store := &fakeStore{
		items: []DoubanItem{{ID: 10, Name: "三体", ProductionYear: &y, ItemType: "series"}},
		byItem: map[int64][]Person{
			10: {
				{ID: 5, ItemID: 10, Name: "张三", Role: strp("San Zhang")},
				{ID: 6, ItemID: 10, Name: "李四", Role: strp("李四")},
			},
		},
	}
	dbn := &fakeDouban{
		enabled:   true,
		searchHit: &douban.SearchResult{ID: "12345"},
		celebs: []douban.Celebrity{
			{Name: "张三", Image: "https://img/a.jpg", Role: "汪淼"},
			{Name: "李四", Image: "https://img/b.jpg", Role: "史强"},
		},
	}
	r := New(testCfg(), store, &fakeTMDB{}, dbn, nil)
	fixed, err := r.fillFromDouban(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// 张三：头像补 + 拼音角色换中文角色；李四：角色已有中文不换，只补头像。
	if fixed != 2 {
		t.Fatalf("fixed: %d", fixed)
	}
	if got := *store.updates[5].Image; got != "https://img/a.jpg" {
		t.Fatalf("p5 image: %q", got)
	}
	if got := *store.updates[5].Role; got != "汪淼" {
		t.Fatalf("p5 role: %q", got)
	}
	if store.updates[6].Role != nil {
		t.Fatalf("p6 role should not change: %+v", store.updates[6])
	}
}

func TestDoubanBannedStopsRound(t *testing.T) {
	store := &fakeStore{
		items: []DoubanItem{{ID: 10, Name: "三体", ItemType: "series"}},
	}
	dbn := &fakeDouban{
		enabled:   true,
		searchErr: &douban.ErrBanned{},
	}
	r := New(testCfg(), store, &fakeTMDB{}, dbn, nil)
	fixed, err := r.fillFromDouban(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if fixed != 0 {
		t.Fatalf("fixed: %d", fixed)
	}
	// 被封条目不算试过：下一轮应能再取到。
	if r.memo.recentlyTried(r.memo.items, 10) {
		t.Fatal("banned item should not be marked tried")
	}
}

func TestDoubanDisabled(t *testing.T) {
	store := &fakeStore{
		items: []DoubanItem{{ID: 10, Name: "三体", ItemType: "series"}},
	}
	r := New(testCfg(), store, &fakeTMDB{}, &fakeDouban{enabled: false}, nil)
	fixed, err := r.fillFromDouban(t.Context())
	if err != nil || fixed != 0 {
		t.Fatalf("fixed=%d err=%v", fixed, err)
	}
}

func TestTruncRunes(t *testing.T) {
	if truncRunes("三体三体", 3) != "三体三" {
		t.Fatalf("trunc: %q", truncRunes("三体三体", 3))
	}
}
