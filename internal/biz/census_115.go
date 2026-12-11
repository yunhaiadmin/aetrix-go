package biz

// census_115.go — 普查补迁 A1 的 115 账号组（portal.py 3108–3420）与
// transfer115.py 的 Cookie 解析 / 客户端移植。
//
// 移植源：
//   - emby_server/portal.py（list/create/update/delete/verify/browse 六端点
//     ＋裸 verify）
//   - emby_server/transfer115.py（normalize_cookie / resolve_cookie /
//     resolve_ua / Pan115Client.check+list_dir / verify_account /
//     _http_json / _raise_for_state / _is_dir）
//
// 口径注记：
//   - Python 生产形态下 115 挂载走 sidecar 进程（PAN115_SIDECAR_ENABLED
//     默认开），但账号端点与 browse 端点在 Python 侧本就走进程内
//     Pan115Client，本文件即该进程内实现，逻辑同源。
//   - resolve_cookie 的 Pan115Error 在 browse 端点未被捕获（FastAPI 默认
//     500 文本）；Go 侧走 biz 既有 acctSecDetail 的 500「内部错误」口径，
//     状态码一致、body 文案为 biz 统一形态（对账表已注明）。
//   - _http_json 的网络层异常在 Python 是 httpx 异常原文穿透；Go 侧网络
//     错误文本为 net/http 形态，属环境相关文本，不可逐字对齐（同样穿透
//     成 500 / test 失败 message）。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// ---- transfer115 基础 ----

type pan115Error struct {
	msg          string
	auth         bool
	channelLimit bool
}

func (e *pan115Error) Error() string { return e.msg }

// pan115NetError 是网络层异常（Python httpx 异常穿透的等价物）。
type pan115NetError struct{ err error }

func (e *pan115NetError) Error() string { return e.err.Error() }

var wsRunRe = regexp.MustCompile(`\s+`)

// normalize_cookie 对齐 transfer115.normalize_cookie。
func normalizeCookie115(raw string) string {
	return wsRunRe.ReplaceAllString(strings.TrimSpace(raw), " ")
}

func pan115UA() string {
	if v := os.Getenv("PAN115_USER_AGENT"); v != "" {
		return v
	}
	return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/122.0 Safari/537.36"
}

func pan115WebAPIBase() string {
	base := os.Getenv("PAN115_WEBAPI_BASE")
	if base == "" {
		base = "https://webapi.115.com"
	}
	return strings.TrimRight(base, "/")
}

func pan115Timeout() time.Duration {
	f := envx.Float(os.Getenv("PAN115_TIMEOUT"), 20)
	return time.Duration(f * float64(time.Second))
}

// unsealAccountCookie 对齐 transfer115.unseal_account_cookie：
// fernet-v1 前缀走解封（失败回 error），旧明文原样。
func (s *Server) unsealAccountCookie(stored string) (string, error) {
	value := strings.TrimSpace(stored)
	if value == "" {
		return "", nil
	}
	if strings.HasPrefix(value, "fernet-v1:") {
		return unsealSecret(value, s.secretTrimmed())
	}
	return value, nil
}

// ---- pan115_accounts 行 ----

type pan115Account struct {
	ID                int64
	Name              string
	Cookie            string
	UA                *string
	IsDefault         bool
	IsEnabled         bool
	Remark            *string
	LastVerifiedAt    *time.Time
	LastVerifyOK      *bool
	LastVerifyMessage *string
	CreatedAt         *time.Time
}

const pan115AccountCols = `id, name, cookie, ua, is_default, is_enabled, remark,
	last_verified_at, last_verify_ok, last_verify_message, created_at`

func scanPan115Account(row pgx.Row) (*pan115Account, error) {
	a := &pan115Account{}
	err := row.Scan(&a.ID, &a.Name, &a.Cookie, &a.UA, &a.IsDefault, &a.IsEnabled,
		&a.Remark, &a.LastVerifiedAt, &a.LastVerifyOK, &a.LastVerifyMessage, &a.CreatedAt)
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (s *Server) loadPan115Account(ctx context.Context, q webauth.Querier, id int64) (*pan115Account, error) {
	a, err := scanPan115Account(q.QueryRow(ctx,
		`SELECT `+pan115AccountCols+` FROM pan115_accounts WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return a, err
}

// sealLegacy115Row 对齐 _seal_legacy_row：旧明文行顺带密封（就地 UPDATE）。
func (s *Server) sealLegacy115Row(ctx context.Context, q webauth.Querier, a *pan115Account) {
	stored := strings.TrimSpace(a.Cookie)
	if stored == "" || strings.HasPrefix(stored, "fernet-v1:") {
		return
	}
	sealed, err := sealSecret(normalizeCookie115(stored), s.secretTrimmed())
	if err != nil {
		return
	}
	a.Cookie = sealed
	_, _ = q.Exec(ctx, `UPDATE pan115_accounts SET cookie = $1 WHERE id = $2`, sealed, a.ID)
}

// accountCookieForUse 对齐 _account_cookie_for_use。
func (s *Server) accountCookieForUse(ctx context.Context, q webauth.Querier, a *pan115Account) (string, error) {
	s.sealLegacy115Row(ctx, q, a)
	plain, err := s.unsealAccountCookie(a.Cookie)
	if err != nil {
		return "", &pan115Error{msg: fmt.Sprintf("115 账号配置档「%s」凭据已损坏，请管理员重录", a.Name)}
	}
	return plain, nil
}

// resolveCookie115 对齐 transfer115.resolve_cookie（library 以绑定账号 id 传入）。
// 返回 (cookie, 来源说明, err)；err 为 *pan115Error。
func (s *Server) resolveCookie115(ctx context.Context, q webauth.Querier, boundAccountID *int64, accountID *int64, explicit string) (string, string, error) {
	if accountID != nil {
		a, err := s.loadPan115Account(ctx, q, *accountID)
		if err != nil {
			return "", "", err
		}
		if a == nil {
			return "", "", &pan115Error{msg: fmt.Sprintf("115 账号配置档 #%d 不存在", *accountID)}
		}
		if !a.IsEnabled {
			return "", "", &pan115Error{msg: fmt.Sprintf("115 账号配置档「%s」已停用", a.Name)}
		}
		plain, err := s.accountCookieForUse(ctx, q, a)
		if err != nil {
			return "", "", err
		}
		return plain, fmt.Sprintf("账号配置档「%s」", a.Name), nil
	}
	if strings.TrimSpace(explicit) != "" {
		return normalizeCookie115(explicit), "表单 Cookie", nil
	}
	if boundAccountID != nil && *boundAccountID != 0 {
		a, err := s.loadPan115Account(ctx, q, *boundAccountID)
		if err != nil {
			return "", "", err
		}
		if a != nil && a.IsEnabled {
			plain, err := s.accountCookieForUse(ctx, q, a)
			if err != nil {
				return "", "", err
			}
			return plain, fmt.Sprintf("媒体库绑定账号「%s」", a.Name), nil
		}
		if a != nil {
			return "", "", &pan115Error{msg: fmt.Sprintf("媒体库绑定的 115 账号「%s」已停用", a.Name)}
		}
		// 已删除：回退默认账号（Python 记 warning 日志）。
	}
	var def *pan115Account
	rows, err := q.Query(ctx, `SELECT `+pan115AccountCols+` FROM pan115_accounts
		WHERE is_default AND is_enabled ORDER BY id LIMIT 1`)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	if rows.Next() {
		if def, err = scanPan115Account(rows); err != nil {
			return "", "", err
		}
	}
	if def != nil {
		plain, err := s.accountCookieForUse(ctx, q, def)
		if err != nil {
			return "", "", err
		}
		return plain, fmt.Sprintf("默认账号「%s」", def.Name), nil
	}
	envCookie := strings.TrimSpace(os.Getenv("PAN115_COOKIE"))
	if envCookie != "" {
		return normalizeCookie115(envCookie), "服务器级 PAN115_COOKIE", nil
	}
	return "", "未配置", nil
}

// resolveUA115 对齐 transfer115.resolve_ua。
func (s *Server) resolveUA115(ctx context.Context, q webauth.Querier, boundAccountID *int64, accountID *int64, explicitUA string) string {
	if accountID != nil {
		a, err := s.loadPan115Account(ctx, q, *accountID)
		if err != nil || a == nil {
			return ""
		}
		return strOrEmpty(a.UA)
	}
	if strings.TrimSpace(explicitUA) != "" {
		return strings.TrimSpace(explicitUA)
	}
	if boundAccountID != nil && *boundAccountID != 0 {
		a, err := s.loadPan115Account(ctx, q, *boundAccountID)
		if err == nil && a != nil && a.IsEnabled {
			return strOrEmpty(a.UA)
		}
	}
	rows, err := q.Query(ctx, `SELECT `+pan115AccountCols+` FROM pan115_accounts
		WHERE is_default AND is_enabled ORDER BY id LIMIT 1`)
	if err != nil {
		return ""
	}
	defer rows.Close()
	if rows.Next() {
		if def, err := scanPan115Account(rows); err == nil && def != nil {
			return strOrEmpty(def.UA)
		}
	}
	return ""
}

// ---- Pan115Client（check / list_dir 子集） ----

type pan115Client struct {
	cookie string
	ua     string
}

// newPan115Client 对齐 Pan115Client.__init__：cookie 规范化后为空 →
// Pan115AuthError「未配置 115 Cookie」（构造在调用方 try 之外）。
func newPan115Client(cookie, ua string) (*pan115Client, error) {
	c := &pan115Client{cookie: normalizeCookie115(cookie)}
	c.ua = strings.TrimSpace(ua)
	if c.ua == "" {
		c.ua = pan115UA()
	}
	if c.cookie == "" {
		return nil, &pan115Error{msg: "未配置 115 Cookie", auth: true}
	}
	return c, nil
}

// jsStr 把 JSON 解出的值渲染成 Python str() 近似文本。
func jsStr(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

func jsTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

func jsInt(v any) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
			return int64(f)
		}
	}
	return 0
}

// httpJSON 对齐 transfer115._http_json。返回 body（恒为 map 形态）。
func (c *pan115Client) httpJSON(method, rawURL string, params url.Values) (map[string]any, error) {
	u := rawURL
	if len(params) > 0 {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u = u + sep + params.Encode()
	}
	req, err := http.NewRequest(method, u, nil)
	if err != nil {
		return nil, &pan115NetError{err: err}
	}
	ua := strings.TrimSpace(c.ua)
	if ua == "" {
		ua = pan115UA()
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Referer", "https://115.com/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	if c.cookie != "" {
		req.Header.Set("Cookie", c.cookie)
	}
	client := &http.Client{Timeout: pan115Timeout()}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &pan115NetError{err: err}
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &pan115NetError{err: err}
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return nil, &pan115Error{msg: fmt.Sprintf("115 返回 HTTP %d，Cookie 可能已失效", resp.StatusCode), auth: true}
	}
	if resp.StatusCode >= 400 {
		return nil, &pan115Error{msg: fmt.Sprintf("115 返回 HTTP %d", resp.StatusCode)}
	}
	var body any
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		return nil, &pan115Error{msg: "115 返回了非 JSON 响应，通常是登录态失效", auth: true}
	}
	if m, ok := body.(map[string]any); ok {
		return m, nil
	}
	return map[string]any{"state": true, "data": body}, nil
}

var pan115AuthErrnos = map[string]bool{
	"401": true, "403": true, "40101017": true, "40101002": true,
	"990002": true, "990009": true,
}

// raiseForState 对齐 transfer115._raise_for_state。
func raiseForState115(body map[string]any) error {
	state := body["state"]
	if b, ok := state.(bool); ok && b {
		return nil
	}
	if f, ok := state.(float64); ok && f == 1 {
		return nil
	}
	if s, ok := state.(string); ok && s == "1" {
		return nil
	}
	errno := ""
	for _, key := range []string{"errno", "errNo", "msg_code"} {
		if v := body[key]; jsTruthy(v) {
			errno = jsStr(v)
			break
		}
	}
	message := ""
	for _, key := range []string{"error", "message", "msg"} {
		if v := body[key]; jsTruthy(v) {
			message = jsStr(v)
			break
		}
	}
	if message == "" {
		message = "115 接口返回失败"
	}
	if pan115AuthErrnos[errno] || strings.Contains(message, "登录") ||
		strings.Contains(strings.ToLower(message), "cookie") {
		return &pan115Error{msg: message, auth: true}
	}
	if errno == "50028" || strings.Contains(message, "文件大小超出限制") {
		return &pan115Error{msg: message, channelLimit: true}
	}
	return &pan115Error{msg: message}
}

// check 对齐 Pan115Client.check。
func (c *pan115Client) check() (*PyObj, error) {
	params := url.Values{
		"aid": {"1"}, "cid": {"0"}, "limit": {"1"}, "offset": {"0"}, "show_dir": {"1"},
	}
	body, err := c.httpJSON("GET", pan115WebAPIBase()+"/files", params)
	if err != nil {
		return nil, err
	}
	if err := raiseForState115(body); err != nil {
		return nil, err
	}
	info, _ := body["data"].(map[string]any)
	if info == nil {
		info = map[string]any{}
	}
	uid := jsStr(info["uid"])
	var uidVal any
	if uid != "" {
		uidVal = uid
	}
	return NewPyObj(
		KV("ok", true),
		KV("uid", uidVal),
		KV("vip", jsTruthy(info["vip"]) || jsTruthy(info["is_vip"])),
	), nil
}

type pan115Entry struct {
	FID      string
	CID      string
	Name     string
	IsDir    bool
	Size     int64
	Pickcode string
	SHA1     string
}

func (e *pan115Entry) toPyObj() *PyObj {
	return NewPyObj(
		KV("fid", e.FID),
		KV("cid", e.CID),
		KV("name", e.Name),
		KV("is_dir", e.IsDir),
		KV("size", pyIntOf(e.Size)),
		KV("pickcode", e.Pickcode),
		KV("sha1", e.SHA1),
	)
}

// isDir115 对齐 transfer115._is_dir。
func isDir115(entry map[string]any) bool {
	if v, ok := entry["is_dir"]; ok {
		return jsTruthy(v)
	}
	if v, ok := entry["isdir"]; ok {
		return jsTruthy(v)
	}
	if v, ok := entry["fc"]; ok && v != nil {
		return jsStr(v) == "0"
	}
	return !jsTruthy(entry["s"]) && !jsTruthy(entry["pc"])
}

// listDir 对齐 Pan115Client.list_dir（自动翻页，上限口径同 Python）。
func (c *pan115Client) listDir(cid string, limit int) ([]pan115Entry, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	if cid == "" {
		cid = "0"
	}
	out := []pan115Entry{}
	offset := 0
	for {
		params := url.Values{
			"aid": {"1"}, "cid": {cid}, "o": {"user_ptime"}, "asc": {"1"},
			"show_dir": {"1"}, "limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)},
		}
		body, err := c.httpJSON("GET", pan115WebAPIBase()+"/files", params)
		if err != nil {
			return nil, err
		}
		if err := raiseForState115(body); err != nil {
			return nil, err
		}
		data, _ := body["data"].([]any)
		if data == nil {
			break
		}
		for _, raw := range data {
			entry, _ := raw.(map[string]any)
			if entry == nil {
				continue
			}
			name := jsStr(entry["n"])
			if !jsTruthy(entry["n"]) {
				name = jsStr(entry["name"])
			}
			cidVal := jsStr(entry["cid"])
			if cidVal == "" {
				cidVal = jsStr(entry["fid"])
			}
			out = append(out, pan115Entry{
				FID:      jsStr(entry["fid"]),
				CID:      cidVal,
				Name:     name,
				IsDir:    isDir115(entry),
				Size:     jsInt(entry["s"]),
				Pickcode: jsStr(entry["pc"]),
				SHA1:     jsStr(entry["sha1"]),
			})
		}
		if len(data) < limit {
			break
		}
		offset += len(data)
		if offset >= 100000 {
			break
		}
	}
	return out, nil
}

// verify115Account 对齐 transfer115.verify_account。构造失败（空 Cookie）
// 按 Python 原样穿透（返回 error），check 的 Pan115Error 收进结果 dict。
func verify115Account(cookie string) (*PyObj, error) {
	client, err := newPan115Client(cookie, "")
	if err != nil {
		return nil, err
	}
	result, err := client.check()
	if err != nil {
		if pe, ok := err.(*pan115Error); ok {
			return NewPyObj(
				KV("ok", false),
				KV("message", pe.msg),
				KV("auth_error", pe.auth),
			), nil
		}
		return nil, err
	}
	return result, nil
}

// ---- 账号端点（portal.py） ----

// maskCookie115 对齐 portal._mask_cookie。
func maskCookie115(plain string) string {
	v := strings.TrimSpace(plain)
	if v == "" {
		return ""
	}
	r := []rune(v)
	if len(r) > 6 {
		return "…" + string(r[len(r)-6:])
	}
	return "…"
}

// accountCookiePlaintext 对齐 portal._account_cookie_plaintext（损坏回空串）。
func (s *Server) accountCookiePlaintext(a *pan115Account) string {
	plain, err := s.unsealAccountCookie(a.Cookie)
	if err != nil {
		return ""
	}
	return plain
}

func (s *Server) serialize115Account(a *pan115Account) *PyObj {
	return NewPyObj(
		KV("id", pyIntOf(a.ID)),
		KV("name", a.Name),
		KV("cookie_preview", maskCookie115(s.accountCookiePlaintext(a))),
		KV("has_cookie", strings.TrimSpace(a.Cookie) != ""),
		KV("ua", strOrNil(a.UA)),
		KV("is_default", a.IsDefault),
		KV("is_enabled", a.IsEnabled),
		KV("remark", strOrNil(a.Remark)),
		KV("last_verified_at", isoFullOrNil(a.LastVerifiedAt)),
		KV("last_verify_ok", boolPtrOrNil(a.LastVerifyOK)),
		KV("last_verify_message", strPtrOrNil(a.LastVerifyMessage)),
		KV("created_at", isoFullOrNil(a.CreatedAt)),
	)
}

func uaPresets115() []any {
	return []any{
		NewPyObj(KV("value", ""), KV("label", "跟随服务器默认（MOUNT_UA）")),
		NewPyObj(KV("value", pan115UA()), KV("label", "Chrome / Windows")),
		NewPyObj(KV("value", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1"), KV("label", "iPhone / Safari")),
		NewPyObj(KV("value", "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Mobile Safari/537.36"), KV("label", "Android / Chrome")),
		NewPyObj(KV("value", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:124.0) Gecko/20100101 Firefox/124.0"), KV("label", "Firefox / Windows")),
		NewPyObj(KV("value", "Lufia/2.2"), KV("label", "115 官方 App（部分接口需要）")),
	}
}

func (s *Server) hList115Accounts(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx, `SELECT `+pan115AccountCols+` FROM pan115_accounts ORDER BY id`)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	defer rows.Close()
	accounts := []any{}
	for rows.Next() {
		a, err := scanPan115Account(rows)
		if err != nil {
			s.writeCensusErr(w, err)
			return
		}
		accounts = append(accounts, s.serialize115Account(a))
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("accounts", accounts),
		KV("env_cookie_configured", strings.TrimSpace(os.Getenv("PAN115_COOKIE")) != ""),
		KV("ua_presets", uaPresets115()),
	))
}

func (s *Server) hCreate115Account(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("name"),
		reqStrField("cookie"),
		boolField("is_default", false),
		boolField("is_enabled", true),
		defStrField("remark", "", -1, -1),
		defStrField("ua", "", -1, -1),
	})
	if !ok {
		return
	}
	ctx := r.Context()
	name := strings.TrimSpace(vals["name"].(string))
	if name == "" {
		writeDetail(w, http.StatusBadRequest, "请填写账号名称")
		return
	}
	if normalizeCookie115(vals["cookie"].(string)) == "" {
		writeDetail(w, http.StatusBadRequest, "请填写 115 Cookie")
		return
	}
	var dup int
	if err := s.pool.QueryRow(ctx, `SELECT 1 FROM pan115_accounts WHERE name = $1`, name).Scan(&dup); err != nil && err != pgx.ErrNoRows {
		writeInternalError(w, "create115_account_dup_check_failed")
		return
	}
	if dup == 1 {
		writeDetail(w, http.StatusBadRequest, fmt.Sprintf("账号名称「%s」已存在", name))
		return
	}
	sealed, err := sealSecret(normalizeCookie115(vals["cookie"].(string)), s.secretTrimmed())
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	ua := truncateRunes(strings.TrimSpace(vals["ua"].(string)), 300)
	account, err := scanPan115Account(s.pool.QueryRow(ctx,
		`INSERT INTO pan115_accounts (name, cookie, is_default, is_enabled, remark, ua)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+pan115AccountCols,
		name, sealed, vals["is_default"].(bool), vals["is_enabled"].(bool),
		vals["remark"].(string), ua))
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if account.IsDefault {
		if _, err := s.pool.Exec(ctx,
			`UPDATE pan115_accounts SET is_default = false WHERE id != $1 AND is_default`, account.ID); err != nil {
			s.writeCensusErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("account", s.serialize115Account(account)),
	))
}

func (s *Server) hUpdate115Account(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	id, ok := parseIntParam(w, params["account_id"], []any{"path", "account_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		optStrField("name", -1),
		optStrField("cookie", -1),
		optBoolField("is_default"),
		optBoolField("is_enabled"),
		optStrField("remark", -1),
		optStrField("ua", -1),
	})
	if !ok {
		return
	}
	ctx := r.Context()
	account, err := s.loadPan115Account(ctx, s.pool, id)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if account == nil {
		writeDetail(w, http.StatusNotFound, "账号配置档不存在")
		return
	}
	sets := []string{}
	args := []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if raw, has := vals["name"]; has && raw != nil {
		name := strings.TrimSpace(raw.(string))
		if name != "" && name != account.Name {
			var dup int
			if err := s.pool.QueryRow(ctx, `SELECT 1 FROM pan115_accounts WHERE name = $1`, name).Scan(&dup); err != nil && err != pgx.ErrNoRows {
				writeInternalError(w, "update115_account_dup_check_failed")
				return
			}
			if dup == 1 {
				writeDetail(w, http.StatusBadRequest, fmt.Sprintf("账号名称「%s」已存在", name))
				return
			}
			add("name", name)
			account.Name = name
		}
	}
	if raw, has := vals["cookie"]; has && raw != nil {
		cookie := normalizeCookie115(raw.(string))
		if cookie == "" {
			writeDetail(w, http.StatusBadRequest, "Cookie 不能为空")
			return
		}
		sealed, err := sealSecret(cookie, s.secretTrimmed())
		if err != nil {
			s.writeCensusErr(w, err)
			return
		}
		add("cookie", sealed)
		account.Cookie = sealed
		add("last_verify_ok", nil)
		account.LastVerifyOK = nil
		add("last_verify_message", nil)
		account.LastVerifyMessage = nil
	}
	if raw, has := vals["is_enabled"]; has && raw != nil {
		add("is_enabled", raw.(bool))
		account.IsEnabled = raw.(bool)
	}
	if raw, has := vals["ua"]; has && raw != nil {
		ua := truncateRunes(strings.TrimSpace(raw.(string)), 300)
		add("ua", ua)
		account.UA = &ua
	}
	if raw, has := vals["remark"]; has && raw != nil {
		add("remark", raw.(string))
		remark := raw.(string)
		account.Remark = &remark
	}
	if raw, has := vals["is_default"]; has && raw != nil {
		add("is_default", raw.(bool))
		account.IsDefault = raw.(bool)
	}
	if len(sets) > 0 {
		args = append(args, id)
		if _, err := s.pool.Exec(ctx, `UPDATE pan115_accounts SET `+
			strings.Join(sets, ", ")+fmt.Sprintf(" WHERE id = $%d", len(args)), args...); err != nil {
			s.writeCensusErr(w, err)
			return
		}
	}
	if account.IsDefault {
		if _, err := s.pool.Exec(ctx,
			`UPDATE pan115_accounts SET is_default = false WHERE id != $1 AND is_default`, id); err != nil {
			s.writeCensusErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("account", s.serialize115Account(account)),
	))
}

func (s *Server) hDelete115Account(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	id, ok := parseIntParam(w, params["account_id"], []any{"path", "account_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	account, err := s.loadPan115Account(ctx, s.pool, id)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if account == nil {
		writeDetail(w, http.StatusNotFound, "账号配置档不存在")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE emby_libraries SET account_115_id = NULL WHERE account_115_id = $1`, id); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if _, err := tx.Exec(ctx, `DELETE FROM pan115_accounts WHERE id = $1`, id); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(KV("success", true)))
}

func (s *Server) hVerify115Account(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	id, ok := parseIntParam(w, params["account_id"], []any{"path", "account_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	account, err := s.loadPan115Account(ctx, s.pool, id)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if account == nil {
		writeDetail(w, http.StatusNotFound, "账号配置档不存在")
		return
	}
	cookie, err := s.unsealAccountCookie(account.Cookie)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, "账号凭据已损坏，请重新录入 Cookie")
		return
	}
	result, err := verify115Account(cookie)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	okVal, _ := result.Get("ok")
	msgRaw, hasMsg := result.Get("message")
	message := ""
	if hasMsg {
		if ms, isStr := msgRaw.(string); isStr {
			message = ms
		}
	}
	if message == "" && okVal == true {
		message = "有效"
	}
	message = truncateRunes(message, 300)
	now := time.Now()
	account.LastVerifiedAt = &now
	okBool := okVal == true
	account.LastVerifyOK = &okBool
	account.LastVerifyMessage = &message
	if _, err := s.pool.Exec(ctx,
		`UPDATE pan115_accounts SET last_verified_at = $1, last_verify_ok = $2,
			last_verify_message = $3 WHERE id = $4`,
		now, okBool, message, id); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("result", result),
		KV("account", s.serialize115Account(account)),
	))
}

func (s *Server) hVerify115Cookie(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("cookie"),
	})
	if !ok {
		return
	}
	result, err := verify115Account(vals["cookie"].(string))
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("success", true),
		KV("result", result),
	))
}

func (s *Server) hBrowse115(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	cid := q.Get("cid")
	if cid == "" {
		cid = "0"
	}
	var accountID *int64
	if raw := q.Get("account_id"); raw != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			validationError(w, "int_parsing", []any{"query", "account_id"},
				"Input should be a valid integer, unable to parse string as an integer", raw, "")
			return
		}
		accountID = &n
	}
	resolved, source, err := s.resolveCookie115(ctx, s.pool, nil, accountID, q.Get("cookie"))
	if err != nil {
		// Python 端点未捕获 Pan115Error → 500（biz 统一 500 形态）。
		s.writeCensusErr(w, err)
		return
	}
	if resolved == "" {
		writeDetail(w, http.StatusBadRequest, "未配置 115 Cookie，请先在账号配置档里添加")
		return
	}
	client, err := newPan115Client(resolved, "")
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	entries, err := client.listDir(cid, 200)
	if err != nil {
		if pe, isPE := err.(*pan115Error); isPE {
			if pe.auth {
				writeDetail(w, http.StatusUnauthorized, "115 登录态失效："+pe.msg)
				return
			}
			writeDetail(w, http.StatusBadGateway, pe.msg)
			return
		}
		s.writeCensusErr(w, err)
		return
	}
	dirs := []any{}
	for i := range entries {
		if entries[i].IsDir {
			dirs = append(dirs, entries[i].toPyObj())
		}
	}
	writeJSON(w, http.StatusOK, NewPyObj(
		KV("cid", cid),
		KV("cookie_source", source),
		KV("entries", dirs),
		KV("total", pyIntOf(int64(len(entries)))),
	))
}
