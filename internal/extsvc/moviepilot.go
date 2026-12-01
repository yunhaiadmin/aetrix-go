// Package extsvc 是外部服务客户端的 Go 形态（第 6 步 S3）：
// MoviePilot（只用 X-API-Key，2026-11-29 用户亲令，绝不移植用户名/
// 密码换 JWT 的旧路径）与 qBittorrent。文案、超时与重试口径逐字
// 对齐 cedar backend/moviepilot.py 与 backend/qbittorrent.py。
package extsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// MPNoTokenMessage / MPBadTokenMessage 对齐 moviepilot.py 常量。
const (
	MPNoTokenMessage  = "没有填写 API 密钥（MoviePilot「设定 → 系统」里的 API_TOKEN）"
	MPBadTokenMessage = "API 密钥不对（在 MoviePilot 的「设定 → 系统」里看 API_TOKEN）"
)

const (
	mpDefaultTimeout      = 15 * time.Second
	mpSubscribeTimeout    = 60 * time.Second
	mpSubscribeRetryDelay = 3 * time.Second
)

// MPTypes 求片类型 → MoviePilot 的 MediaType 取值（认不出回空串）。
var mpTypes = map[string]string{
	"movie": "电影",
	"tv":    "电视剧",
	"电影":    "电影",
	"电视剧":   "电视剧",
}

// MPMediaType 对齐 moviepilot.media_type。
func MPMediaType(raw string) string {
	return mpTypes[strings.ToLower(strings.TrimSpace(raw))]
}

func mpBase(url string) string {
	return strings.TrimRight(strings.TrimSpace(url), "/")
}

// httpOutcome 一次 HTTP 尝试的结果分类（对齐 httpx 的异常分档：
// 连接阶段失败与读/写超时在 subscribe 的重试口径里不同）。
type httpOutcome struct {
	resp *http.Response
	body []byte
	// err 非空时为传输层失败；dialFailed 表示连接没建起来
	// （httpx ConnectError 一档，不重试）；timeout 表示已连接后
	// 的读/写超时（httpx ReadTimeout/WriteTimeout 一档）。
	err        error
	dialFailed bool
	timeout    bool
}

func doHTTP(ctx context.Context, client *http.Client, req *http.Request) httpOutcome {
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		out := httpOutcome{err: err}
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			out.dialFailed = true
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			out.timeout = true
		}
		if errors.Is(err, context.DeadlineExceeded) {
			out.timeout = true
		}
		return out
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	return httpOutcome{resp: resp, body: body}
}

func mpClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout}
}

// MPCheckResult check_api_key / probe 的回执形状。
type MPCheckResult struct {
	OK      bool
	Message string
}

// MPCheckAPIKey 对齐 moviepilot.check_api_key（GET /api/v1/user/current）。
func MPCheckAPIKey(ctx context.Context, baseURL, apiKey string, timeout time.Duration) MPCheckResult {
	if apiKey == "" {
		return MPCheckResult{OK: false, Message: MPNoTokenMessage}
	}
	if timeout <= 0 {
		timeout = mpDefaultTimeout
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		mpBase(baseURL)+"/api/v1/user/current", nil)
	if err != nil {
		return MPCheckResult{OK: false, Message: fmt.Sprintf("无法连接 MoviePilot: %v", err)}
	}
	req.Header.Set("X-Api-Key", apiKey)
	out := doHTTP(ctx, mpClient(timeout), req)
	if out.err != nil {
		return MPCheckResult{OK: false, Message: fmt.Sprintf("无法连接 MoviePilot: %v", out.err)}
	}
	if out.resp.StatusCode == 401 || out.resp.StatusCode == 403 {
		return MPCheckResult{OK: false, Message: MPBadTokenMessage}
	}
	if out.resp.StatusCode >= 400 {
		return MPCheckResult{OK: false, Message: fmt.Sprintf("MoviePilot 返回 HTTP %d", out.resp.StatusCode)}
	}
	return MPCheckResult{OK: true, Message: ""}
}

// MPProbeResult 对齐 moviepilot.probe 的返回 dict。
type MPProbeResult struct {
	OK             bool
	Message        string
	CanQuery       bool
	CanSubscribe   bool
	SubscribeCount *int64
	Version        string
}

// MPProbe 对齐 moviepilot.probe（只走 check_api_key 轻端点）。
func MPProbe(ctx context.Context, baseURL, apiToken string, timeout time.Duration) MPProbeResult {
	if strings.TrimSpace(apiToken) == "" {
		return MPProbeResult{OK: false, Message: MPNoTokenMessage, Version: ""}
	}
	checked := MPCheckAPIKey(ctx, mpBase(baseURL), apiToken, timeout)
	if !checked.OK {
		msg := checked.Message
		if msg == "" {
			msg = "API 密钥不可用"
		}
		return MPProbeResult{OK: false, Message: msg, Version: ""}
	}
	return MPProbeResult{
		OK: true, Message: "API 密钥可用，可查订阅也可提交订阅",
		CanQuery: true, CanSubscribe: true, Version: "",
	}
}

// MPSubscribeResult 对齐 moviepilot.subscribe 的返回 dict。
type MPSubscribeResult struct {
	OK      bool
	Message string
	ID      any
}

func mpSubscribeOnce(ctx context.Context, baseURL, apiToken string, payload map[string]any, timeout time.Duration) (MPSubscribeResult, *httpOutcome) {
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		mpBase(baseURL)+"/api/v1/subscribe/", bytes.NewReader(raw))
	if err != nil {
		out := &httpOutcome{err: err, dialFailed: true}
		return MPSubscribeResult{}, out
	}
	req.Header.Set("X-Api-Key", apiToken)
	req.Header.Set("Content-Type", "application/json")
	out := doHTTP(ctx, mpClient(timeout), req)
	if out.err != nil {
		return MPSubscribeResult{}, &out
	}
	if out.resp.StatusCode == 401 || out.resp.StatusCode == 403 {
		return MPSubscribeResult{OK: false, Message: MPBadTokenMessage}, nil
	}
	if out.resp.StatusCode >= 400 {
		return MPSubscribeResult{OK: false, Message: fmt.Sprintf("MoviePilot 返回 HTTP %d", out.resp.StatusCode)}, nil
	}
	var body map[string]any
	if err := json.Unmarshal(out.body, &body); err != nil || body == nil {
		return MPSubscribeResult{OK: false, Message: "MoviePilot 返回的不是 JSON"}, nil
	}
	if _, has := body["success"]; has {
		ok, _ := body["success"].(bool)
		msg, _ := body["message"].(string)
		if msg == "" {
			if ok {
				msg = "订阅已提交"
			} else {
				msg = "MoviePilot 未能创建订阅"
			}
		}
		var id any
		if data, isMap := body["data"].(map[string]any); isMap {
			id = data["id"]
		}
		return MPSubscribeResult{OK: ok, Message: msg, ID: id}, nil
	}
	return MPSubscribeResult{OK: true, Message: "订阅已提交", ID: nil}, nil
}

// MPSubscribe 对齐 moviepilot.subscribe：60 秒超时、读/写超时后
// 等 3 秒原样重试一次、连接错误不重试。
func MPSubscribe(ctx context.Context, baseURL string, apiToken string, name string, year *string, mtype string, season *int, savePath string, timeout time.Duration) MPSubscribeResult {
	if strings.TrimSpace(apiToken) == "" {
		return MPSubscribeResult{OK: false, Message: MPNoTokenMessage}
	}
	if timeout <= 0 {
		timeout = mpSubscribeTimeout
	}
	payload := map[string]any{"name": name}
	if year != nil && *year != "" {
		payload["year"] = *year
	}
	if mtype != "" {
		payload["type"] = mtype
	}
	if season != nil {
		payload["season"] = *season
	}
	if savePath != "" {
		payload["save_path"] = savePath
	}
	res, out := mpSubscribeOnce(ctx, baseURL, apiToken, payload, timeout)
	if out == nil {
		return res
	}
	if out.timeout && !out.dialFailed {
		// 读/写超时：等 3 秒原样重试一次（MP exist_ok 幂等）。
		select {
		case <-ctx.Done():
		case <-time.After(mpSubscribeRetryDelay):
		}
		res2, out2 := mpSubscribeOnce(ctx, baseURL, apiToken, payload, timeout)
		if out2 == nil {
			return res2
		}
		if out2.timeout || errors.Is(out2.err, context.DeadlineExceeded) {
			return MPSubscribeResult{OK: false, Message: "提交订阅两次都超时，MoviePilot 可能仍在处理；请先到 MoviePilot 的订阅列表确认这条是否已建成，不要重复提交"}
		}
		return MPSubscribeResult{OK: false, Message: fmt.Sprintf("提交订阅时无法连接 MoviePilot: %v", out2.err)}
	}
	return MPSubscribeResult{OK: false, Message: fmt.Sprintf("提交订阅时无法连接 MoviePilot: %v", out.err)}
}
