package httpx

import (
	"errors"
	"testing"
)

// RedactBotToken：真实请求 URL、url.Error 形态、行尾退化形态、无 token 直通。
func TestRedactBotToken(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "request url",
			in:   "https://api.telegram.org/bot123456:FAKE-TOKEN-FOR-TEST/getUpdates?offset=0&timeout=30",
			want: "https://api.telegram.org/bot<redacted>/getUpdates?offset=0&timeout=30",
		},
		{
			name: "url.Error form",
			in:   `Get "https://api.telegram.org/bot123456:FAKE-TOKEN-FOR-TEST/sendMessage": dial tcp: connection refused`,
			want: `Get "https://api.telegram.org/bot<redacted>/sendMessage": dial tcp: connection refused`,
		},
		{
			name: "trailing token without method",
			in:   "parse \"https://api.telegram.org/bot123456:FAKE-TOKEN-FOR-TEST\"",
			want: "parse \"https://api.telegram.org/bot<redacted>\"",
		},
		{
			name: "no token passthrough",
			in:   "getUpdates HTTP 500",
			want: "getUpdates HTTP 500",
		},
		{
			name: "empty passthrough",
			in:   "",
			want: "",
		},
		{
			name: "keeps surrounding context",
			in:   "Telegram 不可达：*url.Error: Get \"https://api.telegram.org/bot123456:FAKE-TOKEN-FOR-TEST/getMe\": connection reset by peer",
			want: "Telegram 不可达：*url.Error: Get \"https://api.telegram.org/bot<redacted>/getMe\": connection reset by peer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactBotToken(tc.in); got != tc.want {
				t.Fatalf("RedactBotToken(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRedactBotTokenErr(t *testing.T) {
	if got := RedactBotTokenErr(nil); got != nil {
		t.Fatalf("RedactBotTokenErr(nil) = %v, want nil", got)
	}
	err := errors.New(`Get "https://api.telegram.org/bot123456:FAKE-TOKEN-FOR-TEST/getUpdates": EOF`)
	got := RedactBotTokenErr(err)
	if got == nil {
		t.Fatal("RedactBotTokenErr returned nil")
	}
	if got == err {
		t.Fatal("RedactBotTokenErr returned the original error")
	}
	if want := `Get "https://api.telegram.org/bot<redacted>/getUpdates": EOF`; got.Error() != want {
		t.Fatalf("got %q, want %q", got.Error(), want)
	}
}
