package logging

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// 中央 logger 必须对 panic/error 等字段里的秘密形态脱敏，
// 各 recover 点裸记 panic 值也不许把令牌/DSN 写进日志。
func TestNewRedactsSecretsInAttrs(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "biz", "info")
	log.Error("boom", "panic", errors.New("postgres://u:p4ssw0rd@host/db token=tok123"))
	log.Warn("req", "path", "/api/x?api_key=key123&ok=1", "auth", "Bearer bearer123")
	out := buf.String()
	for _, leak := range []string{"p4ssw0rd", "tok123", "key123", "bearer123"} {
		if strings.Contains(out, leak) {
			t.Fatalf("日志泄露 %q：%s", leak, out)
		}
	}
	if !strings.Contains(out, "ok=1") {
		t.Fatalf("非敏感字段不应被误伤：%s", out)
	}
}
