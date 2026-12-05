package notify

// L-069 回归：TelegramChannel.postJSON 网络失败返回的 errText 会被
// 记入日志（Telegram 消息发送失败）与通知历史落库，不得含 Bot token。
// 假 token 仅用于测试，绝非真实凭证：123456:FAKE-TOKEN-FOR-TEST。

import (
	"context"
	"strings"
	"testing"
)

const l069FakeToken = "123456:FAKE-TOKEN-FOR-TEST"

func TestL069TelegramChannelPostJSONRedactsToken(t *testing.T) {
	c := &TelegramChannel{BotToken: l069FakeToken, Base: "http://127.0.0.1:1"}
	ok, errText := c.Deliver(context.Background(), 123, "标题", "内容")
	if ok {
		t.Fatal("Deliver against closed port should fail")
	}
	if strings.Contains(errText, l069FakeToken) {
		t.Fatalf("Deliver errText leaks token: %q", errText)
	}
	if !strings.Contains(errText, "<redacted>") {
		t.Fatalf("Deliver errText lost the URL shape: %q", errText)
	}
	if !strings.Contains(errText, "sendMessage") {
		t.Fatalf("Deliver errText lost diagnosable context: %q", errText)
	}
}
