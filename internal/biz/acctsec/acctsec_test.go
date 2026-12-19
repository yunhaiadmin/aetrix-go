package acctsec

import (
	"encoding/base32"
	"strings"
	"testing"
	"time"
)

func TestTOTPHotpAndMatchWindow(t *testing.T) {
	secret := "JBSWY3DPEHPK3PXP"
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	nowCounter := time.Now().Unix() / 30
	code := HotpCode(raw, uint64(nowCounter))
	if len(code) != 6 {
		t.Fatalf("code length = %d (%q)", len(code), code)
	}
	got, ok := MatchTOTPCounter(secret, code, nil)
	if !ok || got < nowCounter-1 || got > nowCounter+1 {
		t.Fatalf("match returned (%d,%v) for counter %d", got, ok, nowCounter)
	}
	// 已用过的 counter 不许重放。
	if _, ok := MatchTOTPCounter(secret, code, &nowCounter); ok {
		t.Fatal("same counter must not match again")
	}
	// 窗口 ±1：上一窗口的码仍可命中。
	prev := HotpCode(raw, uint64(nowCounter-1))
	if got, ok := MatchTOTPCounter(secret, prev, nil); !ok || got != nowCounter-1 {
		t.Fatalf("prev window: (%d,%v)", got, ok)
	}
	if _, ok := MatchTOTPCounter(secret, "000000", nil); ok && code != "000000" {
		t.Fatal("wrong code must not match")
	}
	if _, ok := MatchTOTPCounter(secret, "12345", nil); ok {
		t.Fatal("short code must not match")
	}
}

func TestChallengeTokenRoundTrip(t *testing.T) {
	svc := New(Deps{Secret: []byte("acctsec-unit-secret")})
	tok := svc.issueChallenge("register", 42, []byte("challenge-bytes"))
	got, err := svc.parseChallenge(tok, "register", 42)
	if err != nil || string(got) != "challenge-bytes" {
		t.Fatalf("parseChallenge = %q, %v", got, err)
	}
	if _, err := svc.parseChallenge(tok, "reauth", 42); err == nil {
		t.Fatal("wrong purpose must fail")
	}
	if _, err := svc.parseChallenge(tok, "register", 43); err == nil {
		t.Fatal("wrong user must fail")
	}
	if _, err := svc.parseChallenge("not-a-token", "register", 42); err == nil {
		t.Fatal("malformed token must fail")
	}
}

func TestSealUnsealRoundTrip(t *testing.T) {
	sealed, err := SealSecret("my-totp-secret", "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, "fernet-v1:") {
		t.Fatalf("sealed = %q", sealed)
	}
	plain, err := UnsealSecret(sealed, "key-1")
	if err != nil || plain != "my-totp-secret" {
		t.Fatalf("UnsealSecret = %q, %v", plain, err)
	}
	if _, err := UnsealSecret("plain", "key-1"); err == nil {
		t.Fatal("unsealed input must be rejected")
	}
}

func TestMaskEmailAndHelpers(t *testing.T) {
	cases := map[string]string{
		"":               "",
		"no-at":          "",
		"a@x.com":        "a***@x.com",
		"ab@x.com":       "a***@x.com",
		"abcd@x.com":     "a***d@x.com",
		"  abcd@x.com  ": "a***d@x.com",
		"测试甲@example.cn": "测***甲@example.cn",
	}
	for in, want := range cases {
		if got := MaskEmail(in); got != want {
			t.Errorf("MaskEmail(%q) = %q, want %q", in, got, want)
		}
	}
	if got := truncRunes("一二三四", 2); got != "一二" {
		t.Errorf("truncRunes = %q", got)
	}
	if got := pyISO(time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)); got != "2026-01-02T03:04:05.123456" {
		t.Errorf("pyISO = %q", got)
	}
	if got := pyISO(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)); got != "2026-01-02T03:04:05" {
		t.Errorf("pyISO whole = %q", got)
	}
}
