package biz

// 工程攻坚批 5：管理端人物列表分页下推对拍。
//
// hAdminPeopleList 口径：tmdb 路＋name 路两条 GROUP BY
// 拉回 Go 内 fold 合并、排序、切片。批 5 实测 fold 下推
// SQL 反而更慢（见 adminPeoplePage 注释），管理端保留
// Go fold、只补覆盖索引。本测试用真库种子把现行实现与
// 旧口径 oracle（逐行复制批 5 前 fold 逻辑）逐字段对拍：
// key/name/image/tmdb_id/credits/works、排序 tiebreak、
// q 过滤、分页边界、空结果——索引与重构不许改结果。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"log/slog"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

const adminPeopleBatch5DDL = `
DROP TABLE IF EXISTS emby_people;
CREATE TABLE emby_people (
	id bigint PRIMARY KEY, item_id bigint, name text, role text,
	image text, sort_order bigint, person_tmdb_id text);
INSERT INTO emby_people (id, item_id, name, image, person_tmdb_id) VALUES
	-- tmdb 数字路：同人多作品，min(name) 与 max(image)
	(11, 100, '张三', 'http://img/zs.jpg', '101'),
	(12, 101, '张三', NULL, '101'),
	(13, 101, '张三丰', '', '101'),
	-- tmdb 数字路：无图
	(21, 100, '李四', NULL, '202'),
	(22, 102, '李四', NULL, '202'),
	-- tmdb 非数字路：fold 进 name 键，与 name 路同名合并
	(31, 100, 'John Smith', 'http://img/js.jpg', 'nm001'),
	(32, 103, 'John Smith', NULL, 'nm002'),
	-- name 路：大小写/多空格变体，SQL 分组键去空格、fold 键折叠空白
	(41, 100, 'john  smith', NULL, ''),
	(42, 104, 'JOHN SMITH', 'http://img/js2.jpg', NULL),
	(43, 105, 'JohnSmith', NULL, ''),
	-- name 路：纯中文同名
	(51, 100, '王小明', 'http://img/wxm.jpg', ''),
	(52, 106, '王小明', NULL, NULL),
	-- works 并列 tiebreak：同 works 不同 name
	(61, 100, 'Alice', NULL, '303'),
	(62, 100, 'bob', NULL, ''),
	(63, 100, 'Émile', NULL, ''),
	-- tmdb 数字路但 name 为空串
	(71, 100, '', NULL, '404'),
	-- name 路 name 为空串，与上一条 key 不同（tmdb:404 vs name:）
	(72, 107, '', 'http://img/empty.jpg', '');`

func adminPeopleBatch5Server(t *testing.T) *Server {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, adminPeopleBatch5DDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	return &Server{pool: pool, cfg: bizcfg.New(pool), log: slog.Default()}
}

// adminPeopleOracle 是批 5 前的旧口径：两路全量分组＋Go fold
// ＋排序＋切片，逐行复制旧 hAdminPeopleList 逻辑。
func adminPeopleOracle(t *testing.T, s *Server, q string, limit, offset int) (int64, []adminPersonGroup) {
	t.Helper()
	ctx := context.Background()
	q = strings.TrimSpace(q)
	groups := map[string]*adminPersonGroup{}
	fold := func(key, name string, image, tmdbID *string, credits, works int64) {
		g, ok := groups[key]
		if !ok {
			groups[key] = &adminPersonGroup{key: key, name: name, image: image,
				tmdbID: tmdbID, credits: credits, works: works}
			return
		}
		g.credits += credits
		g.works += works
		if g.image == nil && image != nil {
			g.image = image
		}
	}
	{
		conds := `person_tmdb_id IS NOT NULL AND person_tmdb_id <> ''`
		args := []any{}
		if q != "" {
			conds += ` AND (name ILIKE $1 OR person_tmdb_id = $2)`
			args = append(args, "%"+q+"%", q)
		}
		rows, err := s.pool.Query(ctx,
			`SELECT person_tmdb_id, count(id), count(DISTINCT item_id),
			        min(name), max(image)
			   FROM emby_people WHERE `+conds+`
			  GROUP BY person_tmdb_id ORDER BY person_tmdb_id`, args...)
		if err != nil {
			t.Fatalf("oracle tmdb query: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var tid string
			var credits, works int64
			var name *string
			var image *string
			if err := rows.Scan(&tid, &credits, &works, &name, &image); err == nil {
				nm := derefStr(name)
				if isDigitID(&tid) {
					tv := tid
					fold("tmdb:"+tid, nm, image, &tv, credits, works)
				} else {
					fold("name:"+normalizePersonName(nm), nm, image, nil, credits, works)
				}
			}
		}
	}
	{
		conds := `(person_tmdb_id IS NULL OR person_tmdb_id = '')`
		args := []any{}
		if q != "" {
			conds += ` AND name ILIKE $1`
			args = append(args, "%"+q+"%")
		}
		rows, err := s.pool.Query(ctx,
			`SELECT count(id), count(DISTINCT item_id), min(name), max(image)
			   FROM emby_people WHERE `+conds+`
			  GROUP BY replace(lower(trim(name)), ' ', '')
			  ORDER BY replace(lower(trim(name)), ' ', '')`, args...)
		if err != nil {
			t.Fatalf("oracle name query: %v", err)
		}
		defer rows.Close()
		for rows.Next() {
			var credits, works int64
			var name, image *string
			if err := rows.Scan(&credits, &works, &name, &image); err == nil {
				nm := derefStr(name)
				fold("name:"+normalizePersonName(nm), nm, image, nil, credits, works)
			}
		}
	}
	items := make([]adminPersonGroup, 0, len(groups))
	for _, g := range groups {
		items = append(items, *g)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].works != items[j].works {
			return items[i].works > items[j].works
		}
		if items[i].name != items[j].name {
			return items[i].name < items[j].name
		}
		return items[i].key < items[j].key
	})
	total := int64(len(items))
	page := []adminPersonGroup{}
	if offset < len(items) {
		end := offset + limit
		if end > len(items) {
			end = len(items)
		}
		page = items[offset:end]
	}
	return total, page
}

func TestAdminPeoplePageParity(t *testing.T) {
	s := adminPeopleBatch5Server(t)
	ctx := context.Background()
	cases := []struct {
		q             string
		limit, offset int
	}{
		{"", 50, 0},     // 默认页
		{"", 2, 0},      // 首页
		{"", 2, 2},      // 中间页
		{"", 2, 100},    // 偏移越界
		{"", 1, 0},      // 单条
		{"", 200, 3},    // 大 limit 带偏移
		{"张三", 50, 0},   // q 命中中文名
		{"101", 50, 0},  // q 命中 tmdb id
		{"john", 50, 0}, // q 大小写不敏感
		{"不存在的人", 50, 0},
		{"  张三  ", 50, 0}, // q 带空白（handler 先 TrimSpace）
	}
	for _, c := range cases {
		wantTotal, wantItems := adminPeopleOracle(t, s, c.q, c.limit, c.offset)
		gotTotal, gotItems := s.adminPeoplePage(ctx, strings.TrimSpace(c.q), c.limit, c.offset)
		if gotTotal != wantTotal {
			t.Errorf("q=%q limit=%d offset=%d: total = %d, want %d", c.q, c.limit, c.offset, gotTotal, wantTotal)
		}
		if !reflect.DeepEqual(gotItems, wantItems) {
			t.Errorf("q=%q limit=%d offset=%d: items mismatch\n got: %+v\nwant: %+v",
				c.q, c.limit, c.offset, gotItems, wantItems)
		}
	}
}

func TestAdminPeoplePageEmptyTable(t *testing.T) {
	s := adminPeopleBatch5Server(t)
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `DELETE FROM emby_people`); err != nil {
		t.Fatalf("clear: %v", err)
	}
	total, items := s.adminPeoplePage(ctx, "", 50, 0)
	if total != 0 || len(items) != 0 {
		t.Errorf("empty table: total=%d items=%d, want 0/0", total, len(items))
	}
}

func TestEnsurePeopleIndexesIdempotent(t *testing.T) {
	s := adminPeopleBatch5Server(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := s.ensurePeopleIndexes(ctx); err != nil {
			t.Fatalf("ensurePeopleIndexes run %d: %v", i, err)
		}
	}
	for _, idx := range []string{
		"idx_emby_people_name", "idx_emby_people_tmdb", "idx_emby_people_namekey",
	} {
		var n int
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_indexes WHERE indexname = $1`, idx).Scan(&n); err != nil {
			t.Fatalf("pg_indexes %s: %v", idx, err)
		}
		if n != 1 {
			t.Errorf("index %s count = %d, want 1", idx, n)
		}
	}
}
