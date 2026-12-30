package webauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
)

// 图片鉴权 HttpOnly Cookie（2026-12-30 治本：图片 URL 去 api_key）。
//
// 网页端 <img> 请求同源 /emby/Items/*/Images/* 时，浏览器自动携带本 Cookie；
// 服务端把它当成与 api_key / X-Emby-Token 同等的一把网页专用 Emby 令牌
// （值就是账号卡下发的 aetrix-web-portal 令牌明文）。这样网页端图片 URL
// 不再拼 api_key，公开库图片全站共享同一份 Cloudflare 边缘缓存。
//
// 约束：Host-only（不设 Domain）、HttpOnly、SameSite=Lax、Path=/emby
// （只随 Emby 协议面请求发送，不发给 /api/*）、HTTPS 时加 Secure。
const (
	// ImageCookieName 是图片鉴权 Cookie 名。
	ImageCookieName = "aetrix_img_token"
	// ImageCookiePath 仅在 /emby 前缀下发送（覆盖 /emby/Items/*/Images/*
	// 与 /emby/Persons/*/Images/*）。
	ImageCookiePath = "/emby"
)

// IsHTTPSRequest 判断原始请求是不是 HTTPS（决定 Cookie 是否带 Secure）。
// 生产在 Cloudflare / 反向代理之后：优先看 r.TLS，其次 X-Forwarded-Proto，
// 最后看 Cloudflare 固定加的 CF-Visitor（{"scheme":"https"}）。
func IsHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(r.URL.Scheme), "https") {
		return true
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		first := strings.TrimSpace(strings.Split(p, ",")[0])
		if strings.EqualFold(first, "https") {
			return true
		}
	}
	if v := r.Header.Get("CF-Visitor"); v != "" && strings.Contains(strings.ToLower(v), "https") {
		return true
	}
	return false
}

// ImageCookieToken 取请求里的图片鉴权 Cookie 值（去首尾空白，缺失回空串）。
func ImageCookieToken(r *http.Request) string {
	if r == nil {
		return ""
	}
	c, err := r.Cookie(ImageCookieName)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(c.Value)
}

// SetImageCookie 下发/覆盖图片鉴权 Cookie。maxAgeSeconds <= 0 时按会话
// Cookie（不带 Max-Age）。
func SetImageCookie(w http.ResponseWriter, r *http.Request, token string, maxAgeSeconds int64) {
	if w == nil || token == "" {
		return
	}
	c := &http.Cookie{
		Name:     ImageCookieName,
		Value:    token,
		Path:     ImageCookiePath,
		HttpOnly: true,
		Secure:   IsHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	}
	if maxAgeSeconds > 0 {
		c.MaxAge = int(maxAgeSeconds)
	}
	http.SetCookie(w, c)
}

// ClearImageCookie 过期清除图片鉴权 Cookie（登出 / 改密 / 吊销 / 切换账号 /
// 失效 Cookie 被服务端识别时调用）。属性与 SetImageCookie 一致，确保浏览器
// 按同 Path 精确覆盖。
func ClearImageCookie(w http.ResponseWriter, r *http.Request) {
	if w == nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     ImageCookieName,
		Value:    "",
		Path:     ImageCookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   IsHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// WebPortalTokenPlaintext 由 SECRET_KEY 确定性地派生「门户网页专用令牌」
// 明文：HMAC-SHA256(secret, "aetrix-web-portal:<userID>:<rowID>") 取前 20 字节
// 转 40 位小写 hex（与旧 secrets.token_hex(20) 同形状）。
//
// 为什么要可复算：emby_api_tokens.token 只存 SHA256 摘要，多端读账号卡时
// 要「已有未吊销、剩余有效期 >24h 的门户令牌就直接复用返回同一把」，
// 必须能由 (userID, rowID) 重新算出当时签发的那把明文；把 rowID 放进
// 派生输入保证每次轮换（新行新 id）得到全新令牌，无 SECRET_KEY 不可预测。
func WebPortalTokenPlaintext(secret []byte, userID, rowID int64) string {
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "aetrix-web-portal:%d:%d", userID, rowID)
	sum := mac.Sum(nil)
	return hex.EncodeToString(sum[:20])
}
