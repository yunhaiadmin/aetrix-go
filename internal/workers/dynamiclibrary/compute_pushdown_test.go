package dynamiclibrary

// 批17 H11 谓词下推对拍（真库，MB_TEST_DATABASE_URL 门控）：
// 下推前后成员/stats 逐字段一致；下推后 baseItemQuery 只拉候选集。

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const pushdownDDL = `
DROP TABLE IF EXISTS emby_items, emby_libraries, emby_item_facets, emby_people, system_configs;
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, item_type text, library_id bigint,
	tmdb_id text, imdb_id text, external_ids text,
	production_year bigint, community_rating double precision,
	date_added timestamptz, sort_name text, name text,
	file_path text, width bigint, genres text,
	has_identity boolean, is_hidden boolean NOT NULL DEFAULT false,
	merged_into_id bigint, deleted_at timestamptz,
	is_announced boolean NOT NULL DEFAULT false);
CREATE TABLE emby_libraries (id bigint PRIMARY KEY, kind text);
CREATE TABLE emby_item_facets (item_id bigint, kind text, value text);
CREATE TABLE emby_people (item_id bigint, name text, person_tmdb_id text);
CREATE TABLE system_configs (key text PRIMARY KEY, value text);
INSERT INTO emby_libraries VALUES (1,'local');
INSERT INTO system_configs VALUES ('item_facets_backfill_max_id','99999999');
-- id, type, tmdb, year, rating, genres
INSERT INTO emby_items (id,item_type,library_id,tmdb_id,production_year,community_rating,
	date_added,sort_name,name,file_path,width,genres,has_identity)
VALUES
 (1,'movie',1,'101',2021,8.5,now(),'a','甲','/m/甲.2021.2160p.WEB-DL.mkv',3840,'动作',true),
 (2,'movie',1,'102',2019,9.0,now(),'b','乙','/m/乙.2019.1080p.BluRay.mkv',1920,'动作',true),
 (3,'movie',1,'103',2022,7.0,now(),'c','丙','/m/丙.2022.1080p.WEB-DL.mkv',1920,'喜剧',true),
 (4,'series',1,'104',2023,8.0,now(),'d','丁','/m/丁.2023.1080p.WEB-DL.mkv',1920,'动作',true),
 (5,'movie',1,'101',2021,8.5,now(),'a2','甲副本','/m/甲2.2021.1080p.WEB-DL.mkv',1920,'动作',true),
 (6,'movie',1,NULL,NULL,NULL,now(),'e','戊','/m/戊.mkv',NULL,'动作',true),
 (7,'movie',1,'107',2024,9.5,now(),'f','己','/m/己.2024.2160p.REMUX.mkv',3840,'科幻',false);
INSERT INTO emby_item_facets VALUES
 (1,'genre','动作'),(2,'genre','动作'),(3,'genre','喜剧'),
 (4,'genre','动作'),(5,'genre','动作'),(6,'genre','动作'),(7,'genre','科幻');
INSERT INTO emby_people VALUES (1,'演员甲','777'),(3,'演员甲','777'),(4,'演员乙','888');
`

type stubChart struct{ entries []any }

func (s stubChart) Configured(context.Context) bool { return true }
func (s stubChart) Trending(context.Context, string, string, int) (map[string]any, error) {
	return map[string]any{"results": s.entries}, nil
}
func (s stubChart) Popular(context.Context, string, int) (map[string]any, error) {
	return map[string]any{"results": s.entries}, nil
}
func (s stubChart) TopRated(context.Context, string, int) (map[string]any, error) {
	return map[string]any{"results": s.entries}, nil
}

func TestComputeMembersPushdownEquivalence(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, pushdownDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	chart := stubChart{entries: []any{
		map[string]any{"id": float64(104), "media_type": "tv"},
		map[string]any{"id": float64(101), "media_type": "movie"},
		map[string]any{"id": float64(999), "media_type": "movie"},
		map[string]any{"id": float64(102), "media_type": "movie"},
	}}
	r := &Runner{pool: pool, tmdb: chart}
	yearMin, yearMax, ratingMin := 2020, 2023, 8.0
	cases := []struct {
		name    string
		rule    *Rule
		wantIDs []int64
		want    refreshStats
	}{
		{"genre+year+rating", &Rule{ContentTypes: []string{"movie", "series"}, Sort: "rating",
			Filters: filterRule{Genres: []string{"动作"}, YearMin: &yearMin, YearMax: &yearMax, RatingMin: &ratingMin}},
			[]int64{1, 4}, refreshStats{AfterFilters: 3, Total: 2}}, // 1,4,5 过滤后；1/5 同 tmdb 去重留 1
		{"person", &Rule{ContentTypes: []string{"movie", "series"}, Sort: "rating",
			Filters: filterRule{PersonTMDBID: "777"}},
			[]int64{1, 3}, refreshStats{AfterFilters: 2, Total: 2}},
		{"person-name", &Rule{ContentTypes: []string{"movie", "series"}, Sort: "name",
			Filters: filterRule{PersonName: "演员乙"}},
			[]int64{4}, refreshStats{AfterFilters: 1, Total: 1}},
		{"chart+year", &Rule{ContentTypes: []string{"movie", "series"},
			Chart:   &chartRule{Source: "tmdb_trending", MediaKind: "all", Pages: 1},
			Filters: filterRule{YearMin: &yearMin}},
			// MatchedLocal 不受过滤影响：104/101/102 本地有、999 无 → 3；
			// 成员按榜单序且过年份过滤：104(2023),101(2021)；102 年份 2019 被滤。
			[]int64{4, 1}, refreshStats{ChartReturned: 4, MatchedLocal: 3, AfterFilters: 3, Total: 2}},
		{"genre-nomatch", &Rule{ContentTypes: []string{"movie", "series"},
			Filters: filterRule{Genres: []string{"恐怖"}}},
			[]int64{}, refreshStats{AfterFilters: 0, Total: 0}},
	}
	for _, c := range cases {
		res, err := r.ComputeMembers(ctx, c.rule)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var ids []int64
		for _, m := range res.Members {
			ids = append(ids, m.ItemID)
		}
		if ids == nil {
			ids = []int64{}
		}
		if !reflect.DeepEqual(ids, c.wantIDs) {
			t.Errorf("%s members = %v, want %v", c.name, ids, c.wantIDs)
		}
		if res.Stats != c.want {
			t.Errorf("%s stats = %+v, want %+v", c.name, res.Stats, c.want)
		}
	}
}

// 下推形状断言：带过滤的 base 查询只回候选行（旧实现回全量，此测试先红）。
func TestBaseItemQueryPushdownNarrows(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, pushdownDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	r := &Runner{pool: pool}
	yearMin, ratingMin := 2020, 8.0
	rule := &Rule{ContentTypes: []string{"movie", "series"},
		Filters: filterRule{Genres: []string{"动作"}, YearMin: &yearMin, RatingMin: &ratingMin}}
	pd, err := r.resolvePushdown(ctx, rule)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := r.baseItemQuery(ctx, rule, []int64{1}, pd)
	if err != nil {
		t.Fatal(err)
	}
	// 候选 = 动作 ∧ 年份>=2020 ∧ 评分>=8 → 1,4,5（6 无年份评分、2 年份不符、3 流派不符、7 流派不符）
	if len(rows) != 3 {
		t.Fatalf("pushdown rows = %d, want 3", len(rows))
	}
}
