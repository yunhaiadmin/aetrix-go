package notify

import (
	"strings"
	"testing"
)

// TruncateCaption：不超限原样、超限按码点截断并补未闭合标签。
func TestTruncateCaption(t *testing.T) {
	if got := TruncateCaption("短文本", 1024); got != "短文本" {
		t.Fatalf("short: %q", got)
	}
	long := strings.Repeat("字", 2000)
	got := TruncateCaption(long, 1024)
	if len([]rune(got)) != 1016 {
		t.Fatalf("long len = %d, want 1016", len([]rune(got)))
	}
	html := "<b>" + strings.Repeat("a", 2000)
	got = TruncateCaption(html, 1024)
	if !strings.HasSuffix(got, "</b>") {
		t.Fatalf("unclosed b not closed: tail %q", got[len(got)-12:])
	}
	if len([]rune(got)) > 1024 {
		t.Fatalf("html len = %d > 1024", len([]rune(got)))
	}
	// 截断点落在标签中间：未闭合标签尾巴应被砍掉。
	mid := strings.Repeat("a", 1014) + "<b>粗" + strings.Repeat("c", 100)
	got = TruncateCaption(mid, 1024)
	if strings.Contains(got, "<b") && !strings.HasSuffix(got, "</b>") {
		t.Fatalf("mid-tag cut wrong: %q", got[len(got)-16:])
	}
}

// IsSafeWebhookURL：SSRF 守卫——内网/保留地址与非 http(s) 一律拒。
func TestIsSafeWebhookURL(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1/hook",
		"http://10.0.0.5/hook",
		"http://172.16.0.1/hook",
		"http://192.168.1.1/hook",
		"http://169.254.1.1/hook",
		"http://[::1]/hook",
		"ftp://example.com/hook",
		"http://localhost/hook",
		"http://192.0.2.10/hook",
		"http://198.51.100.7/hook",
		"http://203.0.113.9/hook",
		"http://198.18.0.1/hook",
		"http://240.0.0.1/hook",
		"",
		"not-a-url",
	}
	for _, u := range blocked {
		if IsSafeWebhookURL(u) {
			t.Errorf("expected blocked: %q", u)
		}
	}
	allowed := []string{
		"https://example.com/hook",
		"http://8.8.8.8/hook",
		"https://hooks.slack.com/services/xxx",
	}
	for _, u := range allowed {
		if !IsSafeWebhookURL(u) {
			t.Errorf("expected allowed: %q", u)
		}
	}
}

// orderedJSON：键序保真＋中文不转义（对齐 Python json.dumps
// ensure_ascii=False 的出站形态）。
func TestOrderedJSONMarshal(t *testing.T) {
	payload := orderedJSON{
		{"mailboxId", int64(82449)},
		{"to", "user@example.com"},
		{"subject", "验证码"},
		{"bodyText", "内容 <b> &"},
	}
	out, err := payload.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.HasPrefix(s, `{"mailboxId": 82449, "to": "user@example.com"`) {
		t.Fatalf("order/escape wrong: %s", s)
	}
	if !strings.Contains(s, "验证码") || !strings.Contains(s, "内容 <b> &") {
		t.Fatalf("unicode/html escaping wrong: %s", s)
	}
}

// pyHTMLEscape 对齐 Python html.escape(quote=True)。
func TestPyHTMLEscape(t *testing.T) {
	got := pyHTMLEscape(`<a href="x">&'</a>`)
	want := `&lt;a href=&quot;x&quot;&gt;&amp;&#x27;&lt;/a&gt;`
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// truncRunes 按码点截断（对齐 Python str[:n]）。
func TestTruncRunes(t *testing.T) {
	if got := truncRunes("你好世界", 2); got != "你好" {
		t.Fatalf("got %q", got)
	}
	if got := truncRunes("abc", 10); got != "abc" {
		t.Fatalf("got %q", got)
	}
}
