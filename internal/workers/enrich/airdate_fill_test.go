package enrich

import (
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// 2026-12-09 日历数据落地 W1 回归：单集 air_date 解析与写入。
func TestEpisodeAirDateParse(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string]any
		want string // "" 表示期望 nil
	}{
		{"正常日期", map[string]any{"air_date": "2026-12-09"}, "2026-12-09"},
		{"单位数月日", map[string]any{"air_date": "2026-1-5"}, "2026-01-05"},
		{"空串", map[string]any{"air_date": ""}, ""},
		{"缺键", map[string]any{}, ""},
		{"nil 数据", nil, ""},
		{"零日期", map[string]any{"air_date": "0000-00-00"}, ""},
		{"不存在的日历日", map[string]any{"air_date": "2026-02-30"}, ""},
		{"月份越界", map[string]any{"air_date": "2026-13-01"}, ""},
		{"非日期串", map[string]any{"air_date": "TBA"}, ""},
		{"非字符串", map[string]any{"air_date": 20261209}, ""},
	} {
		got := tmdb.EpisodeAirDate(tc.data)
		if tc.want == "" {
			if got != nil {
				t.Errorf("%s: got %v, want nil", tc.name, got)
			}
			continue
		}
		if got == nil {
			t.Errorf("%s: got nil, want %s", tc.name, tc.want)
			continue
		}
		if got.Format("2006-01-02") != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got.Format("2006-01-02"), tc.want)
		}
		if got.Hour() != 0 || got.Minute() != 0 || got.Second() != 0 {
			t.Errorf("%s: 落库应为零点，got %v", tc.name, got)
		}
	}
}

func TestApplyEpisodeTmdbAirDate(t *testing.T) {
	airDate := time.Date(2026, 12, 9, 0, 0, 0, 0, time.Local)
	existing := time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local)
	newItem := func(row map[string]any) *Item {
		return NewItemFromRow(row)
	}
	data := map[string]any{"air_date": "2026-12-09"}
	fields := map[string]bool{"title": false, "overview": false, "still": false}

	// 缺日期时只填空写回。
	it := newItem(map[string]any{"id": int64(1), "item_type": "episode"})
	updated, _ := ApplyEpisodeTmdb(it, data, fields)
	if !updated {
		t.Errorf("缺日期时应返回有更新")
	}
	got := it.TimePtr("premiere_date")
	if got == nil || !got.Equal(airDate) {
		t.Errorf("缺日期时 premiere_date = %v, want %v", got, airDate)
	}

	// 已有日期时不动（只填空）。
	it = newItem(map[string]any{"id": int64(1), "item_type": "episode", "premiere_date": existing})
	ApplyEpisodeTmdb(it, data, fields)
	if got := it.TimePtr("premiere_date"); got == nil || !got.Equal(existing) {
		t.Errorf("已有日期时应不动，got %v, want %v", got, existing)
	}

	// 非法 air_date 不写。
	it = newItem(map[string]any{"id": int64(1), "item_type": "episode"})
	ApplyEpisodeTmdb(it, map[string]any{"air_date": "2026-02-30"}, fields)
	if got := it.TimePtr("premiere_date"); got != nil {
		t.Errorf("非法 air_date 应丢弃，got %v", got)
	}

	// 锁定行不写。
	it = newItem(map[string]any{"id": int64(1), "item_type": "episode", "metadata_locked": true})
	ApplyEpisodeTmdb(it, data, fields)
	if got := it.TimePtr("premiere_date"); got != nil {
		t.Errorf("锁定行不应写 TMDB 日期，got %v", got)
	}

	// 解绑行不写。
	it = newItem(map[string]any{"id": int64(1), "item_type": "episode", "manual_unbound": true})
	ApplyEpisodeTmdb(it, data, fields)
	if got := it.TimePtr("premiere_date"); got != nil {
		t.Errorf("解绑行不应写 TMDB 日期，got %v", got)
	}
}

func TestDetailsNeededForPremiereDate(t *testing.T) {
	full := map[string]any{
		"id": int64(1), "item_type": "series",
		"imdb_id": "tt1234567", "studios": "制作公司",
		// 2026-12-09 播出平台 PR-2：剧的“齐全”含 networks，
		// 缺 networks 时详情落库门同样触发。
		"networks": "HBO",
		// 2026-12-09 播出平台 PR-3：剧的“齐全”含两 logo 列，
		// 缺 logo 时详情落库门同样触发。
		"studios_logos":  "/logo.png",
		"networks_logos": "/hbo.png",
		"premiere_date":  time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	}
	if got := detailsNeededFor(NewItemFromRow(full), false, true); got {
		t.Errorf("各项齐全时不应触发详情落库")
	}
	delete(full, "premiere_date")
	if got := detailsNeededFor(NewItemFromRow(full), false, true); !got {
		t.Errorf("只缺 premiere_date 时应触发详情落库（否则回捞入队也白跑）")
	}
}
