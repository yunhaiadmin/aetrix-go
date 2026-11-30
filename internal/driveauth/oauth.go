package driveauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// parseFloat64 是 strconv.ParseFloat 的薄封装（供包内 env 解析共用）。
func parseFloat64(s string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(s), 64)
}

// AuthError 对应 drive_changes.DriveAuthError：个人盘凭据失败的
// 显式错误，禁止静默回退 SA 池（回退会查错盘）。
type AuthError struct{ Msg string }

func (e *AuthError) Error() string { return e.Msg }

// IsPersonalDriveKey 对应 drive_changes._is_personal_drive_key：
// 个人盘 key 形如 "myDrive:<remote 名>"。
func IsPersonalDriveKey(driveID string) bool {
	return strings.HasPrefix(driveID, "myDrive:")
}

// ------------------------------------------------------- rclone.conf 解析

// rcloneConf 是 rclone.conf 的最小 INI 视图（configparser 口径：
// 段名保真、键名小写、无插值、;/# 注释）。
type rcloneConf struct {
	order []string
	data  map[string]map[string]string
}

func (c *rcloneConf) sectionNames() []string { return c.order }

func (c *rcloneConf) section(name string) map[string]string {
	if c == nil {
		return nil
	}
	return c.data[name]
}

// parseRcloneConf 读并解析 rclone.conf；文件不存在回 error。
func parseRcloneConf(path string) (*rcloneConf, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	conf := &rcloneConf{data: map[string]map[string]string{}}
	current := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			current = strings.TrimSpace(line[1 : len(line)-1])
			if _, ok := conf.data[current]; !ok {
				conf.data[current] = map[string]string{}
				conf.order = append(conf.order, current)
			}
			continue
		}
		if current == "" {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			key, value, found = strings.Cut(line, ":")
			if !found {
				continue
			}
		}
		conf.data[current][strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	return conf, nil
}

// ------------------------------------------------------------- 个人盘 OAuth

// oauthRefreshMarginSec 对应 drive_changes
// .OAUTH_TOKEN_REFRESH_MARGIN_SEC（300 秒）。
const oauthRefreshMarginSec = 300

// oauthConf 是 _oauth_conf_for_remote 的产出。
type oauthConf struct {
	clientID     string
	clientSecret string
	tokenJSON    map[string]any
}

// oauthConfForRemote 对应 drive_changes._oauth_conf_for_remote：从
// rclone.conf 读 remote 的 OAuth 段；缺文件/缺段/缺字段回 nil。
// 凭据值永不进日志。
func (p *Pool) oauthConfForRemote(remote string) *oauthConf {
	conf, err := parseRcloneConf(p.cfg.RcloneConf)
	if err != nil {
		return nil
	}
	sec := conf.section(remote)
	if sec == nil {
		return nil
	}
	clientID := strings.TrimSpace(sec["client_id"])
	clientSecret := strings.TrimSpace(sec["client_secret"])
	tokenRaw := strings.TrimSpace(sec["token"])
	if clientID == "" || clientSecret == "" || tokenRaw == "" {
		return nil
	}
	var tokenJSON map[string]any
	if err := json.Unmarshal([]byte(tokenRaw), &tokenJSON); err != nil || tokenJSON == nil {
		return nil
	}
	return &oauthConf{clientID: clientID, clientSecret: clientSecret, tokenJSON: tokenJSON}
}

// oauthTokenForRemote 对应 drive_changes._oauth_token_for_remote：
// 该 remote 自己的 OAuth access_token。优先复用 conf 里未过期
// （留 300 秒余量）的 access_token，过期走 refresh_token 刷新；
// 刷新结果只做进程内缓存，不写回 rclone.conf。任何失败抛
// AuthError，不回退 SA 池。
func (p *Pool) oauthTokenForRemote(ctx context.Context, remote string, forceRefresh bool) (string, error) {
	now := p.cfg.WallNow()
	if !forceRefresh {
		p.oauthMu.Lock()
		cached, ok := p.oauthCache[remote]
		p.oauthMu.Unlock()
		if ok && cached.expire.After(now.Add(oauthRefreshMarginSec*time.Second)) {
			return cached.token, nil
		}
	}
	conf := p.oauthConfForRemote(remote)
	if conf == nil {
		return "", &AuthError{Msg: fmt.Sprintf(
			"个人盘 remote '%s' 在 rclone.conf 中缺 OAuth 配置(client_id/client_secret/token)", remote)}
	}
	accessToken, _ := conf.tokenJSON["access_token"].(string)
	if !forceRefresh && accessToken != "" {
		if expText, _ := conf.tokenJSON["expiry"].(string); expText != "" {
			if exp, err := time.Parse(time.RFC3339, expText); err == nil {
				if exp.After(now.Add(oauthRefreshMarginSec * time.Second)) {
					return accessToken, nil
				}
			}
		}
	}
	refreshToken, _ := conf.tokenJSON["refresh_token"].(string)
	if refreshToken == "" {
		return "", &AuthError{Msg: fmt.Sprintf(
			"个人盘 remote '%s' 的 OAuth token 缺 refresh_token，无法刷新", remote)}
	}
	// double-checked：真正刷新前在锁内再查一次缓存（Python R33
	// P3-6：避免缓存 miss 时多线程各刷一次打爆刷新配额）。
	if !forceRefresh {
		p.oauthMu.Lock()
		cached, ok := p.oauthCache[remote]
		p.oauthMu.Unlock()
		if ok && cached.expire.After(p.cfg.WallNow().Add(oauthRefreshMarginSec*time.Second)) {
			return cached.token, nil
		}
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {conf.clientID},
		"client_secret": {conf.clientSecret},
		"refresh_token": {refreshToken},
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		p.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", &AuthError{Msg: fmt.Sprintf("个人盘 remote '%s' OAuth 刷新失败: %v", remote, err)}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", &AuthError{Msg: fmt.Sprintf("个人盘 remote '%s' OAuth 刷新失败: %v", remote, err)}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &AuthError{Msg: fmt.Sprintf("个人盘 remote '%s' OAuth 刷新失败: HTTP %d", remote, resp.StatusCode)}
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", &AuthError{Msg: fmt.Sprintf("个人盘 remote '%s' OAuth 刷新失败: %v", remote, err)}
	}
	if tr.AccessToken == "" {
		return "", &AuthError{Msg: fmt.Sprintf("个人盘 remote '%s' OAuth 刷新返回空 access_token", remote)}
	}
	expiresIn := tr.ExpiresIn
	if expiresIn == 0 {
		expiresIn = 3600
	}
	p.oauthMu.Lock()
	p.oauthCache[remote] = oauthEntry{token: tr.AccessToken, expire: now.Add(time.Duration(expiresIn) * time.Second)}
	p.oauthMu.Unlock()
	return tr.AccessToken, nil
}

// ------------------------------------------------------------- 按盘取凭据

// TokenForDrive 对应 drive_changes.get_token_for_drive——全项目
// 唯一入口（横切只许这一套）：
//   - myDrive:<remote>：该 remote 自身的 OAuth 凭据，失败抛
//     AuthError，不回退 SA 池；
//   - 共享盘：SA 轮换（getToken 口径）；force_refresh 对 SA 路径
//     等价于再轮换一次。无可用凭据回 ("", nil)。
func (p *Pool) TokenForDrive(ctx context.Context, driveID string, forceRefresh bool) (string, error) {
	if IsPersonalDriveKey(driveID) {
		return p.oauthTokenForRemote(ctx, strings.TrimPrefix(driveID, "myDrive:"), forceRefresh)
	}
	return p.getToken(ctx), nil
}

// getToken 对应 drive_changes._get_token：轮换 SA 取 token，最多试
// min(3, SA 文件数) 次（无文件时试 1 次）。
func (p *Pool) getToken(ctx context.Context) string {
	files := p.DiscoverSAFiles()
	tries := len(files)
	if tries > 3 {
		tries = 3
	}
	if tries < 1 {
		tries = 1
	}
	for i := 0; i < tries; i++ {
		sa := p.NextSA()
		if sa == nil {
			continue
		}
		if token := p.MintSAToken(ctx, sa, 60); token != "" {
			return token
		}
	}
	return ""
}

// ErrDriveAuth 是 AuthError 的别名导出（供调用方 errors.As 判型）。
var ErrDriveAuth = errors.New("driveauth: auth error")
