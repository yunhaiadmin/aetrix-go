package httpx

import (
	"net/http"
	"strings"
)

// Bearer 提取的三种既有口径（批 13a 合一，语义逐项保留）：
//   - BearerToken：scheme 不分大小写、param 原样不去空白（biz）；
//   - BearerTokenTrimmed：同上但 param 去空白、缺失回 ""（readapi）；
//   - BearerReplaceAll：去掉全部 "Bearer " 子串后去空白
//     （biz embyUser / readapi authenticateMixed 的 Python 口径）。
//
// biz ws.go 的 ReplaceAll(..., "Bearer", "")（无尾空格）语义不同
// （会删 token 中间的 Bearer 子串），未并入、原地保留。

func BearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return "", false
	}
	scheme, param, found := strings.Cut(h, " ")
	if !found || !strings.EqualFold(scheme, "bearer") {
		return "", false
	}
	return param, true
}

func BearerTokenTrimmed(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return ""
	}
	scheme, rest, ok := strings.Cut(auth, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(rest)
}

func BearerReplaceAll(r *http.Request) string {
	return strings.TrimSpace(strings.ReplaceAll(r.Header.Get("Authorization"), "Bearer ", ""))
}
