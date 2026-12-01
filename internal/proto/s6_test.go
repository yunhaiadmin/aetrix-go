package proto

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---- 滑动窗口限流 ----

func TestSlidingLimiterWindow(t *testing.T) {
	l := newSlidingLimiter()
	for i := 0; i < 10; i++ {
		ok, _ := l.check("k", 10, 60)
		if !ok {
			t.Fatalf("attempt %d should pass", i+1)
		}
	}
	ok, retry := l.check("k", 10, 60)
	if ok {
		t.Fatal("11th attempt must be limited")
	}
	if retry < 59 || retry > 61 {
		t.Fatalf("retry_after = %d, want ~60 (oldest-entry based)", retry)
	}
	// 桶隔离：别的 key 不受影响。
	if ok, _ := l.check("other", 10, 60); !ok {
		t.Fatal("other key must pass")
	}
}

func TestSlidingLimiterExpiry(t *testing.T) {
	l := newSlidingLimiter()
	if ok, _ := l.check("k", 1, 0.05); !ok {
		t.Fatal("first must pass")
	}
	if ok, _ := l.check("k", 1, 0.05); ok {
		t.Fatal("second within window must be limited")
	}
	time.Sleep(70 * time.Millisecond)
	if ok, _ := l.check("k", 1, 0.05); !ok {
		t.Fatal("after window expiry must pass again")
	}
}

// ---- 失败锁定 ----

func lockCfg() lockoutConfig {
	return lockoutConfig{enabled: true, accountMax: 3, ipMax: 2, windowSec: 900, lockSec: 900}
}

func TestLockoutAccountAndIP(t *testing.T) {
	g := newLockoutGuard()
	cfg := lockCfg()
	// IP 维度先达阈值（2）：第二次失败后 IP 锁定，换账号也锁。
	g.recordFailure("emby", "alice", "1.2.3.4", cfg)
	if blocked, _ := g.check("emby", "alice", "1.2.3.4", cfg); blocked {
		t.Fatal("one failure must not lock")
	}
	g.recordFailure("emby", "alice", "1.2.3.4", cfg)
	blocked, retry := g.check("emby", "bob", "1.2.3.4", cfg)
	if !blocked || retry < 899 || retry > 901 {
		t.Fatalf("ip lock expected, blocked=%v retry=%d", blocked, retry)
	}
	// 换 IP 不锁（账号才 2 次 < 3）。
	if blocked, _ := g.check("emby", "alice", "5.6.7.8", cfg); blocked {
		t.Fatal("account not yet at threshold from another ip")
	}
	g.recordFailure("emby", "alice", "5.6.7.8", cfg)
	if blocked, _ := g.check("emby", "alice", "9.9.9.9", cfg); !blocked {
		t.Fatal("account lock expected after 3rd failure")
	}
	// 成功只清账号维度：IP 锁仍在。
	g.recordSuccess("emby", "alice")
	if blocked, _ := g.check("emby", "alice", "9.9.9.9", cfg); blocked {
		t.Fatal("recordSuccess must clear the account dimension")
	}
	if blocked, _ := g.check("emby", "alice", "1.2.3.4", cfg); !blocked {
		t.Fatal("recordSuccess must not clear the ip dimension")
	}
}

func TestLockoutDisabledAndKeyNormalization(t *testing.T) {
	g := newLockoutGuard()
	off := lockoutConfig{enabled: false, accountMax: 1, ipMax: 1, windowSec: 900, lockSec: 900}
	g.recordFailure("emby", "alice", "1.2.3.4", off)
	if blocked, _ := g.check("emby", "alice", "1.2.3.4", off); blocked {
		t.Fatal("disabled guard must never lock")
	}
	on := lockoutConfig{enabled: true, accountMax: 1, ipMax: 100, windowSec: 900, lockSec: 900}
	g.recordFailure("emby", "  Alice ", "", on)
	if blocked, _ := g.check("emby", "alice", "", on); !blocked {
		t.Fatal("account key must be strip+lower normalized")
	}
	if blocked, _ := g.check("emby", "", "  ", on); blocked {
		t.Fatal("blank account maps to '-' bucket, separate from alice")
	}
}

// ---- 黑名单 coerce 与匹配 ----

func TestCoerceBlacklistRules(t *testing.T) {
	if got := coerceBlacklistRules("not-a-list"); len(got) != 0 {
		t.Fatalf("non-list → empty, got %v", got)
	}
	if got := coerceBlacklistRules(nil); len(got) != 0 {
		t.Fatalf("null → empty, got %v", got)
	}
	parsed := []any{
		"junk-entry",
		map[string]any{"label": "A", "match": []any{" Foo ", "", "BAR"}, "exclude": []any{"x"}},
		map[string]any{"label": json.Number("2"), "match": []any{"ok", float64(3)}, "exclude": nil},
		map[string]any{"label": nil, "match": "notalist"},
		map[string]any{"label": true, "match": []any{}, "exclude": []any{}},
	}
	got := coerceBlacklistRules(parsed)
	if len(got) != 4 {
		t.Fatalf("want 4 rules (junk skipped), got %d: %+v", len(got), got)
	}
	if got[0].label != "A" || len(got[0].match) != 2 || got[0].match[0] != "foo" || got[0].match[1] != "bar" {
		t.Fatalf("rule0 wrong: %+v", got[0])
	}
	// 含非字符串元素 → 整字段回空（Python coerce 同口径）。
	if len(got[1].match) != 0 || got[1].label != "2" {
		t.Fatalf("rule1 wrong: %+v", got[1])
	}
	if got[2].label != "" || len(got[2].match) != 0 {
		t.Fatalf("rule2 wrong: %+v", got[2])
	}
	if got[3].label != "True" {
		t.Fatalf("rule3 label = %q, want True", got[3].label)
	}
}

func TestMatchBlacklist(t *testing.T) {
	rules := defaultBlacklistRules
	if r := matchBlacklist(rules, "PopcornTV/1.0", ""); r == nil || r.label != "爆米花" {
		t.Fatalf("popcorn client must hit, got %+v", r)
	}
	if r := matchBlacklist(rules, "", "Mozilla Popcorn"); r == nil || r.label != "爆米花" {
		t.Fatalf("UA hit expected, got %+v", r)
	}
	if r := matchBlacklist(rules, "Infuse-Direct/8", ""); r != nil {
		t.Fatalf("exclude must exempt, got %+v", r)
	}
	if r := matchBlacklist(rules, "Infuse/8", ""); r == nil || r.label != "Infuse 媒体库模式" {
		t.Fatalf("infuse hit expected, got %+v", r)
	}
	if r := matchBlacklist(rules, "", ""); r != nil {
		t.Fatal("empty haystacks must not hit")
	}
	if r := matchBlacklist([]blacklistRule{{label: "x"}}, "anything", ""); r != nil {
		t.Fatal("rule without match patterns must be skipped")
	}
}

// ---- 登录 body 形状 ----

func loginReq(body string, contentType string) *httptest.ResponseRecorder {
	return httptest.NewRecorder()
}

func TestParseLoginBody(t *testing.T) {
	mk := func(body []byte, ct string) (map[string]any, *loginBodyFail) {
		r := httptest.NewRequest("POST", "/Users/AuthenticateByName", strings.NewReader(string(body)))
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		return parseLoginBody(r)
	}

	// 空 body → 422 missing。
	_, fail := mk(nil, "application/json")
	if fail == nil || fail.kind != "validation" || fail.errs[0].Type != "missing" {
		t.Fatalf("empty body: %+v", fail)
	}
	// 正常 dict。
	creds, fail := mk([]byte(`{"Username":"a","Pw":"b"}`), "application/json")
	if fail != nil || creds["Username"] != "a" {
		t.Fatalf("valid dict: creds=%v fail=%+v", creds, fail)
	}
	// +json 后缀与大小写不敏感的参数化 CT。
	if _, fail := mk([]byte(`{}`), "Application/Vnd.X+JSON; charset=utf-8"); fail != nil {
		t.Fatalf("+json CT must parse as JSON: %+v", fail)
	}
	// UTF-8 BOM 剥除。
	if _, fail := mk([]byte("\xef\xbb\xbf{}"), "application/json"); fail != nil {
		t.Fatalf("BOM body must parse: %+v", fail)
	}
	// 语法错 "{" → json_invalid pos 1（CPython 实测）。
	_, fail = mk([]byte("{"), "application/json")
	if fail == nil || fail.errs[0].Type != "json_invalid" || fail.errs[0].Loc[1] != 1 {
		t.Fatalf("lbrace: %+v", fail)
	}
	if fail.errs[0].Ctx["error"] != "Expecting property name enclosed in double quotes" {
		t.Fatalf("lbrace ctx: %+v", fail.errs[0].Ctx)
	}
	// 多字节后的错误位：字符口径 9（字节口径 10）。
	_, fail = mk([]byte(`{"x":"é" z}`), "application/json")
	if fail == nil || fail.errs[0].Loc[1] != 9 {
		t.Fatalf("multibyte pos: %+v", fail)
	}
	// 纯空白 → pos = len（CPython 实测 " "→1）。
	_, fail = mk([]byte(" "), "application/json")
	if fail == nil || fail.errs[0].Loc[1] != 1 {
		t.Fatalf("blank pos: %+v", fail)
	}
	// JSON 非 dict → dict_type，input 是解出的值。
	_, fail = mk([]byte(`[1,2]`), "application/json")
	if fail == nil || fail.errs[0].Type != "dict_type" {
		t.Fatalf("array body: %+v", fail)
	}
	_, fail = mk([]byte(`null`), "application/json")
	if fail == nil || fail.errs[0].Type != "dict_type" || fail.errs[0].Input != nil {
		t.Fatalf("null body: %+v", fail)
	}
	// JSON 路径非法 UTF-8 → 400。
	_, fail = mk([]byte{'{', 0xff, '}'}, "application/json")
	if fail == nil || fail.kind != "badrequest" {
		t.Fatalf("bad utf8 json: %+v", fail)
	}
	// 非 JSON CT：原始字节走 dict_type（input 是原文串）。
	_, fail = mk([]byte(`{"a":1}`), "text/plain")
	if fail == nil || fail.errs[0].Type != "dict_type" || fail.errs[0].Input != `{"a":1}` {
		t.Fatalf("text ct: %+v", fail)
	}
	// 无 CT 同样走原始字节口径（strict_content_type）。
	_, fail = mk([]byte(`{}`), "")
	if fail == nil || fail.errs[0].Type != "dict_type" {
		t.Fatalf("no ct: %+v", fail)
	}
	// 非 JSON 路径非法 UTF-8 → 500（错误序列化期抛错）。
	_, fail = mk([]byte{0xff, 0xfe}, "text/plain")
	if fail == nil || fail.kind != "plain500" {
		t.Fatalf("bad utf8 raw: %+v", fail)
	}
}

func TestExtractCreds(t *testing.T) {
	// Username 真值非字符串 → crash（500 口径）。
	if _, crash := extractCredUsername(map[string]any{"Username": float64(3)}); !crash {
		t.Fatal("numeric Username must crash")
	}
	// Username 假值折叠。
	for _, v := range []any{nil, "", float64(0), false, []any{}, map[string]any{}} {
		name, crash := extractCredUsername(map[string]any{"Username": v})
		if crash || name != "" {
			t.Fatalf("falsy Username %v → (%q,%v)", v, name, crash)
		}
	}
	if name, _ := extractCredUsername(map[string]any{"Username": "  Bob "}); name != "Bob" {
		t.Fatalf("strip: %q", name)
	}
	// Pw 折叠链：Pw 假值 → password；都假 → 空。
	pw := extractCredPassword(map[string]any{"Pw": "", "password": "x"})
	if !pw.truthy || pw.str != "x" {
		t.Fatalf("password fallback: %+v", pw)
	}
	pw = extractCredPassword(map[string]any{"Pw": float64(5)})
	if !pw.truthy || !pw.nonStr {
		t.Fatalf("non-string Pw: %+v", pw)
	}
	pw = extractCredPassword(map[string]any{})
	if pw.truthy {
		t.Fatalf("missing Pw must be falsy: %+v", pw)
	}
}

func TestWriteTooManyAndErrorMessage(t *testing.T) {
	rec := loginReq("", "")
	writeTooMany(rec, 42)
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "42" ||
		rec.Header().Get("Content-Type") != "application/json" ||
		rec.Body.String() != `{"error": "TooManyAttempts"}` {
		t.Fatalf("429 shape: %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
	rec = loginReq("", "")
	writeErrorMessage(rec, 403, "PlayerBlacklisted", blacklistBlockMessage)
	want := `{"error": "PlayerBlacklisted", "message": "该播放器已被服务器停用，请更换播放器"}`
	if rec.Code != 403 || rec.Body.String() != want ||
		rec.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("403 shape: %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
}
