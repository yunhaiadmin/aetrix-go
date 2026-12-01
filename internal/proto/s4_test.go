package proto

import (
	"encoding/json"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

func int64ptr(n int64) *int64 { return &n }

func TestParseSessionAuthHeader(t *testing.T) {
	f := parseSessionAuthHeader(`MediaBrowser Client="Rex", DeviceId="dev-1", Device="iPhone", Version="1.0"`)
	if f["Client"] != "Rex" || f["DeviceId"] != "dev-1" || f["Device"] != "iPhone" || f["Version"] != "1.0" {
		t.Fatalf("unexpected parse: %#v", f)
	}
	// key 不转小写：小写 token 不进 Token 字段。
	f = parseSessionAuthHeader(`MediaBrowser token="abc"`)
	if _, ok := f["Token"]; ok {
		t.Fatalf("lowercase token must not map to Token: %#v", f)
	}
	if f["token"] != "abc" {
		t.Fatalf("lowercase token kept as-is: %#v", f)
	}
	// 无等号段跳过；值无引号也取。
	f = parseSessionAuthHeader(`garbage, DeviceId=dev-2`)
	if f["DeviceId"] != "dev-2" {
		t.Fatalf("unexpected parse: %#v", f)
	}
	if parseSessionAuthHeader("")["DeviceId"] != "" {
		t.Fatal("empty header must parse to empty map")
	}
}

func TestSessionKeyRE(t *testing.T) {
	for _, good := range []string{"probe-key-1", "s2-101", "a.b_c:d-e", "x"} {
		if !sessionKeyRE.MatchString(good) {
			t.Errorf("should match: %q", good)
		}
	}
	for _, bad := range []string{"", "has space", "bad/key", "bad@key", "toolong" + string(make([]byte, 60))} {
		if sessionKeyRE.MatchString(bad) {
			t.Errorf("should not match: %q", bad)
		}
	}
}

func TestDeriveSessionKeyVector(t *testing.T) {
	// 探针 P2 的实测向量：SECRET_KEY=proto-parity-secret。
	s := &Server{s4Secret: "proto-parity-secret"}
	got := s.deriveSessionKey(2, "dev-1", "s2-101")
	want := "sa5d1f80bef0bae26e30a1de8746e577e"
	if got != want {
		t.Fatalf("deriveSessionKey = %q, want %q", got, want)
	}
	// 探针 P15 的向量：用户 3、无设备、s2-101。
	got = s.deriveSessionKey(3, "unknown-device", "s2-101")
	want = "sef63022f1f42c90c35f97aba290e526e"
	if got != want {
		t.Fatalf("deriveSessionKey = %q, want %q", got, want)
	}
}

func TestParsePositionTicks(t *testing.T) {
	zero := big.NewInt(0)
	cases := []struct {
		in   any
		want *big.Int
		err  bool
		ovf  bool
	}{
		{nil, zero, false, false},
		{false, zero, false, false},
		{json.Number("0"), zero, false, false},
		{json.Number("123"), big.NewInt(123), false, false},
		{json.Number("1e3"), big.NewInt(1000), false, false},
		{"123", big.NewInt(123), false, false},
		{" 12 ", big.NewInt(12), false, false},
		{"1_000", big.NewInt(1000), false, false},
		{"12.5", nil, true, false},
		{"abc", nil, true, false},
		{json.Number("1e400"), nil, false, true},
		{[]any{}, zero, false, false}, // falsy → 0
		{[]any{1}, nil, true, false},  // 真值非数 → 错误
		{map[string]any{}, zero, false, false},
		{map[string]any{"a": 1}, nil, true, false},
	}
	for _, c := range cases {
		got, ovf, err := parsePositionTicks(c.in)
		if c.err && err == nil {
			t.Errorf("parsePositionTicks(%v): want error", c.in)
		}
		if !c.err && err != nil {
			t.Errorf("parsePositionTicks(%v): unexpected error %v", c.in, err)
		}
		if ovf != c.ovf {
			t.Errorf("parsePositionTicks(%v): overflow=%v want %v", c.in, ovf, c.ovf)
		}
		if c.want != nil && got != nil && got.Cmp(c.want) != 0 {
			t.Errorf("parsePositionTicks(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestFinishedFor(t *testing.T) {
	item := &readapi.Item{DurationTicks: int64ptr(10000)}
	if !finishedFor(item, big.NewInt(9000)) {
		t.Error("pos 9000 of runtime 10000 must finish")
	}
	if finishedFor(item, big.NewInt(8999)) {
		t.Error("pos 8999 of runtime 10000 must not finish")
	}
	noRuntime := &readapi.Item{}
	if finishedFor(noRuntime, big.NewInt(1<<62)) {
		t.Error("zero runtime must never finish")
	}
	// 超大 pos（超 int64）仍判定 finished。
	if !finishedFor(item, new(big.Int).Lsh(big.NewInt(1), 100)) {
		t.Error("huge pos must finish")
	}
}

func TestGuardActionAndInt(t *testing.T) {
	if guardAction("ENFORCE") != "enforce" || guardAction("bogus") != "off" || guardAction("") != "off" {
		t.Error("guardAction mismatch")
	}
	if guardInt("2.7", 2, 1, 20) != 2 || guardInt("abc", 2, 1, 20) != 2 ||
		guardInt("", 2, 1, 20) != 2 || guardInt("99", 2, 1, 20) != 20 ||
		guardInt("-5", 2, 1, 20) != 1 || guardInt("0", 2, 1, 20) != 1 {
		t.Error("guardInt mismatch")
	}
}

func TestGuardNotifierThrottle(t *testing.T) {
	n := newGuardNotifier()
	now := time.Now()
	if !n.shouldNotify(2, "concurrent", now) {
		t.Fatal("first notify must pass")
	}
	if n.shouldNotify(2, "concurrent", now.Add(9*time.Minute)) {
		t.Fatal("within 10m must throttle")
	}
	if !n.shouldNotify(2, "concurrent", now.Add(10*time.Minute)) {
		t.Fatal("after 10m must pass again")
	}
	if !n.shouldNotify(2, "travel", now) {
		t.Fatal("different kind must pass")
	}
}

func TestSeekJumped(t *testing.T) {
	if !seekJumped(big.NewInt(300000000), 0, 300000000) {
		t.Error("exactly threshold must count as jump")
	}
	if seekJumped(big.NewInt(299999999), 0, 300000000) {
		t.Error("below threshold must not count")
	}
	if !seekJumped(big.NewInt(0), 300000000, 300000000) {
		t.Error("seek back over threshold must count")
	}
}

func TestLogoutTokenFromRequest(t *testing.T) {
	newReq := func(headers map[string]string, query string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/Sessions/Logout"+query, nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}
	if got := logoutTokenFromRequest(newReq(map[string]string{"X-Emby-Token": "tok-a"}, "")); got != "tok-a" {
		t.Errorf("X-Emby-Token: got %q", got)
	}
	// X-Emby-Token 优先于 Bearer（Python _token_from_request 顺序）。
	r := newReq(map[string]string{
		"X-Emby-Token":  "tok-a",
		"Authorization": "Bearer tok-b",
	}, "")
	if got := logoutTokenFromRequest(r); got != "tok-a" {
		t.Errorf("priority: got %q want tok-a", got)
	}
	// Authorization 的 Token 字段不取（Python 只认 Bearer）；回落 api_key。
	r = newReq(map[string]string{"Authorization": `MediaBrowser Token="tok-c"`}, "?api_key=tok-d")
	if got := logoutTokenFromRequest(r); got != "tok-d" {
		t.Errorf("MediaBrowser Token in Authorization: got %q want tok-d", got)
	}
	// Bearer 大小写不敏感。
	r = newReq(map[string]string{"Authorization": "bearer tok-e"}, "")
	if got := logoutTokenFromRequest(r); got != "tok-e" {
		t.Errorf("bearer lowercase: got %q", got)
	}
	// X-Emby-Authorization 的 Token 字段。
	r = newReq(map[string]string{"X-Emby-Authorization": `MediaBrowser Token="tok-f", DeviceId="d"`}, "")
	if got := logoutTokenFromRequest(r); got != "tok-f" {
		t.Errorf("X-Emby-Authorization Token: got %q", got)
	}
}

func TestFoldPending(t *testing.T) {
	item := &readapi.Item{DurationTicks: int64ptr(10000)}
	fl := &progressFlight{folded: map[uint64]bool{}, gone: map[uint64]bool{}}
	leader := progressInput{pos: big.NewInt(100)}
	fl.pendings = []progressPending{
		{seq: 1, in: progressInput{pos: big.NewInt(200)}},
		{seq: 2, in: progressInput{pos: big.NewInt(150)}},  // 乱序到达：比已折叠值小，不折叠
		{seq: 3, in: progressInput{pos: big.NewInt(9500)}}, // finished 不同，不折叠
		{seq: 4, in: progressInput{pos: big.NewInt(300)}},
	}
	cur := leader
	if !fl.foldPending(&cur, item) {
		t.Fatal("must fold something")
	}
	if cur.pos.Cmp(big.NewInt(300)) != 0 {
		t.Fatalf("folded cur pos = %v, want 300", cur.pos)
	}
	if !fl.folded[1] || !fl.folded[4] {
		t.Fatalf("seq 1 and 4 must be folded: %#v", fl.folded)
	}
	if fl.folded[2] || fl.folded[3] {
		t.Fatalf("seq 2 and 3 must not be folded: %#v", fl.folded)
	}
	if !fl.hasUnresolved() {
		t.Fatal("seq 2/3 unresolved")
	}
}

func TestPyFloatRepr(t *testing.T) {
	// CPython repr(float) 向量。
	for in, want := range map[float64]string{
		2.0:         "2.0",
		100.0:       "100.0",
		1.5:         "1.5",
		0.1:         "0.1",
		0.0001:      "0.0001",
		0.00001:     "1e-05",
		1.5e-7:      "1.5e-07",
		1e16:        "1e+16",
		1e15:        "1000000000000000.0",
		123456789.0: "123456789.0",
	} {
		if got := pyFloatRepr(in); got != want {
			t.Fatalf("pyFloatRepr(%v) = %q, want %q", in, got, want)
		}
	}
	// -0.0 不能放进上面的 map（float64 键 -0.0 与 +0.0 同键），单独测。
	if got := pyFloatRepr(math.Copysign(0, -1)); got != "-0.0" {
		t.Fatalf("pyFloatRepr(-0.0) = %q, want \"-0.0\"", got)
	}
	if got := pyFloatRepr(math.NaN()); got != "nan" {
		t.Fatalf("pyFloatRepr(NaN) = %q", got)
	}
}

func TestProxyClientHost(t *testing.T) {
	// 直连 127.0.0.1 + XFF：uvicorn get_trusted_client_address
	// 自右向左取首个未信任项（旧期望「首项」是误读，S6 对拍
	// a-xff-logip 以 Python 侧终态实证：多段 XFF 落最右未信任项）。
	r := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing", nil)
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("X-Forwarded-For", "8.8.8.8, 1.1.1.1")
	if got := proxyClientHost(r); got != "1.1.1.1" {
		t.Fatalf("proxyClientHost = %q, want 1.1.1.1", got)
	}
	// 最右是可信回环时继续左移取客户端项（生产链形态）。
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("X-Forwarded-For", "8.8.8.8, 127.0.0.1")
	if got := proxyClientHost(r); got != "8.8.8.8" {
		t.Fatalf("proxyClientHost = %q, want 8.8.8.8", got)
	}
	// 无 XFF：直连对端。
	r2 := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing", nil)
	r2.RemoteAddr = "127.0.0.1:1234"
	if got := proxyClientHost(r2); got != "127.0.0.1" {
		t.Fatalf("proxyClientHost = %q, want 127.0.0.1", got)
	}
	// 直连非 127.0.0.1：uvicorn 默认不信任，不改写。
	r3 := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing", nil)
	r3.RemoteAddr = "10.0.0.1:1234"
	r3.Header.Set("X-Forwarded-For", "8.8.8.8")
	if got := proxyClientHost(r3); got != "10.0.0.1" {
		t.Fatalf("proxyClientHost = %q, want 10.0.0.1", got)
	}
	// X-Real-IP 不被 uvicorn 采信：remote_addr 仍是直连对端。
	r4 := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing", nil)
	r4.RemoteAddr = "127.0.0.1:1234"
	r4.Header.Set("X-Real-IP", "8.8.8.8")
	if got := proxyClientHost(r4); got != "127.0.0.1" {
		t.Fatalf("proxyClientHost = %q, want 127.0.0.1", got)
	}
}

func TestPlayMethodCoercion(t *testing.T) {
	mkReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing", nil)
		r.RemoteAddr = "127.0.0.1:1234"
		return r
	}
	// 整数 123 → "123"（psycopg2 适配进 varchar）。
	in, err := parseProgressInput(map[string]any{"PlayMethod": json.Number("123")}, mkReq())
	if err != nil || in.playMethod == nil || *in.playMethod != "123" || in.playMethodBad {
		t.Fatalf("int PlayMethod: %+v err=%v", in, err)
	}
	// 浮点 1.5 → "1.5"（Python repr）。
	in, err = parseProgressInput(map[string]any{"PlayMethod": json.Number("1.5")}, mkReq())
	if err != nil || in.playMethod == nil || *in.playMethod != "1.5" || in.playMethodBad {
		t.Fatalf("float PlayMethod: %+v err=%v", in, err)
	}
	// 布尔 true → "true"。
	in, err = parseProgressInput(map[string]any{"PlayMethod": true}, mkReq())
	if err != nil || in.playMethod == nil || *in.playMethod != "true" || in.playMethodBad {
		t.Fatalf("bool PlayMethod: %+v err=%v", in, err)
	}
	// 空串 falsy → 保留旧值。
	in, err = parseProgressInput(map[string]any{"PlayMethod": ""}, mkReq())
	if err != nil || in.playMethod != nil || in.playMethodBad {
		t.Fatalf("empty PlayMethod: %+v err=%v", in, err)
	}
	// dict 真值但适配失败 → 写盘时 500。
	in, err = parseProgressInput(map[string]any{"PlayMethod": map[string]any{"x": 1}}, mkReq())
	if err != nil || in.playMethod != nil || !in.playMethodBad {
		t.Fatalf("dict PlayMethod: %+v err=%v", in, err)
	}
	// remote_addr 取 uvicorn 改写后的 client host。
	r := mkReq()
	r.Header.Set("X-Forwarded-For", "8.8.8.8")
	in, err = parseProgressInput(map[string]any{}, r)
	if err != nil || in.remoteAddr != "8.8.8.8" {
		t.Fatalf("remoteAddr = %q err=%v", in.remoteAddr, err)
	}
}
