package proto

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"net/http"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// TestPyJSONDecodeErrors 对齐 CPython json.loads 的错误表：期望
// 值由 muse 上 python3 的 json.loads 实测生成（见 /tmp/
// pyjson_expected.py 的输出逐条转录）。
func TestPyJSONDecodeErrors(t *testing.T) {
	cases := []struct {
		in      string
		msg     string
		pos     int
		wantOK  bool
		wantVal any
	}{
		{"", "Expecting value", 0, false, nil},
		{"   ", "Expecting value", 3, false, nil},
		{"{", "Expecting property name enclosed in double quotes", 1, false, nil},
		{`{"a"}`, "Expecting ':' delimiter", 4, false, nil},
		{`{"a":}`, "Expecting value", 5, false, nil},
		{`{"a":1,}`, "Expecting property name enclosed in double quotes", 7, false, nil},
		{"[1,2", "Expecting ',' delimiter", 4, false, nil},
		{"[1 2]", "Expecting ',' delimiter", 3, false, nil},
		{`{"a": 1} x`, "Extra data", 9, false, nil},
		{`"abc`, "Unterminated string starting at", 0, false, nil},
		{`"\q"`, `Invalid \escape`, 1, false, nil},
		{"\"a\x01b\"", "Invalid control character at", 2, false, nil},
		{"tru", "Expecting value", 0, false, nil},
		{"nul", "Expecting value", 0, false, nil},
		{"falsx", "Expecting value", 0, false, nil},
		{"01", "Extra data", 1, false, nil},
		{"1e", "Extra data", 1, false, nil},
		{"-", "Expecting value", 0, false, nil},
		{"1.", "Extra data", 1, false, nil},
		{"{a:1}", "Expecting property name enclosed in double quotes", 1, false, nil},
		{"NaN", "", -1, true, math.NaN()},
		{"Infinity", "", -1, true, math.Inf(1)},
		{"-Infinity", "", -1, true, math.Inf(-1)},
		{"[NaN]", "", -1, true, nil},
		{`{"a": NaN}`, "", -1, true, nil},
		{"1.5e3x", "Extra data", 5, false, nil},
		{`"\u12"`, `Invalid \uXXXX escape`, 2, false, nil},
		{`"\uZZZZ"`, `Invalid \uXXXX escape`, 2, false, nil},
		{`{"a": 01}`, "Expecting ',' delimiter", 7, false, nil},
		{"[}", "Expecting value", 1, false, nil},
		{`{"a" 1}`, "Expecting ':' delimiter", 5, false, nil},
		{"1 2", "Extra data", 2, false, nil},
		{`"\uD800"`, "", -1, true, nil},
		{`"\uD800\uDC00"`, "", -1, true, "\U00010000"},
		{`"\uD800x"`, "", -1, true, nil},
		{"truex", "Extra data", 4, false, nil},
		{"[true,]", "Expecting value", 6, false, nil},
		{`{"a":1 "b":2}`, "Expecting ',' delimiter", 7, false, nil},
		{"-x", "Expecting value", 0, false, nil},
		{"+1", "Expecting value", 0, false, nil},
		{".5", "Expecting value", 0, false, nil},
		{"00", "Extra data", 1, false, nil},
		{`{"a": Infinity}`, "", -1, true, nil},
		{"[Infinity, -Infinity]", "", -1, true, nil},
		{"\"a\rb\"", "Invalid control character at", 2, false, nil},
		{`{"a": 1}`, "", -1, true, nil},
		{`[1, "x", true, null]`, "", -1, true, nil},
	}
	for _, c := range cases {
		v, msg, pos := pyJSONDecode([]byte(c.in))
		if c.wantOK {
			if msg != "" {
				t.Errorf("%q: want OK, got error %q at %d", c.in, msg, pos)
				continue
			}
			if c.wantVal != nil {
				switch w := c.wantVal.(type) {
				case float64:
					f, ok := v.(float64)
					if !ok {
						t.Errorf("%q: want float64, got %T", c.in, v)
					} else if math.IsNaN(w) {
						if !math.IsNaN(f) {
							t.Errorf("%q: want NaN, got %v", c.in, f)
						}
					} else if f != w {
						t.Errorf("%q: want %v, got %v", c.in, w, f)
					}
				case string:
					if v != w {
						t.Errorf("%q: want %q, got %v", c.in, w, v)
					}
				}
			}
			continue
		}
		if msg != c.msg || pos != c.pos {
			t.Errorf("%q: want (%q, %d), got (%q, %d)", c.in, c.msg, c.pos, msg, pos)
		}
	}
}

func TestPyBool(t *testing.T) {
	truthy := []any{"x", 1, -1, 1.5, true, []any{"x"}, map[string]any{"a": 1},
		math.NaN(), math.Inf(1), math.Inf(-1),
		json.Number("1"), json.Number("1e400"), json.Number("0.5")}
	for _, v := range truthy {
		if !pyBool(v) {
			t.Errorf("pyBool(%v) = false, want true", v)
		}
	}
	falsy := []any{nil, false, 0, 0.0, "", []any{}, map[string]any{},
		json.Number("0"), json.Number("0.0"), json.Number("0e999"), json.Number("-0")}
	for _, v := range falsy {
		if pyBool(v) {
			t.Errorf("pyBool(%v) = true, want false", v)
		}
	}
}

func TestPyIntCoerce(t *testing.T) {
	cases := []struct {
		in       any
		want     int64
		wantErr  bool
		overflow bool
	}{
		{nil, 0, true, false},
		{true, 1, false, false},
		{false, 0, false, false},
		{json.Number("42"), 42, false, false},
		{json.Number("3.9"), 3, false, false},
		{json.Number("-3.9"), -3, false, false},
		{json.Number("1e20"), 0, true, true},
		{json.Number("9223372036854775807"), math.MaxInt64, false, false},
		{json.Number("9223372036854775808"), 0, true, true},
		{"100", 100, false, false},
		{" 100 ", 100, false, false},
		{"+100", 100, false, false},
		{"-5", -5, false, false},
		{"1.5", 0, true, false},
		{"1_0", 10, false, false},
		{"1__0", 0, true, false},
		{"_1", 0, true, false},
		{"", 0, true, false},
		{"0x10", 0, true, false},
		{"99999999999999999999", 0, true, true},
		{[]any{}, 0, true, false},
		{map[string]any{}, 0, true, false},
		{math.NaN(), 0, true, false},
		{math.Inf(1), 0, true, true},
		{math.Inf(-1), 0, true, true},
		{1.5, 1, false, false},
		{1e20, 0, true, true},
		{float64(math.MaxInt64), 0, true, true}, // float64 的 MaxInt64 即 2^63
	}
	for _, c := range cases {
		v, err := pyIntCoerce(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("pyIntCoerce(%v) = %d, want error", c.in, v)
			} else if c.overflow && !errors.Is(err, errPyIntOverflow) {
				t.Errorf("pyIntCoerce(%v) err = %v, want overflow", c.in, err)
			} else if !c.overflow && errors.Is(err, errPyIntOverflow) {
				t.Errorf("pyIntCoerce(%v) err = overflow, want plain error", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("pyIntCoerce(%v) err = %v, want %d", c.in, err, c.want)
		} else if v != c.want {
			t.Errorf("pyIntCoerce(%v) = %d, want %d", c.in, v, c.want)
		}
	}
}

func TestPyStrOrEmpty(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{nil, ""},
		{"", ""},
		{"intro", "intro"},
		{0, ""},
		{5, "5"},
		{true, "True"},
		{false, ""},
		{1.5, "1.5"},
		{math.NaN(), "nan"},
		{math.Inf(1), "inf"},
		{math.Inf(-1), "-inf"},
	}
	for _, c := range cases {
		if got := pyStrOrEmpty(c.in); got != c.want {
			t.Errorf("pyStrOrEmpty(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestParsePathSegmentID(t *testing.T) {
	cases := []struct {
		in       string
		want     int64
		overflow bool
		wantErr  bool
	}{
		{"+5", 5, false, false},
		{"007", 7, false, false},
		{"-3", -3, false, false},
		{" 5 ", 5, false, false},
		{"1_0", 10, false, false},
		{"1.5", 0, false, true},
		{"abc", 0, false, true},
		{"", 0, false, true},
		{"99999999999999999999", 0, true, false},
		{"-99999999999999999999", 0, true, false},
	}
	for _, c := range cases {
		v, overflow, err := parsePathSegmentID(c.in)
		if c.wantErr {
			if err == nil || err.Type != "int_parsing" {
				t.Errorf("parsePathSegmentID(%q) err = %v, want int_parsing", c.in, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("parsePathSegmentID(%q) err = %v", c.in, err)
			continue
		}
		if overflow != c.overflow {
			t.Errorf("parsePathSegmentID(%q) overflow = %v, want %v", c.in, overflow, c.overflow)
		}
		if !overflow && v != c.want {
			t.Errorf("parsePathSegmentID(%q) = %d, want %d", c.in, v, c.want)
		}
	}
}

func TestNormalizeRole(t *testing.T) {
	sp := func(s string) *string { return &s }
	cases := []struct {
		in   *string
		want string
	}{
		{nil, "viewer"},
		{sp(""), "viewer"},
		{sp("super"), "super"},
		{sp("SUPER"), "super"},
		{sp("  operator  "), "operator"},
		{sp("admin"), "viewer"},
		{sp("viewer"), "viewer"},
	}
	for _, c := range cases {
		if got := normalizeRole(c.in); got != c.want {
			t.Errorf("normalizeRole(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestBlockedReason(t *testing.T) {
	sp := func(s string) *string { return &s }
	mkReq := func(method, path string) *http.Request {
		r, _ := http.NewRequest(method, "http://x"+path, nil)
		return r
	}
	cases := []struct {
		role    *string
		method  string
		path    string
		blocked bool
	}{
		{nil, "POST", "/emby/Users/2/Items/s2-101/Rating", true}, // viewer 写
		{nil, "GET", "/emby/Users/2/Items/s2-101/Rating", false}, // viewer 读
		{sp("operator"), "POST", "/emby/Users/2/Items/s2-101/Rating", false},
		{sp("operator"), "POST", "/api/admin/admins", true},       // 超管前缀
		{sp("operator"), "GET", "/api/admin/admins", false},       // 读不拦
		{sp("operator"), "GET", "/api/admin/system/backup", true}, // 全子树读也拦
		{sp("super"), "POST", "/api/admin/system/backup", false},
		{sp("viewer"), "GET", "/api/admin/license", true},
		{sp("operator"), "POST", "/api/admin/servers/1/rclone-conf", true}, // 后缀
		{sp("operator"), "POST", "/api/admin/economy/wallet/settings", true},  // L-029 前缀
		{sp("operator"), "GET", "/api/admin/economy/wallet/settings", false}, // L-029 读放行
		{sp("operator"), "POST", "/api/admin/teams/config", true},             // L-029 前缀
		{sp("operator"), "GET", "/api/admin/teams/config", false},             // L-029 读放行
	}
	for _, c := range cases {
		u := &readapi.User{AdminRole: c.role}
		got := blockedReason(mkReq(c.method, c.path), u)
		if (got != "") != c.blocked {
			t.Errorf("role=%v %s %s: blocked=%v (%q), want %v", c.role, c.method, c.path, got != "", got, c.blocked)
		}
	}
}

func TestValidateSegment(t *testing.T) {
	cases := []struct {
		payload  map[string]any
		start    int64
		endIsNil bool
		end      int64
		detail   string
		overflow bool
	}{
		{map[string]any{"segment_type": "intro", "start_ticks": json.Number("100"), "end_ticks": json.Number("200")}, 100, false, 200, "", false},
		{map[string]any{"segment_type": "outro", "start_ticks": json.Number("9000")}, 9000, true, 0, "", false},
		{map[string]any{"segment_type": "outro", "start_ticks": json.Number("9000"), "end_ticks": nil}, 9000, true, 0, "", false},
		{map[string]any{"segment_type": "intro", "start_ticks": "100", "end_ticks": "200"}, 100, false, 200, "", false},
		{map[string]any{"segment_type": "intro", "start_ticks": 1.5, "end_ticks": 2}, 1, false, 2, "", false},
		{map[string]any{"segment_type": "intro", "start_ticks": true, "end_ticks": 2}, 1, false, 2, "", false},
		{map[string]any{"segment_type": "intro", "start_ticks": json.Number("100")}, 100, true, 0, "", false},
		{map[string]any{"segment_type": "bad", "start_ticks": 1}, 0, true, 0, "segment_type 不合法", false},
		{map[string]any{"segment_type": 5, "start_ticks": 1}, 0, true, 0, "segment_type 不合法", false},
		{map[string]any{"segment_type": "intro"}, 0, true, 0, "start_ticks 不合法", false},
		{map[string]any{"segment_type": "intro", "start_ticks": nil}, 0, true, 0, "start_ticks 不合法", false},
		{map[string]any{"segment_type": "intro", "start_ticks": "1.5"}, 0, true, 0, "start_ticks 不合法", false},
		{map[string]any{"segment_type": "intro", "start_ticks": []any{}}, 0, true, 0, "start_ticks 不合法", false},
		{map[string]any{"segment_type": "intro", "start_ticks": -1}, 0, true, 0, "start_ticks 不能为负", false},
		{map[string]any{"segment_type": "intro", "start_ticks": 100, "end_ticks": 100}, 0, true, 0, "end_ticks 必须大于 start_ticks", false},
		{map[string]any{"segment_type": "intro", "start_ticks": 100, "end_ticks": 50}, 0, true, 0, "end_ticks 必须大于 start_ticks", false},
		{map[string]any{"segment_type": "intro", "start_ticks": 100, "end_ticks": "x"}, 0, true, 0, "end_ticks 不合法", false},
		{map[string]any{"segment_type": "intro", "start_ticks": json.Number("1e20")}, 0, true, 0, "", true},
		{map[string]any{"segment_type": "intro", "start_ticks": json.Number("99999999999999999999"), "end_ticks": json.Number("2")}, 0, true, 0, "end_ticks 必须大于 start_ticks", false},
		{map[string]any{"segment_type": "intro", "start_ticks": json.Number("99999999999999999999")}, 0, true, 0, "", true},
		{map[string]any{"segment_type": "intro", "start_ticks": json.Number("99999999999999999999"), "end_ticks": json.Number("100000000000000000000")}, 0, true, 0, "", true},
		{map[string]any{"segment_type": "intro", "start_ticks": "99999999999999999999", "end_ticks": 2}, 0, true, 0, "end_ticks 必须大于 start_ticks", false},
		{map[string]any{"segment_type": "intro", "start_ticks": 100, "end_ticks": math.Inf(1)}, 0, true, 0, "", true},
		{map[string]any{"segment_type": "intro", "start_ticks": math.NaN()}, 0, true, 0, "start_ticks 不合法", false},
	}
	for i, c := range cases {
		start, end, detail, overflow := validateSegment(c.payload)
		if detail != c.detail || overflow != c.overflow {
			t.Errorf("case %d: detail=%q overflow=%v, want detail=%q overflow=%v", i, detail, overflow, c.detail, c.overflow)
			continue
		}
		if c.detail == "" && !c.overflow {
			if start != c.start {
				t.Errorf("case %d: start=%d, want %d", i, start, c.start)
			}
			if c.endIsNil {
				if end != nil {
					t.Errorf("case %d: end=%v, want nil", i, *end)
				}
			} else if end == nil || *end != c.end {
				t.Errorf("case %d: end=%v, want %d", i, end, c.end)
			}
		}
	}
}

func TestPyIntBig(t *testing.T) {
	// 20 位整数精确解析（不走 float64，避免 1e20 截断丢精度）。
	bi, overflow, err := pyIntBig(json.Number("99999999999999999999"))
	if overflow || err != nil || bi == nil || bi.String() != "99999999999999999999" {
		t.Errorf("huge int: got %v %v %v", bi, overflow, err)
	}
	bi, overflow, err = pyIntBig(json.Number("100000000000000000000"))
	if overflow || err != nil || bi == nil || bi.Cmp(big.NewInt(0)) <= 0 {
		t.Errorf("huger int: got %v %v %v", bi, overflow, err)
	}
	if bi.IsInt64() {
		t.Errorf("huger int should exceed int64")
	}
	// 小数向零截断。
	bi, _, err = pyIntBig(json.Number("1.5"))
	if err != nil || bi.Int64() != 1 {
		t.Errorf("1.5: got %v %v", bi, err)
	}
	// 1e400 → 溢出（Python int(float inf) 是 OverflowError）。
	_, overflow, _ = pyIntBig(json.Number("1e400"))
	if !overflow {
		t.Errorf("1e400: want overflow")
	}
	// 字符串超大整数精确解析。
	bi, _, err = pyIntBig("99999999999999999999")
	if err != nil || bi.String() != "99999999999999999999" {
		t.Errorf("huge string: got %v %v", bi, err)
	}
	// NaN 非法，Inf 溢出。
	if _, _, err := pyIntBig(math.NaN()); err == nil {
		t.Errorf("NaN: want error")
	}
	if _, overflow, _ := pyIntBig(math.Inf(1)); !overflow {
		t.Errorf("Inf: want overflow")
	}
}

func TestRatingKeys(t *testing.T) {
	// 对象：键存在即应用，值走 pyBool。
	hasFav, fav, hasPlayed, played, typeErr := ratingKeys(map[string]any{"IsFavorite": "yes", "Played": 0})
	if !hasFav || !fav || !hasPlayed || played || typeErr {
		t.Errorf("object case: got %v %v %v %v %v", hasFav, fav, hasPlayed, played, typeErr)
	}
	// 数组含键 → TypeError（500）。
	_, _, _, _, typeErr = ratingKeys([]any{"IsFavorite"})
	if !typeErr {
		t.Errorf("array [IsFavorite]: want typeErr")
	}
	// 数组无键 → 无事发生。
	_, _, _, _, typeErr = ratingKeys([]any{"x"})
	if typeErr {
		t.Errorf("array [x]: want no typeErr")
	}
	// 字符串含键子串 → TypeError。
	_, _, _, _, typeErr = ratingKeys("Played")
	if !typeErr {
		t.Errorf("string Played: want typeErr")
	}
	// 字符串无键 → 无事发生。
	_, _, _, _, typeErr = ratingKeys("hello")
	if typeErr {
		t.Errorf("string hello: want no typeErr")
	}
	// 大小写敏感。
	_, _, _, _, typeErr = ratingKeys([]any{"isFavorite"})
	if typeErr {
		t.Errorf("array [isFavorite]: want no typeErr")
	}
}

func TestIsJSONContentType(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", false},
		{"application/json", true},
		{"Application/JSON", true},
		{"application/json; charset=utf-8", true},
		{"application/vnd.api+json", true},
		{"application/vnd.api+json; charset=utf-8", true},
		{"text/plain", false},
		{"text/json", false},
		{"application/x-www-form-urlencoded", false},
		{"application", false},
		{"garbage", false},
	}
	for _, c := range cases {
		if got := isJSONContentType(c.in); got != c.want {
			t.Errorf("isJSONContentType(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}
