package biz

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

func paymentLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("支付日志行不是合法 JSON：%v，行：%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func TestSafeOrderIDStripsControlsAndTruncates(t *testing.T) {
	if got := safeOrderID("ORD-1\n{\"level\":\"ERROR\"}"); strings.Contains(got, "\n") {
		t.Fatalf("safeOrderID 未去换行：%q", got)
	}
	if got := safeOrderID(strings.Repeat("x", 500)); len(got) != 128 {
		t.Fatalf("safeOrderID 长度 = %d, want 128", len(got))
	}
}

func TestTopupNotifyHandleLogsArrivalAndVerifyFailure(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{log: slog.New(slog.NewJSONHandler(&buf, nil))}
	ctx := httpx.WithRequestID(context.Background(), "req-test-1")
	req := httptest.NewRequest(http.MethodPost,
		"/api/user/wallet/topup/notify?out_trade_no=ORD-9&trade_status=TRADE_SUCCESS&sign=should-not-appear",
		nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	s.topupNotifyHandle(rec, req, "merchant-key", false)
	if rec.Body.String() != "fail" {
		t.Fatalf("验签失败应回 fail，got %q", rec.Body.String())
	}
	lines := paymentLogLines(t, &buf)
	if len(lines) != 2 {
		t.Fatalf("日志行数 = %d, want 2（到达+验签失败），输出：%s", len(lines), buf.String())
	}
	if lines[0]["level"] != "INFO" || lines[0]["order_id"] != "ORD-9" ||
		lines[0]["request_id"] != "req-test-1" {
		t.Fatalf("到达行字段不符：%v", lines[0])
	}
	if lines[1]["level"] != "WARN" {
		t.Fatalf("验签失败应记 Warn：%v", lines[1])
	}
	if strings.Contains(buf.String(), "should-not-appear") ||
		strings.Contains(buf.String(), "merchant-key") {
		t.Fatalf("支付日志泄漏签名或 key：%s", buf.String())
	}
}

func TestTopupNotifyHandleLogsMissingConfigError(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{log: slog.New(slog.NewJSONHandler(&buf, nil))}
	req := httptest.NewRequest(http.MethodGet,
		"/api/user/wallet/topup/notify?out_trade_no=ORD-10&trade_status=TRADE_SUCCESS", nil)
	rec := httptest.NewRecorder()
	s.topupNotifyHandle(rec, req, "", true)
	lines := paymentLogLines(t, &buf)
	if len(lines) != 2 || lines[1]["level"] != "ERROR" {
		t.Fatalf("未配置应记 Error：%v", lines)
	}
}
