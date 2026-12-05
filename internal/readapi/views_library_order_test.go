package readapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

// 本文件覆盖「媒体库排序合并」后的 Views 生效排序（真库，
// MB_TEST_DATABASE_URL 门控）：
//   - 排序只有一处口径：用户存了 sort 的库按用户 sort 在前，
//     没存的按默认序（sort_order→id，即原 L4 库设序冻结值）
//     跟在后面；无设置用户整表默认序；
//   - 该排序在不带 ApplyLibrarySettings 的普通 Views（片库
//     索引页、第三方客户端同一出口）同样生效——本文件的主
//     证据；
//   - ApplyLibrarySettings 路径的主题过滤与隐藏语义不变，
//     段内排序与全局生效排序同口径。
// 夹具与生产同形：15 个库，sort_order 按生产现行值
// （17→1, 16→2, 15→3, 1→4, 2→5, 3→6, 4→7, 5→8, 6→9,
// 7→10, 9→11, 10→12, 11→13, 12→14, 14→15），默认序即
// [17 16 15 1 2 3 4 5 6 7 9 10 11 12 14]。库 1、11 内容
// 全动画 → 动漫类，其余剧情 → 影视类。

var orderDefaultIDs = []int64{17, 16, 15, 1, 2, 3, 4, 5, 6, 7, 9, 10, 11, 12, 14}

func orderGUIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = "ord-guid-" + strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

func viewsOrderServer(t *testing.T) (*Server, *pgxpool.Pool, map[int64]string) {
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
	if _, err := pool.Exec(ctx, viewsSettingsSchema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	// staff 用户（可见范围不设限）：11 无设置、12 部分存序、
	// 13 完整存序、14 opt-in 回归用。
	tokens := map[int64]string{}
	for _, id := range []int64{11, 12, 13, 14} {
		raw := "order-token-" + strconv.FormatInt(id, 10)
		tokens[id] = raw
		sum := sha256.Sum256([]byte(raw))
		if _, err := pool.Exec(ctx,
			`INSERT INTO web_users (id, username, is_active, is_staff)
			 VALUES ($1, $2, true, true)`, id, "orduser"+strconv.FormatInt(id, 10)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO emby_api_tokens (user_id, token, is_revoked)
			 VALUES ($1, $2, false)`, id, hex.EncodeToString(sum[:])); err != nil {
			t.Fatalf("seed token: %v", err)
		}
	}
	// 15 个本地库（生产同形 sort_order）＋每库一条目供分类：
	// 库 1、11 的条目挂「动画」facet（占比 1 → 动漫类），
	// 其余挂「剧情」（→ 影视类）。
	sortOf := map[int64]int64{}
	for rank, id := range orderDefaultIDs {
		sortOf[id] = int64(rank + 1)
	}
	var libRows, itemRows, facetRows []string
	for _, id := range orderDefaultIDs {
		guid := "ord-guid-" + strconv.FormatInt(id, 10)
		ct := "tvshows"
		if id == 9 || id == 10 || id == 11 || id == 14 || id == 15 {
			ct = "movies"
		}
		libRows = append(libRows, "("+strconv.FormatInt(id, 10)+", '"+guid+"', '库"+
			strconv.FormatInt(id, 10)+"', '"+ct+"', true, false, 'local', "+
			strconv.FormatInt(sortOf[id], 10)+", false, now())")
		itemID := 1000 + id
		itemRows = append(itemRows, "("+strconv.FormatInt(itemID, 10)+", "+
			strconv.FormatInt(id, 10)+", 'series', now(), true)")
		genre := "剧情"
		if id == 1 || id == 11 {
			genre = "动画"
		}
		facetRows = append(facetRows, "("+strconv.FormatInt(itemID, 10)+", 'genre', '"+genre+"')")
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO emby_libraries (id, guid, name, collection_type, is_enabled,
			is_virtual, kind, sort_order, enable_merge, created_at) VALUES `+
		strings.Join(libRows, ",")+`;
		INSERT INTO emby_items (id, library_id, item_type, date_added, has_identity) VALUES `+
		strings.Join(itemRows, ",")+`;
		INSERT INTO emby_item_facets (item_id, kind, value) VALUES `+
		strings.Join(facetRows, ",")+`;
		INSERT INTO emby_home_sections (key, title, provider, position, enabled)
		VALUES ('continue_watching', '继续观看', 'resume', 0, true),
			('recently_updated', '最近更新', 'recently_added', 1, true);`)
	if err != nil {
		t.Fatalf("seed libraries: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(pool, cfg), pool, tokens
}

func TestViewsLibraryOrderUnified(t *testing.T) {
	s, pool, tokens := viewsOrderServer(t)
	ctx := context.Background()
	wantDefault := orderGUIDs(orderDefaultIDs)

	// 无设置用户：带参与不带参都是默认序（与合并前逐字一致）。
	if got := strings.Join(viewsIDs(t, s, tokens[11], ""), ","); got != wantDefault {
		t.Fatalf("no-settings plain Views = %s, want %s", got, wantDefault)
	}
	if got := strings.Join(viewsIDs(t, s, tokens[11], "?ApplyLibrarySettings=true"), ","); got != wantDefault {
		t.Fatalf("no-settings opt-in Views = %s, want %s", got, wantDefault)
	}

	// 部分存序（12 号）：动漫主题存 library:1 sort=0、影视
	// 主题存 library:2 sort=1，其余库无条目。普通 Views：
	// 存序两库按存序在前，其余按默认序跟随。
	_, err := pool.Exec(ctx,
		`INSERT INTO user_library_settings (user_id, default_theme, sections)
		 VALUES (12, 'film', '{"anime":[
			{"key":"library:1","visible":true,"sort":0}],
			"film":[
			{"key":"library:2","visible":true,"sort":1}]}'::jsonb)`)
	if err != nil {
		t.Fatalf("seed partial settings: %v", err)
	}
	wantPartial := orderGUIDs([]int64{1, 2, 17, 16, 15, 3, 4, 5, 6, 7, 9, 10, 11, 12, 14})
	if got := strings.Join(viewsIDs(t, s, tokens[12], ""), ","); got != wantPartial {
		t.Fatalf("partial plain Views = %s, want %s", got, wantPartial)
	}

	// 完整存序（13 号）：15 库全存，sort = 默认序的逆序名次。
	// 普通 Views 必须完全按用户序（默认序的逆序）。
	fullDoc := func() string {
		rev := make([]int64, len(orderDefaultIDs))
		for i, id := range orderDefaultIDs {
			rev[len(orderDefaultIDs)-1-i] = id
		}
		rank := map[int64]int64{}
		for i, id := range rev {
			rank[id] = int64(i)
		}
		var film, anime []string
		for _, id := range orderDefaultIDs {
			entry := `{"key":"library:` + strconv.FormatInt(id, 10) +
				`","visible":true,"sort":` + strconv.FormatInt(rank[id], 10) + `}`
			if id == 1 || id == 11 {
				anime = append(anime, entry)
			} else {
				film = append(film, entry)
			}
		}
		return `{"anime":[` + strings.Join(anime, ",") + `],"film":[` +
			strings.Join(film, ",") + `]}`
	}()
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_library_settings (user_id, default_theme, sections)
		 VALUES (13, 'film', $1::jsonb)`, fullDoc); err != nil {
		t.Fatalf("seed full settings: %v", err)
	}
	wantFull := orderGUIDs([]int64{14, 12, 11, 10, 9, 7, 6, 5, 4, 3, 2, 1, 15, 16, 17})
	if got := strings.Join(viewsIDs(t, s, tokens[13], ""), ","); got != wantFull {
		t.Fatalf("full plain Views = %s, want %s", got, wantFull)
	}

	// opt-in 回归（14 号）：默认主题 film，存 library:2
	// sort=0、library:3 sort=1 且隐藏、library:17 sort=2。
	// 带参：只剩 film 库、3 被隐藏、存序在前其余默认序；
	// 不带参：隐藏不生效（3 照常在列），但排序同样生效。
	_, err = pool.Exec(ctx,
		`INSERT INTO user_library_settings (user_id, default_theme, sections)
		 VALUES (14, 'film', '{"film":[
			{"key":"library:2","visible":true,"sort":0},
			{"key":"library:3","visible":false,"sort":1},
			{"key":"library:17","visible":true,"sort":2}]}'::jsonb)`)
	if err != nil {
		t.Fatalf("seed opt-in settings: %v", err)
	}
	wantOptIn := orderGUIDs([]int64{2, 17, 16, 15, 4, 5, 6, 7, 9, 10, 12, 14})
	if got := strings.Join(viewsIDs(t, s, tokens[14], "?ApplyLibrarySettings=true"), ","); got != wantOptIn {
		t.Fatalf("opt-in Views = %s, want %s", got, wantOptIn)
	}
	wantPlain14 := orderGUIDs([]int64{2, 3, 17, 16, 15, 1, 4, 5, 6, 7, 9, 10, 11, 12, 14})
	if got := strings.Join(viewsIDs(t, s, tokens[14], ""), ","); got != wantPlain14 {
		t.Fatalf("plain Views (hide not applied, order applied) = %s, want %s", got, wantPlain14)
	}
}
