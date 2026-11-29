package playsign

import (
	"testing"
)

// 签名固定向量：用 Python 标准库按 play_sign.make_play_sign 的同一算法
// （hmac-sha256(key, "{uid}:{item}:{exp}").hexdigest()[:32]）离线算出，
// 与 cedar-stack tests/test_play_sign.py 的 fixed_secret 夹具同密钥。
var testSecret = []byte("test-secret-key-for-play-sign-0000")

func TestMakeVectors(t *testing.T) {
	cases := []struct {
		uid  int64
		item string
		exp  int64
		want string
	}{
		{42, "item-guid-1", 1700003600, "bf4dbe4a5d4c91e1b95f8235e4196d10"},
		{7, "9e75eb838294aca13f3c3cf5fee73c46", 1893456000, "dc1f6b814dc1f3d027bdc0c285ed6621"},
		{123456, "abc", 2000000000, "e73412a77daee0ae7062bb197c81fbdb"},
	}
	for _, c := range cases {
		if got := Make(testSecret, c.uid, c.item, c.exp); got != c.want {
			t.Errorf("Make(%d,%q,%d) = %q, want %q", c.uid, c.item, c.exp, got, c.want)
		}
	}
	if got := Make([]byte("another-secret"), 1, "x", 1700000001); got != "a6a8e2e4dc964f1bf83dcf4e18a69662" {
		t.Errorf("Make(other-secret) = %q", got)
	}
}

func TestVerify(t *testing.T) {
	const now = 1700000000
	sign := Make(testSecret, 42, "item-guid-1", 1700003600)
	if !Verify(testSecret, "42", "item-guid-1", "1700003600", sign, now) {
		t.Fatal("valid sign rejected")
	}
	// 带空白的 int 串：Python int() 接受，Go 侧同样接受。
	if !Verify(testSecret, " 42 ", "item-guid-1", " 1700003600", sign, now) {
		t.Fatal("whitespace int rejected")
	}
	bad := []struct {
		name, uid, exp, sign string
	}{
		{"expired-eq", "42", "1700000000", Make(testSecret, 42, "item-guid-1", 1700000000)},
		{"expired-lt", "42", "1699999999", Make(testSecret, 42, "item-guid-1", 1699999999)},
		{"tampered", "42", "1700003600", "af4dbe4a5d4c91e1b95f8235e4196d10"},
		{"wrong-user", "43", "1700003600", sign},
		{"short-sign", "42", "1700003600", sign[:31]},
		{"long-sign", "42", "1700003600", sign + "0"},
		{"non-ascii", "42", "1700003600", sign[:31] + "é"},
		{"bad-user", "abc", "1700003600", sign},
		{"bad-exp", "42", "soon", sign},
		{"empty-exp", "42", "", sign},
	}
	for _, b := range bad {
		if Verify(testSecret, b.uid, "item-guid-1", b.exp, b.sign, now) {
			t.Errorf("%s: Verify accepted", b.name)
		}
	}
	// 错密钥必拒。
	if Verify([]byte("wrong-secret"), "42", "item-guid-1", "1700003600", sign, now) {
		t.Error("wrong secret accepted")
	}
	// 错条目必拒。
	if Verify(testSecret, "42", "other-item", "1700003600", sign, now) {
		t.Error("wrong item accepted")
	}
}

// TTL 表逐行对齐 cedar-stack tests/test_play_sign_duration_ttl.py 的
// DEFAULT_KNOBS 用例（buffer 900 / floor 1800 / cap 21600 / unknown 3600）。
func TestTTLForRuntimeTable(t *testing.T) {
	k := DefaultKnobs()
	cases := []struct {
		runtime int64
		want    int64
	}{
		{2700, 3600},   // 45 分钟 + buffer 900
		{7800, 8700},   // 2 小时剧集 + 900
		{0, 3600},      // 未知时长
		{-5, 3600},     // 负数按未知
		{60, 1800},     // 触下限
		{900, 1800},    // 900+900=1800 恰下限
		{36000, 21600}, // 触上限
	}
	for _, c := range cases {
		if got := TTLForRuntime(c.runtime, k); got != c.want {
			t.Errorf("TTLForRuntime(%d) = %d, want %d", c.runtime, got, c.want)
		}
	}
	// 下限/上限配反：下限优先（max(floor, min(cap, base))）。
	weird := Knobs{BufferSeconds: 0, FloorSeconds: 5000, CapSeconds: 1000, UnknownSeconds: 3000}
	if got := TTLForRuntime(2000, weird); got != 5000 {
		t.Errorf("inverted knobs = %d, want 5000", got)
	}
}

type mapStore map[string]string

func (m mapStore) GetValue(key string) (string, bool) { v, ok := m[key]; return v, ok }

func TestRuntimeKnobsClamp(t *testing.T) {
	// 非法值回默认、越界钳制，与 _clamp_ttl 一致。
	s := mapStore{
		"play_sign_ttl_buffer_seconds":  "-5",    // 钳到 0
		"play_sign_ttl_min_seconds":     "30",    // 钳到 60
		"play_sign_ttl_max_seconds":     "99999", // 钳到 86400
		"play_sign_ttl_unknown_seconds": "abc",   // 回默认 3600
	}
	k := RuntimeKnobs(s)
	if k.BufferSeconds != 0 || k.FloorSeconds != 60 || k.CapSeconds != 86400 || k.UnknownSeconds != 3600 {
		t.Errorf("knobs = %+v", k)
	}
	if got := RuntimeKnobs(nil); got != DefaultKnobs() {
		t.Errorf("nil store knobs = %+v", got)
	}
	if got := LegacyTTLSeconds(mapStore{"play_sign_ttl_seconds": "30"}); got != 60 {
		t.Errorf("legacy ttl = %d, want 60", got)
	}
	if got := LegacyTTLSeconds(nil); got != 900 {
		t.Errorf("legacy ttl default = %d", got)
	}
}

func TestReferer(t *testing.T) {
	hosts := map[string]string{
		"https://Example.COM:8443/play?x=1": "example.com",
		"example.com/path":                  "example.com",
		"EXAMPLE.com.":                      "example.com",
		"  https://a.b-c.cn/ ":              "a.b-c.cn",
		"":                                  "",
		"http://exa mple.com/":              "",
		"[::1]:8080":                        "::1",
	}
	for in, want := range hosts {
		if got := NormalizeRefererHost(in); got != want {
			t.Errorf("NormalizeRefererHost(%q) = %q, want %q", in, got, want)
		}
	}
	allowed := ParseAllowedReferers(mapStore{"play_allowed_referers": "Example.com, https://foo.bar:9000/x"})
	if len(allowed) != 2 || allowed[0] != "example.com" || allowed[1] != "foo.bar" {
		t.Fatalf("allowed = %v", allowed)
	}
	if !CheckReferer(nil, "https://anything.example/") {
		t.Error("empty whitelist must allow")
	}
	if !CheckReferer(allowed, "") {
		t.Error("missing referer must allow")
	}
	if !CheckReferer(allowed, "https://example.com/watch") {
		t.Error("whitelisted host rejected")
	}
	if CheckReferer(allowed, "https://evil.com/") {
		t.Error("unknown host allowed")
	}
}

func TestHotlinkEnabled(t *testing.T) {
	if !HotlinkEnabled(nil) || !HotlinkEnabled(mapStore{}) {
		t.Error("default must be true")
	}
	if HotlinkEnabled(mapStore{"hotlink_protection_enabled": "0"}) {
		t.Error("'0' must be false")
	}
	if !HotlinkEnabled(mapStore{"hotlink_protection_enabled": "yes"}) {
		t.Error("'yes' must be true")
	}
}
