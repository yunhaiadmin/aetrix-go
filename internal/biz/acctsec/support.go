package acctsec

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// 本文件是账号安全域共用的小工具：响应写出（与 biz writeJSON /
// writeDetail / writeCodedError 逐字节同口径）、当前用户回调、
// Python 时间渲染与账号安全用到的哈希/截断助手。

func writeJSON(w http.ResponseWriter, status int, v any) { httpx.WriteJSON(w, status, v) }

// writeDetail 与 biz.writeDetail 同口径：401/422 套错误信封，
// 其余状态走 httpx（5xx 信封、其它 4xx 逐字节不变）。
func writeDetail(w http.ResponseWriter, status int, msg string) {
	switch status {
	case http.StatusUnauthorized:
		writeCodedError(w, status, httpx.CodeUnauthorized, msg)
	case http.StatusUnprocessableEntity:
		writeCodedError(w, status, httpx.CodeValidationFailed, msg)
	default:
		httpx.WriteDetail(w, status, msg)
	}
}

func writeCodedError(w http.ResponseWriter, status int, code, msg string) {
	httpx.WriteError(w, status, code, msg)
}

// currentUser 通过注入回调取 JWT 当前用户（biz currentFullUser）。
func (s *Service) currentUser(r *http.Request) (*User, *httpx.HTTPError) {
	return s.deps.CurrentUser(r.Context(), r)
}

// pyISO 对齐 Python isoformat（微秒为 0 时不带小数，accounts.py 同口径）。
func pyISO(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		return fmt.Sprintf("%s.%06d", base, us)
	}
	return base
}

// truncRunes 按码点截断到 n 个字符（accounts.trunc_rune / truncRunes 同口径）。
func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

func bearerToken(r *http.Request) (string, bool) { return httpx.BearerToken(r) }

// MaskEmail 对齐 emby_portal.mask_email（码点切片）。
func MaskEmail(email string) string {
	raw := strings.TrimSpace(email)
	at := strings.Index(raw, "@")
	if at < 0 {
		return ""
	}
	local := []rune(raw[:at])
	domain := raw[at+1:]
	var masked string
	if len(local) <= 2 {
		if len(local) == 0 {
			masked = "***"
		} else {
			masked = string(local[:1]) + "***"
		}
	} else {
		masked = string(local[:1]) + "***" + string(local[len(local)-1:])
	}
	return masked + "@" + domain
}
