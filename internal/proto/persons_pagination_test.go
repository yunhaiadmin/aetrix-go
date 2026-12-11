package proto

// 工程攻坚批 5：/Persons 分页下推对拍。
//
// handlePersons 旧口径：全量 GROUP BY name 拉回内存再切片。
// 新口径：GROUP BY … LIMIT/OFFSET + 分组计数取总数。
// 本测试用真库种子，把新实现与旧口径 oracle（全量拉回＋
// 内存切片，逐行复制旧逻辑）逐字段对拍：排序、总数、
// 分页边界、空结果、有图标记。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

const personsBatch5DDL = `
DROP TABLE IF EXISTS emby_people;
CREATE TABLE emby_people (
	id bigint PRIMARY KEY, item_id bigint, name text, role text,
	image text, sort_order bigint, person_tmdb_id text);
INSERT INTO emby_people (id, item_id, name, image, person_tmdb_id) VALUES
	(11, 100, '张三', 'http://img/zs.jpg', '101'),
	(12, 101, '张三', NULL, '101'),
	(13, 102, '张三', '', '101'),
	(21, 100, '李四', NULL, ''),
	(22, 103, '李四', NULL, NULL),
	(31, 100, 'Alice Smith', 'http://img/alice.jpg', '202'),
	(32, 104, 'Alice Smith', 'http://img/alice2.jpg', '202'),
	(41, 100, 'bob', '', ''),
	(51, 100, '王小明', 'http://img/wxm.jpg', '303'),
	(61, 100, 'Émile', NULL, ''),
	(71, 100, '10号演员', 'http://img/10.jpg', ''),
	(81, 100, 'Zed', NULL, '404');`

func personsBatch5Server(t *testing.T) *Server {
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
	if _, err := pool.Exec(ctx, personsBatch5DDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(pool, cfg)
}

// personsOracle 是批 5 前的旧口径：全量分组拉回内存切片。
func personsOracle(t *testing.T, s *Server, limit, start int) ([]personEntry, int64) {
	t.Helper()
	ctx := context.Background()
	rows, err := s.pool.Query(ctx,
		`SELECT name, MIN(id), MAX(image) FROM emby_people GROUP BY name ORDER BY name`)
	if err != nil {
		t.Fatalf("oracle query: %v", err)
	}
	defer rows.Close()
	type personRow struct {
		name string
		pid  int64
		img  *string
	}
	var all []personRow
	for rows.Next() {
		var pr personRow
		if err := rows.Scan(&pr.name, &pr.pid, &pr.img); err != nil {
			t.Fatalf("oracle scan: %v", err)
		}
		all = append(all, pr)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("oracle rows: %v", err)
	}
	total := int64(len(all))
	page := all
	if start >= len(page) {
		page = []personRow{}
	} else {
		page = page[start:]
	}
	if limit < len(page) {
		page = page[:limit]
	}
	items := make([]personEntry, 0, len(page))
	for _, pr := range page {
		tags := map[string]any{}
		if pr.img != nil && *pr.img != "" {
			tags["Primary"] = strconv.FormatInt(pr.pid, 10)
		}
		items = append(items, personEntry{
			Name:              pr.name,
			ID:                strconv.FormatInt(pr.pid, 10),
			Type:              "Person",
			ImageTags:         tags,
			BackdropImageTags: []any{},
		})
	}
	return items, total
}

func TestPersonsPageParity(t *testing.T) {
	s := personsBatch5Server(t)
	ctx := context.Background()
	cases := []struct{ limit, start int }{
		{5000, 0},   // 默认全量页
		{2, 0},      // 首页
		{2, 2},      // 中间页
		{2, 6},      // 末页不满
		{2, 7},      // 起点恰在总数
		{2, 100},    // 起点越界
		{0, 0},      // limit 0
		{1, 0},      // 单条
		{5000, 3},   // 大 limit 带偏移
		{3, 100000}, // StartIndex 钳制上界
	}
	for _, c := range cases {
		wantItems, wantTotal := personsOracle(t, s, c.limit, c.start)
		gotItems, gotTotal, err := s.personsPage(ctx, c.limit, c.start)
		if err != nil {
			t.Fatalf("limit=%d start=%d: personsPage err: %v", c.limit, c.start, err)
		}
		if gotTotal != wantTotal {
			t.Errorf("limit=%d start=%d: total = %d, want %d", c.limit, c.start, gotTotal, wantTotal)
		}
		if !reflect.DeepEqual(gotItems, wantItems) {
			t.Errorf("limit=%d start=%d: items mismatch\n got: %+v\nwant: %+v",
				c.limit, c.start, gotItems, wantItems)
		}
	}
}

func TestPersonsPageEmptyTable(t *testing.T) {
	s := personsBatch5Server(t)
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `DELETE FROM emby_people`); err != nil {
		t.Fatalf("clear: %v", err)
	}
	items, total, err := s.personsPage(ctx, 5000, 0)
	if err != nil {
		t.Fatalf("personsPage err: %v", err)
	}
	if total != 0 || len(items) != 0 {
		t.Errorf("empty table: total=%d items=%d, want 0/0", total, len(items))
	}
	// handler 形状：Items 必须是 [] 不是 null。
	req := httptest.NewRequest("GET", "/emby/Persons", nil)
	rec := httptest.NewRecorder()
	s.handlePersons(rec, req, nil)
	if rec.Code != 200 {
		t.Fatalf("handlePersons status = %d, want 200", rec.Code)
	}
	var out personsResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Items == nil || out.TotalRecordCount != 0 || out.StartIndex != 0 {
		t.Errorf("handler empty shape: %+v", out)
	}
}

func TestPersonsHandlerShapeParity(t *testing.T) {
	s := personsBatch5Server(t)
	wantItems, wantTotal := personsOracle(t, s, 2, 1)
	req := httptest.NewRequest("GET", "/emby/Persons?Limit=2&StartIndex=1", nil)
	rec := httptest.NewRecorder()
	s.handlePersons(rec, req, nil)
	if rec.Code != 200 {
		t.Fatalf("handlePersons status = %d, want 200", rec.Code)
	}
	var out personsResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.TotalRecordCount != wantTotal || out.StartIndex != 1 {
		t.Errorf("handler total/start = %d/%d, want %d/1", out.TotalRecordCount, out.StartIndex, wantTotal)
	}
	if !reflect.DeepEqual(out.Items, wantItems) {
		t.Errorf("handler items mismatch\n got: %+v\nwant: %+v", out.Items, wantItems)
	}
}
