package missingepisodes

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

type fakeTMDB struct {
	details map[string]map[string]any
	seasons map[string]map[int][]any
	err     error
}

func (f *fakeTMDB) Details(ctx context.Context, tmdbID, kind string, lang ...string) (map[string]any, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.details[tmdbID], nil
}

func (f *fakeTMDB) SeasonEpisodes(ctx context.Context, tmdbID string, seasonNumber int, lang ...string) ([]any, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.seasons[tmdbID][seasonNumber], nil
}

type fakeStore struct {
	series   []Series
	records  map[int64]*Record
	actual   map[int64]map[int]map[int]bool
	plays    int
	applyErr error

	applied []applyCall
}

type applyCall struct {
	series  Series
	missing map[int][]int
}

func (f *fakeStore) RecentPlayStarts(ctx context.Context, minutes int) (int, error) {
	return f.plays, nil
}
func (f *fakeStore) VisibleSeries(ctx context.Context) ([]Series, error) { return f.series, nil }
func (f *fakeStore) Records(ctx context.Context) (map[int64]*Record, error) {
	return f.records, nil
}
func (f *fakeStore) ActualEpisodes(ctx context.Context, seriesID int64) (map[int]map[int]bool, error) {
	return f.actual[seriesID], nil
}
func (f *fakeStore) ApplyResult(ctx context.Context, series Series, missing map[int][]int, now time.Time) (ApplyOutcome, error) {
	if f.applyErr != nil {
		return ApplyOutcome{}, f.applyErr
	}
	f.applied = append(f.applied, applyCall{series: series, missing: missing})
	count := MissingCount(missing)
	rec := f.records[series.ID]
	if rec == nil {
		rec = &Record{SeriesItemID: series.ID}
		if f.records == nil {
			f.records = map[int64]*Record{}
		}
		f.records[series.ID] = rec
	}
	out := ApplyOutcome{}
	if count > 0 {
		wasOpen := rec.Status == "open" && rec.MissingCount > 0
		if !wasOpen {
			rec.FirstDetectedAt = &now
			out.Opened = 1
		} else {
			out.KeptOpen = 1
		}
		rec.Status = "open"
		rec.MissingDetail = MissingDetailToJSON(missing)
		rec.MissingCount = count
	} else {
		wasOpen := rec.Status == "open" && rec.MissingCount > 0
		rec.Status = "resolved"
		rec.MissingDetail = "{}"
		rec.MissingCount = 0
		if wasOpen {
			rec.ResolvedAt = &now
			out.Resolved = 1
		} else {
			out.Clean = 1
		}
	}
	rec.TmdbID = series.TmdbID
	rec.SeriesName = series.Name
	rec.LastCheckedAt = &now
	return out, nil
}
func (f *fakeStore) InvalidateGone(ctx context.Context, visibleIDs map[int64]bool, now time.Time) (int, error) {
	n := 0
	for id, rec := range f.records {
		if rec.Status == "open" && !visibleIDs[id] {
			rec.Status = "resolved"
			rec.ResolvedAt = &now
			n++
		}
	}
	return n, nil
}

func testCfg() Config {
	return Config{
		Enabled: true, IntervalSec: 3600, RefreshDays: 7,
		MaxSeriesPerRound: 200, MaxTmdbCalls: 400, RoundBudgetSec: 600,
		IncludeSpecials: false, JitterSec: 0, BusyPlays5Min: 30, LoadRatio: 10,
	}
}

func ep(sn, en int, air string) map[string]any {
	return map[string]any{
		"season_number": sn, "episode_number": en, "air_date": air,
	}
}

func TestComputeMissing(t *testing.T) {
	expected := map[int]map[int]bool{1: {1: true, 2: true, 3: true}, 2: {1: true}}
	actual := map[int]map[int]bool{1: {1: true, 3: true}}
	got := ComputeMissing(expected, actual)
	want := map[int][]int{1: {2}, 2: {1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestMissingDetailToJSONNumericOrder(t *testing.T) {
	got := MissingDetailToJSON(map[int][]int{2: {1}, 10: {3, 4}, 1: {2}})
	// 季号数值升序（"10" 不能排在 "2" 前面）。
	if got != `{"1":[2],"2":[1],"10":[3,4]}` {
		t.Fatalf("json: %s", got)
	}
	if MissingDetailToJSON(nil) != "{}" {
		t.Fatalf("empty: %s", MissingDetailToJSON(nil))
	}
}

func TestBuildRequestDetail(t *testing.T) {
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	got := BuildRequestDetail(123, map[int][]int{1: {2, 5}}, now)
	want := `{"series_item_id":123,"missing":{"1":[2,5]},"missing_count":2,"checked_at":"2026-11-30T10:00:00"}`
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

func TestParseAirDate(t *testing.T) {
	if d := ParseAirDate("2026-01-15"); d.Format("2006-01-02") != "2026-01-15" {
		t.Fatalf("date: %v", d)
	}
	if !ParseAirDate("").IsZero() || !ParseAirDate("not-a-date").IsZero() {
		t.Fatal("bad dates should parse to zero")
	}
	if d := ParseAirDate("2026-01-15T08:00:00"); d.Format("2006-01-02") != "2026-01-15" {
		t.Fatalf("datetime prefix: %v", d)
	}
}

func TestAuditOnceDisabled(t *testing.T) {
	cfg := testCfg()
	cfg.Enabled = false
	r := New(cfg, &fakeStore{}, &fakeTMDB{}, nil, nil)
	st, err := r.AuditOnce(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.Ran || st.Reason != "disabled" {
		t.Fatalf("stats: %+v", st)
	}
}

func TestAuditOnceBusy(t *testing.T) {
	r := New(testCfg(), &fakeStore{plays: 30}, &fakeTMDB{}, nil, nil)
	st, err := r.AuditOnce(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.Ran || st.Reason != "busy" {
		t.Fatalf("stats: %+v", st)
	}
}

func TestAuditOnceFull(t *testing.T) {
	store := &fakeStore{
		series: []Series{
			{ID: 1, Name: "三体", TmdbID: "100"},
			{ID: 2, Name: "无号剧", TmdbID: ""},
			{ID: 3, Name: "已补齐", TmdbID: "101"},
		},
		records: map[int64]*Record{
			3: {SeriesItemID: 3, Status: "open", MissingCount: 1,
				LastCheckedAt: ptrTime(time.Now().AddDate(0, 0, -10))},
		},
		actual: map[int64]map[int]map[int]bool{
			1: {1: {1: true}},          // 缺 S1E2
			3: {1: {1: true, 2: true}}, // 全齐
		},
	}
	tmdbClient := &fakeTMDB{
		details: map[string]map[string]any{
			"100": {"seasons": []any{
				map[string]any{"season_number": float64(0)},
				map[string]any{"season_number": float64(1)},
			}},
			"101": {"seasons": []any{
				map[string]any{"season_number": float64(1)},
			}},
		},
		seasons: map[string]map[int][]any{
			"100": {1: []any{ep(1, 1, "2020-01-01"), ep(1, 2, "2020-01-08"), ep(1, 3, "2999-01-01")}},
			"101": {1: []any{ep(1, 1, "2020-01-01"), ep(1, 2, "2020-01-08")}},
		},
	}
	r := New(testCfg(), store, tmdbClient, nil, nil)
	st, err := r.AuditOnce(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Ran {
		t.Fatalf("should run: %+v", st)
	}
	if st.Checked != 2 || st.Opened != 1 || st.Resolved != 1 {
		t.Fatalf("stats: %+v", st)
	}
	if st.SkippedNoTmdb != 1 {
		t.Fatalf("skipped_no_tmdb: %+v", st)
	}
	// details 1 + season 1 = 2 次调用 × 2 部剧。
	if st.TmdbCalls != 4 {
		t.Fatalf("tmdb_calls: %d", st.TmdbCalls)
	}
	// 第 0 季默认不算、未播出的 S1E3 不算。
	if got := store.records[1].MissingDetail; got != `{"1":[2]}` {
		t.Fatalf("series 1 detail: %s", got)
	}
	if store.records[3].Status != "resolved" || store.records[3].MissingCount != 0 {
		t.Fatalf("series 3: %+v", store.records[3])
	}
}

func TestAuditOnceBudgetExhausted(t *testing.T) {
	cfg := testCfg()
	cfg.MaxTmdbCalls = 2
	store := &fakeStore{
		series: []Series{{ID: 1, Name: "剧", TmdbID: "100"}},
	}
	tmdbClient := &fakeTMDB{
		details: map[string]map[string]any{
			"100": {"seasons": []any{
				map[string]any{"season_number": float64(1)},
				map[string]any{"season_number": float64(2)},
			}},
		},
		seasons: map[string]map[int][]any{
			"100": {
				1: []any{ep(1, 1, "2020-01-01")},
				2: []any{ep(2, 1, "2020-01-01")},
			},
		},
	}
	r := New(cfg, store, tmdbClient, nil, nil)
	st, err := r.AuditOnce(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// details(1) + S1(2) 用完预算，S2 拿不到 → 整轮停在 tmdb_budget。
	if st.Stopped != "tmdb_budget" || st.Checked != 0 {
		t.Fatalf("stats: %+v", st)
	}
}

func TestAuditOnceTransientSkips(t *testing.T) {
	store := &fakeStore{
		series: []Series{{ID: 1, Name: "剧", TmdbID: "100"}},
	}
	tmdbClient := &fakeTMDB{err: &tmdb.ErrTransient{}}
	r := New(testCfg(), store, tmdbClient, nil, nil)
	st, err := r.AuditOnce(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// 瞬态异常整部跳过、下轮再试，不算失败、不算全缺。
	if !st.Ran || st.TmdbSkipped != 1 || st.Checked != 0 {
		t.Fatalf("stats: %+v", st)
	}
}

func TestAuditOnceNonTransientPropagates(t *testing.T) {
	store := &fakeStore{
		series: []Series{{ID: 1, Name: "剧", TmdbID: "100"}},
	}
	tmdbClient := &fakeTMDB{err: errors.New("boom")}
	r := New(testCfg(), store, tmdbClient, nil, nil)
	if _, err := r.AuditOnce(t.Context()); err == nil {
		t.Fatal("non-transient error should propagate")
	}
}

func TestDueOrdering(t *testing.T) {
	old := time.Now().AddDate(0, 0, -10)
	recent := time.Now().AddDate(0, 0, -8)
	store := &fakeStore{
		series: []Series{
			{ID: 1, Name: "新剧", TmdbID: "1"},
			{ID: 2, Name: "旧剧", TmdbID: "2"},
			{ID: 3, Name: "更旧", TmdbID: "3"},
			{ID: 4, Name: "刚算过", TmdbID: "4"},
		},
		records: map[int64]*Record{
			2: {SeriesItemID: 2, LastCheckedAt: &recent},
			3: {SeriesItemID: 3, LastCheckedAt: &old},
			4: {SeriesItemID: 4, LastCheckedAt: ptrTime(time.Now())},
		},
	}
	r := New(testCfg(), store, &fakeTMDB{}, nil, nil)
	due, skipped, err := r.dueSeries(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 0 {
		t.Fatalf("skipped: %d", skipped)
	}
	// 从未核算优先，其次 last_checked_at 最久在前。
	want := []int64{1, 3, 2}
	if len(due) != len(want) {
		t.Fatalf("due: %+v", due)
	}
	for i, id := range want {
		if due[i].ID != id {
			t.Fatalf("due[%d]=%d want %d", i, due[i].ID, id)
		}
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
