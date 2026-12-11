// census_misc.go 是全量路由对账普查（2026-12-03）补迁的散组：
// 平台 API Key 管理（api/admin_apikey.py + api/api_key.py，5 条）、
// 媒体版本合并（api/admin.py versions 段，4 条）与五条散路由
// （home/summary、announcements、probe-4k/result、tg-bot/status、
// play-start-stats）。行为逐条对齐 Python 现行版。
//
// 差异注记（不可观察级）：admin_apikey 的 Python 端点是「主写
// commit → 审计 → 再 commit」的多次提交口径，Go 侧合并为单事务
// （审计失败时 Python 会留下无审计的主写行，Go 不会；除故障注入
// 外不可观察）。
package biz

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/clockutil"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/mergeversions"
)

// ---------- 共享小件（census_* 文件共用） ----------

// kvPair 是 NewPyObj 的键值对（PyObj 本身只有 Set/Get，这里补一个
// 字面量构造器供 census 文件批量拼响应）。
type kvPair struct {
	k string
	v any
}

// KV 构造一个键值对。
func KV(k string, v any) kvPair { return kvPair{k: k, v: v} }

// NewPyObj 按给定键值对顺序构造 PyObj。
func NewPyObj(pairs ...kvPair) *PyObj {
	o := newPyObj()
	for _, p := range pairs {
		o.Set(p.k, p.v)
	}
	return o
}

// presentSet 返回 PyObj 已设置的键集合（对齐 pydantic
// model_fields_set 的「出现过」语义）。
func presentSet(o *PyObj) map[string]bool {
	out := map[string]bool{}
	if o == nil {
		return out
	}
	for _, k := range o.Keys {
		out[k] = true
	}
	return out
}

// ---------- A4 平台 API Key（admin_apikey.py + api_key.py） ----------

// apiKeyPepper 对齐 api_key._key_pepper：env API_KEY_PEPPER 非空
// 用之，否则 HMAC-SHA256(SECRET_KEY, "aetrix-api-key")；
// SECRET_KEY 为空时 pepper 为 ""。
func (s *Server) apiKeyPepper() string {
	if p := os.Getenv("API_KEY_PEPPER"); p != "" {
		return p
	}
	secret := s.secretTrimmed()
	if secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("aetrix-api-key"))
	return hex.EncodeToString(mac.Sum(nil))
}

// apiKeyHash 对齐 _hash_key：SHA256(plaintext + pepper) hex。
func (s *Server) apiKeyHash(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext + s.apiKeyPepper()))
	return hex.EncodeToString(sum[:])
}

// apiKeyAllowedScopes 对齐 allowed_scopes：env API_KEY_SCOPES
// 逗号分隔（strip/小写/去空），缺省 read/write/admin；顺序即层级。
func apiKeyAllowedScopes() []string {
	raw := strings.TrimSpace(os.Getenv("API_KEY_SCOPES"))
	if raw == "" {
		return []string{"read", "write", "admin"}
	}
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{"read", "write", "admin"}
	}
	return out
}

// apiKeyMaxExpireDays 对齐 max_expire_days：env
// API_KEY_MAX_EXPIRE_DAYS，默认 3650、下限 1。
func apiKeyMaxExpireDays() int64 {
	v := envx.Int64FloatFallback(os.Getenv("API_KEY_MAX_EXPIRE_DAYS"), 3650)
	if v < 1 {
		v = 1
	}
	return v
}

// checkScopesBiz 对齐 _check_scopes：返回错误文案（"" 表示通过）。
func checkScopesBiz(scopes []string) string {
	allowed := apiKeyAllowedScopes()
	allowedSet := map[string]bool{}
	for _, a := range allowed {
		allowedSet[a] = true
	}
	bad := []string{}
	for _, sc := range scopes {
		if !allowedSet[sc] {
			bad = append(bad, sc)
		}
	}
	if len(bad) > 0 {
		return "未知 scope: " + strings.Join(bad, ", ") +
			"（允许: " + strings.Join(allowed, ", ") + "）"
	}
	return ""
}

// checkExpiresDaysBiz 对齐 _check_expires_days。
func checkExpiresDaysBiz(days *int64) string {
	if days == nil {
		return ""
	}
	if limit := apiKeyMaxExpireDays(); *days > limit {
		return "有效期不能超过 " + itoa64(limit) + " 天（API_KEY_MAX_EXPIRE_DAYS）"
	}
	return ""
}

type apiKeyRow struct {
	ID         int64
	KeyID      string
	KeyHash    string
	Name       string
	Scopes     []string
	ExpiresAt  *time.Time
	IsActive   bool
	LastUsedAt *time.Time
	CreatedBy  *int64
	CreatedAt  *time.Time
}

const apiKeyCols = `id, key_id, key_hash, name, scopes, expires_at,
	is_active, last_used_at, created_by, created_at`

func scanAPIKeyRow(row interface{ Scan(...any) error }) (*apiKeyRow, error) {
	rec := &apiKeyRow{}
	var scopesRaw []byte
	err := row.Scan(&rec.ID, &rec.KeyID, &rec.KeyHash, &rec.Name, &scopesRaw,
		&rec.ExpiresAt, &rec.IsActive, &rec.LastUsedAt, &rec.CreatedBy,
		&rec.CreatedAt)
	if err != nil {
		return nil, err
	}
	rec.Scopes = []string{}
	if len(scopesRaw) > 0 {
		if v, perr := ParsePyJSON(scopesRaw); perr == nil {
			if arr, ok := v.([]any); ok {
				for _, el := range arr {
					if str, ok := el.(string); ok {
						rec.Scopes = append(rec.Scopes, str)
					}
				}
			}
		}
	}
	return rec, nil
}

// apiKeyToDict 对齐 _key_to_dict（无 created_by）。
func apiKeyToDict(rec *apiKeyRow) *PyObj {
	masked := ""
	if rec.KeyID != "" {
		if len(rec.KeyID) > 8 {
			masked = rec.KeyID[:8] + "••••"
		} else {
			masked = rec.KeyID
		}
	}
	scopes := []any{}
	for _, sc := range rec.Scopes {
		scopes = append(scopes, sc)
	}
	return NewPyObj(
		KV("id", rec.ID),
		KV("key_id", rec.KeyID),
		KV("key_id_masked", masked),
		KV("name", rec.Name),
		KV("scopes", scopes),
		KV("expires_at", isoFullOrNil(rec.ExpiresAt)),
		KV("is_active", rec.IsActive),
		KV("last_used_at", isoFullOrNil(rec.LastUsedAt)),
		KV("created_at", isoFullOrNil(rec.CreatedAt)),
	)
}

// generateAPIKeyPlaintext 对齐 generate_api_key 的随机部分：
// "ak_" + secrets.token_urlsafe(36)。
func generateAPIKeyPlaintext() (string, error) {
	buf := make([]byte, 36)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "ak_" + base64.RawURLEncoding.EncodeToString(buf), nil
}

// hListAPIKeys 对齐 list_api_keys（GET /api/admin/api-keys）。
func (s *Server) hListAPIKeys(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 200, 1, 500)
	if !ok {
		return
	}
	offset, ok := queryIntBounded(w, r, "offset", 0, 0, -1)
	if !ok {
		return
	}
	ctx := r.Context()
	var total int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM api_keys`).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+apiKeyCols+` FROM api_keys ORDER BY id DESC LIMIT $1 OFFSET $2`,
		limit, offset)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		rec, err := scanAPIKeyRow(rows)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		items = append(items, apiKeyToDict(rec))
	}
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(KV("items", items), KV("total", total)))
}

// apiKeyScopesField 读 scopes 字段（list[str]）：非字符串元素回
// pydantic 风格 422。返回 (scopes, present, ok)。
func apiKeyScopesField(w http.ResponseWriter, obj *PyObj) ([]string, bool, bool) {
	v, present := objGet(obj, "scopes")
	if !present {
		return nil, false, true
	}
	if v == nil {
		// pydantic list[str] 不接受 None → 422。
		validationError(w, "list_type", []any{"body", "scopes"},
			"Input should be a valid list", nil, "")
		return nil, true, false
	}
	arr, isArr := v.([]any)
	if !isArr {
		validationError(w, "list_type", []any{"body", "scopes"},
			"Input should be a valid list", v, "")
		return nil, true, false
	}
	out := []string{}
	for i, el := range arr {
		str, isStr := el.(string)
		if !isStr {
			validationError(w, "string_type", []any{"body", "scopes", i},
				"Input should be a valid string", el, "")
			return nil, true, false
		}
		out = append(out, str)
	}
	return out, true, true
}

func objGet(o *PyObj, key string) (any, bool) {
	if o == nil {
		return nil, false
	}
	return o.Get(key)
}

// hCreateAPIKey 对齐 create_api_key_endpoint（POST /api/admin/api-keys）。
func (s *Server) hCreateAPIKey(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		optStrField("name", 100),
		optIntSpec("expires_days"),
	})
	if !ok {
		return
	}
	scopesRaw, scopesPresent, ok := apiKeyScopesField(w, body)
	if !ok {
		return
	}
	name := ""
	if v, has := vals["name"]; has {
		if str, isStr := v.(string); isStr {
			name = str
		}
	}
	var expiresDays *int64
	if v, has := vals["expires_days"]; has {
		if n, isNum := v.(int64); isNum {
			nn := n
			expiresDays = &nn
		}
	}
	if expiresDays != nil && *expiresDays < 1 {
		validationError(w, "greater_than_equal", []any{"body", "expires_days"},
			"Input should be greater than or equal to 1", *expiresDays, "")
		return
	}
	scopes := []string{"read"}
	if scopesPresent {
		scopes = scopesRaw
	}
	name = strings.TrimSpace(name)
	if name == "" {
		writeDetail(w, http.StatusBadRequest, "名称不能为空")
		return
	}
	if msg := checkScopesBiz(scopes); msg != "" {
		writeDetail(w, http.StatusBadRequest, msg)
		return
	}
	if msg := checkExpiresDaysBiz(expiresDays); msg != "" {
		writeDetail(w, http.StatusBadRequest, msg)
		return
	}
	// create_api_key：scopes 先过滤到允许名单，空 → ValueError 400。
	allowedSet := map[string]bool{}
	for _, a := range apiKeyAllowedScopes() {
		allowedSet[a] = true
	}
	filtered := []string{}
	for _, sc := range scopes {
		if allowedSet[sc] {
			filtered = append(filtered, sc)
		}
	}
	if len(filtered) == 0 {
		writeDetail(w, http.StatusBadRequest,
			"scopes 不能为空，且必须在允许名单内："+
				strings.Join(apiKeyAllowedScopes(), ", "))
		return
	}
	ctx := r.Context()
	now := webauth.NowWall()
	var expiresAt *time.Time
	if expiresDays != nil && *expiresDays > 0 {
		t := now.Add(time.Duration(*expiresDays) * 24 * time.Hour)
		expiresAt = &t
	}
	scopesArr := []any{}
	for _, sc := range filtered {
		scopesArr = append(scopesArr, sc)
	}
	scopesJSON := dumpPyJSON(scopesArr)
	var rec *apiKeyRow
	var plaintext string
	for attempt := 0; attempt < 5; attempt++ {
		cand, err := generateAPIKeyPlaintext()
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		keyID := cand[:12]
		var exists bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM api_keys WHERE key_id = $1)`,
			keyID).Scan(&exists); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if exists {
			continue
		}
		row := s.pool.QueryRow(ctx, `
			INSERT INTO api_keys
			 (key_id, key_hash, name, scopes, expires_at, is_active,
			  last_used_at, created_by, created_at)
			VALUES ($1, $2, $3, $4::jsonb, $5, true, NULL, $6, $7)
			RETURNING `+apiKeyCols,
			keyID, s.apiKeyHash(cand), truncateRunes(name, 100), scopesJSON,
			expiresAt, admin.ID, now)
		got, err := scanAPIKeyRow(row)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		rec = got
		plaintext = cand
		break
	}
	if rec == nil {
		s.acctSecDetail(w, errAPIKeyGenCollision)
		return
	}
	details := NewPyObj(
		KV("key_id", rec.KeyID),
		KV("name", rec.Name),
		KV("scopes", func() []any {
			out := []any{}
			for _, sc := range rec.Scopes {
				out = append(out, sc)
			}
			return out
		}()),
	)
	if err := s.core.Audit.Write(ctx, s.pool, &admin.ID, "create_api_key",
		strPtr("api_key"), &rec.ID, details, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := apiKeyToDict(rec)
	out.Set("key", plaintext)
	writeJSON(w, http.StatusOK, out)
}

var errAPIKeyGenCollision = &pyValueError{msg: "API Key 生成碰撞，请重试"}

// hUpdateAPIKey 对齐 update_api_key_endpoint（PUT /api/admin/api-keys/{key_id}）。
func (s *Server) hUpdateAPIKey(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	keyID := params["key_id"]
	row := s.pool.QueryRow(ctx,
		`SELECT `+apiKeyCols+` FROM api_keys WHERE key_id = $1`, keyID)
	rec, err := scanAPIKeyRow(row)
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "API Key 不存在")
		return
	}
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	present := presentSet(body)
	vals, ok := validateFields(w, body, []fieldSpec{
		optStrField("name", 100),
		optIntSpec("expires_days"),
		optBoolField("is_active"),
	})
	if !ok {
		return
	}
	scopesRaw, scopesPresent, ok := apiKeyScopesField(w, body)
	if !ok {
		return
	}
	changed := newPyObj()
	if present["name"] {
		rawName, _ := vals["name"].(string)
		trimmed := strings.TrimSpace(rawName)
		if trimmed == "" {
			writeDetail(w, http.StatusBadRequest, "名称不能为空")
			return
		}
		rec.Name = truncateRunes(trimmed, 100)
		changed.Set("name", rec.Name)
	}
	if scopesPresent {
		if msg := checkScopesBiz(scopesRaw); msg != "" {
			writeDetail(w, http.StatusBadRequest, msg)
			return
		}
		if len(scopesRaw) == 0 {
			writeDetail(w, http.StatusBadRequest, "scopes 不能为空")
			return
		}
		rec.Scopes = scopesRaw
		arr := []any{}
		for _, sc := range scopesRaw {
			arr = append(arr, sc)
		}
		changed.Set("scopes", arr)
	}
	var expiresDays *int64
	if present["expires_days"] {
		if n, isNum := vals["expires_days"].(int64); isNum {
			nn := n
			expiresDays = &nn
		}
		if expiresDays != nil && *expiresDays < 1 {
			validationError(w, "greater_than_equal", []any{"body", "expires_days"},
				"Input should be greater than or equal to 1", *expiresDays, "")
			return
		}
		if msg := checkExpiresDaysBiz(expiresDays); msg != "" {
			writeDetail(w, http.StatusBadRequest, msg)
			return
		}
		if expiresDays != nil {
			t := webauth.NowWall().Add(time.Duration(*expiresDays) * 24 * time.Hour)
			rec.ExpiresAt = &t
			changed.Set("expires_days", *expiresDays)
		}
	}
	if present["is_active"] {
		if b, isBool := vals["is_active"].(bool); isBool {
			rec.IsActive = b
			changed.Set("is_active", b)
		}
	}
	scopesArr := []any{}
	for _, sc := range rec.Scopes {
		scopesArr = append(scopesArr, sc)
	}
	scopesJSON := dumpPyJSON(scopesArr)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		UPDATE api_keys SET name = $2, scopes = $3::jsonb, expires_at = $4,
			is_active = $5 WHERE id = $1`,
		rec.ID, rec.Name, scopesJSON, rec.ExpiresAt, rec.IsActive); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	details := NewPyObj(KV("key_id", rec.KeyID))
	for _, k := range changed.Keys {
		details.Set(k, changed.Vals[k])
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "update_api_key",
		strPtr("api_key"), &rec.ID, details, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, apiKeyToDict(rec))
}

// hDeleteAPIKey 对齐 revoke_api_key_endpoint（DELETE /api/admin/api-keys/{key_id}）。
func (s *Server) hDeleteAPIKey(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	keyID := params["key_id"]
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx,
		`UPDATE api_keys SET is_active = false WHERE key_id = $1`, keyID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		writeDetail(w, http.StatusNotFound, "API Key 不存在")
		return
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "revoke_api_key",
		strPtr("api_key"), nil, NewPyObj(KV("key_id", keyID)), nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(KV("ok", true), KV("key_id", keyID)))
}

// verifyAPIKey 对齐 verify_api_key + touch_last_used：命中回记录。
func (s *Server) verifyAPIKey(ctx context.Context, plaintext string) *apiKeyRow {
	if !strings.HasPrefix(plaintext, "ak_") || len(plaintext) < 12 {
		return nil
	}
	keyID := plaintext[:12]
	rows, err := s.pool.Query(ctx,
		`SELECT `+apiKeyCols+` FROM api_keys WHERE key_id = $1 AND is_active = true`,
		keyID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	want := s.apiKeyHash(plaintext)
	now := webauth.NowWall()
	for rows.Next() {
		rec, err := scanAPIKeyRow(rows)
		if err != nil {
			continue
		}
		if !hmac.Equal([]byte(rec.KeyHash), []byte(want)) {
			continue
		}
		if rec.ExpiresAt != nil && rec.ExpiresAt.Before(now) {
			continue
		}
		// touch_last_used：独立更新，失败吞掉。
		_, _ = s.pool.Exec(ctx,
			`UPDATE api_keys SET last_used_at = $2 WHERE id = $1`,
			rec.ID, now)
		return rec
	}
	return nil
}

// hVerifyAPIKey 对齐 GET /api/admin/api-keys/verify
// （dependencies=[Depends(require_api_key("read"))]，无管理员 JWT）。
func (s *Server) hVerifyAPIKey(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	plaintext := strings.TrimSpace(r.Header.Get("X-API-Key"))
	rec := s.verifyAPIKey(r.Context(), plaintext)
	if rec == nil {
		writeDetail(w, http.StatusUnauthorized, "API Key 无效、已过期或已吊销")
		return
	}
	allowed := apiKeyAllowedScopes()
	rank := map[string]int{}
	for i, sc := range allowed {
		rank[sc] = i + 1
	}
	need, needOK := rank["read"]
	have := 0
	for _, sc := range rec.Scopes {
		if rk, ok := rank[sc]; ok && rk > have {
			have = rk
		}
	}
	if !needOK || have < need {
		writeDetail(w, http.StatusForbidden, "API Key 缺少 scope: read")
		return
	}
	scopes := []any{}
	for _, sc := range rec.Scopes {
		scopes = append(scopes, sc)
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("ok", true),
		KV("key_id", rec.KeyID),
		KV("name", rec.Name),
		KV("scopes", scopes),
	))
}

// ---------- A5 媒体版本（api/admin.py versions 段） ----------

type versionItemRow struct {
	ID         int64
	MergedInto *int64
	LibraryID  int64
	Name       string
}

func (s *Server) loadVersionItem(ctx context.Context, guid string) (*versionItemRow, error) {
	row := &versionItemRow{}
	var name *string
	err := s.pool.QueryRow(ctx, `
		SELECT id, merged_into_id, library_id, name FROM emby_items
		 WHERE guid = $1 AND deleted_at IS NULL`, guid).
		Scan(&row.ID, &row.MergedInto, &row.LibraryID, &name)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if name != nil {
		row.Name = *name
	}
	return row, nil
}

// hAdminGetVersions 对齐 admin_get_versions。
func (s *Server) hAdminGetVersions(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	item, err := s.loadVersionItem(ctx, params["item_id"])
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if item == nil {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return
	}
	primaryID := item.ID
	if item.MergedInto != nil {
		primaryID = *item.MergedInto
	}
	rows, err := mergeversions.AlternateVersions(ctx, s.pool, primaryID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	versions := []any{}
	for _, v := range rows {
		versions = append(versions, NewPyObj(
			KV("id", v.ID),
			KV("guid", v.GUID),
			KV("name", v.Name),
			KV("file_path", strPtrOrNil(v.FilePath)),
			KV("height", int64(v.Height)),
			KV("size", v.Size),
			KV("is_primary", v.ID == primaryID),
			KV("is_merged", v.MergedIntoID != nil),
		))
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("primary_id", primaryID),
		KV("versions", versions),
	))
}

// hAdminUnmergeVersion 对齐 admin_unmerge_version。
func (s *Server) hAdminUnmergeVersion(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	item, err := s.loadVersionItem(ctx, params["item_id"])
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if item == nil {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return
	}
	done, err := mergeversions.UnmergeVersion(ctx, s.pool, item.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !done {
		writeDetail(w, http.StatusBadRequest, "该条目未被合并")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "unmerge_version",
		strPtr("media_item"), &item.ID, NewPyObj(KV("name", item.Name)), nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := s.bumpLibVersionTx(ctx, tx, item.LibraryID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("message", "已解除合并："+item.Name),
	))
}

// hAdminUnmergeAll 对齐 admin_unmerge_all。
func (s *Server) hAdminUnmergeAll(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	item, err := s.loadVersionItem(ctx, params["item_id"])
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if item == nil {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return
	}
	primaryID := item.ID
	if item.MergedInto != nil {
		primaryID = *item.MergedInto
	}
	count, err := mergeversions.UnmergeAll(ctx, s.pool, primaryID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "unmerge_all_versions",
		strPtr("media_item"), &primaryID, NewPyObj(KV("count", int64(count))), nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := s.bumpLibVersionTx(ctx, tx, item.LibraryID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("message", "已解除 "+strconv.Itoa(count)+" 个版本的合并"),
	))
}

// hAdminMergeEpisodeVersions 对齐 admin_merge_episode_versions。
func (s *Server) hAdminMergeEpisodeVersions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var libraryID *int64
	if raw := r.URL.Query().Get("library_id"); raw != "" {
		v, ok := parseIntParam(w, raw, []any{"query", "library_id"})
		if !ok {
			return
		}
		libraryID = &v
	}
	if !mergeversions.EpisodeVersionsEnabled(os.Getenv) {
		writeDetail(w, http.StatusBadRequest,
			"单集多版本功能已关闭（EPISODE_VERSIONS_ENABLED=0）")
		return
	}
	stats, err := mergeversions.MergeEpisodeVersionsOnce(ctx, s.pool, os.Getenv, libraryID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	statsObj := NewPyObj(
		KV("groups", int64(stats.Groups)),
		KV("merged", int64(stats.Merged)),
		KV("promoted", int64(stats.Promoted)),
		KV("unmerged_orphans", int64(stats.UnmergedOrphans)),
		KV("repointed_orphans", int64(stats.RepointedOrphans)),
		KV("skipped_no_tmdb", int64(stats.SkippedNoTMDB)),
	)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	targetID := int64(0)
	if libraryID != nil {
		targetID = *libraryID
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "merge_episode_versions",
		strPtr("library"), &targetID, statsObj, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if stats.Groups != 0 || stats.Merged != 0 || stats.Promoted != 0 ||
		stats.UnmergedOrphans != 0 || stats.RepointedOrphans != 0 {
		libs := []int64{}
		if libraryID != nil {
			libs = append(libs, *libraryID)
		} else {
			rows, err := tx.Query(ctx,
				`SELECT id FROM emby_libraries WHERE is_enabled = true ORDER BY id`)
			if err != nil {
				s.acctSecDetail(w, err)
				return
			}
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err == nil {
					libs = append(libs, id)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				s.acctSecDetail(w, err)
				return
			}
		}
		for _, libID := range libs {
			if err := s.bumpLibVersionTx(ctx, tx, libID); err != nil {
				s.acctSecDetail(w, err)
				return
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := NewPyObj(KV("success", true))
	for _, k := range statsObj.Keys {
		out.Set(k, statsObj.Vals[k])
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- A6 散条 ----------

// announcementsList 对齐 user.py / home_summary 的公告查询：
// is_active、置顶优先＋created_at 倒序、limit 20。
func (s *Server) announcementsList(ctx context.Context) ([]any, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, title, content, type, is_pinned, created_at
		  FROM announcements
		 WHERE is_active = true
		 ORDER BY is_pinned DESC, created_at DESC
		 LIMIT 20`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		var id int64
		var title, content, typ *string
		var pinned *bool
		var createdAt *time.Time
		if err := rows.Scan(&id, &title, &content, &typ, &pinned, &createdAt); err != nil {
			return nil, err
		}
		out = append(out, NewPyObj(
			KV("id", id),
			KV("title", strOrNil(title)),
			KV("content", strOrNil(content)),
			KV("type", strOrNil(typ)),
			KV("is_pinned", pinned != nil && *pinned),
			KV("created_at", isoFullOrNil(createdAt)),
		))
	}
	return out, rows.Err()
}

// hUserAnnouncements 对齐 GET /api/user/announcements（公开无鉴权，
// 响应是裸数组）。
func (s *Server) hUserAnnouncements(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	items, err := s.announcementsList(r.Context())
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

// homeSafe 对齐 home_summary._safe：子项失败回 None。
func (s *Server) homeSafe(name string, fn func() (any, error)) any {
	v, err := fn()
	if err != nil {
		s.log.Warn("home summary section failed", "section", name, "err", err)
		return nil
	}
	return v
}

// hHomeSummary 对齐 GET /api/user/home/summary：顶层只有 7 个键，
// 每子项独立 _safe 包裹。
func (s *Server) hHomeSummary(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	out := NewPyObj(
		KV("invite", s.homeSafe("invite", func() (any, error) {
			return s.homeInvite(ctx, u.ID)
		})),
		KV("subscriptions", s.homeSafe("subscriptions", func() (any, error) {
			return s.homeSubscriptions(ctx, u.ID)
		})),
		KV("announcements", s.homeSafe("announcements", func() (any, error) {
			return s.announcementsList(ctx)
		})),
		KV("stats", s.homeSafe("stats", func() (any, error) {
			return s.homeStats(ctx, u.ID)
		})),
		KV("media_seek", s.homeSafe("media_seek", func() (any, error) {
			return s.homeMediaSeek(ctx, u.ID)
		})),
		KV("tickets", s.homeSafe("tickets", func() (any, error) {
			return s.homeTickets(ctx, u.ID)
		})),
		KV("sessions", s.homeSafe("sessions", func() (any, error) {
			return s.homeSessions(ctx, u.ID)
		})),
	)
	writeJSON(w, http.StatusOK, out)
}

// homeInvite 对齐 _invite：无自有码时自动生成。
func (s *Server) homeInvite(ctx context.Context, userID int64) (any, error) {
	var code string
	var useCount, maxUses *int64
	err := s.pool.QueryRow(ctx, `
		SELECT code, use_count, max_uses FROM invitation_codes
		 WHERE user_id = $1 AND is_active = true LIMIT 1`, userID).
		Scan(&code, &useCount, &maxUses)
	if err == pgx.ErrNoRows {
		created := false
		for attempt := 0; attempt < 2 && !created; attempt++ {
			candidate := genInviteCode()
			_, ierr := s.pool.Exec(ctx, `
				INSERT INTO invitation_codes
				 (code, user_id, reward_points, use_count, max_uses, is_active, created_at)
				VALUES ($1, $2, 0, 0, 100, true, $3)`,
				candidate, userID, webauth.NowWall())
			if ierr == nil {
				code = candidate
				zero := int64(0)
				useCount = &zero
				hundred := int64(100)
				maxUses = &hundred
				created = true
			}
		}
		if !created {
			return nil, errInviteGen
		}
	} else if err != nil {
		return nil, err
	}
	var invited int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM invitation_records WHERE inviter_id = $1`,
		userID).Scan(&invited); err != nil {
		return nil, err
	}
	return NewPyObj(
		KV("code", code),
		KV("use_count", int64PtrVal(useCount)),
		KV("max_uses", intPtrOrNil(maxUses)),
		KV("invited_count", invited),
		KV("config", s.inviteConfig(ctx)),
	), nil
}

var errInviteGen = &pyValueError{msg: "邀请码生成失败"}

// homeSubscriptions 对齐 _subscriptions。
func (s *Server) homeSubscriptions(ctx context.Context, userID int64) (any, error) {
	full := s.fullUserByIDOpt(ctx, userID)
	if full == nil {
		return nil, errInviteGen
	}
	isSub := isSubAccount(full)
	ownerID := s.effectiveUserID(ctx, s.pool, full)
	rows, err := s.pool.Query(ctx,
		`SELECT `+subCols+` FROM user_subscriptions
		 WHERE user_id = $1 ORDER BY created_at DESC`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	subs := []*subRow{}
	planIDs := []int64{}
	for rows.Next() {
		sub, err := scanSub(rows)
		if err != nil {
			return nil, err
		}
		subs = append(subs, sub)
		planIDs = append(planIDs, int64PtrVal(sub.PlanID))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	planNames := map[int64]string{}
	if len(planIDs) > 0 {
		prows, err := s.pool.Query(ctx,
			`SELECT id, name FROM subscription_plans WHERE id = ANY($1)`, planIDs)
		if err != nil {
			return nil, err
		}
		defer prows.Close()
		for prows.Next() {
			var id int64
			var name string
			if err := prows.Scan(&id, &name); err == nil {
				planNames[id] = name
			}
		}
		if err := prows.Err(); err != nil {
			return nil, err
		}
	}
	realmNames := s.realmNamesAll(ctx)
	now := webauth.NowWall()
	out := []any{}
	for _, sub := range subs {
		active := sub.Status == "active" && sub.EndDate != nil &&
			sub.EndDate.After(now)
		status := "expired"
		if active {
			status = "active"
		}
		var daysLeft int64
		if sub.EndDate != nil && sub.EndDate.After(now) {
			daysLeft = int64(sub.EndDate.Sub(now) / (24 * time.Hour))
		}
		planName := "未知套餐"
		if sub.PlanID != nil {
			if n, ok := planNames[*sub.PlanID]; ok {
				planName = n
			}
		}
		realmName := ""
		if sub.RealmID != nil {
			realmName = realmNames[*sub.RealmID]
		}
		out = append(out, NewPyObj(
			KV("id", sub.ID),
			KV("plan_name", planName),
			KV("realm_id", intPtrOrNil(sub.RealmID)),
			KV("realm_name", realmName),
			KV("start_date", isoFullOrNil(sub.StartDate)),
			KV("end_date", isoFullOrNil(sub.EndDate)),
			KV("status", status),
			KV("is_current", active),
			KV("auto_renew", sub.AutoRenew),
			KV("days_left", daysLeft),
			KV("shared_from_family", isSub),
		))
	}
	return out, nil
}

// homeStats 对齐 _stats。
func (s *Server) homeStats(ctx context.Context, userID int64) (any, error) {
	var watched, totalPlays int64
	if err := s.pool.QueryRow(ctx, `
		SELECT count(id), coalesce(sum(play_count), 0)
		  FROM emby_user_media_data WHERE user_id = $1`, userID).
		Scan(&watched, &totalPlays); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT i.name, i.item_type, s.device_name, s.client_name,
		       s.position_ticks, i.duration_ticks, s.last_update_at
		  FROM emby_playback_sessions s
		  JOIN emby_items i ON i.id = s.item_id
		 WHERE s.user_id = $1 AND i.deleted_at IS NULL
		 ORDER BY s.last_update_at DESC
		 LIMIT 20`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	const ticksPerSecond = int64(10_000_000)
	var totalSeconds int64
	recent := []any{}
	seen := 0
	for rows.Next() {
		var itemName, itemType, device, client *string
		var position, duration *int64
		var lastUpdate *time.Time
		if err := rows.Scan(&itemName, &itemType, &device, &client,
			&position, &duration, &lastUpdate); err != nil {
			return nil, err
		}
		pos := int64PtrVal(position)
		if duration != nil && *duration != 0 {
			v := pos
			if v > *duration {
				v = *duration
			}
			totalSeconds += v / ticksPerSecond
		} else {
			totalSeconds += pos / ticksPerSecond
		}
		if seen < 10 {
			recent = append(recent, NewPyObj(
				KV("item", strOrNil(itemName)),
				KV("type", strOrNil(itemType)),
				KV("device", strOrNil(device)),
				KV("client", strOrNil(client)),
				KV("position_ticks", intPtrOrNil(position)),
				KV("duration_ticks", intPtrOrNil(duration)),
				KV("at", isoFullOrNil(lastUpdate)),
			))
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return NewPyObj(
		KV("total_plays", totalPlays),
		KV("watched_items", watched),
		KV("total_seconds", totalSeconds),
		KV("recent", recent),
	), nil
}

// homeSessions 对齐 _sessions。
func (s *Server) homeSessions(ctx context.Context, userID int64) (any, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT s.session_key, i.guid, i.name, i.item_type, s.device_name,
		       s.client_name, s.remote_addr, s.play_method, s.is_paused,
		       s.position_ticks, i.duration_ticks, s.start_time, s.last_update_at
		  FROM emby_playback_sessions s
		  JOIN emby_items i ON i.id = s.item_id
		 WHERE s.user_id = $1 AND s.ended_at IS NULL AND i.deleted_at IS NULL
		 ORDER BY s.last_update_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []any{}
	for rows.Next() {
		// session_key 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
		var sessionKeyPtr *string
		var sessionKey, guid string
		var itemName, itemType, device, client, remoteAddr, playMethod *string
		var isPaused *bool
		var position, duration *int64
		var startTime, lastUpdate *time.Time
		if err := rows.Scan(&sessionKeyPtr, &guid, &itemName, &itemType, &device,
			&client, &remoteAddr, &playMethod, &isPaused, &position, &duration,
			&startTime, &lastUpdate); err != nil {
			return nil, err
		}
		if sessionKeyPtr != nil {
			sessionKey = *sessionKeyPtr
		}
		dur := int64(1)
		if duration != nil {
			dur = *duration
		}
		if dur == 0 {
			dur = 1
		}
		progress := pyRound1(float64(int64PtrVal(position)) / float64(dur) * 100)
		list = append(list, NewPyObj(
			KV("session_key", sessionKey),
			KV("item_id", guid),
			KV("item", strOrNil(itemName)),
			KV("item_type", strOrNil(itemType)),
			KV("device", strOrNil(device)),
			KV("client", strOrNil(client)),
			KV("remote_addr", strOrNil(remoteAddr)),
			KV("play_method", strOrNil(playMethod)),
			KV("is_paused", isPaused != nil && *isPaused),
			KV("position_ticks", intPtrOrNil(position)),
			KV("duration_ticks", intPtrOrNil(duration)),
			KV("progress", pyNumOfFloat(progress)),
			KV("started_at", isoFullOrNil(startTime)),
			KV("updated_at", isoFullOrNil(lastUpdate)),
		))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return NewPyObj(KV("sessions", list)), nil
}

// homeMediaSeek 对齐 _media_seek（插件面禁用回零形）。
func (s *Server) homeMediaSeek(ctx context.Context, userID int64) (any, error) {
	if !s.registry.PluginFaceEnabled(ctx, s.pool, plugins.SeekCenterPluginID) {
		return NewPyObj(
			KV("requests", []any{}),
			KV("quota", NewPyObj(
				KV("used_today", int64(0)),
				KV("daily_limit", int64(0)),
				KV("remaining", int64(0)),
			)),
		), nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, movie_name, year, type, note, status, admin_note,
		       season, emby_item_id, realm_id, created_at
		  FROM movie_requests
		 WHERE user_id = $1 AND status <> 'withdrawn'
		 ORDER BY created_at DESC
		 LIMIT 200`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	realmNames := s.realmNamesAll(ctx)
	requests := []any{}
	for rows.Next() {
		var id int64
		var movieName, typ, note, status, adminNote, season, embyItemID *string
		var year, realmID *int64
		var createdAt *time.Time
		if err := rows.Scan(&id, &movieName, &year, &typ, &note, &status,
			&adminNote, &season, &embyItemID, &realmID, &createdAt); err != nil {
			return nil, err
		}
		realmName := ""
		if realmID != nil {
			realmName = realmNames[*realmID]
		}
		requests = append(requests, NewPyObj(
			KV("id", id),
			KV("movie_name", strOrNil(movieName)),
			KV("year", intPtrOrNil(year)),
			KV("type", strOrNil(typ)),
			KV("note", strOrNil(note)),
			KV("status", strOrNil(status)),
			KV("admin_note", strOrNil(adminNote)),
			KV("season", strOrNil(season)),
			KV("season_label", seeksvc.SeasonLabel(season)),
			KV("emby_item_id", strOrNil(embyItemID)),
			KV("realm_id", intPtrOrNil(realmID)),
			KV("realm_name", realmName),
			KV("created_at", isoFullOrNil(createdAt)),
		))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var used int64
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM movie_requests
		 WHERE user_id = $1 AND created_at >= $2`,
		userID, clockutil.TodayStartUTCNaive()).Scan(&used); err != nil {
		return nil, err
	}
	limit := s.seekHandlers().S.DailyLimit(ctx, s.pool)
	remaining := limit - used
	if remaining < 0 {
		remaining = 0
	}
	return NewPyObj(
		KV("requests", requests),
		KV("quota", NewPyObj(
			KV("used_today", used),
			KV("daily_limit", limit),
			KV("remaining", remaining),
		)),
	), nil
}

// homeTickets 对齐 _tickets（插件禁用回 []）。
func (s *Server) homeTickets(ctx context.Context, userID int64) (any, error) {
	if !s.registry.IsEnabled(ctx, s.pool, "aetrix.tickets") {
		return []any{}, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, title, category, status, priority, created_at, updated_at
		  FROM tickets
		 WHERE user_id = $1
		 ORDER BY updated_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		var id int64
		var title, category, status, priority *string
		var createdAt, updatedAt *time.Time
		if err := rows.Scan(&id, &title, &category, &status, &priority,
			&createdAt, &updatedAt); err != nil {
			return nil, err
		}
		out = append(out, NewPyObj(
			KV("id", id),
			KV("title", strOrNil(title)),
			KV("category", strOrNil(category)),
			KV("status", strOrNil(status)),
			KV("priority", strOrNil(priority)),
			KV("created_at", isoFullOrNil(createdAt)),
			KV("updated_at", isoFullOrNil(updatedAt)),
		))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// hProbe4kResult 对齐 POST /api/user/probe-4k/result（仅 staff）。
func (s *Server) hProbe4kResult(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	if !u.IsStaff {
		writeDetail(w, http.StatusForbidden, "仅管理员可用")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		optStrField("item_guid", 64),
		optStrField("attempt", 64),
		optStrField("outcome", 64),
		optStrField("payload", 20000),
	})
	if !ok {
		return
	}
	get := func(name string) string {
		if v, has := vals[name]; has {
			if str, isStr := v.(string); isStr {
				return str
			}
		}
		return ""
	}
	ua := r.UserAgent()
	if len([]rune(ua)) > 400 {
		ua = string([]rune(ua)[:400])
	}
	var id int64
	err := s.pool.QueryRow(r.Context(), `
		INSERT INTO probe_4k_results
		 (user_id, item_guid, attempt, outcome, payload, user_agent, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id`,
		u.ID, strings.TrimSpace(get("item_guid")),
		strings.TrimSpace(get("attempt")), strings.TrimSpace(get("outcome")),
		get("payload"), ua, webauth.NowWall()).Scan(&id)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(KV("ok", true), KV("id", id)))
}

// parseISODateTimeBiz 近似 datetime.fromisoformat（常见形态）。
func parseISODateTimeBiz(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// hTgBotStatus 对齐 GET /api/admin/tg-bot/status。
func (s *Server) hTgBotStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	readCfg := func(key string) string {
		v, err := s.configValueDirect(ctx, s.pool, key)
		if err != nil || v == nil {
			return ""
		}
		return *v
	}
	heartbeat := readCfg("tg_bot_poller_heartbeat")
	lastError := readCfg("tg_bot_poller_last_error")
	var boundUsers int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM web_users WHERE telegram_id IS NOT NULL`).
		Scan(&boundUsers); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	now := webauth.NowWall()
	var age any
	active := false
	if last, ok := parseISODateTimeBiz(heartbeat); ok {
		delta := now.Sub(last)
		secs := int64(delta / time.Second)
		if secs < 0 {
			secs = 0
		}
		age = secs
		active = delta < 360*time.Second
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("poller_active", active),
		KV("last_heartbeat", heartbeat),
		KV("heartbeat_age_seconds", age),
		KV("last_error", lastError),
		KV("bound_users", boundUsers),
	))
}

// hPlayStartStats 对齐 GET /api/admin/playback/play-start-stats。
func (s *Server) hPlayStartStats(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	hours := int64(24)
	if raw := r.URL.Query().Get("hours"); raw != "" {
		v, ok := parseIntParam(w, raw, []any{"query", "hours"})
		if !ok {
			return
		}
		hours = v
	}
	if hours > 720 {
		hours = 720
	}
	window := hours
	if window < 1 {
		window = 1
	}
	since := webauth.NowWall().Add(-time.Duration(window) * time.Hour)
	rows, err := s.pool.Query(ctx, `
		SELECT provider, mount_id, count(id),
		       coalesce(sum(CASE WHEN result = 'error' THEN 1 ELSE 0 END), 0),
		       avg(resolve_ms), max(resolve_ms)
		  FROM emby_play_start_events
		 WHERE created_at >= $1
		 GROUP BY provider, mount_id`, since)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	type providerRow struct {
		provider string
		mountID  *int64
		total    int64
		errors   int64
		avg      *float64
		max      *int64
	}
	prows := []providerRow{}
	mountIDs := []int64{}
	for rows.Next() {
		var pr providerRow
		if err := rows.Scan(&pr.provider, &pr.mountID, &pr.total, &pr.errors,
			&pr.avg, &pr.max); err != nil {
			rows.Close()
			s.acctSecDetail(w, err)
			return
		}
		prows = append(prows, pr)
		if pr.mountID != nil {
			mountIDs = append(mountIDs, *pr.mountID)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	type mountLite struct {
		name, typ string
	}
	mounts := map[int64]mountLite{}
	if len(mountIDs) > 0 {
		mrows, err := s.pool.Query(ctx,
			`SELECT id, name, mount_type FROM storage_mounts WHERE id = ANY($1)`,
			mountIDs)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		defer mrows.Close()
		for mrows.Next() {
			var id int64
			var name, typ *string
			if err := mrows.Scan(&id, &name, &typ); err == nil {
				mounts[id] = mountLite{name: strOrEmpty(name), typ: strOrEmpty(typ)}
			}
		}
	}
	sort.SliceStable(prows, func(i, j int) bool { return prows[i].total > prows[j].total })
	byProvider := []any{}
	for _, pr := range prows {
		var mountName, mountType any
		if pr.mountID != nil {
			if m, ok := mounts[*pr.mountID]; ok {
				mountName = m.name
				mountType = m.typ
			}
		}
		var avg any
		if pr.avg != nil {
			avg = pyNumOfFloat(pyRound1(*pr.avg))
		}
		byProvider = append(byProvider, NewPyObj(
			KV("provider", pr.provider),
			KV("mount_id", intPtrOrNil(pr.mountID)),
			KV("mount_name", mountName),
			KV("mount_type", mountType),
			KV("total", pr.total),
			KV("errors", pr.errors),
			KV("avg_resolve_ms", avg),
			KV("max_resolve_ms", intPtrOrNil(pr.max)),
		))
	}
	erows, err := s.pool.Query(ctx, `
		SELECT error_kind, count(id)
		  FROM emby_play_start_events
		 WHERE created_at >= $1 AND result = 'error'
		 GROUP BY error_kind`, since)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer erows.Close()
	type errRow struct {
		kind  string
		total int64
	}
	elist := []errRow{}
	for erows.Next() {
		var kind *string
		var total int64
		if err := erows.Scan(&kind, &total); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		k := "unknown"
		if kind != nil && *kind != "" {
			k = *kind
		}
		elist = append(elist, errRow{kind: k, total: total})
	}
	if err := erows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	sort.SliceStable(elist, func(i, j int) bool { return elist[i].total > elist[j].total })
	byErrorKind := []any{}
	for _, e := range elist {
		byErrorKind = append(byErrorKind, NewPyObj(
			KV("error_kind", e.kind),
			KV("total", e.total),
		))
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("window_hours", window),
		KV("by_provider", byProvider),
		KV("by_error_kind", byErrorKind),
	))
}
