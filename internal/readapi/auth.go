package readapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件对齐 backend/emby_server/auth.py 的令牌校验（与现行逐字一致，
// 不自立第二套鉴权）。与 Python 的有意偏差：resolve_token 的
// touch_device、get_emby_user 的 last_used_at 节流写均为写副作用，
// Go 只读面不做（见 readapi-spec §16）。

// parseEmbyAuthorization 解析 X-Emby-Authorization / Emby Authorization
// 头：逗号分段，首段剥 "MediaBrowser " 前缀，键大小写不敏感，
// 值去成对引号。返回小写键 → 值。
func parseEmbyAuthorization(raw string) map[string]string {
	out := map[string]string{}
	if raw == "" {
		return out
	}
	parts := strings.Split(raw, ",")
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if i == 0 {
			part = strings.TrimPrefix(part, "MediaBrowser ")
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out
}

// bearerToken 委托 httpx 唯一实现（批 13a 合一）。
func bearerToken(r *http.Request) string { return httpx.BearerTokenTrimmed(r) }

// nonCookieTokenCandidates 是请求头 / 查询参数里的候选令牌原文（去重保序）：
// Bearer → X-Emby-Token / X-MediaBrowser-Token →
// X-Emby-Authorization 的 Token 字段 → api_key 查询参数。
// 第三方 Emby 客户端（Infuse/VidHub/SenPlayer 等）走这一组，口径不变。
func nonCookieTokenCandidates(r *http.Request) []string {
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	add(bearerToken(r))
	if t := r.Header.Get("X-Emby-Token"); t != "" {
		add(t)
	} else if t := r.Header.Get("X-MediaBrowser-Token"); t != "" {
		add(t)
	}
	if fields := parseEmbyAuthorization(r.Header.Get("X-Emby-Authorization")); fields != nil {
		add(fields["token"])
	}
	add(r.URL.Query().Get("api_key"))
	return out
}

// tokenCandidates 按 Python 的尝试顺序给出候选令牌原文（去重保序），
// 末尾追加同源图片鉴权 HttpOnly Cookie（2026-12-30 治本：网页端图片 URL
// 去 api_key 后由浏览器自动携带的凭据；排在最后，不影响原有头/查询参数优先）。
func tokenCandidates(r *http.Request) []string {
	out := nonCookieTokenCandidates(r)
	if c := webauth.ImageCookieToken(r); c != "" {
		dup := false
		for _, t := range out {
			if t == c {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, c)
		}
	}
	return out
}

// hasAnyCredential 判断请求是否带了任何凭据（optional_emby_user 的
// 401/匿名分界：完全无凭据才匿名）。
func hasAnyCredential(r *http.Request) bool {
	return len(tokenCandidates(r)) > 0
}

// imageCookieOnly 判断请求唯一的凭据是图片 HttpOnly Cookie（没有
// Bearer / Emby 头 / api_key 查询参数）。用于区分「Cookie 过期/被吊销」
// 与「带了无效头/查询参数」：前者公开图可按匿名继续、受限图保留 401。
func imageCookieOnly(r *http.Request) bool {
	if webauth.ImageCookieToken(r) == "" {
		return false
	}
	return len(nonCookieTokenCandidates(r)) == 0
}

// resolveTokenRow 按 sha256 摘要查可用令牌行并回用户。
// 口径：token 列存 SHA256 hex、is_revoked=false、expires_at 为空或
// > 当前墙钟；用户须存在且 is_active。
func (s *Server) resolveTokenRow(ctx context.Context, raw string) (*User, bool) {
	sum := sha256.Sum256([]byte(raw))
	digest := hex.EncodeToString(sum[:])
	var userID int64
	var expires *time.Time
	err := s.store.pool.QueryRow(ctx,
		`SELECT user_id, expires_at FROM emby_api_tokens
		 WHERE token = $1 AND is_revoked = false`, digest).Scan(&userID, &expires)
	if err != nil {
		return nil, false
	}
	if expires != nil && !expires.After(nowWall()) {
		return nil, false
	}
	u, err := s.userByID(ctx, userID)
	if err != nil || u == nil || !u.IsActive {
		return nil, false
	}
	return u, true
}

func (s *Server) userByID(ctx context.Context, id int64) (*User, error) {
	var u User
	var isActive, isStaff *bool
	err := s.store.pool.QueryRow(ctx,
		`SELECT id, username, is_active, is_staff, parent_user_id, admin_role
		 FROM web_users WHERE id = $1`, id).
		Scan(&u.ID, &u.Username, &isActive, &isStaff, &u.ParentUserID, &u.AdminRole)
	if err != nil {
		return nil, err
	}
	// is_active/is_staff 可空口径：NULL 落 false（L-056 同族硬化）。
	if isActive != nil {
		u.IsActive = *isActive
	}
	if isStaff != nil {
		u.IsStaff = *isStaff
	}
	return &u, nil
}

// requireUser = get_emby_user：候选令牌首个命中者胜，全败 401。
func (s *Server) requireUser(ctx context.Context, r *http.Request) (*User, *httpError) {
	for _, cand := range tokenCandidates(r) {
		if u, ok := s.resolveTokenRow(ctx, cand); ok {
			return u, nil
		}
	}
	return nil, &httpError{Status: 401, Detail: "Invalid access token"}
}

// optionalUser = optional_emby_user（图片专用）：完全无凭据 → (nil, nil)；
// 带凭据但无效 → 401；有效 → 用户。
func (s *Server) optionalUser(ctx context.Context, r *http.Request) (*User, *httpError) {
	if !hasAnyCredential(r) {
		return nil, nil
	}
	return s.requireUser(ctx, r)
}

// apiKeyFor = _api_key_for：回显请求里带的 Emby 令牌原文（URL 转义由
// 调用方在拼 URL 时处理）；能被 JWT 解析的凭据返回 ""（JWT 绝不进 URL）。
func (s *Server) apiKeyFor(r *http.Request) string {
	// _token_from_request 的净效果：X-Emby-Token 等头 / Authorization
	// 解析出的 Token 字段 / Bearer / api_key，首个非空。
	var tok string
	if t := r.Header.Get("X-Emby-Token"); t != "" {
		tok = t
	} else if t := r.Header.Get("X-MediaBrowser-Token"); t != "" {
		tok = t
	} else if fields := parseEmbyAuthorization(r.Header.Get("X-Emby-Authorization")); fields["token"] != "" {
		tok = fields["token"]
	} else if fields := parseEmbyAuthorization(r.Header.Get("Authorization")); fields["token"] != "" {
		tok = fields["token"]
	} else if b := bearerToken(r); b != "" {
		tok = b
	} else {
		tok = r.URL.Query().Get("api_key")
	}
	if tok == "" {
		return ""
	}
	if s.jwtUserID(r.Context(), tok) != nil {
		return ""
	}
	return tok
}
