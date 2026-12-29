package proto

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// isWebRemuxStreamRequest 识别网页 remux 引擎标记：query mse=1/true 与
// 既有网页播放器头 X-Aetrix-Client: web-player；其余（0/非法/其他客户端）
// 不命中，第三方客户端行为零变化。
func TestIsWebRemuxStreamRequest(t *testing.T) {
	cases := []struct {
		name   string
		target string
		header string
		want   bool
	}{
		{"query_mse_1", "/emby/Videos/g/stream.mkv?static=true&mse=1", "", true},
		{"query_mse_true", "/emby/Videos/g/stream.mkv?mse=true", "", true},
		{"query_mse_upper", "/emby/Videos/g/stream.mkv?mse=TRUE", "", true},
		{"query_mse_0", "/emby/Videos/g/stream.mkv?mse=0", "", false},
		{"query_mse_bad", "/emby/Videos/g/stream.mkv?mse=banana", "", false},
		{"query_other_only", "/emby/Videos/g/stream.mkv?sign=x&uid=1", "", false},
		{"header_web_player", "/emby/Videos/g/stream.mkv", "web-player", true},
		{"header_other", "/emby/Videos/g/stream.mkv", "infuse", false},
		{"none", "/emby/Videos/g/stream.mkv", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			if tc.header != "" {
				req.Header.Set("X-Aetrix-Client", tc.header)
			}
			if got := isWebRemuxStreamRequest(req); got != tc.want {
				t.Fatalf("isWebRemuxStreamRequest = %v, want %v", got, tc.want)
			}
		})
	}
	if isWebRemuxStreamRequest(nil) {
		t.Fatal("nil request must not be marked")
	}
}
