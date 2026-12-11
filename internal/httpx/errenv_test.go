package httpx

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

// 批 11a：5xx 错误信封 {detail, code, message, request_id}。
// detail 保留原文案（前端 toUserMessage/toAdminError 透传 detail，
// 状态码语义不变），code 为稳定机器码，message 与 detail 同文案
// （新调用方读 message/code，老调用方读 detail），request_id 与
// X-Request-Id 响应头一致，可拿去日志里定位。

func TestWriteErrorEnvelopeShape(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set(RequestIDHeader, "req-abc-123")
	WriteError(rec, 500, CodeInternalError, "服务器内部错误")
	if rec.Code != 500 {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body not json: %v (%s)", err, rec.Body.String())
	}
	if body["detail"] != "服务器内部错误" || body["message"] != "服务器内部错误" {
		t.Fatalf("detail/message = %v/%v", body["detail"], body["message"])
	}
	if body["code"] != CodeInternalError {
		t.Fatalf("code = %v", body["code"])
	}
	if body["request_id"] != "req-abc-123" {
		t.Fatalf("request_id = %v", body["request_id"])
	}
	// detail 必须排第一（老解析器/对拍按前缀读时不变）。
	if !strings.HasPrefix(rec.Body.String(), `{"detail":"服务器内部错误",`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestWriteErrorGeneratesRequestID(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, 503, CodeServiceBusy, "服务繁忙")
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	rid, _ := body["request_id"].(string)
	if rid == "" {
		t.Fatalf("request_id missing: %s", rec.Body.String())
	}
	if rec.Header().Get(RequestIDHeader) != rid {
		t.Fatalf("header %q != body request_id %q", rec.Header().Get(RequestIDHeader), rid)
	}
}

func TestDefaultCodeForVague500(t *testing.T) {
	cases := []struct {
		status  int
		message string
		want    string
	}{
		{500, "服务器内部错误", CodeInternalError},
		{500, "内部错误", CodeInternalError},
		{500, "Internal Server Error", CodeInternalError},
		{500, "查询失败", CodeQueryFailed},
		{500, "保存失败", CodeSaveFailed},
		{500, "操作失败", CodeOperationFailed},
		{503, "服务繁忙", CodeServiceBusy},
		{500, "某个具体失败", CodeInternalError},
		{404, "Not Found", ""},
		{400, "参数错误", ""},
	}
	for _, c := range cases {
		if got := DefaultCodeFor(c.status, c.message); got != c.want {
			t.Errorf("DefaultCodeFor(%d, %q) = %q, want %q", c.status, c.message, got, c.want)
		}
	}
}

func TestHTTPErrorType(t *testing.T) {
	e := &HTTPError{Status: 404, Detail: "源人物不存在"}
	if e.Error() != "源人物不存在" {
		t.Fatalf("Error() = %q", e.Error())
	}
	var err error = e
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 404 {
		t.Fatalf("errors.As: %+v", he)
	}
}
