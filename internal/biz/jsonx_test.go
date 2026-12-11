package biz

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParsePyJSONErrors(t *testing.T) {
	cases := []struct {
		in  string
		msg string
		pos int
	}{
		{"not json", "Expecting value", 0},
		{"", "Expecting value", 0},
		{`{"a": }`, "Expecting value", 6},
		{`{"a" 1}`, "Expecting ':' delimiter", 5},
		{`[1,2`, "Expecting ',' delimiter", 4},
		{`{"a":1} x`, "Extra data", 8},
		{`"abc`, "Unterminated string starting at", 0},
	}
	for _, c := range cases {
		_, err := ParsePyJSON([]byte(c.in))
		if err == nil {
			t.Fatalf("%q: expected error", c.in)
		}
		if err.Msg != c.msg || err.Pos != c.pos {
			t.Fatalf("%q: got (%q, %d), want (%q, %d)", c.in, err.Msg, err.Pos, c.msg, c.pos)
		}
	}
}

func TestParsePyJSONValuesAndOrder(t *testing.T) {
	v, err := ParsePyJSON([]byte(`{"b":1,"a":[1.5,"x",true,null],"c":{"z":0}}`))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	obj, ok := v.(*PyObj)
	if !ok {
		t.Fatalf("type = %T", v)
	}
	if len(obj.Keys) != 3 || obj.Keys[0] != "b" || obj.Keys[1] != "a" || obj.Keys[2] != "c" {
		t.Fatalf("keys = %v", obj.Keys)
	}
	b, merr := json.Marshal(obj)
	if merr != nil {
		t.Fatal(merr)
	}
	want := `{"b":1,"a":[1.5,"x",true,null],"c":{"z":0}}`
	if string(b) != want {
		t.Fatalf("marshal = %s, want %s", b, want)
	}
}

// 422 三形状的字节形态（与 FastAPI 探针实测对齐）。
func TestValidationErrorShapes(t *testing.T) {
	rec := httptest.NewRecorder()
	validationError(rec, "missing", []any{"body"}, "Field required", nil, "")
	want := `{"detail":[{"type":"missing","loc":["body"],"msg":"Field required","input":null}]}`
	if rec.Code != 422 || rec.Body.String() != want {
		t.Fatalf("missing: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	validationError(rec, "json_invalid", []any{"body", 0}, "JSON decode error", newPyObj(), "Expecting value")
	want = `{"detail":[{"type":"json_invalid","loc":["body",0],"msg":"JSON decode error","input":{},"ctx":{"error":"Expecting value"}}]}`
	if rec.Body.String() != want {
		t.Fatalf("json_invalid: %s", rec.Body.String())
	}

	v, _ := ParsePyJSON([]byte(`[1,2]`))
	rec = httptest.NewRecorder()
	validationError(rec, "dict_type", []any{"body"}, "Input should be a valid dictionary", v, "")
	want = `{"detail":[{"type":"dict_type","loc":["body"],"msg":"Input should be a valid dictionary","input":[1,2]}]}`
	if rec.Body.String() != want {
		t.Fatalf("dict_type: %s", rec.Body.String())
	}
}

func TestWriteJSONStarletteShape(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, 200, map[string]any{"a": "<b>&", "n": nil})
	if rec.Body.String() != `{"a":"<b>&","n":null}` {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q", ct)
	}
}

// 批 11a：writeDetail 的 5xx 走错误信封（detail 原文案保留 +
// code/message/request_id），非 5xx 形状逐字节不变（前端与
// Emby 客户端依赖 detail 文案与状态码语义，401/422 信封属 11c）。
func TestWriteDetail500Envelope(t *testing.T) {
	rec := httptest.NewRecorder()
	writeDetail(rec, 500, "服务器内部错误")
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body not json: %s", rec.Body.String())
	}
	if body["detail"] != "服务器内部错误" || body["message"] != "服务器内部错误" {
		t.Fatalf("detail/message = %v/%v", body["detail"], body["message"])
	}
	if body["code"] != "internal_error" {
		t.Fatalf("code = %v", body["code"])
	}
	if rid, _ := body["request_id"].(string); rid == "" {
		t.Fatalf("request_id missing: %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	writeDetail(rec, 500, "查询失败")
	body = nil
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != "query_failed" || body["detail"] != "查询失败" {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestWriteDetailNon500Unchanged(t *testing.T) {
	for _, c := range []struct {
		status int
		msg    string
		want   string
	}{
		{404, "Not Found", `{"detail":"Not Found"}`},
		{400, "参数错误", `{"detail":"参数错误"}`},
		{403, "当前客户端已被站点屏蔽", `{"detail":"当前客户端已被站点屏蔽"}`},
	} {
		rec := httptest.NewRecorder()
		writeDetail(rec, c.status, c.msg)
		if rec.Code != c.status || rec.Body.String() != c.want {
			t.Fatalf("writeDetail(%d, %q) = %d %s, want %s", c.status, c.msg, rec.Code, rec.Body.String(), c.want)
		}
	}
}

// 批 11c：biz 面 401/422 套错误信封（detail 原文案保留 +
// code/message/request_id）；401 code=unauthorized、
// 422 code=validation_failed。proto/readapi 协议面不走 biz
// writeDetail，形状不变。
func TestWriteDetail401422Envelope(t *testing.T) {
	for _, c := range []struct {
		status int
		msg    string
		code   string
	}{
		{401, "用户名或密码错误", "unauthorized"},
		{422, "user_id 不合法", "validation_failed"},
	} {
		rec := httptest.NewRecorder()
		writeDetail(rec, c.status, c.msg)
		if rec.Code != c.status {
			t.Fatalf("writeDetail(%d) status = %d", c.status, rec.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body not json: %s", rec.Body.String())
		}
		if body["detail"] != c.msg || body["message"] != c.msg || body["code"] != c.code {
			t.Fatalf("writeDetail(%d, %q) body = %s", c.status, c.msg, rec.Body.String())
		}
		if rid, _ := body["request_id"].(string); rid == "" {
			t.Fatalf("request_id missing: %s", rec.Body.String())
		}
	}
}

// 批 11c：钱包核销面 error_code 与 code 并表——双键同值输出，
// error_code 保留给既有消费方，code 与全站信封词表对齐。
func TestWriteDetailErrCodeDualKey(t *testing.T) {
	rec := httptest.NewRecorder()
	writeDetailErrCode(rec, 400, "兑换码不存在", "code_not_found")
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body not json: %s", rec.Body.String())
	}
	if body["detail"] != "兑换码不存在" || body["error_code"] != "code_not_found" || body["code"] != "code_not_found" {
		t.Fatalf("body = %s", rec.Body.String())
	}
	// errorCode 为空时双键都不出（原口径不变）。
	rec = httptest.NewRecorder()
	writeDetailErrCode(rec, 400, "兑换失败", "")
	if rec.Body.String() != `{"detail":"兑换失败"}` {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

// 批 13b 钉死：biz writeInternalError 文案「服务器内部错误」，
// 与 proto 面 "Internal Server Error" 不同，两面各保留。
func TestWriteInternalErrorDetailPinned(t *testing.T) {
	rec := httptest.NewRecorder()
	writeInternalError(rec, "some_failed")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), `"detail":"服务器内部错误"`) ||
		!strings.Contains(rec.Body.String(), `"code":"some_failed"`) {
		t.Fatalf("biz internal: %d %s", rec.Code, rec.Body.String())
	}
}
