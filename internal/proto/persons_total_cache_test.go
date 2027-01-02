package proto

// /Persons 分组总数进程内 TTL 缓存测试（真库，MB_TEST_DATABASE_URL 门控）：
// 命中期内总数不重新查库；TTL 过期后重新查库得到最新总数；页查询每次现查。

import (
	"context"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

func TestPersonsTotalTTLCacheHitAndExpiry(t *testing.T) {
	s := personsBatch5Server(t)
	ctx := context.Background()

	// 先用长 TTL 验证命中：第一次查得到 8 个不同姓名。
	s.personsTotalCache = readapi.NewTTLMap[string, int64](time.Minute)
	_, total, err := s.personsPage(ctx, 5000, 0)
	if err != nil {
		t.Fatalf("personsPage first: %v", err)
	}
	if total != 8 {
		t.Fatalf("initial total = %d, want 8", total)
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO emby_people (id, item_id, name, image, person_tmdb_id)
		 VALUES (901, 100, '新演员A', NULL, '')`); err != nil {
		t.Fatalf("insert new person: %v", err)
	}
	items, total, err := s.personsPage(ctx, 5000, 0)
	if err != nil {
		t.Fatalf("personsPage cached: %v", err)
	}
	if total != 8 {
		t.Errorf("cached total = %d, want 8 (cache hit within TTL)", total)
	}
	// 页查询不走缓存：新演员已出现在本页（总数短暂滞后属 TTL 预期）。
	if len(items) != 9 {
		t.Errorf("page len = %d, want 9 (page query not cached)", len(items))
	}

	// 换成短 TTL 验证过期后回源：缓存 9 → 再插一人 → 过期后得到 10。
	s.personsTotalCache = readapi.NewTTLMap[string, int64](20 * time.Millisecond)
	_, total, err = s.personsPage(ctx, 5000, 0)
	if err != nil {
		t.Fatalf("personsPage short ttl first: %v", err)
	}
	if total != 9 {
		t.Fatalf("short ttl initial total = %d, want 9", total)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO emby_people (id, item_id, name, image, person_tmdb_id)
		 VALUES (902, 100, '新演员B', NULL, '')`); err != nil {
		t.Fatalf("insert second new person: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	_, total, err = s.personsPage(ctx, 5000, 0)
	if err != nil {
		t.Fatalf("personsPage after expiry: %v", err)
	}
	if total != 10 {
		t.Errorf("total after TTL expiry = %d, want 10", total)
	}
}
