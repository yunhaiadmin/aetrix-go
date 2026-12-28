package redact

import (
	"strings"
	"testing"
)

func TestSecrets(t *testing.T) {
	cases := []struct{ in, leak string }{
		{"postgres://u:p4ss@host:5432/db", "p4ss"},
		{"https://api.telegram.org/bot123:AAEsec/sendMessage", "AAEsec"},
		{"Authorization: Bearer abc.def", "abc.def"},
		{"/x?api_key=key123&ok=1", "key123"},
		{"password=hunter2 token: tok123", "hunter2"},
	}
	for _, c := range cases {
		out := Secrets(c.in)
		if strings.Contains(out, c.leak) {
			t.Errorf("Secrets(%q) = %q 仍含 %q", c.in, out, c.leak)
		}
		if !strings.Contains(out, "<redacted>") {
			t.Errorf("Secrets(%q) = %q 缺脱敏标记", c.in, out)
		}
	}
	// 非敏感串原样返回（含 change-password 路由名、token_type）。
	for _, s := range []string{"/api/admin/auth/change-password", "token_type=Bearer", "status=200 ok=1", ""} {
		if got := Secrets(s); got != s {
			t.Errorf("Secrets(%q) = %q, want 原样", s, got)
		}
	}
	if got := Secrets("/x?api_key=key123&ok=1"); !strings.Contains(got, "ok=1") {
		t.Errorf("非敏感参数被误伤：%q", got)
	}
}
