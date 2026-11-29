// Package playsign 是播放签名（play_sign）的 Go 实现，算法与口径逐项对齐
// Python 侧 backend/emby_server/play_sign.py（行为规格见
// docs/go-migration/relay-spec.md 第 12 节）：
//
//   - 签名 = HMAC-SHA256(key=SECRET_KEY, msg="{user_id}:{item_id}:{exp}")
//     的 hexdigest 前 32 个字符；
//   - 校验：exp/user_id 先按 Python int() 语义解析（失败即拒）、exp <= now
//     即拒、签名必须恰好 32 字符且全 ASCII、最后常量时间比较；
//   - 按条目时长发放的 TTL 纯函数与四个热读旋钮的钳制域逐字对齐。
package playsign

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// DefaultSignTTLSeconds 是固定口径 TTL（SIGN_TTL_SECONDS）：不按时长发放的
// 签发点用它。按时长发放走 TTLForRuntime。
const DefaultSignTTLSeconds = 900

// 旋钮默认值与钳制域（play_sign.py 的 _DEFAULT_* 与 _clamp_ttl 调用点）。
const (
	defaultBufferSeconds  = 900
	defaultFloorSeconds   = 1800
	defaultCapSeconds     = 21600
	defaultUnknownSeconds = 3600

	knobMinSeconds    = 60
	knobMaxSeconds    = 86400
	bufferMinSeconds  = 0
	legacyTTLDefault  = 900
	legacyTTLMinSecs  = 60
	legacyTTLMaxSecs  = 86400
	refererConfigKey  = "play_allowed_referers"
	hotlinkConfigKey  = "hotlink_protection_enabled"
	ttlBufferKey      = "play_sign_ttl_buffer_seconds"
	ttlMinKey         = "play_sign_ttl_min_seconds"
	ttlMaxKey         = "play_sign_ttl_max_seconds"
	ttlUnknownKey     = "play_sign_ttl_unknown_seconds"
	legacyTTLConfKey  = "play_sign_ttl_seconds"
	asciiMaxByte      = 0x80
	signHexPrefixLen  = 32
	whitespaceCutset  = " \t\n\r\v\f"
	dotCutset         = "."
	bracketCutset     = "[]"
	schemeSeparator   = "://"
	httpSchemePrefix  = "http://"
	refererListSep    = ","
	boolTrueValue1    = "1"
	boolTrueValueTrue = "true"
	boolTrueValueYes  = "yes"
	boolTrueValueOn   = "on"
)

// Knobs 是按时长发放 TTL 的四个旋钮（已钳制后的有效值）。
type Knobs struct {
	BufferSeconds  int64
	FloorSeconds   int64
	CapSeconds     int64
	UnknownSeconds int64
}

// DefaultKnobs 返回代码内置默认旋钮。
func DefaultKnobs() Knobs {
	return Knobs{
		BufferSeconds:  defaultBufferSeconds,
		FloorSeconds:   defaultFloorSeconds,
		CapSeconds:     defaultCapSeconds,
		UnknownSeconds: defaultUnknownSeconds,
	}
}

// parsePyInt 近似 Python int(str)：允许首尾空白与正负号，其余必须全是数字。
// Python 还接受下划线分隔数字（如 "1_0"）等极端写法，播放签名入参不会出现，
// 不做兼容（差异记在规格的未知项里）。
func parsePyInt(s string) (int64, bool) {
	t := strings.Trim(s, whitespaceCutset)
	if t == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// ClampTTL 对齐 _clamp_ttl：raw 缺失/不可解析 → def；否则钳到 [lo, hi]。
func ClampTTL(raw string, present bool, lo, hi, def int64) int64 {
	if !present {
		return def
	}
	n, ok := parsePyInt(raw)
	if !ok {
		return def
	}
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

// TTLForRuntime 是 ttl_for_runtime 的纯函数口径：
// runtime>0 时 base=runtime+buffer，否则 base=unknown；
// 结果 = max(floor, min(cap, base))（下限/上限配反时下限优先）。
func TTLForRuntime(runtimeSeconds int64, k Knobs) int64 {
	var base int64
	if runtimeSeconds > 0 {
		base = runtimeSeconds + k.BufferSeconds
	} else {
		base = k.UnknownSeconds
	}
	ttl := base
	if ttl > k.CapSeconds {
		ttl = k.CapSeconds
	}
	if ttl < k.FloorSeconds {
		ttl = k.FloorSeconds
	}
	return ttl
}

// Make 对齐 make_play_sign：HMAC-SHA256 hexdigest 的前 32 个字符。
// userID/exp 传解析后的整数（Python 签发侧用 int 原值、校验侧用 int() 解析
// 后再 str() 拼串，两边拼出的串一致）。
func Make(secret []byte, userID int64, itemID string, exp int64) string {
	msg := strconv.FormatInt(userID, 10) + ":" + itemID + ":" + strconv.FormatInt(exp, 10)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))[:signHexPrefixLen]
}

// Issue 对齐 issue_play_sign：exp = now + ttl，返回 (签名, exp)。
func Issue(secret []byte, userID int64, itemID string, ttlSeconds, now int64) (string, int64) {
	exp := now + ttlSeconds
	return Make(secret, userID, itemID, exp), exp
}

// Verify 对齐 verify_play_sign。userIDRaw/expRaw 是未解析的原始串
// （Python 入参经 int() 解析，失败即 False）。
func Verify(secret []byte, userIDRaw, itemID, expRaw, sign string, now int64) bool {
	exp, ok := parsePyInt(expRaw)
	if !ok {
		return false
	}
	uid, ok := parsePyInt(userIDRaw)
	if !ok {
		return false
	}
	if exp <= now {
		return false
	}
	if len(sign) != signHexPrefixLen {
		return false
	}
	for i := 0; i < len(sign); i++ {
		if sign[i] >= asciiMaxByte { // str.isascii()
			return false
		}
	}
	expected := Make(secret, uid, itemID, exp)
	return subtle.ConstantTimeCompare([]byte(sign), []byte(expected)) == 1
}

// StringStore 是 SystemConfig 字符串读口（与热缓存的 max_bytes 读口同形）。
// found=false 表示键不存在（用默认）；读失败由实现方自行回落并报告 found=false。
type StringStore interface {
	GetValue(key string) (value string, found bool)
}

// RuntimeKnobs 对齐 runtime_ttl_knobs：四个热读键逐个钳制。
func RuntimeKnobs(store StringStore) Knobs {
	if store == nil {
		return DefaultKnobs()
	}
	get := func(key string) (string, bool) { return store.GetValue(key) }
	bufRaw, bufOK := get(ttlBufferKey)
	minRaw, minOK := get(ttlMinKey)
	maxRaw, maxOK := get(ttlMaxKey)
	unkRaw, unkOK := get(ttlUnknownKey)
	return Knobs{
		BufferSeconds:  ClampTTL(bufRaw, bufOK, bufferMinSeconds, knobMaxSeconds, defaultBufferSeconds),
		FloorSeconds:   ClampTTL(minRaw, minOK, knobMinSeconds, knobMaxSeconds, defaultFloorSeconds),
		CapSeconds:     ClampTTL(maxRaw, maxOK, knobMinSeconds, knobMaxSeconds, defaultCapSeconds),
		UnknownSeconds: ClampTTL(unkRaw, unkOK, knobMinSeconds, knobMaxSeconds, defaultUnknownSeconds),
	}
}

// LegacyTTLSeconds 读旧键 play_sign_ttl_seconds（默认 900、钳 [60, 86400]）。
// 该键已不再驱动条目签发，仅兼容保留。
func LegacyTTLSeconds(store StringStore) int64 {
	if store == nil {
		return legacyTTLDefault
	}
	raw, ok := store.GetValue(legacyTTLConfKey)
	return ClampTTL(raw, ok, legacyTTLMinSecs, legacyTTLMaxSecs, legacyTTLDefault)
}

// ParseStoreBool 按本仓配置层通行口径解析布尔字符串。
func ParseStoreBool(raw string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case boolTrueValue1, boolTrueValueTrue, boolTrueValueYes, boolTrueValueOn:
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// HotlinkEnabled 对齐 hotlink_enabled：SystemConfig 键
// hotlink_protection_enabled，缺失默认 True，读失败 fail-open 回默认。
// 注意 Python 写侧已改走 env HOTLINK_PROTECTION_ENABLED、读侧仍读
// SystemConfig——Go 侧照读侧口径实现，差异记在规格里。
func HotlinkEnabled(store StringStore) bool {
	if store == nil {
		return true
	}
	raw, ok := store.GetValue(hotlinkConfigKey)
	if !ok {
		return true
	}
	return ParseStoreBool(raw, true)
}

// NormalizeRefererHost 对齐 _normalize_referer_host：小写、取 hostname、
// 去方括号与尾点、含空白即无效。
func NormalizeRefererHost(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return ""
	}
	var host string
	if strings.Contains(v, schemeSeparator) {
		u, err := url.Parse(v)
		if err != nil {
			return ""
		}
		host = u.Hostname()
	} else {
		u, err := url.Parse(httpSchemePrefix + v)
		if err != nil {
			return ""
		}
		host = u.Hostname()
	}
	host = strings.Trim(host, bracketCutset)
	host = strings.TrimRight(host, dotCutset)
	if host == "" {
		return ""
	}
	if strings.IndexFunc(host, unicode.IsSpace) >= 0 {
		return ""
	}
	return host
}

// ParseAllowedReferers 对齐 allowed_referers 的解析段：逗号分隔、逐个归一、
// 丢空。store 为 nil 或键缺失 → 空（不检查）。
func ParseAllowedReferers(store StringStore) []string {
	if store == nil {
		return nil
	}
	raw, ok := store.GetValue(refererConfigKey)
	if !ok || raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, refererListSep) {
		if h := NormalizeRefererHost(part); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// CheckReferer 对齐 check_referer：白名单为空 → 放行；Referer 缺失 → 放行；
// 否则归一后的 host 必须在白名单里。
func CheckReferer(allowed []string, referer string) bool {
	if len(allowed) == 0 {
		return true
	}
	if referer == "" {
		return true
	}
	host := NormalizeRefererHost(referer)
	if host == "" {
		return false
	}
	for _, h := range allowed {
		if h == host {
			return true
		}
	}
	return false
}
