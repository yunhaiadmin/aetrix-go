package tgbot

import (
	"context"
	"strings"
	"testing"
)

func kbRows(mk map[string]any) [][]map[string]any {
	raw := mk["inline_keyboard"].([]any)
	rows := make([][]map[string]any, len(raw))
	for i, r := range raw {
		for _, b := range r.([]any) {
			rows[i] = append(rows[i], b.(map[string]any))
		}
	}
	return rows
}

func TestSupportVerifyCardShape(t *testing.T) {
	text, mk := supportVerifyCard("Aetrix")
	if !strings.Contains(text, "人工客服 · 安全验证") || !strings.Contains(text, "排查 Aetrix 的使用问题") {
		t.Fatalf("verify text: %s", text)
	}
	rows := kbRows(mk)
	want := []string{"人工工单", "清除浏览记录", "调整音量", "跳过片头"}
	if len(rows) != 4 {
		t.Fatalf("rows=%d want 4 single column", len(rows))
	}
	for i, w := range want {
		if len(rows[i]) != 1 || rows[i][0]["text"] != w {
			t.Fatalf("row %d = %v want %s", i, rows[i], w)
		}
	}
	if rows[0][0]["callback_data"] != "support:verify:ok" {
		t.Fatalf("ok callback: %v", rows[0][0])
	}
}

func TestSupportTypeCardShape(t *testing.T) {
	b := &Bot{}
	text, mk := b.supportTypeCard(context.Background())
	for _, s := range []string{"验证通过", "人工客服", "来源 · 主 Bot · 客服排障页", "请选择咨询类型"} {
		if !strings.Contains(text, s) {
			t.Fatalf("type text missing %q: %s", s, text)
		}
	}
	rows := kbRows(mk)
	if len(rows) != 3 {
		t.Fatalf("rows=%d want 3", len(rows))
	}
	for i, r := range rows {
		if len(r) != 2 {
			t.Fatalf("row %d len=%d want 2", i, len(r))
		}
	}
	if !strings.Contains(rows[0][0]["text"].(string), "售前咨询") ||
		!strings.Contains(rows[0][1]["text"].(string), "注册与绑定") ||
		!strings.Contains(rows[1][0]["text"].(string), "其他帮助") ||
		!strings.Contains(rows[1][1]["text"].(string), "常见问题") ||
		!strings.Contains(rows[2][0]["text"].(string), "官网注册") ||
		rows[2][1]["text"] != "取消" {
		t.Fatalf("type buttons: %v", rows)
	}
	if _, ok := rows[1][1]["url"]; !ok {
		t.Fatalf("faq must be url button: %v", rows[1][1])
	}
}

func TestSupportDescribeCardAndArgs(t *testing.T) {
	text, mk := supportDescribeCard("其他帮助")
	if !strings.Contains(text, "已选择 其他帮助") ||
		!strings.Contains(text, "支持文字、截图、视频或文件") ||
		!strings.Contains(text, "立即为您转接人工客服") {
		t.Fatalf("describe text: %s", text)
	}
	if rows := kbRows(mk); len(rows) != 1 || rows[0][0]["text"] != "取消" {
		t.Fatalf("describe buttons: %v", rows)
	}
	if !isSupportStartArg("support") || !isSupportStartArg("src_support") || isSupportStartArg("register") {
		t.Fatal("start arg matching wrong")
	}
}

func TestSupportStateGate(t *testing.T) {
	supportStates.Delete(int64(424242))
	b := &Bot{}
	msg := map[string]any{"text": "你好", "from": map[string]any{"id": float64(424242)}}
	if b.consumeSupportDescribe(context.Background(), 424242, msg) {
		t.Fatal("no state must not consume")
	}
	supportSet(424242, supportState{stage: "verified"})
	if b.consumeSupportDescribe(context.Background(), 424242, msg) {
		t.Fatal("verified stage must not consume describe")
	}
	supportStates.Delete(int64(424242))
}
