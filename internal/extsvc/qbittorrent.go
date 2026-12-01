package extsvc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

const qbDefaultTimeout = 15 * time.Second

var qbDNSHints = []string{
	"name or service not known",
	"nodename nor servname",
	"getaddrinfo failed",
	"name does not resolve",
	"temporary failure in name resolution",
}

// qbNetworkErrorHint 对齐 qbittorrent._network_error_hint（顺序：
// 先 ConnectTimeout，再 ConnectError，再其余超时）。
func qbNetworkErrorHint(err error) string {
	text := strings.ToLower(err.Error())
	var opErr *net.OpError
	isDial := errors.As(err, &opErr) && opErr.Op == "dial"
	var netErr net.Error
	isTimeout := errors.As(err, &netErr) && netErr.Timeout()
	if isDial && isTimeout {
		return "连接 qBittorrent 超时：目标地址长时间无响应。排查：1) 地址和端口是否正确 2) 服务器防火墙/安全组是否放行该端口 3) 是否在用公网地址访问内网服务"
	}
	if isDial {
		if strings.Contains(text, "refused") {
			return "连不上 qBittorrent：目标地址拒绝连接。排查：1) qBittorrent 是否正在运行 2) 地址和端口是否正确 3) qB 的 Web UI 是否已启用（qB「选项 → Web UI」）"
		}
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			return "域名解析失败：请检查地址中的域名/IP 是否写对"
		}
		if strings.Contains(text, "ssl") || strings.Contains(text, "certificate") ||
			strings.Contains(text, "wrong version number") {
			return "HTTPS 握手失败：对面可能没开 HTTPS。排查：地址改成 http:// 再试，或在 qB「选项 → Web UI」里启用 HTTPS"
		}
		for _, h := range qbDNSHints {
			if strings.Contains(text, h) {
				return "域名解析失败：请检查地址中的域名/IP 是否写对"
			}
		}
		return fmt.Sprintf("无法与 qBittorrent 建立连接：%v。排查：1) 地址和端口是否正确 2) 网络是否通 3) 防火墙是否放行", err)
	}
	var tlsErr *tls.RecordHeaderError
	var certErr *x509.CertificateInvalidError
	if errors.As(err, &tlsErr) || errors.As(err, &certErr) ||
		strings.Contains(text, "tls") || strings.Contains(text, "certificate") {
		if isTimeout {
			return "qBittorrent 响应超时：服务可能卡住或网络太慢。排查：1) qB 是否正常运行 2) 稍后重试"
		}
		return "HTTPS 握手失败：对面可能没开 HTTPS。排查：地址改成 http:// 再试，或在 qB「选项 → Web UI」里启用 HTTPS"
	}
	if isTimeout || errors.Is(err, context.DeadlineExceeded) {
		return "qBittorrent 响应超时：服务可能卡住或网络太慢。排查：1) qB 是否正常运行 2) 稍后重试"
	}
	return fmt.Sprintf("连接 qBittorrent 失败：%v", err)
}

// qbHTTPStatusHint 对齐 qbittorrent._http_status_hint。
func qbHTTPStatusHint(status int, action string) string {
	switch {
	case status == 401:
		return "qBittorrent 要求身份验证（HTTP 401）：可能是中间有反向代理加了认证，请检查代理配置，或确认地址直接指向 qBittorrent"
	case status == 404:
		return fmt.Sprintf("qBittorrent %s返回 404：地址路径不对（一般填到端口即可，如 http://192.168.1.10:8080），或 qB 的 Web UI 未启用", action)
	case status == 500 || status == 502 || status == 503 || status == 504:
		return fmt.Sprintf("qBittorrent/网关返回 HTTP %d：服务或反向代理异常，请检查 qB 是否正常运行", status)
	default:
		return fmt.Sprintf("qBittorrent %s返回 HTTP %d", action, status)
	}
}

func qbBase(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// QBResult qB 客户端统一回执。
type QBResult struct {
	OK           bool
	Message      string
	Version      string
	TorrentCount *int64
}

type qbSession struct {
	client *http.Client
	base   string
}

func newQBSession(timeout time.Duration) *qbSession {
	jar, _ := cookiejar.New(nil)
	return &qbSession{
		client: &http.Client{Timeout: timeout, Jar: jar},
	}
}

func qbSessionCookieValue(client *http.Client, base string) string {
	if client.Jar == nil {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	for _, c := range client.Jar.Cookies(u) {
		if c.Name == "SID" || strings.HasPrefix(c.Name, "QBT_SID") || strings.HasPrefix(c.Name, "SID_") {
			if c.Value != "" {
				return c.Value
			}
		}
	}
	return ""
}

// login 对齐 qbittorrent._login。
func (s *qbSession) login(ctx context.Context, baseURL, username, password string) QBResult {
	s.base = qbBase(baseURL)
	form := url.Values{"username": {username}, "password": {password}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.base+"/api/v2/auth/login", strings.NewReader(form.Encode()))
	if err != nil {
		return QBResult{OK: false, Message: fmt.Sprintf("qBittorrent 地址格式有误：%v，请检查是否多写了字符或端口不对", err)}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", s.base)
	resp, err := s.client.Do(req)
	if err != nil {
		return QBResult{OK: false, Message: qbNetworkErrorHint(err)}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	body := strings.TrimSpace(string(raw))
	if resp.StatusCode == 403 || strings.HasPrefix(strings.ToLower(body), "banned") {
		return QBResult{OK: false, Message: "qBittorrent 因多次登录失败已暂时封禁该 IP，请稍后再试"}
	}
	if resp.StatusCode >= 400 {
		return QBResult{OK: false, Message: qbHTTPStatusHint(resp.StatusCode, "登录")}
	}
	if strings.HasPrefix(strings.ToLower(body), "fails") {
		return QBResult{OK: false, Message: "qBittorrent 用户名或密码不对"}
	}
	if qbSessionCookieValue(s.client, s.base) == "" {
		return QBResult{OK: false, Message: "qBittorrent 没有返回会话 Cookie（对面可能不是 qBittorrent）。排查：1) 用浏览器打开该地址，确认是 qB 的 Web UI 登录页 2) 地址一般填到端口即可，不要带多余路径 3) 如经过反向代理，确认代理没有拦截或吃掉 Cookie"}
	}
	return QBResult{OK: true, Message: "登录成功"}
}

func (s *qbSession) get(ctx context.Context, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+path, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return resp.StatusCode, raw, nil
}

// QBVersion 对齐 qbittorrent.version。
func QBVersion(ctx context.Context, baseURL, username, password string, timeout time.Duration) QBResult {
	if qbBase(baseURL) == "" {
		return QBResult{OK: false, Message: "没有填写 qBittorrent 的地址"}
	}
	if username == "" {
		return QBResult{OK: false, Message: "没有填写 qBittorrent 的用户名"}
	}
	if timeout <= 0 {
		timeout = qbDefaultTimeout
	}
	s := newQBSession(timeout)
	auth := s.login(ctx, baseURL, username, password)
	if !auth.OK {
		return auth
	}
	status, raw, err := s.get(ctx, "/api/v2/app/version")
	if err != nil {
		return QBResult{OK: false, Message: qbNetworkErrorHint(err)}
	}
	if status >= 400 {
		return QBResult{OK: false, Message: qbHTTPStatusHint(status, "查询版本")}
	}
	version := strings.TrimSpace(string(raw))
	return QBResult{OK: true, Message: "已连接 qBittorrent " + version, Version: version}
}

// QBProbe 对齐 qbittorrent.probe（版本 + 当前任务数）。
func QBProbe(ctx context.Context, baseURL, username, password string, timeout time.Duration) QBResult {
	result := QBVersion(ctx, baseURL, username, password, timeout)
	if !result.OK {
		return result
	}
	if timeout <= 0 {
		timeout = qbDefaultTimeout
	}
	var torrents *int64
	s := newQBSession(timeout)
	if auth := s.login(ctx, baseURL, username, password); auth.OK {
		if status, raw, err := s.get(ctx, "/api/v2/torrents/info"); err == nil && status < 400 {
			var body []any
			if json.Unmarshal(raw, &body) == nil {
				n := int64(len(body))
				torrents = &n
			}
		}
	}
	msg := result.Message
	if torrents != nil {
		msg += fmt.Sprintf("（当前 %d 个任务）", *torrents)
	}
	return QBResult{OK: true, Message: msg, Version: result.Version, TorrentCount: torrents}
}

// QBAddTorrent 对齐 qbittorrent.add_torrent。
func QBAddTorrent(ctx context.Context, baseURL, username, password, link, savePath, category string, paused bool, timeout time.Duration) QBResult {
	link = strings.TrimSpace(link)
	if link == "" {
		return QBResult{OK: false, Message: "没有可提交的下载链接：请填写磁力链接或 .torrent 地址"}
	}
	if !strings.HasPrefix(link, "magnet:") && !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") {
		return QBResult{OK: false, Message: "下载链接必须是 magnet: 磁力链接或 http(s) 的 .torrent 地址"}
	}
	if qbBase(baseURL) == "" {
		return QBResult{OK: false, Message: "没有填写 qBittorrent 的地址"}
	}
	if timeout <= 0 {
		timeout = qbDefaultTimeout
	}
	form := url.Values{"urls": {link}}
	if savePath != "" {
		form.Set("savepath", savePath)
	}
	if category != "" {
		form.Set("category", category)
	}
	if paused {
		form.Set("paused", "true")
	}
	s := newQBSession(timeout)
	auth := s.login(ctx, baseURL, username, password)
	if !auth.OK {
		return auth
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.base+"/api/v2/torrents/add", strings.NewReader(form.Encode()))
	if err != nil {
		return QBResult{OK: false, Message: fmt.Sprintf("qBittorrent 地址格式有误：%v，请检查是否多写了字符或端口不对", err)}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return QBResult{OK: false, Message: qbNetworkErrorHint(err)}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return QBResult{OK: false, Message: qbHTTPStatusHint(resp.StatusCode, "提交下载任务")}
	}
	body := strings.TrimSpace(string(raw))
	if body != "" && !strings.HasPrefix(strings.ToLower(body), "ok") {
		trimmed := body
		if len([]rune(trimmed)) > 120 {
			trimmed = string([]rune(trimmed)[:120])
		}
		return QBResult{OK: false, Message: fmt.Sprintf("qBittorrent 未接受该链接：%s", trimmed)}
	}
	return QBResult{OK: true, Message: "已交给 qBittorrent 下载（可在 qB 里看进度）"}
}

// QBPickLink 对齐 qbittorrent.pick_link。
func QBPickLink(raw string) (string, bool) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "magnet:") || strings.HasPrefix(text, "http") {
		return text, true
	}
	idx := strings.Index(text, "magnet:?")
	if idx >= 0 {
		tail := text[idx:]
		if space := strings.Index(tail, " "); space >= 0 {
			return tail[:space], true
		}
		return tail, true
	}
	return "", false
}
