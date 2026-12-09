// Package webauth 是门户 JWT 与登录横切的唯一 Go 实现（第 6 步 S2
// 收口）：security.py 的 JWT 签发/校验本体、吊销与新鲜度执法、
// ratelimit.py 的滑动窗口限流与登录失败锁定、get_client_ip 全口径、
// 密码哈希口径。第 5 步 readapi/proto 与第 6 步 biz 三方共用本包，
// 不许再有第二套（横切只许一套）。
//
// 口径逐字对齐 Python 现行代码；强化（§8 S2）：Validator 的解码
// 缓存（签名已验载荷进程内复用，时间检查每次重跑）＋吊销表增量
// 同步（200ms 轮询水位，同步健康时内存负结论权威，吊销可见上界
// 亚秒；同步不健康回落逐次查库 = Python 即时口径）。偏差登记
// 见 business-spec DV-48。
package webauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
)

// NowWall 对齐 Python datetime.now() 落 timestamp 列的口径：本地
// 墙钟分量按 UTC 标记（与 readapi.nowWall 同实现）。
func NowWall() time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

// Falsy 对齐 Python 真值判定（JSON 值域）：None/False/0/""/[]/{}
// 为假，其余为真。
func Falsy(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case bool:
		return !t
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		return err == nil && f == 0
	case float64:
		return t == 0
	case int64:
		return t == 0
	case int:
		return t == 0
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	default:
		return false
	}
}

// PyIntLoose 对齐 Python int(v) 的宽容口径（JWT 载荷字段用）：
// 字符串去空白后按十进制解析（允许正负号与数字间单下划线）、
// 浮点向零截断、bool 取 1/0；其余（None/容器/非法串）失败。
// 与 Python 的已知边角差异：超出 int64 的大整数 Python 可转、
// 此处失败（调用方语境里只会落在「用户不存在/500」边角，S1/S6
// 既有口径，见规格 §14）。
func PyIntLoose(v any) (int64, bool) {
	switch t := v.(type) {
	case nil:
		return 0, false
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case json.Number:
		return pyIntLooseNumber(t.String())
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, false
		}
		if t >= float64(math.MaxInt64) || t < float64(math.MinInt64) {
			return 0, false
		}
		return int64(t), true
	case int64:
		return t, true
	case int:
		return int64(t), true
	case string:
		return PyIntFromString(t)
	default:
		return 0, false
	}
}

func pyIntLooseNumber(s string) (int64, bool) {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i, true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f >= float64(math.MaxInt64) || f < float64(math.MinInt64) {
		return 0, false
	}
	return int64(f), true
}

// PyIntFromString 对齐 Python int(str)：去空白、正负号、数字间
// 单下划线（不许首尾/连续下划线）；其余失败。
func PyIntFromString(s string) (int64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	neg := false
	if t[0] == '+' || t[0] == '-' {
		neg = t[0] == '-'
		t = t[1:]
	}
	if t == "" {
		return 0, false
	}
	parts := strings.Split(t, "_")
	if len(parts) > 1 {
		for _, p := range parts {
			if p == "" {
				return 0, false
			}
		}
		t = strings.Join(parts, "")
	}
	for _, c := range t {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		n = -n
	}
	return n, true
}

// PyStrip 对齐 Python str.strip()（空白集近似：Go TrimSpace 的
// Unicode 空白集与 Python 的 str.strip 集合基本一致）。
func PyStrip(s string) string { return strings.TrimSpace(s) }

// ---- JWT 解码（security.decode_token / python-jose HS256） ----

// Decode 对齐 security.decode_token：三段式、header.alg 须为
// HS256、HMAC-SHA256 验签、载荷须为 JSON 对象；exp 存在时须可转
// int 且 exp > 当前时刻（jose 口径：exp <= now 即过期）、nbf 不得
// 在未来、iat 须可转 int；expectedType 非空时类型须符。任何不合
// → nil（与 jose 的 JWTError 归一口径一致）。载荷数值以
// json.Number 呈现（与 int()/float() 的 Python 语义衔接）。
func Decode(secret []byte, token, expectedType string) map[string]any {
	payload, ok := verifyAndParse(secret, token)
	if !ok {
		return nil
	}
	if !checkTimeClaims(payload, time.Now().Unix()) {
		return nil
	}
	if expectedType != "" {
		if typ, _ := payload["type"].(string); typ != expectedType {
			return nil
		}
	}
	return payload
}

// verifyAndParse 只做结构/签名/载荷解析（不查时间声明），供解码
// 缓存复用：签名已验的载荷可安全缓存，时间声明每次重查。
func verifyAndParse(secret []byte, token string) (map[string]any, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(secret) == 0 {
		return nil, false
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, false
	}
	var header map[string]any
	if err := json.Unmarshal(headerRaw, &header); err != nil {
		return nil, false
	}
	if alg, _ := header["alg"].(string); alg != "HS256" {
		return nil, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, false
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(string(payloadRaw)))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return nil, false
	}
	return payload, true
}

// checkTimeClaims 对齐 jose 的 exp/nbf/iat 校验（每次调用重跑，
// 解码缓存不豁免）。
func checkTimeClaims(payload map[string]any, now int64) bool {
	if v, present := payload["exp"]; present {
		exp, ok := PyIntLoose(v)
		if !ok || exp <= now {
			return false
		}
	}
	if v, present := payload["nbf"]; present {
		nbf, ok := PyIntLoose(v)
		if !ok || nbf > now {
			return false
		}
	}
	if v, present := payload["iat"]; present {
		if _, ok := PyIntLoose(v); !ok {
			return false
		}
	}
	return true
}

// ResolveUserID 对齐 security.resolve_jwt_user_id：
// decode_token(access) → int(sub)。
func ResolveUserID(secret []byte, token string) (int64, bool) {
	payload := Decode(secret, token, "access")
	if payload == nil {
		return 0, false
	}
	return PyIntLoose(payload["sub"])
}

// ---- JWT 签发（security._create_token / create_*_token） ----

// sign 对齐 jose jwt.encode：header {"typ":"JWT","alg":"HS256"}、
// 载荷 JSON 紧凑序由 map 决定（校验只看解码后字段，序不入对拍）。
func sign(secret []byte, payload map[string]any) string {
	header := map[string]any{"typ": "JWT", "alg": "HS256"}
	hb, _ := json.Marshal(header)
	pb, _ := json.Marshal(payload)
	enc := base64.RawURLEncoding
	unsigned := enc.EncodeToString(hb) + "." + enc.EncodeToString(pb)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(unsigned))
	return unsigned + "." + enc.EncodeToString(mac.Sum(nil))
}

// TokenHex 对齐 secrets.token_hex(n)：n 字节随机 → 2n 位小写 hex。
func TokenHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// createToken 对齐 security._create_token：data 拷贝后 update
// {exp, type, jti=token_hex(16)} 再签。exp 取整秒（jose 把
// datetime 转 int 时间戳）。
func createToken(secret []byte, data map[string]any, ttl time.Duration, tokenType string) string {
	payload := make(map[string]any, len(data)+3)
	for k, v := range data {
		payload[k] = v
	}
	payload["exp"] = time.Now().Add(ttl).Unix()
	payload["type"] = tokenType
	payload["jti"] = TokenHex(16)
	return sign(secret, payload)
}

// CreateAccessToken 对齐 security.create_access_token：
// payload {sub: str(id), tv: int(tv or 0)}，extra 先剔保留键
// (sub, exp, type, jti, tv, fid) 再 update；fid 非空才写入。
// accessMinutes = ACCESS_TOKEN_EXPIRE_MINUTES（env，缺省 120）。
func CreateAccessToken(secret []byte, userID int64, extra map[string]any, tv int64, fid string, accessMinutes int) string {
	payload := map[string]any{"sub": strconv.FormatInt(userID, 10), "tv": tv}
	if len(extra) > 0 {
		cleaned := make(map[string]any, len(extra))
		for k, v := range extra {
			switch k {
			case "sub", "exp", "type", "jti", "tv", "fid":
				continue
			}
			cleaned[k] = v
		}
		for k, v := range cleaned {
			payload[k] = v
		}
	}
	if fid != "" {
		payload["fid"] = fid
	}
	return createToken(secret, payload, time.Duration(accessMinutes)*time.Minute, "access")
}

// CreateRefreshTokenTTL 与 CreateRefreshToken 同形，TTL 由调用方
// 按时长给（登录签发／刷新轮换时不许超过家族绝对到期）。
func CreateRefreshTokenTTL(secret []byte, userID int64, tv int64, fid string, ttl time.Duration) string {
	if fid == "" {
		fid = TokenHex(16)
	}
	payload := map[string]any{
		"sub": strconv.FormatInt(userID, 10),
		"tv":  tv,
		"fid": fid,
	}
	return createToken(secret, payload, ttl, "refresh")
}

// CreateRefreshToken 对齐 security.create_refresh_token：
// {sub, tv, fid or 新 token_hex(16)}，TTL REFRESH_TOKEN_EXPIRE_DAYS
// （env，缺省 30）天。
func CreateRefreshToken(secret []byte, userID int64, tv int64, fid string, refreshDays int) string {
	return CreateRefreshTokenTTL(secret, userID, tv, fid, time.Duration(refreshDays)*24*time.Hour)
}

// EnvInt 对齐 emby_server.env_util.env_int：strip 后 int() 解析，
// 空/非法回默认（无钳制，除非调用方传 lo/hi——本包两处 TTL 均无）。
func EnvInt(getenv func(string) string, name string, def int) int {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return def
	}
	if v, ok := PyIntFromString(raw); ok {
		return int(v)
	}
	return def
}
