package biz

// 台账 P3 回归：
//   - L-023/L-024 邮箱查重/查找大小写敏感精确匹配、找回密码
//     ILIKE 未转义通配符（%@% 可命中最小 id 有邮箱用户烧额度）；
//   - L-084 probe_queue_high 告警数全部 pending，含已可判 done
//     的假排队行（codec+duration 齐、已探过/有内部流）。
// 真库门控同 admin_people_pagination_test。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

func ledgerP3Server(t *testing.T, ddl string) *Server {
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
	if _, err := pool.Exec(ctx, ddl); err != nil {
		t.Fatalf("setup: %v", err)
	}
	return &Server{pool: pool, cfg: bizcfg.New(pool), log: slog.Default()}
}

func TestUserIDByEmailCICaseInsensitiveNoWildcard(t *testing.T) {
	s := ledgerP3Server(t, `
		DROP TABLE IF EXISTS web_users;
		CREATE TABLE web_users (id bigint PRIMARY KEY, email text);
		INSERT INTO web_users (id, email) VALUES
			(1, 'Alice@Example.com'), (2, 'bob@example.com');`)
	ctx := context.Background()
	// 大小写不敏感：注册查重/改邮箱/找回三口同口径。
	id, err := s.userIDByEmailCI(ctx, "alice@example.COM")
	if err != nil || id != 1 {
		t.Fatalf("userIDByEmailCI(alice@example.COM) = %d, %v; want 1", id, err)
	}
	// 通配符不当模式：%@% 不许命中任何人（L-024 烧额度形态）。
	if id, err := s.userIDByEmailCI(ctx, "%@%"); err == nil {
		t.Fatalf("userIDByEmailCI(%%@%%) = %d, want 未找到错误", id)
	}
	if id, err := s.userIDByEmailCI(ctx, "bob@example.co_"); err == nil {
		t.Fatalf("userIDByEmailCI(bob@example.co_) = %d, want 未找到错误", id)
	}
}

func TestProbeQueueHighCountsOnlyClaimable(t *testing.T) {
	s := ledgerP3Server(t, `
		DROP TABLE IF EXISTS emby_media_streams;
		DROP TABLE IF EXISTS emby_items;
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY, item_type text, file_path text,
			probe_status text, probe_next_retry_at timestamp,
			video_codec text, duration_ticks bigint,
			last_probed_at timestamp,
			deleted_at timestamp, merged_into_id bigint);
		CREATE TABLE emby_media_streams (item_id bigint, is_external boolean);
		INSERT INTO emby_items (id, item_type, file_path, probe_status, video_codec, duration_ticks, last_probed_at) VALUES
			-- 真排队：缺 codec，可认领
			(1, 'episode', 'mount://1/a.mkv', 'pending', NULL, NULL, NULL),
			-- 假排队：codec+duration 齐且探过，Triage 应判 done，不计数
			(2, 'episode', 'mount://1/b.mkv', 'pending', 'hevc', 1000, now()),
			-- 假排队：codec+duration 齐且有内部流，不计数
			(3, 'movie', 'mount://1/c.mkv', 'pending', 'h264', 1000, NULL),
			-- 补流排队：codec 齐、从未探过、无内部流，ClaimRows 第二分支可认领，计数
			(4, 'episode', 'mount://1/d.mkv', 'pending', 'hevc', 1000, NULL),
			-- 无路径：Triage 应判 skipped，不计数
			(5, 'series', NULL, 'pending', NULL, NULL, NULL),
			-- 重试未到期：暂不可认领，不计数
			(6, 'episode', 'mount://1/f.mkv', 'pending', NULL, NULL, NULL);
		UPDATE emby_items SET probe_next_retry_at = now() + interval '1 hour' WHERE id = 6;
		INSERT INTO emby_media_streams (item_id, is_external) VALUES (3, false);`)
	v, _, ok := s.alertMetricValue(context.Background(), "probe_queue_high", 5000)
	if !ok {
		t.Fatal("alertMetricValue probe_queue_high ok=false")
	}
	if v != 2 {
		t.Fatalf("probe_queue_high = %v, want 2（仅真排队 id=1 与补流排队 id=4）", v)
	}
}
