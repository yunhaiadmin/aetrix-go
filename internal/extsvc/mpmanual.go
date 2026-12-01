package extsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 本文件移植 cedar backend/mp_manual.py：MP 手动通道唯一实现
// （配置解析 + MpClient + 门面供函数）。token 只进 X-API-Key
// 请求头，绝不进日志与异常文本；凭据未配响亮失败。

// MPFillDefaults 对齐 MP_FILL_CONFIG_DEFAULTS。
var MPFillDefaults = map[string]string{
	"mp_download_base":               "",
	"mp_download_token":              "",
	"mp_episode_fill_enabled":        "false",
	"mp_episode_fill_daily_cap":      "10",
	"mp_episode_fill_cooldown_hours": "24",
}

// MPFillKeys 配置家族键序（与 Python dict 声明序一致）。
var MPFillKeys = []string{
	"mp_download_base", "mp_download_token", "mp_episode_fill_enabled",
	"mp_episode_fill_daily_cap", "mp_episode_fill_cooldown_hours",
}

// ConfigSource 配置读取口（store.get_values 语义：行在用行值，
// 缺行用 defaults，env 摘面板开关叠加由实现方负责）。
type ConfigSource interface {
	GetValues(ctx context.Context, keys []string, defaults map[string]string) map[string]string
}

// MPFillConfig 类型化的补集通道生效配置。
type MPFillConfig struct {
	Base          string
	Token         string
	Enabled       bool
	DailyCap      int64
	CooldownHours int64
}

// MPFillConfigPayload 对齐 mp_manual.mp_fill_config_payload。
func MPFillConfigPayload(ctx context.Context, src ConfigSource) MPFillConfig {
	raw := src.GetValues(ctx, MPFillKeys, MPFillDefaults)
	cfg := MPFillConfig{DailyCap: 10, CooldownHours: 24}
	cfg.Base = raw["mp_download_base"]
	cfg.Token = raw["mp_download_token"]
	cfg.Enabled = strings.ToLower(strings.TrimSpace(raw["mp_episode_fill_enabled"])) == "true"
	if n, err := strconv.ParseInt(strings.TrimSpace(raw["mp_episode_fill_daily_cap"]), 10, 64); err == nil {
		cfg.DailyCap = n
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(raw["mp_episode_fill_cooldown_hours"]), 10, 64); err == nil {
		cfg.CooldownHours = n
	}
	return cfg
}

// MissingCredential 对齐 mp_manual.missing_credential（先 token 后 base）。
func (c MPFillConfig) MissingCredential() string {
	if strings.TrimSpace(c.Token) == "" {
		return "token"
	}
	if strings.TrimSpace(c.Base) == "" {
		return "base"
	}
	return ""
}

// MpError 对齐 mp_manual.MpError。
type MpError struct{ Msg string }

func (e *MpError) Error() string { return e.Msg }

// MpClient 对齐 mp_manual.MpClient（三个已实证端点）。
type MpClient struct {
	Base    string
	Token   string
	Client  *http.Client
	Timeout time.Duration
}

// NewMpClient 构造客户端（默认 30 秒超时）。
func NewMpClient(baseURL, token string) *MpClient {
	return &MpClient{
		Base:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Token:   token,
		Timeout: 30 * time.Second,
	}
}

func (c *MpClient) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: c.Timeout}
}

func (c *MpClient) request(ctx context.Context, method, path string, query url.Values, jsonBody any) (any, error) {
	if c.Base == "" {
		return nil, &MpError{Msg: "MP 地址未配置"}
	}
	var body io.Reader
	if jsonBody != nil {
		raw, err := json.Marshal(jsonBody)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	u := c.Base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, &MpError{Msg: fmt.Sprintf("MP 请求失败：%T", err)}
	}
	req.Header.Set("X-API-Key", c.Token)
	if jsonBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		// 异常文本只带类型名（凭据不进异常文本，与 Python 口径一致：
		// MpError(f"MP 请求失败：{type(exc).__name__}")）。
		return nil, &MpError{Msg: fmt.Sprintf("MP 请求失败：%T", err)}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode >= 400 {
		return nil, &MpError{Msg: fmt.Sprintf("MP HTTP %d", resp.StatusCode)}
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return nil, &MpError{Msg: "MP 响应非 JSON"}
	}
	if ok, _ := payload["success"].(bool); !ok {
		msg, _ := payload["message"].(string)
		if len([]rune(msg)) > 120 {
			msg = string([]rune(msg)[:120])
		}
		if msg != "" {
			return nil, &MpError{Msg: "MP 返回失败：" + msg}
		}
		return nil, &MpError{Msg: "MP 返回失败"}
	}
	return payload["data"], nil
}

// GetMedia 对齐 MpClient.get_media。
func (c *MpClient) GetMedia(ctx context.Context, tmdbID int64) (map[string]any, error) {
	q := url.Values{"type_name": {"电视剧"}, "media_source": {"themoviedb"}}
	data, err := c.request(ctx, http.MethodGet, fmt.Sprintf("/api/v1/media/%d", tmdbID), q, nil)
	if err != nil {
		return nil, err
	}
	if m, ok := data.(map[string]any); ok {
		return m, nil
	}
	return nil, nil
}

// SearchTitle 对齐 MpClient.search_title。
func (c *MpClient) SearchTitle(ctx context.Context, keyword string) ([]any, error) {
	q := url.Values{"keyword": {keyword}}
	data, err := c.request(ctx, http.MethodGet, "/api/v1/search/title", q, nil)
	if err != nil {
		return nil, err
	}
	if arr, ok := data.([]any); ok {
		return arr, nil
	}
	return []any{}, nil
}

// StartDownload 对齐 MpClient.start_download。
func (c *MpClient) StartDownload(ctx context.Context, mediaIn, torrentIn map[string]any) (string, error) {
	data, err := c.request(ctx, http.MethodPost, "/api/v1/download/", nil,
		map[string]any{"media_in": mediaIn, "torrent_in": torrentIn})
	if err != nil {
		return "", err
	}
	if m, ok := data.(map[string]any); ok {
		if v, present := m["download_id"]; present && v != nil {
			switch t := v.(type) {
			case string:
				return t, nil
			case float64:
				return strconv.FormatFloat(t, 'f', -1, 64), nil
			default:
				return fmt.Sprintf("%v", t), nil
			}
		}
	}
	return "", nil
}

// configuredClient 对齐 mp_manual._configured_client。
func configuredClient(ctx context.Context, src ConfigSource) (*MpClient, error) {
	cfg := MPFillConfigPayload(ctx, src)
	switch cfg.MissingCredential() {
	case "token":
		return nil, &MpError{Msg: "MP 手动通道未配置 token"}
	case "base":
		return nil, &MpError{Msg: "MP 手动通道未配置地址"}
	}
	return NewMpClient(cfg.Base, cfg.Token), nil
}

// MpManualMedia 对齐 mp_manual.media（ctx.core.mp_manual.media 转调）。
func MpManualMedia(ctx context.Context, src ConfigSource, tmdbID int64) (map[string]any, error) {
	client, err := configuredClient(ctx, src)
	if err != nil {
		return nil, err
	}
	return client.GetMedia(ctx, tmdbID)
}

// MpManualSearchTitle 对齐 mp_manual.search_title。
func MpManualSearchTitle(ctx context.Context, src ConfigSource, keyword string) ([]any, error) {
	client, err := configuredClient(ctx, src)
	if err != nil {
		return nil, err
	}
	return client.SearchTitle(ctx, keyword)
}

// MpManualStartDownload 对齐 mp_manual.start_download。
func MpManualStartDownload(ctx context.Context, src ConfigSource, mediaIn, torrentIn map[string]any) (string, error) {
	client, err := configuredClient(ctx, src)
	if err != nil {
		return "", err
	}
	return client.StartDownload(ctx, mediaIn, torrentIn)
}
