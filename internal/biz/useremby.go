package biz

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	neturl "net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/browseproj"
)

// 本文件是用户端自建 Emby 接口的移植：Python
// backend/emby_server/portal.py 的 user_emby_router（prefix
// /api/user/emby）＋ auth.py 的 get_admin_or_emby_user /
// resolve_token。行为逐条对齐 Python 现行实现：路由级闸门
// （ensure_emby_backend_available）先于鉴权执行；鉴权 JWT 腿
// 优先、Emby 令牌腿回退。

// ---- env 开关（identity_gate.py：模块加载期读一次） ----

var (
	// identityShelfGate 对齐 identity_gate 的总门
	// IDENTITY_SHELF_GATE（默认 1）。
	identityShelfGate = envx.IntPy(os.Getenv("IDENTITY_SHELF_GATE"), 1, 0, 1) == 1
	// identityShelfPhase2 对齐 IDENTITY_SHELF_PHASE2_ENABLED
	// （默认 1）：phase2 = 总门 AND 本开关。
	identityShelfPhase2 = envx.IntPy(os.Getenv("IDENTITY_SHELF_PHASE2_ENABLED"), 1, 0, 1) == 1
)

// identityPhase2On 对齐 identity_gate.phase2_enabled()。
func identityPhase2On() bool { return identityShelfGate && identityShelfPhase2 }

// identityClauseSQL 对齐 identity_gate.identity_clause() 的 SQL
// 形态（has_identity 是物化列，集/季已跟随 series）。alias 为
// 表别名（如 "MI"），空串表示无别名。
func identityClauseSQL(alias string) string {
	p := ""
	if alias != "" {
		p = alias + "."
	}
	return fmt.Sprintf("((%sitem_type IN ('movie','series','season','episode') AND %shas_identity IS TRUE)"+
		" OR %sitem_type NOT IN ('movie','series','season','episode'))", p, p, p)
}

// ---- 条目 / UMD / 会话行视图 ----

// mlItem 是 emby_items 的全列视图（列集对齐 readapi 的 Item）。
type mlItem struct {
	ID                   int64
	GUID                 string
	LibraryID            *int64
	ItemType             string
	Name                 *string
	OriginalTitle        *string
	SortName             *string
	FilePath             *string
	DriveFileID          *string
	Size                 *int64
	Container            *string
	DurationTicks        *int64
	MetadataRuntimeTicks *int64
	Bitrate              *int64
	Width                *int64
	Height               *int64
	VideoCodec           *string
	AudioCodec           *string
	ProductionYear       *int64
	PremiereDate         *time.Time
	DateAdded            *time.Time
	CommunityRating      *float64
	OfficialRating       *string
	Overview             *string
	Genres               *string
	Tags                 *string
	Studios              *string
	Countries            *string
	Languages            *string
	PosterPath           *string
	PrimaryImageURL      *string
	BackdropPath         *string
	BackdropImageURL     *string
	PosterBlurHash       *string
	BackdropBlurHash     *string
	SeriesID             *int64
	ParentID             *int64
	SeasonNumber         *int64
	EpisodeNumber        *int64
	TmdbID               *string
	ImdbID               *string
	ExternalIDs          *string
	MetadataSource       *string
	IsHidden             bool
	IsAnnounced          bool
	HasIdentity          bool
	MergedIntoID         *int64
	DeletedAt            *time.Time
}

const mlItemCols = `id, guid, library_id, item_type, name, original_title, sort_name,
	file_path, drive_file_id, size, container, duration_ticks, metadata_runtime_ticks,
	bitrate, width, height, video_codec, audio_codec, production_year, premiere_date,
	date_added, community_rating, official_rating, overview, genres, tags, studios,
	countries, languages, poster_path, primary_image_url, backdrop_path,
	backdrop_image_url, poster_blur_hash, backdrop_blur_hash, series_id, parent_id,
	season_number, episode_number, tmdb_id, imdb_id, external_ids, metadata_source,
	is_hidden, has_identity, merged_into_id, deleted_at, is_announced`

// mlItemTemps 承接 mlItem 扫描中需要 NULL 安全中转的列。
type mlItemTemps struct {
	guid, itemType *string
	isHidden       *bool
	isAnnounced    *bool
	hasIdentity    *bool
}

// mlItemDests 按 mlItemCols 顺序给出扫描目标（供单表与带前缀
// 联结扫描共用）。
func mlItemDests(it *mlItem, t *mlItemTemps) []any {
	return []any{&it.ID, &t.guid, &it.LibraryID, &t.itemType, &it.Name,
		&it.OriginalTitle, &it.SortName, &it.FilePath, &it.DriveFileID,
		&it.Size, &it.Container, &it.DurationTicks, &it.MetadataRuntimeTicks,
		&it.Bitrate, &it.Width, &it.Height, &it.VideoCodec, &it.AudioCodec,
		&it.ProductionYear, &it.PremiereDate, &it.DateAdded,
		&it.CommunityRating, &it.OfficialRating, &it.Overview, &it.Genres,
		&it.Tags, &it.Studios, &it.Countries, &it.Languages, &it.PosterPath,
		&it.PrimaryImageURL, &it.BackdropPath, &it.BackdropImageURL,
		&it.PosterBlurHash, &it.BackdropBlurHash, &it.SeriesID, &it.ParentID,
		&it.SeasonNumber, &it.EpisodeNumber, &it.TmdbID, &it.ImdbID,
		&it.ExternalIDs, &it.MetadataSource, &t.isHidden, &t.hasIdentity,
		&it.MergedIntoID, &it.DeletedAt, &t.isAnnounced}
}

func (t *mlItemTemps) apply(it *mlItem) {
	if t.guid != nil {
		it.GUID = *t.guid
	}
	if t.itemType != nil {
		it.ItemType = *t.itemType
	}
	it.IsHidden = boolVal(t.isHidden)
	it.HasIdentity = boolVal(t.hasIdentity)
	it.IsAnnounced = boolVal(t.isAnnounced)
}

func scanMlItem(row interface{ Scan(dest ...any) error }) (*mlItem, error) {
	it := &mlItem{}
	temps := &mlItemTemps{}
	if err := row.Scan(mlItemDests(it, temps)...); err != nil {
		return nil, err
	}
	temps.apply(it)
	return it, nil
}

func boolVal(p *bool) bool { return p != nil && *p }

// mlItemByID 按主键取条目（deletedOnly=true 时加软删过滤，对齐
// Python ORM 单表查询的软删钩子）。
func (s *Server) mlItemByID(ctx context.Context, id int64, aliveOnly bool) (*mlItem, error) {
	sql := `SELECT ` + mlItemCols + ` FROM emby_items WHERE id = $1`
	if aliveOnly {
		sql += ` AND deleted_at IS NULL`
	}
	it, err := scanMlItem(s.pool.QueryRow(ctx, sql, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return it, err
}

// mlItemByGUID 按 guid 取条目（无软删/隐藏过滤，对齐 portal 中
// 直接按 MediaItem.guid 查的口径）。
func (s *Server) mlItemByGUID(ctx context.Context, guid string) (*mlItem, error) {
	it, err := scanMlItem(s.pool.QueryRow(ctx,
		`SELECT `+mlItemCols+` FROM emby_items WHERE guid = $1`, guid))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return it, err
}

func (s *Server) mlItemsByIDs(ctx context.Context, ids []int64, aliveOnly bool) (map[int64]*mlItem, error) {
	out := map[int64]*mlItem{}
	if len(ids) == 0 {
		return out, nil
	}
	sql := `SELECT ` + mlItemCols + ` FROM emby_items WHERE id = ANY($1)`
	if aliveOnly {
		sql += ` AND deleted_at IS NULL`
	}
	rows, err := s.pool.Query(ctx, sql, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		it, err := scanMlItem(rows)
		if err != nil {
			return nil, err
		}
		out[it.ID] = it
	}
	return out, rows.Err()
}

// umdRow 是 emby_user_media_data 行视图。
type umdRow struct {
	ID                    int64
	UserID                int64
	ItemID                int64
	PlaybackPositionTicks int64
	MaxPositionTicks      int64
	PlayCount             int64
	Played                bool
	IsFavorite            bool
	HideFromResume        bool
	LastPlayedAt          *time.Time
	UpdatedAt             *time.Time
}

const umdCols = `id, user_id, item_id, playback_position_ticks, max_position_ticks,
	play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at`

func scanUMD(row interface{ Scan(dest ...any) error }) (*umdRow, error) {
	u := &umdRow{}
	var pos, maxPos, playCount *int64
	var played, fav, hide *bool
	err := row.Scan(&u.ID, &u.UserID, &u.ItemID, &pos, &maxPos, &playCount,
		&played, &fav, &hide, &u.LastPlayedAt, &u.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if pos != nil {
		u.PlaybackPositionTicks = *pos
	}
	if maxPos != nil {
		u.MaxPositionTicks = *maxPos
	}
	if playCount != nil {
		u.PlayCount = *playCount
	}
	u.Played = boolVal(played)
	u.IsFavorite = boolVal(fav)
	u.HideFromResume = boolVal(hide)
	return u, nil
}

func (s *Server) umdByUserItem(ctx context.Context, userID, itemID int64) (*umdRow, error) {
	u, err := scanUMD(s.pool.QueryRow(ctx,
		`SELECT `+umdCols+` FROM emby_user_media_data WHERE user_id = $1 AND item_id = $2`,
		userID, itemID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return u, err
}

// sessionRow 是 emby_playback_sessions 行视图。
type sessionRow struct {
	ID            int64
	SessionKey    string
	UserID        int64
	ItemID        int64
	DeviceName    *string
	ClientName    *string
	RemoteAddr    *string
	PlayMethod    *string
	IsPaused      bool
	PositionTicks *int64
	StartTime     *time.Time
	LastUpdateAt  *time.Time
	EndedAt       *time.Time
}

const sessionCols = `id, session_key, user_id, item_id, device_name, client_name,
	remote_addr, play_method, is_paused, position_ticks, start_time,
	last_update_at, ended_at`

func scanSession(row interface{ Scan(dest ...any) error }) (*sessionRow, error) {
	sess := &sessionRow{}
	var key *string
	var paused *bool
	err := row.Scan(&sess.ID, &key, &sess.UserID, &sess.ItemID,
		&sess.DeviceName, &sess.ClientName, &sess.RemoteAddr,
		&sess.PlayMethod, &paused, &sess.PositionTicks,
		&sess.StartTime, &sess.LastUpdateAt, &sess.EndedAt)
	if err != nil {
		return nil, err
	}
	if key != nil {
		sess.SessionKey = *key
	}
	sess.IsPaused = boolVal(paused)
	return sess, nil
}

// ---- 媒体库可见范围（library_scope.py） ----

// scopeConfigGet 直查 system_configs（Python 走 store 热读短 TTL
// 缓存；直查行为等价、仅陈旧窗口差，同仓既有口径）。
func (s *Server) scopeConfigGet(ctx context.Context, key, def string) string {
	v, err := s.configValueDirect(ctx, nil, key)
	if err != nil || v == nil {
		return def
	}
	return strings.TrimSpace(*v)
}

func scopeTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// scopeParseList 对齐 library_scope._parse_list：JSON 数组 → 去重
// int 列表（坏元素跳过、坏 JSON 回空）。
func scopeParseList(raw string) []int64 {
	v, jerr := ParsePyJSON([]byte(raw))
	if jerr != nil {
		return nil
	}
	return scopeListFromValue(v)
}

// scopeListFromValue 处理已解析的 JSON 值（_parse_list 的非字符串
// 入参分支与覆盖里的 libraries 字段共用）。
func scopeListFromValue(v any) []int64 {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []int64
	seen := map[int64]bool{}
	for _, one := range arr {
		n, ok := pyIntLoose(one)
		if !ok || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

// scopeResolveIDs 对齐 library_scope._resolve：只保留还存在的库
// id，上限 500。
func (s *Server) scopeResolveIDs(ctx context.Context, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM emby_libraries WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		known[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if known[id] {
			out = append(out, id)
		}
	}
	if len(out) > 500 {
		out = out[:500]
	}
	return out, nil
}

// scopeFallbackPolicy 对齐 library_scope._fallback_policy。
func (s *Server) scopeFallbackPolicy(ctx context.Context) (map[int64]bool, error) {
	enabled := scopeTruthy(s.scopeConfigGet(ctx, "library_scope_default_enabled", "0"))
	ids, err := s.scopeResolveIDs(ctx,
		scopeParseList(s.scopeConfigGet(ctx, "library_scope_default_libraries", "[]")))
	if err != nil {
		return nil, err
	}
	if !enabled || len(ids) == 0 {
		return nil, nil
	}
	set := map[int64]bool{}
	for _, id := range ids {
		set[id] = true
	}
	return set, nil
}

// libraryScopeIDs 对齐 library_scope.effective_ids_safe：
// 返回 nil = 不过滤；空集 = 恒假（fail-closed）；读失败时 staff
// 回 nil、其余回空集。
func (s *Server) libraryScopeIDs(ctx context.Context, user *webUser) map[int64]bool {
	allowed, err := s.libraryScopeEffective(ctx, user)
	if err != nil {
		if user != nil && user.IsStaff {
			return nil
		}
		s.log.Warn("library scope read failed, fail-closed", "user_id", userIDOf(user), "error", err)
		return map[int64]bool{}
	}
	return allowed
}

func userIDOf(u *webUser) int64 {
	if u == nil {
		return 0
	}
	return u.ID
}

func (s *Server) libraryScopeEffective(ctx context.Context, user *webUser) (map[int64]bool, error) {
	if user == nil || user.IsStaff {
		return nil, nil
	}
	// 个人覆盖：{uid: {enabled, libraries}}。
	raw := s.scopeConfigGet(ctx, "library_scope_user_overrides", "{}")
	if v, jerr := ParsePyJSON([]byte(raw)); jerr == nil {
		if obj, ok := v.(*PyObj); ok {
			if ov, ok := obj.Get(strconv.FormatInt(user.ID, 10)); ok {
				if ovObj, ok := ov.(*PyObj); ok {
					enabled := true
					if ev, ok := ovObj.Get("enabled"); ok {
						if b, ok := ev.(bool); ok {
							enabled = b
						}
					}
					if enabled {
						var libsVal any
						if lv, ok := ovObj.Get("libraries"); ok {
							libsVal = lv
						}
						ids, err := s.scopeResolveIDs(ctx, scopeListFromValue(libsVal))
						if err != nil {
							return nil, err
						}
						if len(ids) > 0 {
							set := map[int64]bool{}
							for _, id := range ids {
								set[id] = true
							}
							return set, nil
						}
					}
				}
			}
		}
	}
	return s.scopeFallbackPolicy(ctx)
}

// scopeCondSQL 对齐 library_scope.scope_query：返回附加 WHERE
// 片段与参数（alias 为条目表别名，如 "MI"）。
func scopeCondSQL(allowed map[int64]bool, alias string, argStart int) (string, []any) {
	if allowed == nil {
		return "", nil
	}
	if len(allowed) == 0 {
		return " AND false", nil
	}
	ids := make([]int64, 0, len(allowed))
	for id := range allowed {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return fmt.Sprintf(" AND (%s.library_id IS NULL OR %s.library_id = ANY($%d))",
		alias, alias, argStart), []any{ids}
}

// ---- 海报口径（api.py 的 season_poster_url / artwork override） ----

// itemArtworkOverrideEnabled 对齐 ITEM_ARTWORK_OVERRIDE_ENABLED
// （media_library.py 与 api.py 同名 env，默认 0，进程级读一次）。
var itemArtworkOverrideEnabled = envx.IntPy(os.Getenv("ITEM_ARTWORK_OVERRIDE_ENABLED"), 0, 0, 1) == 1

// artworkOverrideURL 对齐 artwork override 的 URL 判定：覆盖行
// 存在且 enabled、url 非空才返回该条目的图床 URL。
func (s *Server) artworkOverrideURL(ctx context.Context, itemID int64, kind string) (string, error) {
	var url *string
	err := s.pool.QueryRow(ctx,
		`SELECT url FROM emby_item_artwork_overrides
		 WHERE item_id = $1 AND kind = $2 AND enabled IS TRUE`, itemID, kind).Scan(&url)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if url == nil {
		return "", nil
	}
	return strings.TrimSpace(*url), nil
}

// imagesURL 组装 /emby/Items/{guid}/Images/{kind}。
func imagesURL(guid, kind string) string {
	return "/emby/Items/" + guid + "/Images/" + kind
}

// seasonPosterURL 对齐 api.py 的 season_poster_url：
// cache 为本次请求内的条目缓存（按 id），可为 nil。
func (s *Server) seasonPosterURL(ctx context.Context, cache map[int64]*mlItem, it *mlItem) (any, error) {
	if itemArtworkOverrideEnabled {
		u, err := s.artworkOverrideURL(ctx, it.ID, "Primary")
		if err != nil {
			return nil, err
		}
		if u != "" {
			return imagesURL(it.GUID, "Primary"), nil
		}
	}
	if strPtrVal(it.PosterPath) != "" || strPtrVal(it.PrimaryImageURL) != "" {
		return imagesURL(it.GUID, "Primary"), nil
	}
	if it.ItemType != "season" {
		return nil, nil
	}
	var parentID *int64
	if it.ParentID != nil {
		parentID = it.ParentID
	} else if it.SeriesID != nil {
		parentID = it.SeriesID
	}
	if parentID == nil {
		return nil, nil
	}
	parent, err := s.mlItemCached(ctx, cache, *parentID)
	if err != nil {
		return nil, err
	}
	// _visible_in_session：软删开启时 deleted_at 为空才可见
	// （本仓口径 deleted_at IS NULL）。
	if parent == nil || parent.DeletedAt != nil {
		return nil, nil
	}
	if strPtrVal(parent.PosterPath) != "" || strPtrVal(parent.PrimaryImageURL) != "" {
		return imagesURL(parent.GUID, "Primary"), nil
	}
	return nil, nil
}

func (s *Server) mlItemCached(ctx context.Context, cache map[int64]*mlItem, id int64) (*mlItem, error) {
	if cache != nil {
		if it, ok := cache[id]; ok {
			return it, nil
		}
	}
	it, err := s.mlItemByID(ctx, id, false)
	if err != nil {
		return nil, err
	}
	if cache != nil {
		cache[id] = it
	}
	return it, nil
}

func int64Val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// ---- 路由级闸门（ensure_emby_backend_available） ----

// embyBackendGate 对齐 portal.ensure_emby_backend_available：
// 返回 false 表示已写出 503，handler 应直接返回。
func (s *Server) embyBackendGate(w http.ResponseWriter, r *http.Request) bool {
	ctx := r.Context()
	realmID, _ := s.activeRealmID(ctx, nil)
	var realmPtr *int64
	if realmID != 0 {
		realmPtr = &realmID
	}
	config := func(key, def string) string {
		return strings.ToLower(strings.TrimSpace(
			s.realmConfigGet(ctx, nil, key, realmPtr, def)))
	}
	mode := config("emby_active_mode", "managed_ea")
	if mode == "external" {
		path := strings.TrimRight(r.URL.Path, "/")
		if strings.HasSuffix(path, "/api/user/emby/server") {
			return true
		}
		writeDetail(w, http.StatusServiceUnavailable,
			"当前已接入已有 Emby 服，本项目自建媒体库功能已停用")
		return false
	}
	managedURL := config("emby_managed_url", "")
	if managedURL != "" &&
		(config("emby_managed_enabled", "") != "true" ||
			config("emby_managed_reachable", "") != "true") {
		writeDetail(w, http.StatusServiceUnavailable,
			"分离部署的 EA 尚未连接成功，请先部署 EA 并在后台「服务器」页添加它为后端服")
		return false
	}
	return true
}

// ---- 鉴权（get_admin_or_emby_user） ----

// embyUser 对齐 auth.get_admin_or_emby_user：JWT 腿优先
// （Authorization 头 replace 掉全部 "Bearer " 后 strip），
// 失败回退 Emby 令牌腿；全失败回 401「未提供认证凭证」。
// 新鲜度校验失败按 Python 口径直接抛错（不回退令牌腿）。
func (s *Server) embyUser(ctx context.Context, r *http.Request) (*webUser, *httpError) {
	raw := httpx.BearerReplaceAll(r)
	if raw != "" {
		if payload := s.jwtDecode(raw, "access"); payload != nil {
			if uid, ok := pyIntLoose(payload["sub"]); ok {
				user, err := s.userByID(ctx, uid)
				if err == nil && user != nil && user.IsActive {
					if herr := s.enforceTokenFreshness(ctx, payload, user); herr != nil {
						return nil, herr
					}
					return user, nil
				}
			}
		}
	}
	if user := s.resolveEmbyToken(ctx, r); user != nil {
		return user, nil
	}
	return nil, &httpError{Status: 401, Detail: "未提供认证凭证"}
}

// requireEmbyUser 是 user_emby_router 的 handler 前置：闸门 →
// 鉴权，任一失败已写响应并返回 nil。
func (s *Server) requireEmbyUser(w http.ResponseWriter, r *http.Request) *webUser {
	if !s.embyBackendGate(w, r) {
		return nil
	}
	user, herr := s.embyUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return nil
	}
	return user
}

// tokenFromPortalRequest 对齐 auth._token_from_request：第一个
// 命中的来源定生死（X-Emby-Token → X-MediaBrowser-Token →
// X-Emby-Authorization 的 Token 字段 → Bearer → api_key）。
func tokenFromPortalRequest(r *http.Request) string {
	t := r.Header.Get("X-Emby-Token")
	if t == "" {
		t = r.Header.Get("X-MediaBrowser-Token")
	}
	if t != "" {
		return strings.TrimSpace(t)
	}
	fields := parseEmbyAuthorizationPy(r.Header.Get("X-Emby-Authorization"))
	if tok := strings.TrimSpace(fields["Token"]); tok != "" {
		return tok
	}
	auth := r.Header.Get("Authorization")
	if auth == "" {
		auth = r.Header.Get("X-Emby-Authorization")
	}
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if tok := r.URL.Query().Get("api_key"); tok != "" {
		return tok
	}
	return ""
}

// parseEmbyAuthorizationPy 对齐 auth.parse_emby_authorization
// （与 readapi 的 ParseEmbyAuthorizationPy 同口径，biz 独立
// 二进制内自备一份）：逗号分段 key=value、key 含空格取首个
// 空格之后、value 剥首尾全部引号，键大小写敏感。
func parseEmbyAuthorizationPy(header string) map[string]string {
	result := map[string]string{}
	if header == "" {
		return result
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if i := strings.Index(key, " "); i >= 0 {
			key = strings.TrimSpace(key[i+1:])
		}
		value := strings.Trim(strings.TrimSpace(v), "\"")
		if key != "" {
			result[key] = value
		}
	}
	return result
}

func hashEmbyToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// resolveEmbyToken 对齐 auth.resolve_token：哈希查未吊销令牌行
// → token_is_usable → 用户存在且启用 → touch_device 副作用。
func (s *Server) resolveEmbyToken(ctx context.Context, r *http.Request) *webUser {
	tokenValue := tokenFromPortalRequest(r)
	if tokenValue == "" {
		return nil
	}
	var rowID, userID int64
	var deviceID *string
	var expiresAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT id, user_id, device_id, expires_at FROM emby_api_tokens
		 WHERE token = $1 AND is_revoked = false`, hashEmbyToken(tokenValue)).
		Scan(&rowID, &userID, &deviceID, &expiresAt)
	if err != nil {
		return nil
	}
	// token_is_usable：expires_at 为空 = 永不过期。
	if expiresAt != nil && !expiresAt.After(nowNaive()) {
		return nil
	}
	user, err := s.userByID(ctx, userID)
	if err != nil || user == nil || !user.IsActive {
		return nil
	}
	s.touchDevice(ctx, user.ID, strPtrVal(deviceID), clientIP(r))
	return user
}

// touchDevice 对齐 devices.touch_device：仅刷新已存在的设备行，
// 间隔 300 秒节流；写失败只记日志（Python 在请求事务里 commit，
// 失败会 500——此处按 biz 既有旁路写口径降级为日志，行为差仅
// 出现在 DB 写失败时）。
func (s *Server) touchDevice(ctx context.Context, userID int64, deviceID, ip string) {
	if deviceID == "" {
		return
	}
	var lastSeen *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT last_seen_at FROM user_devices WHERE user_id = $1 AND device_id = $2`,
		userID, deviceID).Scan(&lastSeen)
	if err != nil {
		return
	}
	now := nowNaive()
	if lastSeen != nil && now.Sub(*lastSeen) < 300*time.Second {
		return
	}
	if ip != "" {
		_, err = s.pool.Exec(ctx,
			`UPDATE user_devices SET last_seen_at = $1, ip = $2
			 WHERE user_id = $3 AND device_id = $4`, now, ip, userID, deviceID)
	} else {
		_, err = s.pool.Exec(ctx,
			`UPDATE user_devices SET last_seen_at = $1
			 WHERE user_id = $2 AND device_id = $3`, now, userID, deviceID)
	}
	if err != nil {
		s.log.Warn("touch device failed", "user_id", userID, "error", err)
	}
}

var _ = neturl.URL{}

// ---- 门户网页专用令牌（auth.rotate_web_portal_token） ----

const webPortalDeviceIDBiz = "aetrix-web-portal"

// webTokenTTLDays 对齐 play_sign 的 EMBY_TOKEN_TTL_DAYS 口径
// （默认 30、<1 钳 1，进程级读一次）。
var webTokenTTLDays = func() int64 {
	n := int64(envx.IntPy(os.Getenv("EMBY_TOKEN_TTL_DAYS"), 30, 0, 1<<62))
	if n < 1 {
		return 1
	}
	return n
}()

// reusableWebPortalTokenBiz 找该用户已有、未吊销、可用且剩余有效期 >24h
// （永久行视为可复用）的 aetrix-web-portal 行，并由 (userID, rowID) 确定性
// 复算出当时签发的那把明文返回（库里只存 SHA256 摘要；旧随机令牌行复算
// 对不上摘要则跳过）。
func (s *Server) reusableWebPortalTokenBiz(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, userID int64, now time.Time) (string, bool, error) {
	rows, err := q.Query(ctx,
		`SELECT id, token, expires_at FROM emby_api_tokens
		 WHERE user_id = $1 AND device_id = $2 AND is_revoked = false
		 ORDER BY id DESC`, userID, webPortalDeviceIDBiz)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var stored string
		var exp *time.Time
		if err := rows.Scan(&id, &stored, &exp); err != nil {
			return "", false, err
		}
		// 已过期或剩余 <=24h：不复用（留给下面轮换续期）。
		if exp != nil && !exp.After(now.Add(24*time.Hour)) {
			continue
		}
		cand := webauth.WebPortalTokenPlaintext(s.secret, userID, id)
		if hashEmbyToken(cand) == stored {
			return cand, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	return "", false, nil
}

// rotateWebPortalTokenBiz 对齐 auth.rotate_web_portal_token：
// currentKey 对得上该用户未吊销专用行、可用且剩余有效期 >24h
// （永久行视为可复用）→ 原样返回。
//
// 2026-12-30 修复：currentKey 缺失/对不上时不再「吊销全部+新建」——
// 只要已有未吊销、剩余 >24h 的 aetrix-web-portal 行，就复算同一把明文
// 直接复用返回（多端/多上下文读卡拿到同一把，不互踢、不写爆令牌表）；
// 只有没有可复用行时才吊销旧行并签发新行。新行令牌由 (userID, rowID)
// 经 HMAC 确定性派生（库里只存摘要），以后任何端都能被复算复用。
func (s *Server) rotateWebPortalTokenBiz(ctx context.Context, userID int64, currentKey string) (string, error) {
	now := nowNaive()
	if currentKey != "" {
		var expiresAt *time.Time
		err := s.pool.QueryRow(ctx,
			`SELECT expires_at FROM emby_api_tokens
			 WHERE user_id = $1 AND device_id = $2 AND token = $3 AND is_revoked = false`,
			userID, webPortalDeviceIDBiz, hashEmbyToken(currentKey)).Scan(&expiresAt)
		if err == nil {
			usable := expiresAt == nil || expiresAt.After(now)
			fresh := expiresAt == nil || expiresAt.After(now.Add(24*time.Hour))
			if usable && fresh {
				return currentKey, nil
			}
		} else if err != pgx.ErrNoRows {
			return "", err
		}
	}
	if key, ok, err := s.reusableWebPortalTokenBiz(ctx, s.pool, userID, now); err != nil {
		return "", err
	} else if ok {
		return key, nil
	}
	expires := now.Add(time.Duration(webTokenTTLDays) * 24 * time.Hour)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	// 同一账号并发轮换串行化：锁住用户行，拿到锁后再查一次可复用行。
	var lockedID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM web_users WHERE id = $1 FOR UPDATE`, userID).Scan(&lockedID); err != nil && err != pgx.ErrNoRows {
		return "", err
	}
	if key, ok, err := s.reusableWebPortalTokenBiz(ctx, tx, userID, now); err != nil {
		return "", err
	} else if ok {
		return key, nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE emby_api_tokens SET is_revoked = true
		 WHERE user_id = $1 AND device_id = $2 AND is_revoked = false`,
		userID, webPortalDeviceIDBiz); err != nil {
		return "", err
	}
	var b [20]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	var newID int64
	if err := tx.QueryRow(ctx,
		`INSERT INTO emby_api_tokens
			(token, user_id, device_id, app_name, app_version, last_ip,
			 created_at, last_used_at, is_revoked, expires_at)
		 VALUES ($1, $2, $3, 'Aetrix Web', '1.0', NULL, $4, $4, false, $5)
		 RETURNING id`,
		"pending-"+hex.EncodeToString(b[:]), userID, webPortalDeviceIDBiz, now, expires).Scan(&newID); err != nil {
		return "", err
	}
	tokenValue := webauth.WebPortalTokenPlaintext(s.secret, userID, newID)
	if _, err := tx.Exec(ctx,
		`UPDATE emby_api_tokens SET token = $1 WHERE id = $2`,
		hashEmbyToken(tokenValue), newID); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return tokenValue, nil
}

// ---- 套餐大类（line_quota._category_of_plan / portal 的
// user_line_category） ----

const defaultLineCategory = "国际线路"

// categoryOfPlan 对齐 line_quota._category_of_plan：套餐不存在
// 或未声明 → ""（对应 Python None）；声明为空 → 缺省大类。
func (s *Server) categoryOfPlan(ctx context.Context, planID *int64) (string, error) {
	return s.categoryOfPlanQ(ctx, s.pool, planID)
}

// categoryOfPlanQ 是 categoryOfPlan 的 Querier 版（可为事务，
// 避免事务内另走连接池）。
func (s *Server) categoryOfPlanQ(ctx context.Context, q bizcfg.Querier, planID *int64) (string, error) {
	if planID == nil {
		return "", nil
	}
	var entitlements *string
	err := q.QueryRow(ctx,
		`SELECT entitlements FROM subscription_plans WHERE id = $1`, *planID).
		Scan(&entitlements)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if entitlements == nil {
		return defaultLineCategory, nil
	}
	v, jerr := ParsePyJSON([]byte(*entitlements))
	if jerr != nil {
		// parse_entitlements 坏 JSON 回空 dict → 缺省大类。
		return defaultLineCategory, nil
	}
	obj, ok := v.(*PyObj)
	if !ok {
		return defaultLineCategory, nil
	}
	declared, ok := obj.Get("line_category")
	if !ok || declared == nil {
		return defaultLineCategory, nil
	}
	if text, ok := declared.(string); ok {
		// 单值语义（2026-12-30 线路权益分开）：多值声明只取首段，
		// 上一单「国际线路,国内直连」多值由此自动失效。
		return singleLineCategory(text), nil
	}
	// 非字符串的真值声明：Python `declared or DEFAULT` 原样返回
	// 该值；entitlements 实际只存字符串，这里按字符串化兜底。
	if b, ok := declared.(bool); ok && !b {
		return defaultLineCategory, nil
	}
	return PyStr(declared), nil
}

// userLineCategory 对齐 portal.user_line_category：本服有效订阅
// 的套餐大类；否则团队资格成立时任意服有效订阅的大类；
// 都没有 → ""（不过滤）。
func (s *Server) userLineCategory(ctx context.Context, user *webUser, realmID int64) (string, error) {
	sub, err := s.activeSubscription(ctx, nil, user.ID, realmID)
	if err != nil {
		return "", err
	}
	if sub != nil {
		// 订阅行所选大类优先（下单选线落行）；存量为空回落套餐
		// 口径（=国际线路），不凭空加直连权益。
		if cat := s.subLineCategory(ctx, nil, sub.ID); cat != "" {
			return cat, nil
		}
		return s.categoryOfPlan(ctx, &sub.PlanID)
	}
	team, err := s.playEligibleTeam(ctx, nil, user.ID)
	if err != nil {
		return "", err
	}
	if team != 0 {
		anySub, err := s.activeSubscription(ctx, nil, user.ID, 0)
		if err != nil {
			return "", err
		}
		if anySub != nil {
			if cat := s.subLineCategory(ctx, nil, anySub.ID); cat != "" {
				return cat, nil
			}
			return s.categoryOfPlan(ctx, &anySub.PlanID)
		}
	}
	return "", nil
}

// ---- 线路卡片（line_quota.card_lines / apply_card_flags） ----

type cardLine struct {
	obj       *PyObj
	id        int64
	url       string
	isPrimary bool
	exhausted bool
}

// lineCategoryMatches 判定一条线路的大类是否在权益声明内。
// 单值语义（2026-12-30 线路权益分开）：声明收敛为首段后等值
// 比较；声明为空（无有效订阅）不过滤，线路弹层照常下发供
// 未开通用户看（播放门禁另行把关）。
func lineCategoryMatches(declared, category string) bool {
	if strings.TrimSpace(declared) == "" {
		return true
	}
	return singleLineCategory(declared) == category
}

// cardLines 对齐 line_quota.card_lines：ensure 线路 → 只取启用
// → 按大类过滤 → 逐条组装（is_primary = 过滤后首条）。
func (s *Server) cardLines(ctx context.Context, realm *realmFullRow, category string) ([]*cardLine, error) {
	lines, err := s.ensureRealmLines(ctx, realm)
	if err != nil {
		return nil, err
	}
	out := []*cardLine{}
	for _, line := range lines {
		if !line.IsActive {
			continue
		}
		cat := strings.TrimSpace(line.Category)
		if cat == "" {
			cat = defaultLineCategory
		}
		if !lineCategoryMatches(category, cat) {
			continue
		}
		total, err := s.lineUsageTotal(ctx, nil, line.ID)
		if err != nil {
			return nil, err
		}
		used := total - line.UsageOffsetBytes
		if used < 0 {
			used = 0
		}
		exhausted := line.QuotaBytes > 0 && used >= line.QuotaBytes
		cl := &cardLine{
			id:        line.ID,
			url:       strings.TrimRight(strings.TrimSpace(line.URL), "/"),
			isPrimary: len(out) == 0,
			exhausted: exhausted,
		}
		obj := newPyObj()
		obj.Set("id", line.ID)
		obj.Set("category", cat)
		obj.Set("name", line.Name)
		obj.Set("url", cl.url)
		obj.Set("is_primary", cl.isPrimary)
		obj.Set("quota_exhausted", exhausted)
		cl.obj = obj
		out = append(out, cl)
	}
	return out, nil
}

// realmCard 是 _user_realm_cards 的一张卡（obj 为输出形状，
// lines/primaryExhausted 供 apply_card_flags 与顶层 quota 回填）。
type realmCard struct {
	obj            *PyObj
	lines          []*cardLine
	quotaExhausted bool
}

// applyCardFlags 对齐 line_quota.apply_card_flags：候选 = 全部
// 卡里有地址的线路；候选全用尽 → 全清；无候选 → 全清；每卡
// quota_exhausted = 其主线路的回落后标记。
func applyCardFlags(cards []*realmCard) {
	flags := map[int64]bool{}
	for _, card := range cards {
		for _, line := range card.lines {
			if strings.TrimSpace(line.url) != "" {
				flags[line.id] = line.exhausted
			}
		}
	}
	if len(flags) > 0 {
		all := true
		for _, v := range flags {
			if !v {
				all = false
				break
			}
		}
		if all {
			for k := range flags {
				flags[k] = false
			}
		}
	}
	for _, card := range cards {
		primaryFlag := false
		for _, line := range card.lines {
			line.exhausted = flags[line.id]
			line.obj.Set("quota_exhausted", line.exhausted)
			if line.isPrimary {
				primaryFlag = line.exhausted
			}
		}
		card.quotaExhausted = primaryFlag
		card.obj.Set("quota_exhausted", primaryFlag)
	}
}

// userRealmCards 对齐 portal._user_realm_cards。
func (s *Server) userRealmCards(ctx context.Context, user *webUser, r *http.Request) ([]*realmCard, error) {
	now := nowNaive()
	// 有效订阅（end_date 现算，status='active'）按 end_date desc，
	// 每服取第一份。
	rows, err := s.pool.Query(ctx,
		`SELECT `+subscriptionCols+` FROM user_subscriptions
		 WHERE user_id = $1 AND status = 'active' AND end_date > $2
		 ORDER BY end_date DESC`, user.ID, now)
	if err != nil {
		return nil, err
	}
	byRealm := map[int64]*subscriptionRow{}
	for rows.Next() {
		sub, err := scanSubscription(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if sub.RealmID != nil {
			if _, ok := byRealm[*sub.RealmID]; !ok {
				byRealm[*sub.RealmID] = sub
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	legacyID, err := s.legacyRealmID(ctx, nil)
	if err != nil {
		return nil, err
	}
	realms, err := s.listRealmsFull(ctx, nil)
	if err != nil {
		return nil, err
	}
	cards := []*realmCard{}
	for _, realm := range realms {
		if !realm.IsActive {
			continue
		}
		sub := byRealm[realm.ID]
		if sub == nil && realm.ID != legacyID {
			continue
		}
		granted, err := s.viewGrant(ctx, nil, user.ID, realm.ID)
		if err != nil {
			return nil, err
		}
		mode := "managed_ea"
		if v := s.realmConfigGet(ctx, nil, "emby_active_mode", &realm.ID, ""); v != "" {
			mode = strings.ToLower(v)
		}
		var endDate any
		var daysLeft any
		planName := any("")
		if sub != nil {
			if sub.EndDate != nil {
				endDate = pyISO(*sub.EndDate)
				d := int64(sub.EndDate.Sub(now).Hours() / 24)
				if d < 0 {
					d = 0
				}
				daysLeft = d
			}
			name, found, err := s.planName(ctx, sub.PlanID)
			if err != nil {
				return nil, err
			}
			if found {
				planName = name
			}
		}
		card := &realmCard{}
		obj := newPyObj()
		obj.Set("id", realm.ID)
		obj.Set("name", realm.Name)
		obj.Set("slug", realm.Slug)
		if granted {
			rid := realm.ID
			obj.Set("base_url", s.resolveEmbyBaseURL(ctx, &rid, r))
		} else {
			obj.Set("base_url", "")
		}
		obj.Set("view_granted", granted)
		obj.Set("mode", mode)
		obj.Set("external", mode == "external")
		obj.Set("subscribed", sub != nil)
		obj.Set("end_date", endDate)
		obj.Set("days_left", daysLeft)
		obj.Set("plan_name", planName)
		obj.Set("is_default", realm.ID == legacyID)
		if granted {
			category, err := s.userLineCategory(ctx, user, realm.ID)
			if err != nil {
				return nil, err
			}
			lines, err := s.cardLines(ctx, realm, category)
			if err != nil {
				return nil, err
			}
			card.lines = lines
			lineObjs := make([]any, 0, len(lines))
			for _, l := range lines {
				lineObjs = append(lineObjs, l.obj)
			}
			obj.Set("lines", lineObjs)
		} else {
			obj.Set("lines", []any{})
		}
		obj.Set("quota_exhausted", false)
		card.obj = obj
		cards = append(cards, card)
	}
	applyCardFlags(cards)
	return cards, nil
}

// planName 取套餐名（不存在 → found=false，对应 Python 的
// plan 为 None 时 plan_name 发 null）。
func (s *Server) planName(ctx context.Context, planID int64) (string, bool, error) {
	var name *string
	err := s.pool.QueryRow(ctx,
		`SELECT name FROM subscription_plans WHERE id = $1`, planID).Scan(&name)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strPtrVal(name), true, nil
}

// ---- 播放器一键导入链接（portal 的 _rex_import_link 等） ----

// pyQuote 对齐 urllib.parse.quote：UTF-8 字节逐个判定，
// unreserved（A-Za-z0-9_.-~）与 safe 集合内字符不转义，其余
// %XX（大写十六进制）。
func pyQuote(s string, safe string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '.' ||
			c == '-' || c == '~' || strings.IndexByte(safe, c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// rexLikeImportLink 对齐 _rex_import_link / _vidhub_import_link
// （base 不同、参数同构；密码从不拼）。
func rexLikeImportLink(base, rawURL, username string) string {
	scheme := os.Getenv("EMBY_URL_SCHEME")
	parseTarget := rawURL
	if scheme == "" {
		if u, err := neturl.Parse(rawURL); err == nil {
			scheme = u.Scheme
		}
	}
	if scheme == "" {
		scheme = "http"
	}
	if !strings.Contains(parseTarget, "://") {
		parseTarget = scheme + "://" + parseTarget
	}
	host := ""
	port := 0
	if u, err := neturl.Parse(parseTarget); err == nil {
		host = strings.ToLower(u.Hostname())
		if p := u.Port(); p != "" {
			port, _ = strconv.Atoi(p)
		}
		if port == 0 {
			if u.Scheme == "https" {
				port = 443
			} else {
				port = 80
			}
		}
	}
	return fmt.Sprintf("%s?type=emby&scheme=%s&host=%s&port=%d&username=%s",
		base, scheme, host, port, pyQuote(username, ""))
}

// senplayerImportLink 对齐 _senplayer_import_link。
func senplayerImportLink(rawURL, username string) string {
	return "senplayer://importserver?type=emby&name=Aetrix&address=" +
		pyQuote(rawURL, ":/") + "&username=" + pyQuote(username, "")
}

// serverIDBiz 对齐 api.py 的 SERVER_ID（env EMBY_SERVER_ID，
// 模块加载期读一次）。
var serverIDBiz = func() string {
	if v := os.Getenv("EMBY_SERVER_ID"); v != "" {
		return v
	}
	return "aetrix-emby-server"
}()

// accountCard 对齐 portal._account_card。
func (s *Server) accountCard(ctx context.Context, user *webUser, realmID int64, r *http.Request) (*PyObj, error) {
	full, err := s.fullUserByID(ctx, nil, user.ID)
	if err != nil {
		return nil, err
	}
	baseURL := s.resolveEmbyBaseURL(ctx, &realmID, r)
	mode := "managed_ea"
	if v := s.realmConfigGet(ctx, nil, "emby_active_mode", &realmID, ""); v != "" {
		mode = strings.ToLower(v)
	}
	external := mode == "external"
	realm, err := s.realmFullByID(ctx, nil, realmID)
	if err != nil {
		return nil, err
	}
	granted, err := s.viewGrant(ctx, nil, user.ID, realmID)
	if err != nil {
		return nil, err
	}
	cardUsername := ""
	if granted {
		cardUsername = user.Username
	}
	allowDownload, err := s.downloadAllowed(ctx, nil, realmID)
	if err != nil {
		return nil, err
	}
	card := newPyObj()
	card.Set("server_id", serverIDBiz)
	card.Set("server_name", s.serverDisplayName(ctx))
	if granted {
		card.Set("base_url", baseURL)
	} else {
		card.Set("base_url", "")
	}
	card.Set("mode", mode)
	card.Set("external", external)
	if external {
		card.Set("account_managed_by", "external")
	} else {
		card.Set("account_managed_by", "portal")
	}
	card.Set("emby_username", cardUsername)
	card.Set("emby_password", nil)
	hasPassword := false
	if full != nil && full.PasswordHash != "" {
		hasPassword = true
	}
	card.Set("has_password", hasPassword)
	if realm != nil {
		card.Set("realm_id", realm.ID)
		card.Set("realm_name", realm.Name)
	} else {
		card.Set("realm_id", nil)
		card.Set("realm_name", "")
	}
	card.Set("allow_download", allowDownload)
	schemes := newPyObj()
	if !external && granted && cardUsername != "" {
		schemes.Set("Rex", rexLikeImportLink("rex://import", baseURL, cardUsername))
		schemes.Set("senplayer", senplayerImportLink(baseURL, cardUsername))
		schemes.Set("VidHub", rexLikeImportLink("vidhub://import", baseURL, cardUsername))
	}
	card.Set("import_schemes", schemes)
	vp := newPyObj()
	vp.Set("granted", granted)
	if granted {
		vp.Set("source", "subscription")
	} else {
		vp.Set("source", nil)
	}
	card.Set("view_permission", vp)
	apiKey := ""
	if granted && !external {
		currentKey := strings.TrimSpace(r.Header.Get("X-Web-Image-Key"))
		key, err := s.rotateWebPortalTokenBiz(ctx, user.ID, currentKey)
		if err != nil {
			s.log.Warn("issue web portal token failed", "user_id", user.ID, "error", err)
		} else {
			apiKey = key
		}
	}
	card.Set("emby_api_key", apiKey)
	cards, err := s.userRealmCards(ctx, user, r)
	if err != nil {
		return nil, err
	}
	realmObjs := make([]any, 0, len(cards))
	quotaExhausted := false
	for _, c := range cards {
		realmObjs = append(realmObjs, c.obj)
		if idv, ok := c.obj.Get("id"); ok {
			if idn, ok := idv.(int64); ok && idn == realmID {
				quotaExhausted = c.quotaExhausted
			}
		}
	}
	card.Set("realms", realmObjs)
	card.Set("quota_exhausted", quotaExhausted)
	return card, nil
}

// hUserEmbyServer 对齐 GET /api/user/emby/server。
func (s *Server) hUserEmbyServer(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	realmID, err := s.activeRealmID(ctx, nil)
	if err != nil {
		s.log.Error("account card active realm failed", "error", err)
		writeInternalError(w, "account_card_active_realm_failed")
		return
	}
	if raw := r.URL.Query().Get("realm_id"); raw != "" {
		t := strings.TrimSpace(raw)
		allDigits := t != ""
		for _, c := range t {
			if !unicode.IsDigit(c) {
				allDigits = false
				break
			}
		}
		if allDigits {
			if id, ok := webauth.PyIntFromString(t); ok {
				realmID = id
			}
		}
	}
	card, err := s.accountCard(ctx, user, realmID, r)
	if err != nil {
		s.log.Error("account card failed", "user_id", user.ID, "error", err)
		writeInternalError(w, "account_card_failed")
		return
	}
	// 2026-12-30 治本：同步下发同源 HttpOnly 图片鉴权 Cookie —— 值就是账号卡
	// 下发的网页专用 Emby 令牌，域名与浏览器一致（Host-only、Path=/emby），
	// 网页端图片 URL 不再拼 api_key 也能带着它取受限库图；账号卡不给 key
	// （未开通 / 外部服）时清掉旧 Cookie，防旧凭据残留。
	syncImageCookie(w, r, card)
	writeJSON(w, http.StatusOK, card)
}

// syncImageCookie 按账号卡的 emby_api_key 下发或清除图片鉴权 Cookie。
func syncImageCookie(w http.ResponseWriter, r *http.Request, card *PyObj) {
	key := ""
	if card != nil {
		if v, ok := card.Get("emby_api_key"); ok {
			if s, ok := v.(string); ok {
				key = strings.TrimSpace(s)
			}
		}
	}
	if key == "" {
		webauth.ClearImageCookie(w, r)
		return
	}
	webauth.SetImageCookie(w, r, key, webTokenTTLDays*24*3600)
}

// hUserEmbyUnlockView 对齐 POST /api/user/emby/unlock-view
// （墓碑端点：服不存在 404，其余恒 400）。请求体走
// UnlockViewRequest 的 pydantic 口径（realm_id: int | None）。
func (s *Server) hUserEmbyUnlockView(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		{Name: "realm_id", Kind: KindInt, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
	})
	if !ok {
		return
	}
	var realmID int64
	haveRealm := false
	if v := vals["realm_id"]; v != nil {
		if n, ok := v.(int64); ok {
			realmID = n
			haveRealm = true
		}
	}
	if !haveRealm {
		id, err := s.activeRealmID(ctx, nil)
		if err != nil {
			s.log.Error("unlock-view active realm failed", "error", err)
			writeInternalError(w, "unlock_view_active_realm_failed")
			return
		}
		realmID = id
	}
	realm, err := s.realmFullByID(ctx, nil, realmID)
	if err != nil {
		s.log.Error("unlock-view realm failed", "error", err)
		writeInternalError(w, "unlock_view_realm_failed")
		return
	}
	if realm == nil {
		writeDetail(w, http.StatusNotFound, "服不存在")
		return
	}
	writeDetail(w, http.StatusBadRequest, "查看权限来自有效订阅，无需单独解锁")
}

// hUserEmbyPlayLine 对齐 GET/PUT /api/user/emby/play-line
// （恒回 {"line": "relay"}；PUT 的 req: dict 走 pydantic 口径：
// 缺体/非 dict → 422）。
func (s *Server) hUserEmbyPlayLine(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	if r.Method == http.MethodPut {
		if _, ok := parseModelBody(w, r); !ok {
			return
		}
	}
	out := newPyObj()
	out.Set("line", "relay")
	writeJSON(w, http.StatusOK, out)
}

// ---- 联结查询的列前缀化与合并扫描 ----

// prefixedCols 把 "a, b, c" 形态的列清单改写成
// "ALIAS.a AS p_a, ALIAS.b AS p_b, ..."（联结查询防列名撞车）。
func prefixedCols(alias, prefix, cols string) string {
	parts := strings.Split(cols, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" {
			continue
		}
		out = append(out, alias+"."+name+" AS "+prefix+name)
	}
	return strings.Join(out, ", ")
}

// scanUMDItemRow 按 (umdCols, mlItemCols) 的顺序扫描联结行。
func scanUMDItemRow(row interface{ Scan(dest ...any) error }) (*umdRow, *mlItem, error) {
	u := &umdRow{}
	it := &mlItem{}
	var pos, maxPos, playCount *int64
	var played, fav, hide *bool
	var guid, itemType *string
	var isHidden, hasIdentity, isAnnounced *bool
	err := row.Scan(
		&u.ID, &u.UserID, &u.ItemID, &pos, &maxPos, &playCount,
		&played, &fav, &hide, &u.LastPlayedAt, &u.UpdatedAt,
		&it.ID, &guid, &it.LibraryID, &itemType, &it.Name,
		&it.OriginalTitle, &it.SortName, &it.FilePath, &it.DriveFileID,
		&it.Size, &it.Container, &it.DurationTicks, &it.MetadataRuntimeTicks,
		&it.Bitrate, &it.Width, &it.Height, &it.VideoCodec, &it.AudioCodec,
		&it.ProductionYear, &it.PremiereDate, &it.DateAdded,
		&it.CommunityRating, &it.OfficialRating, &it.Overview, &it.Genres,
		&it.Tags, &it.Studios, &it.Countries, &it.Languages, &it.PosterPath,
		&it.PrimaryImageURL, &it.BackdropPath, &it.BackdropImageURL,
		&it.PosterBlurHash, &it.BackdropBlurHash, &it.SeriesID, &it.ParentID,
		&it.SeasonNumber, &it.EpisodeNumber, &it.TmdbID, &it.ImdbID,
		&it.ExternalIDs, &it.MetadataSource, &isHidden, &hasIdentity,
		&it.MergedIntoID, &it.DeletedAt, &isAnnounced)
	if err != nil {
		return nil, nil, err
	}
	if pos != nil {
		u.PlaybackPositionTicks = *pos
	}
	if maxPos != nil {
		u.MaxPositionTicks = *maxPos
	}
	if playCount != nil {
		u.PlayCount = *playCount
	}
	u.Played = boolVal(played)
	u.IsFavorite = boolVal(fav)
	u.HideFromResume = boolVal(hide)
	if guid != nil {
		it.GUID = *guid
	}
	if itemType != nil {
		it.ItemType = *itemType
	}
	it.IsHidden = boolVal(isHidden)
	it.HasIdentity = boolVal(hasIdentity)
	it.IsAnnounced = boolVal(isAnnounced)
	return u, it, nil
}

// scanSessionItemRow 按 (sessionCols, mlItemCols) 的顺序扫描
// 联结行。
func scanSessionItemRow(row interface{ Scan(dest ...any) error }) (*sessionRow, *mlItem, error) {
	sess := &sessionRow{}
	it := &mlItem{}
	var key *string
	var paused *bool
	var guid, itemType *string
	var isHidden, hasIdentity, isAnnounced *bool
	err := row.Scan(
		&sess.ID, &key, &sess.UserID, &sess.ItemID,
		&sess.DeviceName, &sess.ClientName, &sess.RemoteAddr,
		&sess.PlayMethod, &paused, &sess.PositionTicks,
		&sess.StartTime, &sess.LastUpdateAt, &sess.EndedAt,
		&it.ID, &guid, &it.LibraryID, &itemType, &it.Name,
		&it.OriginalTitle, &it.SortName, &it.FilePath, &it.DriveFileID,
		&it.Size, &it.Container, &it.DurationTicks, &it.MetadataRuntimeTicks,
		&it.Bitrate, &it.Width, &it.Height, &it.VideoCodec, &it.AudioCodec,
		&it.ProductionYear, &it.PremiereDate, &it.DateAdded,
		&it.CommunityRating, &it.OfficialRating, &it.Overview, &it.Genres,
		&it.Tags, &it.Studios, &it.Countries, &it.Languages, &it.PosterPath,
		&it.PrimaryImageURL, &it.BackdropPath, &it.BackdropImageURL,
		&it.PosterBlurHash, &it.BackdropBlurHash, &it.SeriesID, &it.ParentID,
		&it.SeasonNumber, &it.EpisodeNumber, &it.TmdbID, &it.ImdbID,
		&it.ExternalIDs, &it.MetadataSource, &isHidden, &hasIdentity,
		&it.MergedIntoID, &it.DeletedAt, &isAnnounced)
	if err != nil {
		return nil, nil, err
	}
	if key != nil {
		sess.SessionKey = *key
	}
	sess.IsPaused = boolVal(paused)
	if guid != nil {
		it.GUID = *guid
	}
	if itemType != nil {
		it.ItemType = *itemType
	}
	it.IsHidden = boolVal(isHidden)
	it.HasIdentity = boolVal(hasIdentity)
	it.IsAnnounced = boolVal(isAnnounced)
	return sess, it, nil
}

// fastapiIntQuery 解析 FastAPI 的 int 查询参数：缺省回 def；
// 非整数形态 → 写 422 并返回 ok=false（pydantic int 口径：
// 允许首尾空白与正负号，不允许小数）。
func fastapiIntQuery(w http.ResponseWriter, r *http.Request, name string, def int64) (int64, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def, true
	}
	t := strings.TrimSpace(raw)
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		return n, true
	}
	errObj := newPyObj()
	errObj.Set("type", "int_parsing")
	errObj.Set("loc", []any{"query", name})
	errObj.Set("msg", "Input should be a valid integer, unable to parse string as an integer")
	errObj.Set("input", raw)
	outer := newPyObj()
	outer.Set("detail", []any{errObj})
	writeJSON(w, 422, outer)
	return 0, false
}

// floatField 把 float64 按 Python json 的 float 渲染发为数字。
func floatField(f float64) PyNum { return PyNum{Raw: pyFloatStr(f)} }

// strOrNilIfEmpty 对齐 Python 的 `value or None`（空串 → null）。
func strOrNilIfEmpty(p *string) any {
	if p == nil || *p == "" {
		return nil
	}
	return *p
}

// ---- 继续观看（portal.get_resume_list；首页分区同实现复用） ----

// resumeItems 组装继续观看条目（limit 已由调用方钳制）。
func (s *Server) resumeItems(ctx context.Context, user *webUser, limit int64) ([]any, error) {
	allowed := s.libraryScopeIDs(ctx, user)
	scopeSQL, scopeArgs := scopeCondSQL(allowed, "MI", 3)
	phaseSQL := ""
	if identityPhase2On() {
		phaseSQL = " AND " + identityClauseSQL("MI")
	}
	sql := `SELECT ` + prefixedCols("UMD", "u_", umdCols) + `, ` +
		prefixedCols("MI", "i_", mlItemCols) + `
		FROM emby_user_media_data UMD
		JOIN emby_items MI ON MI.id = UMD.item_id
		WHERE UMD.user_id = $1
		  AND UMD.playback_position_ticks > 0
		  AND UMD.played = false
		  AND UMD.hide_from_resume = false
		  AND MI.item_type IN ('movie', 'episode')
		  AND MI.is_hidden = false
		  AND MI.deleted_at IS NULL` + phaseSQL + scopeSQL + `
		ORDER BY UMD.last_played_at DESC NULLS LAST, UMD.id DESC
		LIMIT $2`
	args := []any{user.ID, limit*5 + 20}
	args = append(args, scopeArgs...)
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	type resumeRow struct {
		umd  *umdRow
		item *mlItem
	}
	var candidates []resumeRow
	for rows.Next() {
		u, it, err := scanUMDItemRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, resumeRow{u, it})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 单集 → 所属剧（一次取齐）：is_hidden=false + phase2 身份门
	// （无 deleted_at 条件，与 Python 原口径一致）。
	seriesIDs := map[int64]bool{}
	for _, c := range candidates {
		if c.item.ItemType == "episode" && c.item.SeriesID != nil {
			seriesIDs[*c.item.SeriesID] = true
		}
	}
	seriesMap := map[int64]*mlItem{}
	if len(seriesIDs) > 0 {
		ids := make([]int64, 0, len(seriesIDs))
		for id := range seriesIDs {
			ids = append(ids, id)
		}
		q := `SELECT ` + mlItemCols + ` FROM emby_items
			WHERE id = ANY($1) AND is_hidden = false`
		if identityPhase2On() {
			q += " AND " + identityClauseSQL("")
		}
		srows, err := s.pool.Query(ctx, q, ids)
		if err != nil {
			return nil, err
		}
		for srows.Next() {
			it, err := scanMlItem(srows)
			if err != nil {
				srows.Close()
				return nil, err
			}
			seriesMap[it.ID] = it
		}
		srows.Close()
		if err := srows.Err(); err != nil {
			return nil, err
		}
	}
	type pageEntry struct {
		umd  *umdRow
		show *mlItem
		ep   *mlItem
	}
	var page []pageEntry
	seenSeries := map[int64]bool{}
	for _, c := range candidates {
		if c.item.ItemType == "episode" {
			var series *mlItem
			if c.item.SeriesID != nil {
				series = seriesMap[*c.item.SeriesID]
			}
			if series == nil || seenSeries[series.ID] {
				continue
			}
			seenSeries[series.ID] = true
			page = append(page, pageEntry{c.umd, series, c.item})
		} else {
			page = append(page, pageEntry{c.umd, c.item, nil})
		}
		if int64(len(page)) >= limit {
			break
		}
	}
	// 每个实际播放条目的最近一次会话（分组 max + join，同刻取
	// id 最大的一条）。
	lastSession := map[int64]*sessionRow{}
	if len(page) > 0 {
		playedIDs := make([]int64, 0, len(page))
		for _, p := range page {
			played := p.show
			if p.ep != nil {
				played = p.ep
			}
			playedIDs = append(playedIDs, played.ID)
		}
		srows, err := s.pool.Query(ctx,
			`SELECT `+prefixedCols("PS", "s_", sessionCols)+`
			 FROM emby_playback_sessions PS
			 JOIN (SELECT item_id, MAX(last_update_at) AS ts
			         FROM emby_playback_sessions
			        WHERE user_id = $1 AND item_id = ANY($2)
			        GROUP BY item_id) latest
			   ON PS.item_id = latest.item_id AND PS.last_update_at = latest.ts
			 WHERE PS.user_id = $1
			 ORDER BY PS.id DESC`, user.ID, playedIDs)
		if err != nil {
			return nil, err
		}
		for srows.Next() {
			var sess sessionRow
			var key *string
			var paused *bool
			if err := srows.Scan(&sess.ID, &key, &sess.UserID, &sess.ItemID,
				&sess.DeviceName, &sess.ClientName, &sess.RemoteAddr,
				&sess.PlayMethod, &paused, &sess.PositionTicks,
				&sess.StartTime, &sess.LastUpdateAt, &sess.EndedAt); err != nil {
				srows.Close()
				return nil, err
			}
			if key != nil {
				sess.SessionKey = *key
			}
			sess.IsPaused = boolVal(paused)
			if _, ok := lastSession[sess.ItemID]; !ok {
				cp := sess
				lastSession[sess.ItemID] = &cp
			}
		}
		srows.Close()
		if err := srows.Err(); err != nil {
			return nil, err
		}
	}
	posterCache := map[int64]*mlItem{}
	items := []any{}
	for _, p := range page {
		played := p.show
		if p.ep != nil {
			played = p.ep
		}
		pos := p.umd.PlaybackPositionTicks
		duration := int64Val(played.DurationTicks)
		var progress float64
		if duration != 0 {
			progress = pyRoundN(float64(pos)/float64(duration)*100, 1)
			if progress > 100.0 {
				progress = 100.0
			}
		}
		poster, err := s.seasonPosterURL(ctx, posterCache, p.show)
		if err != nil {
			return nil, err
		}
		entry := newPyObj()
		entry.Set("id", p.show.GUID)
		entry.Set("name", p.show.Name)
		entry.Set("type", p.show.ItemType)
		entry.Set("year", p.show.ProductionYear)
		entry.Set("position_ticks", pos)
		entry.Set("duration_ticks", duration)
		entry.Set("progress", floatField(progress))
		entry.Set("poster_url", poster)
		entry.Set("tmdb_id", strOrNilIfEmpty(p.show.TmdbID))
		entry.Set("last_played_at", pyISOPtr(p.umd.LastPlayedAt))
		var sess *sessionRow
		if v, ok := lastSession[played.ID]; ok {
			sess = v
		}
		if sess != nil {
			entry.Set("client", strOrNilIfEmpty(sess.ClientName))
			entry.Set("device", strOrNilIfEmpty(sess.DeviceName))
		} else {
			entry.Set("client", nil)
			entry.Set("device", nil)
		}
		if p.ep != nil {
			entry.Set("episode_id", p.ep.GUID)
			entry.Set("episode_name", p.ep.Name)
			entry.Set("season_number", p.ep.SeasonNumber)
			entry.Set("episode_number", p.ep.EpisodeNumber)
			entry.Set("series_name", p.show.Name)
		}
		items = append(items, entry)
	}
	return items, nil
}

// hUserEmbyResume 对齐 GET /api/user/emby/resume。
func (s *Server) hUserEmbyResume(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	limit, ok := fastapiIntQuery(w, r, "limit", 12)
	if !ok {
		return
	}
	if limit == 0 {
		limit = 12
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 50 {
		limit = 50
	}
	items, err := s.resumeItems(r.Context(), user, limit)
	if err != nil {
		s.log.Error("resume failed", "user_id", user.ID, "error", err)
		writeInternalError(w, "resume_failed")
		return
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

// ---- 收藏（portal.get_favorite_list / toggle_favorite） ----

// hUserEmbyFavorites 对齐 GET /api/user/emby/favorites。
func (s *Server) hUserEmbyFavorites(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	sql := `SELECT ` + prefixedCols("MI", "i_", mlItemCols) + `
		FROM emby_items MI
		JOIN emby_user_media_data UMD ON UMD.item_id = MI.id
		WHERE UMD.user_id = $1 AND UMD.is_favorite = true
		  AND MI.deleted_at IS NULL`
	if identityPhase2On() {
		sql += " AND " + identityClauseSQL("MI")
	}
	sql += ` ORDER BY UMD.updated_at DESC`
	rows, err := s.pool.Query(ctx, sql, user.ID)
	if err != nil {
		s.log.Error("favorites failed", "user_id", user.ID, "error", err)
		writeInternalError(w, "favorites_failed")
		return
	}
	defer rows.Close()
	posterCache := map[int64]*mlItem{}
	items := []any{}
	for rows.Next() {
		it, err := scanMlItem(rows)
		if err != nil {
			s.log.Error("favorites scan failed", "error", err)
			writeInternalError(w, "favorites_scan_failed")
			return
		}
		poster, err := s.seasonPosterURL(ctx, posterCache, it)
		if err != nil {
			s.log.Error("favorites poster failed", "error", err)
			writeInternalError(w, "favorites_poster_failed")
			return
		}
		entry := newPyObj()
		entry.Set("id", it.GUID)
		entry.Set("name", it.Name)
		entry.Set("type", it.ItemType)
		entry.Set("year", it.ProductionYear)
		if it.CommunityRating != nil {
			entry.Set("rating", floatField(*it.CommunityRating))
		} else {
			entry.Set("rating", nil)
		}
		entry.Set("poster_url", poster)
		items = append(items, entry)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("favorites rows failed", "error", err)
		writeInternalError(w, "favorites_rows_failed")
		return
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

// hUserEmbyFavoriteToggle 对齐 POST /api/user/emby/favorites/{item_id}。
func (s *Server) hUserEmbyFavoriteToggle(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	item, err := s.mlItemByGUID(ctx, params["item_id"])
	if err != nil {
		s.log.Error("favorite toggle lookup failed", "error", err)
		writeInternalError(w, "favorite_toggle_lookup_failed")
		return
	}
	if item == nil {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return
	}
	allowed := s.libraryScopeIDs(ctx, user)
	visible := allowed == nil ||
		(item.LibraryID != nil && allowed[*item.LibraryID])
	if !visible {
		writeDetail(w, http.StatusForbidden, "该条目所在媒体库对你不可见")
		return
	}
	umd, err := s.umdByUserItem(ctx, user.ID, item.ID)
	if err != nil {
		s.log.Error("favorite toggle umd failed", "error", err)
		writeInternalError(w, "favorite_toggle_umd_failed")
		return
	}
	now := nowNaive()
	newFav := true
	if umd != nil {
		newFav = !umd.IsFavorite
		_, err = s.pool.Exec(ctx,
			`UPDATE emby_user_media_data SET is_favorite = $1, updated_at = $2
			 WHERE id = $3`, newFav, now, umd.ID)
	} else {
		_, err = s.pool.Exec(ctx,
			`INSERT INTO emby_user_media_data
				(user_id, item_id, playback_position_ticks, max_position_ticks,
				 play_count, played, is_favorite, hide_from_resume,
				 last_played_at, updated_at)
			 VALUES ($1, $2, 0, NULL, 0, false, $3, false, NULL, $4)`,
			user.ID, item.ID, newFav, now)
	}
	if err != nil {
		s.log.Error("favorite toggle write failed", "error", err)
		writeInternalError(w, "favorite_toggle_write_failed")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("is_favorite", newFav)
	writeJSON(w, http.StatusOK, out)
}

// ---- 演职人员收藏（portal 的 normalize_person_name 起；
// normalizePersonName / personKeyOf / parsePersonKey 复用
// adminusers2.go 的同源移植） ----

// personCreditRow 是 emby_people 的一行 credits。
type personCreditRow struct {
	ID           int64
	ItemID       int64
	Name         *string
	Role         *string
	Image        *string
	SortOrder    int64
	PersonTmdbID *string
}

const personCols = `id, item_id, name, role, image, sort_order, person_tmdb_id`

func scanPerson(row interface{ Scan(dest ...any) error }) (*personCreditRow, error) {
	p := &personCreditRow{}
	var sortOrder *int64
	err := row.Scan(&p.ID, &p.ItemID, &p.Name, &p.Role, &p.Image,
		&sortOrder, &p.PersonTmdbID)
	if err != nil {
		return nil, err
	}
	if sortOrder != nil {
		p.SortOrder = *sortOrder
	}
	return p, nil
}

// personCreditRows 对齐 portal._person_credit_rows。
func (s *Server) personCreditRows(ctx context.Context, kind, value string) ([]*personCreditRow, error) {
	var rows pgx.Rows
	var err error
	if kind == "tmdb" {
		rows, err = s.pool.Query(ctx,
			`SELECT `+personCols+` FROM emby_people
			 WHERE person_tmdb_id = $1 ORDER BY id`, value)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT `+personCols+` FROM emby_people
			 WHERE replace(lower(trim(name)), ' ', '') = $1 ORDER BY id`,
			strings.ReplaceAll(value, " ", ""))
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*personCreditRow
	for rows.Next() {
		p, err := scanPerson(rows)
		if err != nil {
			return nil, err
		}
		if kind == "name" && normalizePersonName(strPtrVal(p.Name)) != value {
			continue
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// personInfo 是 _resolve_person 的产物。
type personInfo struct {
	key        string
	name       *string
	image      *string
	tmdbID     *string
	candidates map[string]bool
	rows       []*personCreditRow
}

// resolvePerson 对齐 portal._resolve_person：credits 一行都
// 没有 → nil。
func (s *Server) resolvePerson(ctx context.Context, key string) (*personInfo, error) {
	kind, value, ok := parsePersonKey(key)
	if !ok {
		return nil, errPersonKeyFormat
	}
	rows, err := s.personCreditRows(ctx, kind, value)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var tmdbID *string
	var withImage *personCreditRow
	for _, r := range rows {
		if tmdbID == nil && r.PersonTmdbID != nil && pyIsDigit(*r.PersonTmdbID) {
			v := *r.PersonTmdbID
			tmdbID = &v
		}
		if withImage == nil && r.Image != nil && *r.Image != "" {
			withImage = r
		}
	}
	nameRow := rows[0]
	if withImage != nil {
		nameRow = withImage
	}
	canonical := personKeyOf(tmdbID, strPtrVal(nameRow.Name))
	candidates := map[string]bool{
		canonical: true,
		"name:" + normalizePersonName(strPtrVal(nameRow.Name)): true,
	}
	if tmdbID != nil {
		candidates["tmdb:"+*tmdbID] = true
	}
	info := &personInfo{
		key: canonical, name: nameRow.Name, tmdbID: tmdbID,
		candidates: candidates, rows: rows,
	}
	if withImage != nil {
		info.image = withImage.Image
	}
	return info, nil
}

var errPersonKeyFormat = fmt.Errorf("person key format")

// personFavoriteRows 对齐 portal._person_favorite_rows。
func (s *Server) personFavoriteRows(ctx context.Context, userID int64, candidates map[string]bool) ([]int64, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(candidates))
	for k := range candidates {
		keys = append(keys, k)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM emby_user_person_favorites
		 WHERE user_id = $1 AND person_key = ANY($2)`, userID, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// personWorks 对齐 portal._person_works。
func (s *Server) personWorks(ctx context.Context, rows []*personCreditRow) ([]any, error) {
	roleByItem := map[int64]*string{}
	var itemOrder []int64
	for _, r := range rows {
		if _, ok := roleByItem[r.ItemID]; !ok {
			roleByItem[r.ItemID] = r.Role
			itemOrder = append(itemOrder, r.ItemID)
		}
	}
	if len(itemOrder) == 0 {
		return []any{}, nil
	}
	visible := func(ids []int64) (map[int64]*mlItem, error) {
		out := map[int64]*mlItem{}
		if len(ids) == 0 {
			return out, nil
		}
		sql := `SELECT ` + mlItemCols + ` FROM emby_items
			WHERE id = ANY($1) AND merged_into_id IS NULL AND is_hidden = false
			  AND deleted_at IS NULL`
		if identityPhase2On() {
			sql += " AND " + identityClauseSQL("")
		}
		qrows, err := s.pool.Query(ctx, sql, ids)
		if err != nil {
			return nil, err
		}
		defer qrows.Close()
		for qrows.Next() {
			it, err := scanMlItem(qrows)
			if err != nil {
				return nil, err
			}
			out[it.ID] = it
		}
		return out, qrows.Err()
	}
	items, err := visible(itemOrder)
	if err != nil {
		return nil, err
	}
	missingSet := map[int64]bool{}
	for _, it := range items {
		if (it.ItemType == "season" || it.ItemType == "episode") && it.SeriesID != nil {
			if _, ok := items[*it.SeriesID]; !ok {
				missingSet[*it.SeriesID] = true
			}
		}
	}
	if len(missingSet) > 0 {
		ids := make([]int64, 0, len(missingSet))
		for id := range missingSet {
			ids = append(ids, id)
		}
		more, err := visible(ids)
		if err != nil {
			return nil, err
		}
		for id, it := range more {
			items[id] = it
		}
	}
	posterCache := map[int64]*mlItem{}
	type workEntry struct {
		obj  *PyObj
		year int64
		name string
	}
	var works []workEntry
	seenTop := map[int64]bool{}
	for _, itemID := range itemOrder {
		it := items[itemID]
		if it == nil {
			continue
		}
		top := it
		if it.ItemType == "season" || it.ItemType == "episode" {
			if it.SeriesID == nil {
				continue
			}
			top = items[*it.SeriesID]
			if top == nil {
				continue
			}
		}
		if seenTop[top.ID] {
			continue
		}
		seenTop[top.ID] = true
		poster, err := s.seasonPosterURL(ctx, posterCache, top)
		if err != nil {
			return nil, err
		}
		obj := newPyObj()
		obj.Set("id", top.GUID)
		obj.Set("name", top.Name)
		obj.Set("type", top.ItemType)
		obj.Set("year", top.ProductionYear)
		if top.CommunityRating != nil {
			obj.Set("rating", floatField(*top.CommunityRating))
		} else {
			obj.Set("rating", nil)
		}
		obj.Set("poster_url", poster)
		obj.Set("role", roleByItem[itemID])
		works = append(works, workEntry{obj, int64Val(top.ProductionYear), strPtrVal(top.Name)})
	}
	sort.SliceStable(works, func(i, j int) bool {
		if works[i].year != works[j].year {
			return works[i].year > works[j].year
		}
		return works[i].name < works[j].name
	})
	out := make([]any, 0, len(works))
	for _, w := range works {
		out = append(out, w.obj)
	}
	return out, nil
}

// hUserEmbyPeopleFavorites 对齐 GET /api/user/emby/people/favorites。
func (s *Server) hUserEmbyPeopleFavorites(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx,
		`SELECT person_key, name, image, person_tmdb_id
		 FROM emby_user_person_favorites WHERE user_id = $1
		 ORDER BY created_at DESC, id DESC`, user.ID)
	if err != nil {
		s.log.Error("people favorites failed", "error", err)
		writeInternalError(w, "people_favorites_failed")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var key *string
		var name, image, tmdbID *string
		if err := rows.Scan(&key, &name, &image, &tmdbID); err != nil {
			s.log.Error("people favorites scan failed", "error", err)
			writeInternalError(w, "people_favorites_scan_failed")
			return
		}
		entry := newPyObj()
		entry.Set("key", key)
		entry.Set("name", name)
		entry.Set("image", image)
		entry.Set("tmdb_id", tmdbID)
		items = append(items, entry)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("people favorites rows failed", "error", err)
		writeInternalError(w, "people_favorites_rows_failed")
		return
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

// hUserEmbyPeopleFavoriteToggle 对齐 POST
// /api/user/emby/people/favorites（PersonFavoriteToggle{key}）。
func (s *Server) hUserEmbyPeopleFavoriteToggle(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{reqStrField("key")})
	if !ok {
		return
	}
	keyText, _ := vals["key"].(string)
	kind, value, okKey := parsePersonKey(keyText)
	if !okKey {
		writeDetail(w, http.StatusBadRequest, "人员键格式不对")
		return
	}
	givenKey := "name:" + value
	if kind == "tmdb" {
		givenKey = "tmdb:" + value
	}
	info, err := s.resolvePerson(ctx, keyText)
	if err != nil {
		s.log.Error("people toggle resolve failed", "error", err)
		writeInternalError(w, "people_toggle_resolve_failed")
		return
	}
	candidates := map[string]bool{givenKey: true}
	if info != nil {
		candidates = info.candidates
	}
	existing, err := s.personFavoriteRows(ctx, user.ID, candidates)
	if err != nil {
		s.log.Error("people toggle favs failed", "error", err)
		writeInternalError(w, "people_toggle_favs_failed")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	if len(existing) > 0 {
		if _, err := s.pool.Exec(ctx,
			`DELETE FROM emby_user_person_favorites WHERE id = ANY($1)`,
			existing); err != nil {
			s.log.Error("people toggle delete failed", "error", err)
			writeInternalError(w, "people_toggle_delete_failed")
			return
		}
		out.Set("is_favorite", false)
		if info != nil {
			out.Set("key", info.key)
		} else {
			out.Set("key", givenKey)
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	if info == nil {
		writeDetail(w, http.StatusNotFound, "演职人员不存在")
		return
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO emby_user_person_favorites
			(user_id, person_key, person_tmdb_id, name, image, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		user.ID, info.key, info.tmdbID, info.name, info.image, nowNaive()); err != nil {
		s.log.Error("people toggle insert failed", "error", err)
		writeInternalError(w, "people_toggle_insert_failed")
		return
	}
	out.Set("is_favorite", true)
	out.Set("key", info.key)
	writeJSON(w, http.StatusOK, out)
}

// hUserEmbyPeopleDetail 对齐 GET /api/user/emby/people/detail。
func (s *Server) hUserEmbyPeopleDetail(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	keyText := r.URL.Query().Get("key")
	if _, present := r.URL.Query()["key"]; !present {
		writeFieldErrors(w, []fieldError{{
			typ: "missing", loc: []any{"query", "key"},
			msg: "Field required", input: nil,
		}})
		return
	}
	info, err := s.resolvePerson(ctx, keyText)
	if err == errPersonKeyFormat {
		writeDetail(w, http.StatusBadRequest, "人员键格式不对")
		return
	}
	if err != nil {
		s.log.Error("people detail resolve failed", "error", err)
		writeInternalError(w, "people_detail_resolve_failed")
		return
	}
	if info == nil {
		writeDetail(w, http.StatusNotFound, "演职人员不存在")
		return
	}
	favs, err := s.personFavoriteRows(ctx, user.ID, info.candidates)
	if err != nil {
		s.log.Error("people detail favs failed", "error", err)
		writeInternalError(w, "people_detail_favs_failed")
		return
	}
	works, err := s.personWorks(ctx, info.rows)
	if err != nil {
		s.log.Error("people detail works failed", "error", err)
		writeInternalError(w, "people_detail_works_failed")
		return
	}
	out := newPyObj()
	out.Set("key", info.key)
	out.Set("name", info.name)
	out.Set("image", info.image)
	out.Set("tmdb_id", info.tmdbID)
	out.Set("is_favorite", len(favs) > 0)
	out.Set("works", works)
	writeJSON(w, http.StatusOK, out)
}

// ---- 观看统计（portal.get_watch_stats） ----

const ticksPerSecond = 10_000_000

// hUserEmbyStats 对齐 GET /api/user/emby/stats。
func (s *Server) hUserEmbyStats(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	var watchedItems, totalPlays int64
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(id), COALESCE(SUM(play_count), 0)
		 FROM emby_user_media_data WHERE user_id = $1`, user.ID).
		Scan(&watchedItems, &totalPlays)
	if err != nil {
		s.log.Error("stats totals failed", "error", err)
		writeInternalError(w, "stats_totals_failed")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+prefixedCols("PS", "s_", sessionCols)+`, `+
			prefixedCols("MI", "i_", mlItemCols)+`
		 FROM emby_playback_sessions PS
		 JOIN emby_items MI ON MI.id = PS.item_id
		 WHERE PS.user_id = $1 AND MI.deleted_at IS NULL
		 ORDER BY PS.last_update_at DESC
		 LIMIT 20`, user.ID)
	if err != nil {
		s.log.Error("stats sessions failed", "error", err)
		writeInternalError(w, "stats_sessions_failed")
		return
	}
	defer rows.Close()
	type sessItem struct {
		sess *sessionRow
		item *mlItem
	}
	var pairs []sessItem
	for rows.Next() {
		sess, it, err := scanSessionItemRow(rows)
		if err != nil {
			s.log.Error("stats scan failed", "error", err)
			writeInternalError(w, "stats_scan_failed")
			return
		}
		pairs = append(pairs, sessItem{sess, it})
	}
	if err := rows.Err(); err != nil {
		s.log.Error("stats rows failed", "error", err)
		writeInternalError(w, "stats_rows_failed")
		return
	}
	var totalSeconds int64
	for _, p := range pairs {
		runtime := int64Val(p.item.DurationTicks)
		pos := int64Val(p.sess.PositionTicks)
		if runtime != 0 {
			if pos < runtime {
				totalSeconds += pos / ticksPerSecond
			} else {
				totalSeconds += runtime / ticksPerSecond
			}
		} else {
			totalSeconds += pos / ticksPerSecond
		}
	}
	recent := []any{}
	for i, p := range pairs {
		if i >= 10 {
			break
		}
		entry := newPyObj()
		entry.Set("item", p.item.Name)
		entry.Set("type", p.item.ItemType)
		entry.Set("device", p.sess.DeviceName)
		entry.Set("client", p.sess.ClientName)
		entry.Set("position_ticks", p.sess.PositionTicks)
		entry.Set("duration_ticks", p.item.DurationTicks)
		entry.Set("at", pyISOPtr(p.sess.LastUpdateAt))
		recent = append(recent, entry)
	}
	out := newPyObj()
	out.Set("total_plays", totalPlays)
	out.Set("watched_items", watchedItems)
	out.Set("total_seconds", totalSeconds)
	out.Set("recent", recent)
	writeJSON(w, http.StatusOK, out)
}

// ---- 我的播放会话（portal.get_my_sessions / stop_my_session） ----

// hUserEmbySessions 对齐 GET /api/user/emby/sessions。
func (s *Server) hUserEmbySessions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx,
		`SELECT `+prefixedCols("PS", "s_", sessionCols)+`, `+
			prefixedCols("MI", "i_", mlItemCols)+`
		 FROM emby_playback_sessions PS
		 JOIN emby_items MI ON MI.id = PS.item_id
		 WHERE PS.user_id = $1 AND PS.ended_at IS NULL AND MI.deleted_at IS NULL
		 ORDER BY PS.last_update_at DESC`, user.ID)
	if err != nil {
		s.log.Error("sessions failed", "error", err)
		writeInternalError(w, "sessions_failed")
		return
	}
	defer rows.Close()
	sessions := []any{}
	for rows.Next() {
		sess, it, err := scanSessionItemRow(rows)
		if err != nil {
			s.log.Error("sessions scan failed", "error", err)
			writeInternalError(w, "sessions_scan_failed")
			return
		}
		pos := int64Val(sess.PositionTicks)
		dur := int64Val(it.DurationTicks)
		if dur == 0 {
			dur = 1
		}
		progress := pyRound1(float64(pos) / float64(dur) * 100)
		entry := newPyObj()
		entry.Set("session_key", sess.SessionKey)
		entry.Set("item_id", it.GUID)
		entry.Set("item", it.Name)
		entry.Set("item_type", it.ItemType)
		entry.Set("device", sess.DeviceName)
		entry.Set("client", sess.ClientName)
		entry.Set("remote_addr", sess.RemoteAddr)
		entry.Set("play_method", sess.PlayMethod)
		entry.Set("is_paused", sess.IsPaused)
		entry.Set("position_ticks", sess.PositionTicks)
		entry.Set("duration_ticks", it.DurationTicks)
		entry.Set("progress", floatField(progress))
		entry.Set("started_at", pyISOPtr(sess.StartTime))
		entry.Set("updated_at", pyISOPtr(sess.LastUpdateAt))
		sessions = append(sessions, entry)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("sessions rows failed", "error", err)
		writeInternalError(w, "sessions_rows_failed")
		return
	}
	out := newPyObj()
	out.Set("sessions", sessions)
	writeJSON(w, http.StatusOK, out)
}

// hUserEmbySessionStop 对齐 DELETE /api/user/emby/sessions/{session_key}。
func (s *Server) hUserEmbySessionStop(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	key := params["session_key"]
	var sessID, sessUser int64
	// user_id 可空口径：指针中转扫，NULL 按 0 落值（与任何真实
	// 用户都不等，与 Python None != user_id 同义）（R7 硬化）。
	var sessUserPtr *int64
	found := false
	if key != "" {
		err := s.pool.QueryRow(ctx,
			`SELECT id, user_id FROM emby_playback_sessions
			 WHERE server_session_id = $1`, key).Scan(&sessID, &sessUserPtr)
		if sessUserPtr != nil {
			sessUser = *sessUserPtr
		}
		if err == nil {
			found = true
		} else if err != pgx.ErrNoRows {
			s.log.Error("session stop lookup failed", "error", err)
			writeInternalError(w, "session_stop_lookup_by_server_session_failed")
			return
		}
		if !found {
			err := s.pool.QueryRow(ctx,
				`SELECT id, user_id FROM emby_playback_sessions
				 WHERE session_key = $1`, key).Scan(&sessID, &sessUserPtr)
			if sessUserPtr != nil {
				sessUser = *sessUserPtr
			}
			if err == nil {
				found = true
			} else if err != pgx.ErrNoRows {
				s.log.Error("session stop lookup failed", "error", err)
				writeInternalError(w, "session_stop_lookup_by_session_key_failed")
				return
			}
		}
	}
	if !found || sessUser != user.ID {
		writeDetail(w, http.StatusNotFound, "播放会话不存在")
		return
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE emby_playback_sessions SET ended_at = $1 WHERE id = $2`,
		nowNaive(), sessID); err != nil {
		s.log.Error("session stop update failed", "error", err)
		writeInternalError(w, "session_stop_update_failed")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

// ---- 观看历史（portal.get_watch_history） ----

// hUserEmbyHistory 对齐 GET /api/user/emby/history。
func (s *Server) hUserEmbyHistory(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	limit, ok := fastapiIntQuery(w, r, "limit", 30)
	if !ok {
		return
	}
	offset, ok := fastapiIntQuery(w, r, "offset", 0)
	if !ok {
		return
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	typeNorm := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("item_type")))
	// 类型过滤片段（作用在 latest 子查询与 total 的 MI 上）。
	typeSQL := ""
	var typeArgs []any
	switch {
	case typeNorm == "series":
		typeSQL = " AND MI.item_type IN ('series', 'episode')"
	case typeNorm != "":
		typeSQL = " AND MI.item_type = $2"
		typeArgs = append(typeArgs, typeNorm)
	}
	latestSQL := `(SELECT PS.item_id AS item_id, MAX(PS.last_update_at) AS max_at
		FROM emby_playback_sessions PS
		JOIN emby_items MI ON MI.id = PS.item_id
		WHERE PS.user_id = $1` + typeSQL + `
		  AND MI.deleted_at IS NULL
		GROUP BY PS.item_id)`
	baseArgs := []any{user.ID}
	baseArgs = append(baseArgs, typeArgs...)

	var total int64
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(PS.id) FROM emby_playback_sessions PS
		 JOIN emby_items MI ON MI.id = PS.item_id
		 WHERE PS.user_id = $1`+typeSQL+` AND MI.deleted_at IS NULL`,
		baseArgs...).Scan(&total)
	if err != nil {
		s.log.Error("history total failed", "error", err)
		writeInternalError(w, "history_total_failed")
		return
	}
	var uniqueTotal int64
	err = s.pool.QueryRow(ctx,
		`SELECT COUNT(DISTINCT CASE
			WHEN MI.item_type = 'episode' AND MI.series_id IS NOT NULL
				AND SR.id IS NOT NULL THEN SR.id
			ELSE MI.id END)
		 FROM `+latestSQL+` latest
		 JOIN emby_items MI ON MI.id = latest.item_id
		 LEFT JOIN emby_items SR ON SR.id = MI.series_id
		 WHERE MI.deleted_at IS NULL`, baseArgs...).Scan(&uniqueTotal)
	if err != nil {
		s.log.Error("history unique total failed", "error", err)
		writeInternalError(w, "history_unique_total_failed")
		return
	}

	const chunkSize = 200
	need := offset + limit
	type aggEntry struct {
		sess *sessionRow
		show *mlItem
		ep   *mlItem
	}
	var aggregated []aggEntry
	seenSeries := map[int64]bool{}
	seriesCache := map[int64]*mlItem{}
	chunkIdx := int64(0)
	for int64(len(aggregated)) < need {
		rows, err := s.pool.Query(ctx,
			`SELECT `+prefixedCols("PS", "s_", sessionCols)+`, `+
				prefixedCols("MI", "i_", mlItemCols)+`
			 FROM emby_playback_sessions PS
			 JOIN emby_items MI ON MI.id = PS.item_id
			 JOIN `+latestSQL+` latest
			   ON latest.item_id = PS.item_id
			  AND latest.max_at = PS.last_update_at
			 WHERE PS.user_id = $1`+typeSQL+`
			   AND MI.deleted_at IS NULL
			 ORDER BY latest.max_at DESC, PS.id DESC
			 OFFSET $`+strconv.Itoa(len(baseArgs)+1)+` LIMIT `+strconv.Itoa(chunkSize),
			append(append([]any{}, baseArgs...), chunkIdx*chunkSize)...)
		if err != nil {
			s.log.Error("history chunk failed", "error", err)
			writeInternalError(w, "history_chunk_failed")
			return
		}
		type candRow struct {
			sess *sessionRow
			item *mlItem
		}
		var cand []candRow
		for rows.Next() {
			sess, it, err := scanSessionItemRow(rows)
			if err != nil {
				rows.Close()
				s.log.Error("history scan failed", "error", err)
				writeInternalError(w, "history_scan_failed")
				return
			}
			cand = append(cand, candRow{sess, it})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.Error("history rows failed", "error", err)
			writeInternalError(w, "history_rows_failed")
			return
		}
		if len(cand) == 0 {
			break
		}
		chunkIdx++
		seenItem := map[int64]bool{}
		var deduped []candRow
		for _, c := range cand {
			if seenItem[c.item.ID] {
				continue
			}
			seenItem[c.item.ID] = true
			deduped = append(deduped, c)
		}
		var needSeries []int64
		for _, c := range deduped {
			if c.item.ItemType == "episode" && c.item.SeriesID != nil {
				if _, ok := seriesCache[*c.item.SeriesID]; !ok {
					needSeries = append(needSeries, *c.item.SeriesID)
				}
			}
		}
		if len(needSeries) > 0 {
			srows, err := s.pool.Query(ctx,
				`SELECT `+mlItemCols+` FROM emby_items
				 WHERE id = ANY($1) AND deleted_at IS NULL`, needSeries)
			if err != nil {
				s.log.Error("history series failed", "error", err)
				writeInternalError(w, "history_series_failed")
				return
			}
			for srows.Next() {
				it, err := scanMlItem(srows)
				if err != nil {
					srows.Close()
					s.log.Error("history series scan failed", "error", err)
					writeInternalError(w, "history_series_scan_failed")
					return
				}
				seriesCache[it.ID] = it
			}
			srows.Close()
			if err := srows.Err(); err != nil {
				s.log.Error("history series rows failed", "error", err)
				writeInternalError(w, "history_series_rows_failed")
				return
			}
		}
		for _, c := range deduped {
			var ep *mlItem
			show := c.item
			if c.item.ItemType == "episode" && c.item.SeriesID != nil {
				series := seriesCache[*c.item.SeriesID]
				if series == nil {
					continue
				}
				if seenSeries[series.ID] {
					continue
				}
				seenSeries[series.ID] = true
				ep = c.item
				show = series
			}
			aggregated = append(aggregated, aggEntry{c.sess, show, ep})
		}
	}
	var page []aggEntry
	if offset < int64(len(aggregated)) {
		end := offset + limit
		if end > int64(len(aggregated)) {
			end = int64(len(aggregated))
		}
		page = aggregated[offset:end]
	}
	// 页内条目（含单集）的 UMD。
	umdMap := map[int64]*umdRow{}
	if len(page) > 0 {
		ids := []int64{}
		for _, p := range page {
			ids = append(ids, p.show.ID)
			if p.ep != nil {
				ids = append(ids, p.ep.ID)
			}
		}
		urows, err := s.pool.Query(ctx,
			`SELECT `+umdCols+` FROM emby_user_media_data
			 WHERE user_id = $1 AND item_id = ANY($2)`, user.ID, ids)
		if err != nil {
			s.log.Error("history umd failed", "error", err)
			writeInternalError(w, "history_umd_failed")
			return
		}
		for urows.Next() {
			u, err := scanUMD(urows)
			if err != nil {
				urows.Close()
				s.log.Error("history umd scan failed", "error", err)
				writeInternalError(w, "history_umd_scan_failed")
				return
			}
			umdMap[u.ItemID] = u
		}
		urows.Close()
		if err := urows.Err(); err != nil {
			s.log.Error("history umd rows failed", "error", err)
			writeInternalError(w, "history_umd_rows_failed")
			return
		}
	}
	posterCache := map[int64]*mlItem{}
	items := []any{}
	for _, p := range page {
		played := p.show
		if p.ep != nil {
			played = p.ep
		}
		umd := umdMap[played.ID]
		pos := int64Val(p.sess.PositionTicks)
		if pos == 0 {
			if umd != nil {
				pos = umd.PlaybackPositionTicks
			} else {
				pos = 0
			}
		}
		poster, err := s.seasonPosterURL(ctx, posterCache, p.show)
		if err != nil {
			s.log.Error("history poster failed", "error", err)
			writeInternalError(w, "history_poster_failed")
			return
		}
		entry := newPyObj()
		entry.Set("id", p.show.GUID)
		entry.Set("name", p.show.Name)
		entry.Set("type", p.show.ItemType)
		entry.Set("year", p.show.ProductionYear)
		entry.Set("poster_url", poster)
		entry.Set("duration_ticks", played.DurationTicks)
		entry.Set("position_ticks", pos)
		if umd != nil {
			entry.Set("played", umd.Played)
			entry.Set("is_favorite", umd.IsFavorite)
			entry.Set("play_count", umd.PlayCount)
		} else {
			entry.Set("played", false)
			entry.Set("is_favorite", false)
			entry.Set("play_count", int64(0))
		}
		entry.Set("device", p.sess.DeviceName)
		entry.Set("client", p.sess.ClientName)
		entry.Set("play_method", p.sess.PlayMethod)
		entry.Set("watched_at", pyISOPtr(p.sess.LastUpdateAt))
		if p.ep != nil {
			entry.Set("episode_id", p.ep.GUID)
			entry.Set("episode_name", p.ep.Name)
			entry.Set("season_number", p.ep.SeasonNumber)
			entry.Set("episode_number", p.ep.EpisodeNumber)
		}
		items = append(items, entry)
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("unique_total", uniqueTotal)
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

// ---- 追新日历（portal.get_chase_calendar） ----

var calendarItemTypes = map[string]bool{"movie": true, "series": true, "episode": true}

// calendarDay 对齐 portal._calendar_day：YYYY-MM-DD → 当天
// 0 点；空/格式不对 → nil。strptime 口径：月/日可不补零。
func calendarDay(raw string) *time.Time {
	t := strings.TrimSpace(raw)
	parts := strings.Split(t, "-")
	if len(parts) != 3 {
		return nil
	}
	nums := make([]int, 3)
	for i, p := range parts {
		if p == "" {
			return nil
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return nil
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		nums[i] = n
	}
	y, m, d := nums[0], nums[1], nums[2]
	if y < 1 || y > 9999 || m < 1 || m > 12 || d < 1 || d > 31 {
		return nil
	}
	dt := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if dt.Year() != y || int(dt.Month()) != m || dt.Day() != d {
		return nil
	}
	return &dt
}

// calendarMonthBounds 对齐 portal._calendar_month_bounds
// （Asia/Shanghai 当月首末日；tzdata 缺失回退本地时间）。
func calendarMonthBounds() (time.Time, time.Time) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	next := time.Date(first.Year()+boolToInt(first.Month() == 12),
		first.Month()%12+1, 1, 0, 0, 0, 0, time.UTC)
	return first, next.AddDate(0, 0, -1)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// resolveCalendarLibrary 对齐 portal._resolve_calendar_library：
// 纯数字 → 库 id；否则按 guid 查；传了但解析不出 →
// (0, true) 表示整体空结果。
func (s *Server) resolveCalendarLibrary(ctx context.Context, raw string) (int64, bool, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, false, nil
	}
	if pyIsDigit(text) {
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return 0, false, nil
		}
		return n, false, nil
	}
	var id int64
	err := s.pool.QueryRow(ctx,
		`SELECT id FROM emby_libraries WHERE guid = $1`, text).Scan(&id)
	if err == pgx.ErrNoRows {
		return 0, true, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, false, nil
}

// ensureCalendarPremiereIndex 幂等建日历分组索引（2026-12-09 日历
// 数据落地 W4：hUserEmbyCalendar 改按 premiere_date 分组，区间
// 扫描需索引，与旧 idx_item_added (date_added, item_type) 同形）。
// CREATE INDEX CONCURRENTLY 不能在事务里跑，pool.Exec 直连自动
// 提交；失败只记日志不挡启动（与 ensureSearchGramFunctions 同口径）。
// 索引已存在时由 dbx.EnsureIndex 预检跳过 DDL（最快启动路径不取表锁）。
// 存档见 deploy/migrations/20261209_calendar_premiere_index.sql，
// 两处须同步。
func (s *Server) ensureCalendarPremiereIndex(ctx context.Context) error {
	_, err := dbx.EnsureIndex(ctx, s.pool, "idx_item_premiere",
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_premiere ON emby_items (premiere_date, item_type)`)
	return err
}

// ensureAnnouncedColumn 幂等建未播出集占位行标记列（2026-12-09
// 日历数据落地 W5）。存档见 deploy/migrations/
// 20261209_announced_is_announced.sql，两处须同步。
// 列已存在时 dbx.EnsureColumns 预检跳过 ALTER TABLE（不取表锁）。
func (s *Server) ensureAnnouncedColumn(ctx context.Context) error {
	_, err := dbx.EnsureColumns(ctx, s.pool, "emby_items", []string{"is_announced"},
		`ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS is_announced boolean NOT NULL DEFAULT false`)
	return err
}

// ensureTvdbIDColumn 幂等建 tvdb_id 列＋btree 索引（2026-12-11
// TVDB 真查到：AnyProviderIdEquals=Tvdb.<id> 走索引等值匹配，与
// tmdb_id 同形；CREATE INDEX CONCURRENTLY 不能在事务里跑，
// pool.Exec 直连自动提交；失败只记日志不挡启动，与
// ensureCalendarPremiereIndex 同口径）。存档见 deploy/migrations/
// 20261211_tvdb_id.sql，两处须同步。readapi（cmd/readapi/main.go）
// 与 worker（enrich Runner.startup）另有同列的列级 ensure——
// 本列被三处 SQL 引用，各二进制启动时各自建回。
// 列与索引均已存在时经 dbx 预检跳过 DDL（启动时不再对 emby_items
// 取 ACCESS EXCLUSIVE 锁 —— 生产重启曾耗时 ~5.2s 慢查询）。
func (s *Server) ensureTvdbIDColumn(ctx context.Context) error {
	if _, err := dbx.EnsureColumns(ctx, s.pool, "emby_items", []string{"tvdb_id"},
		`ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS tvdb_id text`); err != nil {
		return err
	}
	_, err := dbx.EnsureIndex(ctx, s.pool, "ix_emby_items_tvdb_id",
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_emby_items_tvdb_id ON emby_items (tvdb_id)`)
	return err
}

// ensureStreamDolbyColumns 幂等建流表杜比/色彩元数据列
// （2026-12-12 杜比参数全链；biz 侧 scan 写这些列，worker 与
// readapi 另有同列 ensure，各二进制启动时各自建回；失败只记
// 日志不挡启动）。存档见 deploy/migrations/
// 20261212_stream_dolby_columns.sql，DDL 与 probe 包
// StreamMetaColumnsDDL 逐字一致，三处须同步。列已存在时预检跳过 DDL。
func (s *Server) ensureStreamDolbyColumns(ctx context.Context) error {
	_, err := dbx.EnsureColumns(ctx, s.pool, "emby_media_streams", []string{
		"codec_tag", "color_primaries", "color_space", "color_transfer",
		"dv_version_major", "dv_version_minor", "dv_profile", "dv_level",
		"dv_rpu_present", "dv_el_present", "dv_bl_present", "dv_bl_compat_id", "hdr10plus",
	},
		`ALTER TABLE emby_media_streams
	ADD COLUMN IF NOT EXISTS codec_tag text,
	ADD COLUMN IF NOT EXISTS color_primaries text,
	ADD COLUMN IF NOT EXISTS color_space text,
	ADD COLUMN IF NOT EXISTS color_transfer text,
	ADD COLUMN IF NOT EXISTS dv_version_major integer,
	ADD COLUMN IF NOT EXISTS dv_version_minor integer,
	ADD COLUMN IF NOT EXISTS dv_profile integer,
	ADD COLUMN IF NOT EXISTS dv_level integer,
	ADD COLUMN IF NOT EXISTS dv_rpu_present integer,
	ADD COLUMN IF NOT EXISTS dv_el_present integer,
	ADD COLUMN IF NOT EXISTS dv_bl_present integer,
	ADD COLUMN IF NOT EXISTS dv_bl_compat_id integer,
	ADD COLUMN IF NOT EXISTS hdr10plus boolean`)
	return err
}

// ensureBrowseProjectionTables 幂等建浏览投影四张表＋补种算法版
// 本键（2026-12-09 列表投影 PR-1，影子投影只写不对读）。
// 与 ensureCalendarPremiereIndex / ensureAnnouncedColumn 同口径：
// 失败只记日志不挡启动。存档见 deploy/migrations/
// 20261209_browse_projection.sql，两处须同步。
func (s *Server) ensureBrowseProjectionTables(ctx context.Context) error {
	if err := browseproj.EnsureTables(ctx, s.pool); err != nil {
		return err
	}
	return browseproj.EnsureAlgoVersion(ctx, s.pool)
}

// hUserEmbyCalendar 对齐 GET /api/user/emby/calendar。
// 分组口径（2026-12-09 日历数据落地 W4）：按 premiere_date
// （播出/上映日期）分组，旧 date_added（入库日）口径下线——
// 入库日已被 Go 迁移批量导入污染（单集 99.5% 落在 2026-11），
// 不是真实上新节奏。premiere_date 为空的行不进日历（回填完成
// 前日历会偏空，这是回填进度的天然仪表盘）。其余口径不变：
// 默认当月、跨度上限 93 天、每天详情至多 24 条、types 计数、
// is_hidden/deleted_at/图书馆 scope/身份门；时区换算不变
// （请求日按 Asia/Shanghai 自然日转 UTC，分组 premiere_date + 8h）。
func (s *Server) hUserEmbyCalendar(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	start := calendarDay(q.Get("start"))
	end := calendarDay(q.Get("end"))
	if start == nil && end == nil {
		f, l := calendarMonthBounds()
		start, end = &f, &l
	} else if start == nil {
		start = end
	} else if end == nil {
		end = start
	}
	if end.Before(*start) {
		end = start
	}
	if int(end.Sub(*start).Hours()/24) >= 93 {
		e := start.AddDate(0, 0, 92)
		end = &e
	}
	endExclusive := end.AddDate(0, 0, 1)
	startUTC := start.Add(-8 * time.Hour)
	endExclusiveUTC := endExclusive.Add(-8 * time.Hour)

	var types []string
	for _, t := range strings.Split(q.Get("item_type"), ",") {
		if calendarItemTypes[strings.TrimSpace(t)] {
			types = append(types, t)
		}
	}
	if len(types) == 0 {
		types = []string{"movie", "series", "episode"}
	}
	typeSet := map[string]bool{}
	for _, t := range types {
		typeSet[t] = true
	}

	allowed := s.libraryScopeIDs(ctx, user)
	libraryID, libraryMissing, err := s.resolveCalendarLibrary(ctx, q.Get("library_id"))
	if err != nil {
		s.log.Error("calendar library resolve failed", "error", err)
		writeInternalError(w, "calendar_library_resolve_failed")
		return
	}
	type calRow struct {
		id           int64
		premiereDate *time.Time
		itemType     string
		libraryID    *int64
	}
	var calRows []calRow
	if !libraryMissing {
		scopeSQL, scopeArgs := scopeCondSQL(allowed, "MI", 3)
		sql := `SELECT MI.id, MI.premiere_date, MI.item_type, MI.library_id
			FROM emby_items MI
			WHERE MI.is_hidden = false
			  AND MI.premiere_date >= $1 AND MI.premiere_date < $2
			  AND MI.deleted_at IS NULL`
		if libraryID != 0 {
			sql += fmt.Sprintf(" AND MI.library_id = $%d", 3+len(scopeArgs))
		}
		if identityPhase2On() {
			sql += " AND " + identityClauseSQL("MI")
		}
		sql += scopeSQL + ` ORDER BY MI.premiere_date DESC, MI.id DESC`
		args := []any{startUTC, endExclusiveUTC}
		args = append(args, scopeArgs...)
		if libraryID != 0 {
			args = append(args, libraryID)
		}
		rows, err := s.pool.Query(ctx, sql, args...)
		if err != nil {
			s.log.Error("calendar query failed", "error", err)
			writeInternalError(w, "calendar_query_failed")
			return
		}
		for rows.Next() {
			var cr calRow
			var itemType *string
			if err := rows.Scan(&cr.id, &cr.premiereDate, &itemType, &cr.libraryID); err != nil {
				rows.Close()
				s.log.Error("calendar scan failed", "error", err)
				writeInternalError(w, "calendar_scan_failed")
				return
			}
			cr.itemType = strPtrVal(itemType)
			calRows = append(calRows, cr)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.Error("calendar rows failed", "error", err)
			writeInternalError(w, "calendar_rows_failed")
			return
		}
	}
	typeCounts := map[string]int64{}
	var typeOrder []string
	for _, cr := range calRows {
		if calendarItemTypes[cr.itemType] {
			if _, ok := typeCounts[cr.itemType]; !ok {
				typeOrder = append(typeOrder, cr.itemType)
			}
			typeCounts[cr.itemType]++
		}
	}
	dayIDs := map[string][]int64{}
	dayCounts := map[string]int64{}
	totalFiltered := int64(0)
	for _, cr := range calRows {
		if !typeSet[cr.itemType] {
			continue
		}
		totalFiltered++
		day := start.Format("2006-01-02")
		if cr.premiereDate != nil {
			day = cr.premiereDate.Add(8 * time.Hour).Format("2006-01-02")
		}
		dayCounts[day]++
		if len(dayIDs[day]) < 24 {
			dayIDs[day] = append(dayIDs[day], cr.id)
		}
	}
	var wanted []int64
	for _, ids := range dayIDs {
		wanted = append(wanted, ids...)
	}
	byID := map[int64]*mlItem{}
	if len(wanted) > 0 {
		items, err := s.mlItemsByIDs(ctx, wanted, true)
		if err != nil {
			s.log.Error("calendar items failed", "error", err)
			writeInternalError(w, "calendar_items_failed")
			return
		}
		byID = items
	}
	dc := s.newMlDtoCtx(ctx, user.ID, true)
	pageItems := make([]*mlItem, 0, len(byID))
	for _, it := range byID {
		pageItems = append(pageItems, it)
	}
	if err := dc.prefetch(pageItems); err != nil {
		s.log.Error("calendar prefetch failed", "error", err)
		writeInternalError(w, "calendar_prefetch_failed")
		return
	}
	libNames := map[int64]*string{}
	{
		rows, err := s.pool.Query(ctx, `SELECT id, name FROM emby_libraries`)
		if err != nil {
			s.log.Error("calendar libraries failed", "error", err)
			writeInternalError(w, "calendar_libraries_failed")
			return
		}
		for rows.Next() {
			var id int64
			var name *string
			if err := rows.Scan(&id, &name); err != nil {
				rows.Close()
				s.log.Error("calendar libraries scan failed", "error", err)
				writeInternalError(w, "calendar_libraries_scan_failed")
				return
			}
			libNames[id] = name
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.log.Error("calendar libraries rows failed", "error", err)
			writeInternalError(w, "calendar_libraries_rows_failed")
			return
		}
	}
	days := []any{}
	dayKeys := make([]string, 0, len(dayIDs))
	for day := range dayIDs {
		dayKeys = append(dayKeys, day)
	}
	sort.Strings(dayKeys)
	for _, day := range dayKeys {
		dayObj := newPyObj()
		dayObj.Set("date", day)
		dayObj.Set("count", dayCounts[day])
		dayItems := []any{}
		for _, id := range dayIDs[day] {
			it := byID[id]
			if it == nil {
				continue
			}
			dto := dc.itemDTO(it)
			var libName any
			if it.LibraryID != nil {
				if n, ok := libNames[*it.LibraryID]; ok {
					libName = n
				}
			}
			dto.Set("LibraryName", libName)
			dayItems = append(dayItems, dto)
		}
		dayObj.Set("items", dayItems)
		days = append(days, dayObj)
	}
	out := newPyObj()
	out.Set("start", start.Format("2006-01-02"))
	out.Set("end", end.Format("2006-01-02"))
	out.Set("total", totalFiltered)
	out.Set("days", days)
	typesObj := newPyObj()
	for _, t := range typeOrder {
		typesObj.Set(t, typeCounts[t])
	}
	out.Set("types", typesObj)
	writeJSON(w, http.StatusOK, out)
}
