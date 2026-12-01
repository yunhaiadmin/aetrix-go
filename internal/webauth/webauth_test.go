package webauth

import (
	"strings"
	"testing"
	"time"
)

var testSecret = []byte("test-secret-key-for-parity-0123456789")

// python-jose 以同一密钥签发的夹具令牌（exp 2100 / 已过期 /
// type=refresh），载荷 {sub:"42", tv:3, username:"alice",
// fid:"f"*32, jti:"5f83…"}。
const pyAccessToken = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiI0MiIsInR2IjozLCJ1c2VybmFtZSI6ImFsaWNlIiwiZmlkIjoiZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmYiLCJleHAiOjQxMDI0NDQ4MDAsInR5cGUiOiJhY2Nlc3MiLCJqdGkiOiI1ZjgzMzhiNTQ2OGY4ZDk4ODA4M2JhOWI3MzJhYjI3YyJ9.lI2C7yBly8D2kqjTGjy7K8JQT_N_m5FTcLnyqBhpj3Q"
const pyExpiredToken = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiI0MiIsInR2IjozLCJ1c2VybmFtZSI6ImFsaWNlIiwiZmlkIjoiZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmYiLCJleHAiOjk0NjY4NDgwMCwidHlwZSI6ImFjY2VzcyIsImp0aSI6IjVmODMzOGI1NDY4ZjhkOTg4MDgzYmE5YjczMmFiMjdjIn0.TP5LnyDxOlsqyDbH4U9nneMnGt4pwV_JvNaSiTErO08"
const pyRefreshToken = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiI0MiIsInR2IjozLCJ1c2VybmFtZSI6ImFsaWNlIiwiZmlkIjoiZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmZmYiLCJleHAiOjQxMDI0NDQ4MDAsInR5cGUiOiJyZWZyZXNoIiwianRpIjoiNWY4MzM4YjU0NjhmOGQ5ODgwODNiYTliNzMyYWIyN2MifQ.3CQmFI-1-6cBCqduX-Db79PY0yAxvoLEg5aN4H18ME4"

func TestDecodePythonFixture(t *testing.T) {
	p := Decode(testSecret, pyAccessToken, "access")
	if p == nil {
		t.Fatal("python token should decode")
	}
	if p["sub"] != "42" || p["username"] != "alice" {
		t.Fatalf("payload mismatch: %v", p)
	}
	if tv, ok := PyIntLoose(p["tv"]); !ok || tv != 3 {
		t.Fatalf("tv mismatch: %v", p["tv"])
	}
	if Decode(testSecret, pyAccessToken, "refresh") != nil {
		t.Fatal("type mismatch must fail")
	}
	if Decode(testSecret, pyExpiredToken, "access") != nil {
		t.Fatal("expired must fail")
	}
	if Decode(testSecret, pyRefreshToken, "refresh") == nil {
		t.Fatal("refresh fixture should decode as refresh")
	}
	if Decode([]byte("wrong-secret"), pyAccessToken, "access") != nil {
		t.Fatal("bad signature must fail")
	}
	if uid, ok := ResolveUserID(testSecret, pyAccessToken); !ok || uid != 42 {
		t.Fatalf("resolve: %d %v", uid, ok)
	}
}

func TestCreateAndDecodeRoundTrip(t *testing.T) {
	before := time.Now().Unix()
	tok := CreateAccessToken(testSecret, 7, map[string]any{"username": "bob", "sub": "evil", "tv": 99}, 5, "abc", 120)
	p := Decode(testSecret, tok, "access")
	if p == nil {
		t.Fatal("created token should decode")
	}
	if p["sub"] != "7" {
		t.Fatalf("reserved sub must not be overridden: %v", p["sub"])
	}
	if tv, _ := PyIntLoose(p["tv"]); tv != 5 {
		t.Fatalf("reserved tv must not be overridden: %v", p["tv"])
	}
	if p["fid"] != "abc" || p["username"] != "bob" {
		t.Fatalf("extra/fid mismatch: %v", p)
	}
	exp, _ := PyIntLoose(p["exp"])
	if exp < before+119*60 || exp > before+121*60 {
		t.Fatalf("exp out of window: %d", exp)
	}
	jti, _ := p["jti"].(string)
	if len(jti) != 32 {
		t.Fatalf("jti len: %q", jti)
	}
	rt := CreateRefreshToken(testSecret, 7, 5, "", 30)
	rp := Decode(testSecret, rt, "refresh")
	if rp == nil || rp["fid"] == "" || rp["fid"] == nil {
		t.Fatalf("refresh must carry a fresh fid: %v", rp)
	}
}

func TestPasswordParity(t *testing.T) {
	// Python hash_password("p@ss wörd") 的一条真实输出。
	pyHash := "$bcrypt-sha256$$2b$12$3hiMZfomILZKfJUZnT/H6eRqQQraNrh9DdnntTarcv7GUGpKvrlP6"
	if !VerifyPassword("p@ss wörd", pyHash) {
		t.Fatal("python new-format hash must verify")
	}
	if VerifyPassword("wrong", pyHash) {
		t.Fatal("wrong password must not verify")
	}
	// Python 旧格式（裸 bcrypt 72 字节口径）。
	oldHash := "$2b$12$eGdHAD31/1YpkoPqjKstnerf2BqIPuTHz6/sQLQ/Vh7qBnTE0YcmO"
	if !VerifyPassword("p@ss wörd", oldHash) {
		t.Fatal("python legacy hash must verify")
	}
	if !NeedsRehash(oldHash) || NeedsRehash(pyHash) || NeedsRehash("") {
		t.Fatal("needs_rehash mismatch")
	}
	if VerifyPassword("anything", DummyPasswordHash) {
		t.Fatal("dummy hash must not verify arbitrary passwords")
	}
	h, err := HashPassword("p@ss wörd")
	if err != nil || !strings.HasPrefix(h, BcryptSHA256Prefix) {
		t.Fatalf("hash: %v %q", err, h)
	}
	if !VerifyPassword("p@ss wörd", h) || VerifyPassword("p@ss wörd!", h) {
		t.Fatal("go hash round trip failed")
	}
	// 超 72 字节旧口径：截断后等价（Python 既有行为，照搬）。
	long := strings.Repeat("a", 100)
	h2, _ := HashPassword(long)
	if !VerifyPassword(long, h2) {
		t.Fatal("long password round trip failed")
	}
}

func TestPyIntLoose(t *testing.T) {
	cases := []struct {
		in   any
		want int64
		ok   bool
	}{
		{"42", 42, true},
		{"  -7 ", -7, true},
		{"1_000", 1000, true},
		{"_100", 0, false},
		{"100_", 0, false},
		{"1__00", 0, false},
		{"", 0, false},
		{"1.5", 0, false},
		{true, 1, true},
		{false, 0, true},
		{nil, 0, false},
		{float64(3.9), 3, true},
		{float64(-3.9), -3, true},
	}
	for _, c := range cases {
		got, ok := PyIntLoose(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("PyIntLoose(%v) = %d,%v want %d,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestSlidingLimiter(t *testing.T) {
	l := NewSlidingLimiter()
	for i := 0; i < 3; i++ {
		if ok, _ := l.Check("k", 3, 60); !ok {
			t.Fatalf("check %d should pass", i)
		}
	}
	if ok, retry := l.Check("k", 3, 60); ok || retry < 1 || retry > 61 {
		t.Fatalf("4th check should fail with retry in [1,61]: %v %d", ok, retry)
	}
	if ok, _ := l.Peek("k", 3, 60); ok {
		t.Fatal("peek should see full bucket")
	}
	if ok, _ := l.Peek("other", 3, 60); !ok {
		t.Fatal("peek on fresh key should pass")
	}
	l.Reset("k")
	if ok, _ := l.Check("k", 3, 60); !ok {
		t.Fatal("after reset should pass")
	}
}

func TestLockoutGuard(t *testing.T) {
	g := NewLockoutGuard()
	cfg := LockoutConfig{Enabled: true, AccountMax: 3, IPMax: 5, WindowSec: 900, LockSec: 900}
	for i := 0; i < 3; i++ {
		g.RecordFailure("portal", "Alice", "1.2.3.4", cfg)
	}
	blocked, retry := g.Check("portal", "alice", "9.9.9.9", cfg)
	if !blocked || retry < 1 {
		t.Fatalf("account should be locked: %v %d", blocked, retry)
	}
	// 锁定中不累加不续期。
	g.RecordFailure("portal", "alice", "9.9.9.9", cfg)
	g.RecordSuccess("portal", "alice")
	if blocked, _ := g.Check("portal", "alice", "9.9.9.9", cfg); blocked {
		t.Fatal("record_success must clear account lock")
	}
	// IP 维度保留：同 IP 换账号累计到 5 次锁 IP。
	for i := 0; i < 2; i++ {
		g.RecordFailure("portal", "bob", "1.2.3.4", cfg)
	}
	if blocked, _ := g.Check("portal", "carol", "1.2.3.4", cfg); !blocked {
		t.Fatal("ip should be locked after 5 failures across accounts")
	}
	// disabled 配置全放行。
	off := LockoutConfig{Enabled: false}
	if blocked, _ := g.Check("portal", "carol", "1.2.3.4", off); blocked {
		t.Fatal("disabled config must not block")
	}
}
