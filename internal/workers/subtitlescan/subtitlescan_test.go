package subtitlescan

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSubtitleLanguage(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Show.S01E01.zh-cn.srt", "chi"},
		{"Show.S01E01.chs.srt", "chi"},
		{"Show.S01E01.cht.srt", "chi"},
		{"Show.S01E01.简.srt", "chi"},
		{"Show.S01E01.中英.srt", "chi"},
		{"Show.S01E01.eng.srt", "eng"},
		{"Show.S01E01.en.srt", "eng"},
		{"Show.S01E01.jpn.srt", "jpn"},
		{"Show.S01E01.kor.srt", "kor"},
		{"Show.S01E01.srt", "eng"}, // 无中文无标签 → eng
		{"三体.S01E01.srt", "chi"},   // 含中文 → chi
		{"Show.S01E01.english.srt", "eng"},
		{"Show.S01E01.zh.srt", "chi"},
	}
	for _, c := range cases {
		stem := c.in
		if i := len(stem) - 4; i > 0 {
			stem = stem[:i]
		}
		if got := SubtitleLanguage(stem); got != c.want {
			t.Errorf("SubtitleLanguage(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestResolutionOf(t *testing.T) {
	if resolutionOf("Movie.2024.4K.mkv") != "2160p" {
		t.Error("4k should normalize to 2160p")
	}
	if resolutionOf("Movie.2024.UHD.mkv") != "2160p" {
		t.Error("uhd should normalize to 2160p")
	}
	if resolutionOf("Movie.2024.1080p.mkv") != "1080p" {
		t.Error("1080p")
	}
	if resolutionOf("Movie.2024.mkv") != "" {
		t.Error("no resolution should be empty")
	}
	// 词界：x4k 不算分辨率（前面是字母）。
	if resolutionOf("ax4k.mkv") != "" {
		t.Errorf("ax4k should not match: %q", resolutionOf("ax4k.mkv"))
	}
}

func TestEpisodeKey(t *testing.T) {
	if episodeKey("Show.S01E01.mkv") != "s01e01" {
		t.Errorf("got %q", episodeKey("Show.S01E01.mkv"))
	}
	if episodeKey("Show.1x02.mkv") != "1x02" {
		t.Errorf("got %q", episodeKey("Show.1x02.mkv"))
	}
	if episodeKey("Show.第3集.mkv") != "第3集" {
		t.Errorf("got %q", episodeKey("Show.第3集.mkv"))
	}
	if episodeKey("Show.EP12.mkv") != "ep12" {
		t.Errorf("got %q", episodeKey("Show.EP12.mkv"))
	}
	if episodeKey("Movie.2024.mkv") != "" {
		t.Errorf("movie should have no episode key: %q", episodeKey("Movie.2024.mkv"))
	}
}

func TestMatchSubtitleNames(t *testing.T) {
	names := []string{
		"Show.S01E01.mkv",
		"Show.S01E01.chi.srt",
		"Show.S01E01.eng.ass",
		"Show.S01E02.chi.srt", // 别的集，不应认给 E01
		"Show.S01E01.1080p.WEB-DL.mkv",
		"Movie.2024.1080p.mkv",
		"Movie.2024.2160p.srt", // 分辨率不一致，不应认给 1080p 版
		"Movie.2024.1080p.srt",
		"Show.S01E01.mkv.zh.srt", // rclone sidecar
		"random.txt",
	}
	got := MatchSubtitleNames("Show.S01E01.1080p.WEB-DL.mkv", names)
	want := map[string]bool{
		"Show.S01E01.chi.srt": true, "Show.S01E01.eng.ass": true,
		"Show.S01E01.mkv.zh.srt": true,
	}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for _, g := range got {
		if !want[g] {
			t.Errorf("unexpected %q", g)
		}
	}
	got2 := MatchSubtitleNames("Movie.2024.1080p.mkv", names)
	if len(got2) != 1 || got2[0] != "Movie.2024.1080p.srt" {
		t.Fatalf("movie match: %v", got2)
	}
}

func TestMatchShortSubtitleName(t *testing.T) {
	// 较短字幕名：视频带发布标签，字幕只有剧名+集号。
	names := []string{"Show.S01E01.ass", "Show.S01E01.1080p.WEB-DL.srt"}
	got := MatchSubtitleNames("Show.S01E01.1080p.WEB-DL.mkv", names)
	if len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}

func TestDetectExternalSubtitles(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("Show.S01E01.mkv", "fake video")
	mustWrite("Show.S01E01.chi.srt", "fake sub")
	mustWrite("Show.S01E01.eng.srt", "fake sub")
	mustWrite("Show.S01E02.chi.srt", "other ep")
	matched, unknown := DetectExternalSubtitles(filepath.Join(dir, "Show.S01E01.mkv"))
	if unknown {
		t.Fatal("should be known")
	}
	if len(matched) != 2 {
		t.Fatalf("got %v", matched)
	}
	langs := map[string]bool{}
	for _, m := range matched {
		langs[m.Language] = true
	}
	if !langs["chi"] || !langs["eng"] {
		t.Fatalf("languages: %v", matched)
	}
	// mount:// 路径不可访问 → 未知。
	_, unknown = DetectExternalSubtitles("mount://2/Show.S01E01.mkv")
	if !unknown {
		t.Fatal("mount path should be unknown")
	}
	// 空目录 → 已知空集合。
	dir2 := t.TempDir()
	mustWrite2 := func() {
		if err := os.WriteFile(filepath.Join(dir2, "Solo.mkv"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite2()
	matched, unknown = DetectExternalSubtitles(filepath.Join(dir2, "Solo.mkv"))
	if unknown || len(matched) != 0 {
		t.Fatalf("empty dir should be known-empty: unknown=%v matched=%v", unknown, matched)
	}
}

type fakeStore struct {
	cursor      int64
	items       []ItemRow
	dbSubs      map[int64]map[string]bool
	updates     []fakeUpdate
	savedCursor int64
}

type fakeUpdate struct {
	item    ItemRow
	streams []MatchedSubtitle
}

func (f *fakeStore) Cursor(ctx context.Context) (int64, error) { return f.cursor, nil }
func (f *fakeStore) FetchBatch(ctx context.Context, after int64, limit int) ([]ItemRow, error) {
	var out []ItemRow
	for _, it := range f.items {
		if it.ID > after {
			out = append(out, it)
		}
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}
func (f *fakeStore) DBExternalSubtitles(ctx context.Context, itemID int64) (map[string]bool, error) {
	return f.dbSubs[itemID], nil
}
func (f *fakeStore) UpdateExternalSubtitles(ctx context.Context, item ItemRow, streams []MatchedSubtitle) (int, error) {
	f.updates = append(f.updates, fakeUpdate{item, streams})
	f.dbSubs[item.ID] = map[string]bool{}
	for _, s := range streams {
		f.dbSubs[item.ID][s.Path] = true
	}
	return len(streams), nil
}
func (f *fakeStore) SaveCursor(ctx context.Context, cursor int64) error {
	f.savedCursor = cursor
	return nil
}

func TestRunnerRound(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Show.S01E01.mkv")
	if err := os.WriteFile(video, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Show.S01E01.chi.srt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := &fakeStore{
		cursor: 0,
		items: []ItemRow{
			{ID: 1, Name: "Show S01E01", FilePath: video},
			{ID: 2, Name: "Remote", FilePath: "mount://2/Show.S01E01.mkv"},
		},
		dbSubs: map[int64]map[string]bool{1: {}},
	}
	r := New(Config{Enabled: true, BatchLimit: 10000, Concurrency: 2}, store, nil, nil)
	res, err := r.RunBatch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 1 || res.Updated != 1 {
		t.Fatalf("res: %+v", res)
	}
	if len(store.updates) != 1 || len(store.updates[0].streams) != 1 {
		t.Fatalf("updates: %+v", store.updates)
	}
	if store.updates[0].streams[0].Language != "chi" {
		t.Fatalf("lang: %+v", store.updates[0].streams)
	}
	// 未知条目（mount）不推进游标：maxID 应为 1。
	if res.LastID != 1 || store.savedCursor != 1 {
		t.Fatalf("cursor: lastID=%d saved=%d", res.LastID, store.savedCursor)
	}
	// 第二轮：已一致，不再更新。
	res, err = r.RunBatch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 0 {
		t.Fatalf("second round should be no-op: %+v", res)
	}
}

func TestRunnerWraparound(t *testing.T) {
	store := &fakeStore{
		cursor: 5,
		items:  []ItemRow{{ID: 1, Name: "A", FilePath: "mount://2/A.mkv"}},
		dbSubs: map[int64]map[string]bool{},
	}
	r := New(Config{Enabled: true, BatchLimit: 10000, Concurrency: 1}, store, nil, nil)
	res, err := r.RunBatch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// 游标 5 之后无条目 → 绕回从头；mount 条目未知，checked=0，
	// 但游标不应回退（maxID 仍为 5，不写游标）。
	if res.Checked != 0 {
		t.Fatalf("res: %+v", res)
	}
	if store.savedCursor != 0 {
		t.Fatalf("cursor should not move backwards: %d", store.savedCursor)
	}
}
