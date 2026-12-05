package readapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

// 本文件覆盖「媒体库设置」在 Views 供数面的应用（真库，
// MB_TEST_DATABASE_URL 门控）：
//   - 不带 ApplyLibrarySettings 的 Views：全库呈现、主题
//     过滤与隐藏不应用，但排序走生效排序（用户存序在前、
//     其余默认序）——排序合并后的口径，全量序证据在
//     views_library_order_test.go；
//   - 带参且用户有设置：按默认主题过滤片库、滤掉隐藏库、
//     段内按同一生效排序；
//   - 带参但用户无设置：整表默认序。
// 设置/分类口径与 biz 共用 internal/libsettings，本测试只钉
// Views 这一条供数路径的行为。

const viewsSettingsSchema = `
DROP TABLE IF EXISTS web_users, emby_api_tokens, system_configs,
	server_realms, emby_libraries, emby_items, emby_item_facets,
	emby_dynamic_library_items, emby_home_sections,
	user_library_settings CASCADE;
CREATE TABLE web_users (id bigint PRIMARY KEY, username text,
	is_active boolean, is_staff boolean, parent_user_id bigint, admin_role text);
CREATE TABLE emby_api_tokens (id bigserial PRIMARY KEY, user_id bigint,
	token text, is_revoked boolean, expires_at timestamp);
CREATE TABLE system_configs (key text PRIMARY KEY, value text);
CREATE TABLE server_realms (id bigint PRIMARY KEY, allow_download boolean,
	is_active boolean);
CREATE TABLE emby_libraries (id bigint PRIMARY KEY, guid text, name text,
	collection_type text, is_enabled boolean, is_virtual boolean,
	platform text, kind text, cover_path text, cover_template text,
	cover_title text, cover_subtitle text, item_count bigint,
	sort_order bigint, merge_same boolean, enable_merge boolean,
	created_at timestamp);
CREATE TABLE emby_items (id bigint PRIMARY KEY, library_id bigint,
	item_type text, date_added timestamp, deleted_at timestamp,
	merged_into_id bigint, has_identity boolean);
CREATE TABLE emby_item_facets (id bigserial PRIMARY KEY, item_id bigint,
	kind text, value text);
CREATE TABLE emby_dynamic_library_items (id bigserial PRIMARY KEY,
	library_id bigint, item_id bigint, rank bigint, source text,
	generation bigint, created_at timestamp);
CREATE TABLE emby_home_sections (id bigserial PRIMARY KEY, key text,
	title text, provider text, position bigint, enabled boolean);
CREATE TABLE user_library_settings (user_id bigint PRIMARY KEY,
	default_theme text, sections jsonb, created_at timestamp,
	updated_at timestamp);`

func viewsSettingsServer(t *testing.T) (*Server, *pgxpool.Pool, map[int64]string) {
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
	// 两名 staff 用户（staff → 可见范围不设限）：1 有设置、2 无设置。
	tokens := map[int64]string{1: "views-token-1", 2: "views-token-2"}
	for id, raw := range tokens {
		sum := sha256.Sum256([]byte(raw))
		if _, err := pool.Exec(ctx,
			`INSERT INTO web_users (id, username, is_active, is_staff)
			 VALUES ($1, $2, true, true)`, id, "user"+strconv.FormatInt(id, 10)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO emby_api_tokens (user_id, token, is_revoked)
			 VALUES ($1, $2, false)`, id, hex.EncodeToString(sum[:])); err != nil {
			t.Fatalf("seed token: %v", err)
		}
	}
	// 三个本地库：sort_order 22<23<21 → canonical 序 [22, 23, 21]。
	// 21 内容全动画 → 动漫类；22/23 剧情 → 影视类。
	_, err = pool.Exec(ctx, `
		INSERT INTO emby_libraries (id, guid, name, collection_type, is_enabled,
			is_virtual, kind, sort_order, enable_merge, created_at)
		VALUES (21, 'lib-guid-21', '动漫', 'tvshows', true, false, 'local', 3, false, now()),
			(22, 'lib-guid-22', '国产剧', 'tvshows', true, false, 'local', 1, false, now()),
			(23, 'lib-guid-23', '华语电影', 'movies', true, false, 'local', 2, false, now());
		INSERT INTO emby_items (id, library_id, item_type, date_added, has_identity)
		VALUES (201, 21, 'series', now(), true), (202, 21, 'series', now(), true),
			(211, 22, 'series', now(), true), (221, 23, 'movie', now(), true);
		INSERT INTO emby_item_facets (item_id, kind, value)
		VALUES (201, 'genre', '动画'), (202, 'genre', '动画'),
			(211, 'genre', '剧情'), (221, 'genre', '剧情');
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

func viewsIDs(t *testing.T, s *Server, token, query string) []string {
	t.Helper()
	req := httptest.NewRequest("GET", "/emby/Users/me/Views"+query, nil)
	req.Header.Set("X-Emby-Token", token)
	rec := httptest.NewRecorder()
	s.handleViews(rec, req, nil)
	if rec.Code != 200 {
		t.Fatalf("Views%s = %d %s", query, rec.Code, rec.Body.String())
	}
	var out struct {
		Items []struct {
			Id string `json:"Id"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("Views decode: %v", err)
	}
	ids := []string{}
	for _, it := range out.Items {
		ids = append(ids, it.Id)
	}
	return ids
}

func TestViewsLibrarySettingsApplication(t *testing.T) {
	s, pool, tokens := viewsSettingsServer(t)
	ctx := context.Background()

	// 基线：无设置用户（2 号）带参与不带参都与现状一致。
	wantBase := "lib-guid-22,lib-guid-23,lib-guid-21"
	if got := strings.Join(viewsIDs(t, s, tokens[2], ""), ","); got != wantBase {
		t.Fatalf("no-settings plain Views = %s, want %s", got, wantBase)
	}
	if got := strings.Join(viewsIDs(t, s, tokens[2], "?ApplyLibrarySettings=true"), ","); got != wantBase {
		t.Fatalf("no-settings opt-in Views = %s, want %s", got, wantBase)
	}

	// 1 号用户存 film 设置：library:23 排到 library:22 前。
	_, err := pool.Exec(ctx,
		`INSERT INTO user_library_settings (user_id, default_theme, sections)
		 VALUES (1, 'film', '{"film":[
			{"key":"continue_watching","visible":true,"sort":0},
			{"key":"recently_updated","visible":true,"sort":1},
			{"key":"library:23","visible":true,"sort":2},
			{"key":"library:22","visible":true,"sort":3}]}'::jsonb)`)
	if err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	// 不带参：全量呈现（主题过滤不应用），但排序已生效——
	// 存了 sort 的 23/22 按存序在前，21 无存序按默认序跟随。
	if got := strings.Join(viewsIDs(t, s, tokens[1], ""), ","); got != "lib-guid-23,lib-guid-22,lib-guid-21" {
		t.Fatalf("with-settings plain Views = %s, want lib-guid-23,lib-guid-22,lib-guid-21", got)
	}
	// 带参：动漫库 21 被主题过滤、22/23 按用户 sort 换序。
	if got := strings.Join(viewsIDs(t, s, tokens[1], "?ApplyLibrarySettings=true"), ","); got != "lib-guid-23,lib-guid-22" {
		t.Fatalf("opt-in Views = %s, want lib-guid-23,lib-guid-22", got)
	}

	// 隐藏 library:22 后带参只剩 23。
	_, err = pool.Exec(ctx,
		`UPDATE user_library_settings SET sections = '{"film":[
			{"key":"continue_watching","visible":true,"sort":0},
			{"key":"recently_updated","visible":true,"sort":1},
			{"key":"library:23","visible":true,"sort":2},
			{"key":"library:22","visible":false,"sort":3}]}'::jsonb
		 WHERE user_id = 1`)
	if err != nil {
		t.Fatalf("hide library: %v", err)
	}
	if got := strings.Join(viewsIDs(t, s, tokens[1], "?ApplyLibrarySettings=true"), ","); got != "lib-guid-23" {
		t.Fatalf("opt-in Views after hide = %s, want lib-guid-23", got)
	}
	// 隐藏≠禁用：不带参仍全量可见（隐藏不应用、排序照常）。
	if got := strings.Join(viewsIDs(t, s, tokens[1], ""), ","); got != "lib-guid-23,lib-guid-22,lib-guid-21" {
		t.Fatalf("plain Views after hide = %s, want lib-guid-23,lib-guid-22,lib-guid-21", got)
	}

	// 切到动漫主题（该主题无已存条目 → 默认全显默认序）：只剩 21。
	_, err = pool.Exec(ctx,
		`UPDATE user_library_settings SET default_theme = 'anime' WHERE user_id = 1`)
	if err != nil {
		t.Fatalf("switch theme: %v", err)
	}
	if got := strings.Join(viewsIDs(t, s, tokens[1], "?ApplyLibrarySettings=true"), ","); got != "lib-guid-21" {
		t.Fatalf("anime opt-in Views = %s, want lib-guid-21", got)
	}
}
