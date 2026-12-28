package safego

import (
	"strings"
	"testing"
)

// 同 label 高频 panic（webauth 200ms 循环等）只许打一条堆栈，
// 其余抑制计数，避免日志洪水。
func TestRunThrottlesRepeatedPanicSameLabel(t *testing.T) {
	log, buf := captureLogger()
	for i := 0; i < 5; i++ {
		Run(log, "unit-test-throttle", func() { panic("boom-throttle") })
	}
	out := buf.String()
	if n := strings.Count(out, "boom-throttle"); n != 1 {
		t.Fatalf("panic 日志条数 = %d, want 1，输出：%s", n, out)
	}
}

// panic 值可能带令牌/DSN/密码，落日志前必须脱敏并截断。
func TestRunRedactsPanicValue(t *testing.T) {
	log, buf := captureLogger()
	Run(log, "unit-test-redact", func() {
		panic("dial postgres://user:s3cr3tpass@db.internal:5432/prod failed token=abc123 Bearer xyz789 https://api.telegram.org/bot123456:AAEsecret/sendMessage")
	})
	out := buf.String()
	for _, leak := range []string{"s3cr3tpass", "abc123", "xyz789", "AAEsecret"} {
		if strings.Contains(out, leak) {
			t.Fatalf("panic 日志泄露 %q：%s", leak, out)
		}
	}
	if !strings.Contains(out, "<redacted>") {
		t.Fatalf("panic 日志应含脱敏标记：%s", out)
	}
}
