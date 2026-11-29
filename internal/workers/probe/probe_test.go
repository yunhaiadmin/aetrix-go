package probe

import (
	"errors"
	"testing"
	"time"
)

func TestMountKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"mount://12/sub/dir/file.mkv", "mount://12/"},
		{"mount://3", "mount://3/"},
		{"https://cdn.example.com:8443/a/b.mkv", "https://cdn.example.com:8443/"},
		{"http://127.0.0.1:5574/x", "http://127.0.0.1:5574/"},
		{"/mnt/paul/movies/a.mkv", "/mnt/paul/"},
		{"/data/file.mkv", "/data/"},
		{"file.mkv", "/file.mkv/"},
		{"", "/"},
		{"  mount://7/a.mkv ", "mount://7/"},
	}
	for _, c := range cases {
		if got := MountKey(c.in); got != c.want {
			t.Errorf("MountKey(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestBreakerTripsAndResets(t *testing.T) {
	b := NewMountBreaker(3, 300, 3600)
	if b.RecordTimeout("k") || b.RecordTimeout("k") {
		t.Fatal("should not trip before threshold")
	}
	if !b.RecordTimeout("k") {
		t.Fatal("should trip at threshold")
	}
	if b.Allow("k") {
		t.Fatal("open breaker must not allow")
	}
	if keys := b.OpenKeys(); len(keys) != 1 || keys[0] != "k" {
		t.Fatalf("OpenKeys = %v", keys)
	}
	// record_ok 清零失败计数但不提前关闭已打开的熔断（Python 口径）。
	b.RecordOK("k")
	if b.Allow("k") {
		t.Fatal("record_ok must not close an open breaker early")
	}
	snap := b.Snapshot()
	if snap["k"].ConsecutiveTimeouts != 0 || snap["k"].Trips != 1 {
		t.Fatalf("snapshot = %+v", snap["k"])
	}
}

func TestBreakerCooldownDoubles(t *testing.T) {
	b := NewMountBreaker(1, 100, 250)
	b.RecordTimeout("k")
	st := b.state["k"]
	if st.cooldown != 200 {
		t.Fatalf("cooldown after first trip = %v, want 200", st.cooldown)
	}
	st.openUntil = 0 // 模拟冷却已过
	b.RecordTimeout("k")
	if st.cooldown != 250 {
		t.Fatalf("cooldown must cap at max 250, got %v", st.cooldown)
	}
}

func TestClassifyResolveError(t *testing.T) {
	cases := []struct {
		msg  string
		want string
	}{
		{"HTTP 403 from api", "quota"},
		{"daily quota exceeded", "quota"},
		{"配额不足", "quota"},
		{"HTTP 429 too many", "ratelimit"},
		{"HTTP 502 bad gateway", "server"},
		{"HTTP 401 unauthorized", "auth"},
		{"HTTP 404 gone", "not_found"},
		{"connection reset", ""},
	}
	for _, c := range cases {
		if got := ClassifyResolveError(errors.New(c.msg)); got != c.want {
			t.Errorf("ClassifyResolveError(%q) = %q, want %q", c.msg, got, c.want)
		}
	}
}

func TestDriveAPIMediaURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://drive.google.com/uc?export=download&id=ABC123",
			"https://www.googleapis.com/drive/v3/files/ABC123?alt=media"},
		{"https://drive.usercontent.google.com/download?id=XYZ&export=download&confirm=t",
			"https://www.googleapis.com/drive/v3/files/XYZ?alt=media&supportsAllDrives=true"},
		{"https://example.com/file.mkv", "https://example.com/file.mkv"},
		{"https://drive.google.com/file/d/ABC/view", "https://drive.google.com/file/d/ABC/view"},
		{"/mnt/local/file.mkv", "/mnt/local/file.mkv"},
	}
	for _, c := range cases {
		if got := DriveAPIMediaURL(c.in); got != c.want {
			t.Errorf("DriveAPIMediaURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParseFFprobeChapters(t *testing.T) {
	raw := []map[string]any{
		{"start_time": "60.5", "tags": map[string]any{"title": "Credits"}},
		{"start_time": "0", "tags": map[string]any{"title": "Opening"}},
		{"start_time": "30.25", "tags": map[string]any{"name": "Part 2"}},
		{"start_time": "-5", "tags": map[string]any{}},
	}
	got := ParseFFprobeChapters(raw)
	if len(got) != 4 {
		t.Fatalf("len = %d", len(got))
	}
	// 排序后：Opening(0)、负数钳 0 的无名章(0)、Part 2(30.25s)、Credits(60.5s)。
	if got[0].Name != "Opening" || got[0].StartTicks != 0 {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].StartTicks != 0 {
		t.Fatalf("negative start must clamp to 0: %+v", got[1])
	}
	if got[2].Name != "Part 2" || got[2].StartTicks != 302500000 {
		t.Fatalf("got[2] = %+v", got[2])
	}
	if got[3].Name != "Credits" || got[3].StartTicks != 605000000 {
		t.Fatalf("got[3] = %+v", got[3])
	}
}

func TestDeriveChapterSegments(t *testing.T) {
	chapters := []Chapter{
		{Name: "Opening", StartTicks: 0},
		{Name: "Chapter 2", StartTicks: 100_000_000},
		{Name: "Episode", StartTicks: 200_000_000},
		{Name: "Ending Credits", StartTicks: 900_000_000},
	}
	segs := DeriveChapterSegments(chapters, 1_000_000_000)
	byType := map[string]DerivedSegment{}
	for _, s := range segs {
		byType[s.Type] = s
	}
	intro, ok := byType["intro"]
	if !ok || intro.StartTicks != 0 || intro.EndTicks != 100_000_000 {
		t.Fatalf("intro = %+v ok=%v", intro, ok)
	}
	outro, ok := byType["outro"]
	if !ok || outro.StartTicks != 900_000_000 || outro.EndTicks != 1_000_000_000 {
		t.Fatalf("outro = %+v ok=%v", outro, ok)
	}
	if _, ok := byType["recap"]; ok {
		t.Fatal("no recap chapter expected")
	}
}

func TestDeriveSkipsUnnamedAndEmptyDuration(t *testing.T) {
	chapters := []Chapter{
		{Name: "1", StartTicks: 0},
		{Name: "Intro", StartTicks: 10},
	}
	// duration 0：intro 无下一章、end=0 <= start → 跳过。
	if segs := DeriveChapterSegments(chapters, 0); len(segs) != 0 {
		t.Fatalf("segs = %+v", segs)
	}
}

func TestMp4ProbeBytes(t *testing.T) {
	// 构造：ftyp(24) + mdat 头（声明大长度）+ 若干字节 + moov 盒。
	head := make([]byte, 0, 64)
	head = append(head, 0, 0, 0, 24)
	head = append(head, []byte("ftypisom")...)
	head = append(head, make([]byte, 12)...) // ftyp 共 24 字节
	// mdat 头：声明 size=10000
	mdatAt := len(head)
	head = append(head, 0, 0, 0x27, 0x10) // 10000
	head = append(head, []byte("mdat")...)
	head = append(head, make([]byte, 100)...)
	// tail：一些 mdat 数据 + moov(size=16)
	tail := make([]byte, 0, 64)
	tail = append(tail, make([]byte, 50)...)
	tail = append(tail, 0, 0, 0, 16)
	tail = append(tail, []byte("moov")...)
	tail = append(tail, make([]byte, 8)...)
	out := mp4ProbeBytes(head, tail)
	if out == nil {
		t.Fatal("mp4ProbeBytes returned nil")
	}
	if len(out) != len(head)+16 {
		t.Fatalf("len = %d, want %d", len(out), len(head)+16)
	}
	// mdat 声明长度应被改写为 moov 起点 - mdat 起点。
	gotSize := int64(uint32(out[mdatAt])<<24 | uint32(out[mdatAt+1])<<16 |
		uint32(out[mdatAt+2])<<8 | uint32(out[mdatAt+3]))
	want := int64(len(head) - mdatAt)
	if gotSize != want {
		t.Fatalf("mdat rewritten size = %d, want %d", gotSize, want)
	}
}

func TestBudgetDiscardTimeouts(t *testing.T) {
	b := NewBudget(time.Minute)
	b.raw.Add(3)
	if b.TimeoutCount() != 3 {
		t.Fatalf("count = %d", b.TimeoutCount())
	}
	b.DiscardTimeouts(2)
	if b.TimeoutCount() != 1 {
		t.Fatalf("after discard count = %d", b.TimeoutCount())
	}
}

func TestHasUsefulData(t *testing.T) {
	if (&ProbeInfo{}).HasUsefulData() {
		t.Fatal("empty info must not be useful")
	}
	if !(&ProbeInfo{Width: 1920}).HasUsefulData() {
		t.Fatal("width counts as useful")
	}
	if !(&ProbeInfo{DurationTicks: 1}).HasUsefulData() {
		t.Fatal("duration counts as useful")
	}
}
