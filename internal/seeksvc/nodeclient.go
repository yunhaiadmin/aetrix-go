package seeksvc

// nodes.py / mount_health.py 的节点通信面：HMAC 签名头、节点身份
// 探测、扫描转发、EA 挂载体检拉取与快照读写。

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// nodeHTTPClient 不跟随重定向（节点口径：3xx 响亮报错）。
var nodeHTTPClient = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// nodeSecret 对齐 node_auth._secret：NODE_SHARED_SECRET 优先，否则
// HMAC(SECRET_KEY, "aetrix-node-auth")；SECRET_KEY 空 → ""。
func (s *Service) nodeSecret() string {
	if v := strings.TrimSpace(s.envGet("NODE_SHARED_SECRET", "")); v != "" {
		return v
	}
	if s.deps.Secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(s.deps.Secret))
	mac.Write([]byte("aetrix-node-auth"))
	return hex.EncodeToString(mac.Sum(nil))
}

// signedHeaders 对齐 node_auth.signed_headers。
func (s *Service) signedHeaders(method, rawURL string) map[string]string {
	secret := s.nodeSecret()
	if secret == "" {
		return nil
	}
	path := "/"
	if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
		path = u.Path
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nonceBytes := make([]byte, 16)
	_, _ = rand.Read(nonceBytes)
	nonce := hex.EncodeToString(nonceBytes)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "\n" + nonce + "\n" + strings.ToUpper(method) + "\n" + path))
	return map[string]string{
		"X-Panel-Ts":    ts,
		"X-Panel-Nonce": nonce,
		"X-Panel-Sign":  hex.EncodeToString(mac.Sum(nil)),
	}
}

// friendlyConnError 对齐 servers.friendly_connection_error。
func friendlyConnError(err error, subject string) string {
	if isTimeoutErr(err) {
		return fmt.Sprintf("连接%s超时：对方迟迟没有响应，请稍后重试，或检查它是否过载、网络是否通畅", subject)
	}
	return fmt.Sprintf("无法连接%s：对方没有响应，请确认%s正在运行、地址与端口填写正确", subject, subject)
}

func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return strings.Contains(err.Error(), "Client.Timeout") ||
		strings.Contains(err.Error(), "context deadline exceeded")
}

// nodeGetResult 是 _get_node / fetch_ea_health 的统一返回面。
type nodeGetResult struct {
	OK         bool
	Data       map[string]any // ok 时的响应 JSON
	Error      string
	StatusCode int
}

// getNode 对齐 nodes._get_node（identity 探测）。
func (s *Service) getNode(ctx context.Context, baseURL, path string, timeout time.Duration) nodeGetResult {
	full := strings.TrimRight(baseURL, "/") + path
	headers := s.signedHeaders("GET", full)
	if headers == nil {
		return nodeGetResult{Error: "EM 未配置 SECRET_KEY / NODE_SHARED_SECRET，无法向节点证明身份"}
	}
	return s.nodeGet(ctx, full, headers, timeout, nodeErrHints{
		subject: "节点", redirectSuffix: "（为安全不跟随，请填写最终地址）",
		unauthorized: "节点拒绝了签名（两端 NODE_SHARED_SECRET / SECRET_KEY 必须一致，且节点需升级）",
		notJSON:      "节点返回的不是 JSON（地址可能指向别的服务）",
		notEA:        "该地址不是 EA（缺少 service=ea 标识）",
	})
}

// nodeGetEA 对齐 mount_health.fetch_ea_health。
func (s *Service) nodeGetEA(ctx context.Context, baseURL string, timeout time.Duration) nodeGetResult {
	full := strings.TrimRight(baseURL, "/") + "/api/admin/mounts/health"
	headers := s.signedHeaders("GET", full)
	if headers == nil {
		return nodeGetResult{Error: "EM 未配置 SECRET_KEY / NODE_SHARED_SECRET，无法向 EA 证明身份"}
	}
	return s.nodeGet(ctx, full, headers, timeout, nodeErrHints{
		subject: "EA", sep: " ", redirectSuffix: "（为安全不跟随，请填写最终地址）",
		unauthorized: "EA 拒绝了节点签名（两端 NODE_SHARED_SECRET / SECRET_KEY 必须一致，且 EA 需升级到同一版本）",
		notJSON:      "EA 返回的不是 JSON（地址可能指向别的服务）",
		notEA:        "该地址不是 EA（缺少 service=ea 标识）",
	})
}

type nodeErrHints struct {
	subject        string
	sep            string // EA 口径为空格（"EA 返回…"），节点口径无空格
	redirectSuffix string
	unauthorized   string
	notJSON        string
	notEA          string
}

func (s *Service) nodeGet(ctx context.Context, full string, headers map[string]string, timeout time.Duration, hints nodeErrHints) nodeGetResult {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, full, nil)
	if err != nil {
		return nodeGetResult{Error: friendlyConnError(err, hints.subject)}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := nodeHTTPClient.Do(req)
	if err != nil {
		return nodeGetResult{Error: friendlyConnError(err, hints.subject)}
	}
	defer resp.Body.Close()
	code := resp.StatusCode
	if code >= 300 && code < 400 {
		return nodeGetResult{Error: fmt.Sprintf("%s%s返回重定向 HTTP %d%s", hints.subject, hints.sep, code, hints.redirectSuffix), StatusCode: code}
	}
	if code == 401 {
		return nodeGetResult{Error: hints.unauthorized, StatusCode: code}
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if code >= 400 {
		return nodeGetResult{Error: fmt.Sprintf("%s%s返回 HTTP %d", hints.subject, hints.sep, code), StatusCode: code}
	}
	var data map[string]any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil || data == nil {
		return nodeGetResult{Error: hints.notJSON, StatusCode: code}
	}
	if strOf(data["service"]) != "ea" {
		return nodeGetResult{Error: hints.notEA, StatusCode: code}
	}
	return nodeGetResult{OK: true, Data: data, StatusCode: code}
}

// FetchNodeIdentity 对齐 nodes.fetch_node_identity（= _get_node 的
// 返回原形）：{ok:true, data, checked_at} 或 {ok:false, error}。
func (s *Service) FetchNodeIdentity(ctx context.Context, baseURL string) map[string]any {
	return s.FetchNodeIdentityTimeout(ctx, baseURL, 12*time.Second)
}

// FetchNodeIdentityTimeout 同上，超时可指定（overview 并发探测用 8s）。
func (s *Service) FetchNodeIdentityTimeout(ctx context.Context, baseURL string, timeout time.Duration) map[string]any {
	res := s.getNode(ctx, baseURL, "/api/admin/nodes/me", timeout)
	if !res.OK {
		return map[string]any{"ok": false, "error": res.Error}
	}
	return map[string]any{"ok": true, "data": res.Data, "checked_at": pyISOStr(wallNow())}
}

// pushScanResult 对齐 nodes.push_scan 的返回面。
type pushScanResult struct {
	OK    bool
	Data  map[string]any
	Error string
}

// PushScan 对齐 nodes.push_scan（POST 节点扫描端点）。
func (s *Service) PushScan(ctx context.Context, baseURL string, libraryID int64, full bool) pushScanResult {
	fullURL := strings.TrimRight(baseURL, "/") + "/api/admin/nodes/libraries/" + strconv.FormatInt(libraryID, 10) + "/scan"
	if full {
		fullURL += "?full=true"
	}
	headers := s.signedHeaders("POST", fullURL)
	if headers == nil {
		return pushScanResult{Error: "EM 未配置 SECRET_KEY / NODE_SHARED_SECRET，无法让节点执行扫描"}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, fullURL, nil)
	if err != nil {
		return pushScanResult{Error: friendlyConnError(err, "节点")}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := nodeHTTPClient.Do(req)
	if err != nil {
		return pushScanResult{Error: friendlyConnError(err, "节点")}
	}
	defer resp.Body.Close()
	code := resp.StatusCode
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if code >= 300 && code < 400 {
		return pushScanResult{Error: fmt.Sprintf("节点返回重定向 HTTP %d（为安全不跟随）", code)}
	}
	if code == 401 {
		return pushScanResult{Error: "节点拒绝了签名（两端 NODE_SHARED_SECRET / SECRET_KEY 必须一致，且节点需升级）"}
	}
	if code >= 400 {
		var data map[string]any
		dec := json.NewDecoder(strings.NewReader(string(body)))
		dec.UseNumber()
		if err := dec.Decode(&data); err == nil && data != nil {
			if detail := strOf(data["detail"]); detail != "" {
				return pushScanResult{Error: detail}
			}
		}
		return pushScanResult{Error: fmt.Sprintf("节点返回 HTTP %d", code)}
	}
	var data map[string]any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil || data == nil {
		return pushScanResult{Error: "节点返回的不是 JSON"}
	}
	return pushScanResult{OK: true, Data: data}
}

// eaFetchTimeout 对齐 mount_health.EA_FETCH_TIMEOUT（env
// MOUNT_HEALTH_FETCH_TIMEOUT，缺省 60 秒）。
func (s *Service) eaFetchTimeout() time.Duration {
	raw := strings.TrimSpace(s.envGet("MOUNT_HEALTH_FETCH_TIMEOUT", ""))
	if raw == "" {
		return 60 * time.Second
	}
	// Python 侧 env 读取为模块常量（float 秒）；解析失败按缺省。
	if f, err := strconv.ParseFloat(raw, 64); err == nil && f > 0 {
		return time.Duration(f * float64(time.Second))
	}
	return 60 * time.Second
}

// readEAHealth 对齐 mount_health.read_ea_health。
func (s *Service) readEAHealth(ctx context.Context, q Querier, realmID *int64) *Obj {
	raw, err := s.realmConfig(ctx, q, "emby_managed_mounts_health", realmID, "")
	if err != nil || strings.TrimSpace(raw) == "" {
		return NewObj().Set("ok", false).Set("checked_at", nil).Set("error", "").Set("mounts", []any{})
	}
	var data any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		return NewObj().Set("ok", false).Set("checked_at", nil).Set("error", "快照无法解析").Set("mounts", []any{})
	}
	m, ok := data.(map[string]any)
	if !ok {
		return NewObj().Set("ok", false).Set("checked_at", nil).Set("error", "快照格式不对").Set("mounts", []any{})
	}
	out := NewObj()
	for _, k := range sortedKeysAny(m) {
		out.Set(k, m[k])
	}
	if _, ok := m["mounts"]; !ok {
		out.Set("mounts", []any{})
	}
	return out
}

// ReadEAHealth 是 readEAHealth 的导出面（biz 管理端 S5b 的
// GET /api/admin/emby/servers 要读同一份快照，口径只许一套）。
func (s *Service) ReadEAHealth(ctx context.Context, q Querier, realmID *int64) *Obj {
	return s.readEAHealth(ctx, q, realmID)
}

// writeEAHealth 对齐 mount_health.write_ea_health。payload 用
// 有序 Obj：Python 侧 dict 构造序为 ok/checked_at/error/
// playback_node/mounts，落库字符串逐字对齐。
func (s *Service) writeEAHealth(ctx context.Context, q Querier, payload *Obj, realmID *int64) error {
	text := pyJSONDumps(payload)
	return s.setRealmConfig(ctx, q, "emby_managed_mounts_health", text, realmID, "EA 视角的挂载体检结果")
}

// RefreshMountHealth 对齐 mount_health.refresh_mount_health。
func (s *Service) RefreshMountHealth(ctx context.Context, q Querier, baseURL string, realmID *int64) (*Obj, error) {
	rid := realmID
	if rid == nil {
		active, err := s.activeRealmID(ctx, q)
		if err != nil {
			return nil, err
		}
		rid = &active
	}
	res := s.nodeGetEA(ctx, baseURL, s.eaFetchTimeout())
	if res.OK {
		data := res.Data
		payload := NewObj().
			Set("ok", true).
			Set("checked_at", data["checked_at"]).
			Set("error", "").
			Set("playback_node", data["playback_node"]).
			Set("mounts", anyOr(data["mounts"], []any{}))
		if err := s.writeEAHealth(ctx, q, payload, rid); err != nil {
			return nil, err
		}
		return NewObj().
			Set("ok", true).
			Set("checked_at", data["checked_at"]).
			Set("total", data["total"]).
			Set("failed_count", data["failed_count"]).
			Set("unreachable", anyOr(data["unreachable"], []any{})), nil
	}
	previous := s.readEAHealth(ctx, q, rid)
	errText := res.Error
	if errText == "" {
		errText = "EA 体检失败"
	}
	if len([]rune(errText)) > 300 {
		errText = string([]rune(errText)[:300])
	}
	prevChecked, _ := previous.Get("checked_at")
	prevNode, _ := previous.Get("playback_node")
	prevMounts, _ := previous.Get("mounts")
	payload := NewObj().
		Set("ok", false).
		Set("checked_at", prevChecked).
		Set("error", errText).
		Set("playback_node", prevNode).
		Set("mounts", anyOr(prevMounts, []any{}))
	if err := s.writeEAHealth(ctx, q, payload, rid); err != nil {
		return nil, err
	}
	return NewObj().
		Set("ok", false).
		Set("error", errText).
		Set("checked_at", prevChecked), nil
}

func anyOr(v any, def any) any {
	if v == nil {
		return def
	}
	return v
}

// sortedKeysAny 返回 map 键的字典序（readEAHealth 的 dict 重组用；
// Python dict 保持 JSON 原序，Go 侧以键序近似——快照键序不进对拍
// 响应面，仅内部传递）。
func sortedKeysAny(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	return keys
}

// pyJSONDumps 对齐 json.dumps(ensure_ascii=False) 的落库形态
// （默认分隔符 ", " 与 ": "）。
func pyJSONDumps(v any) string {
	return pyJSONDumpsValue(v)
}

func pyJSONDumpsValue(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		if t {
			return "true"
		}
		return "false"
	case string:
		return pyJSONString(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case int:
		return strconv.Itoa(t)
	case float64:
		return PyFloat(t).Raw
	case json.Number:
		return t.String()
	case map[string]any:
		parts := make([]string, 0, len(t))
		for _, k := range sortedKeysAny(t) {
			parts = append(parts, pyJSONString(k)+": "+pyJSONDumpsValue(t[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case *Obj:
		parts := make([]string, 0, len(t.Keys))
		for _, k := range t.Keys {
			parts = append(parts, pyJSONString(k)+": "+pyJSONDumpsValue(t.Vals[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		parts := make([]string, len(t))
		for i, e := range t {
			parts[i] = pyJSONDumpsValue(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case []string:
		parts := make([]string, len(t))
		for i, e := range t {
			parts[i] = pyJSONString(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return pyJSONString(fmt.Sprint(v))
}

// pyJSONString 对齐 json.dumps(str, ensure_ascii=False)：转义引号、
// 反斜杠与控制字符，不转义非 ASCII。
func pyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString("\\\"")
		case '\\':
			b.WriteString("\\\\")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		case '\b':
			b.WriteString("\\b")
		case '\f':
			b.WriteString("\\f")
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, "\\u%04x", r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
