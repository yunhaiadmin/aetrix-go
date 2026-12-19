package pyvalidate

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyjson"
)

func objWith(kv map[string]any) *pyjson.Obj {
	o := pyjson.New()
	for k, v := range kv {
		o.Set(k, v)
	}
	return o
}

func decode422(t *testing.T, rec *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	if rec.Code != 422 {
		t.Fatalf("status = %d, want 422 (body %s)", rec.Code, rec.Body.String())
	}
	var out struct {
		Detail []map[string]any `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode 422 body: %v (%s)", err, rec.Body.String())
	}
	return out.Detail
}

func TestValidateFieldsStringRuneLimits(t *testing.T) {
	// 3 个汉字 = 3 码点（不是 9 字节）：min=3 过、max=2 报 string_too_long。
	rec := httptest.NewRecorder()
	vals, ok := ValidateFields(rec, objWith(map[string]any{"name": "测试字"}), []FieldSpec{
		StrField("name", 3, 3),
	})
	if !ok || vals["name"] != "测试字" {
		t.Fatalf("3 runes should pass min3/max3, ok=%v vals=%v", ok, vals)
	}

	rec = httptest.NewRecorder()
	_, ok = ValidateFields(rec, objWith(map[string]any{"name": "测试字"}), []FieldSpec{
		StrField("name", -1, 2),
	})
	if ok {
		t.Fatal("4 runes should fail max2")
	}
	errs := decode422(t, rec)
	if errs[0]["type"] != "string_too_long" {
		t.Fatalf("type = %v", errs[0]["type"])
	}
	if !strings.Contains(errs[0]["msg"].(string), "at most 2 characters") {
		t.Fatalf("msg = %v", errs[0]["msg"])
	}
}

func TestValidateFieldsMissingAndOptional(t *testing.T) {
	rec := httptest.NewRecorder()
	vals, ok := ValidateFields(rec, objWith(map[string]any{}), []FieldSpec{
		OptStrField("nick", 10),
		DefStrField("role", "user", 1, 20),
	})
	if !ok {
		t.Fatalf("optional/default fields should pass: %s", rec.Body.String())
	}
	if vals["nick"] != nil || vals["role"] != "user" {
		t.Fatalf("vals = %v", vals)
	}

	rec = httptest.NewRecorder()
	_, ok = ValidateFields(rec, objWith(map[string]any{}), []FieldSpec{ReqStrField("name")})
	if ok {
		t.Fatal("required field missing should fail")
	}
	if errs := decode422(t, rec); errs[0]["type"] != "missing" {
		t.Fatalf("type = %v", errs[0]["type"])
	}
}

func TestValidateFieldsIntAndBoolLax(t *testing.T) {
	rec := httptest.NewRecorder()
	vals, ok := ValidateFields(rec, objWith(map[string]any{
		"n_int":   pyjson.Num{Raw: "12"},
		"n_str":   " 34 ",
		"n_bool":  true,
		"flag":    "yes",
		"flagOff": "0",
	}), []FieldSpec{
		IntField("n_int", 0, false),
		IntField("n_str", 0, false),
		IntField("n_bool", 0, false),
		BoolField("flag", false),
		BoolField("flagOff", true),
	})
	if !ok {
		t.Fatalf("lax conversions should pass: %s", rec.Body.String())
	}
	if vals["n_int"] != int64(12) || vals["n_str"] != int64(34) || vals["n_bool"] != int64(1) {
		t.Fatalf("int vals = %v", vals)
	}
	if vals["flag"] != true || vals["flagOff"] != false {
		t.Fatalf("bool vals = %v", vals)
	}

	// 带小数数值 → int_from_float；整数形态字符串解析失败 → int_parsing。
	rec = httptest.NewRecorder()
	_, ok = ValidateFields(rec, objWith(map[string]any{
		"n_int": pyjson.Num{Raw: "1.5"},
		"n_str": "1.5",
	}), []FieldSpec{
		IntField("n_int", 0, false),
		IntField("n_str", 0, false),
	})
	if ok {
		t.Fatal("fractional ints should fail")
	}
	errs := decode422(t, rec)
	if len(errs) != 2 || errs[0]["type"] != "int_from_float" || errs[1]["type"] != "int_parsing" {
		t.Fatalf("errs = %v", errs)
	}
}

func TestParseModelBodyAndParseIntParam(t *testing.T) {
	// 空体 → missing
	rec := httptest.NewRecorder()
	if _, ok := ParseModelBody(rec, httptest.NewRequest("POST", "/x", strings.NewReader(""))); ok {
		t.Fatal("empty body should fail")
	}
	if errs := decode422(t, rec); errs[0]["type"] != "missing" {
		t.Fatalf("errs = %v", errs)
	}
	// 坏 JSON → json_invalid；非 dict → dict_type
	rec = httptest.NewRecorder()
	if _, ok := ParseModelBody(rec, httptest.NewRequest("POST", "/x", strings.NewReader("{"))); ok {
		t.Fatal("bad json should fail")
	}
	if errs := decode422(t, rec); errs[0]["type"] != "json_invalid" {
		t.Fatalf("errs = %v", errs)
	}
	rec = httptest.NewRecorder()
	if _, ok := ParseModelBody(rec, httptest.NewRequest("POST", "/x", strings.NewReader("[1]"))); ok {
		t.Fatal("array body should fail")
	}
	if errs := decode422(t, rec); errs[0]["type"] != "dict_type" {
		t.Fatalf("errs = %v", errs)
	}
	// 正常 dict
	rec = httptest.NewRecorder()
	obj, ok := ParseModelBody(rec, httptest.NewRequest("POST", "/x", strings.NewReader(`{"a":1}`)))
	if !ok || obj == nil {
		t.Fatal("valid dict body should parse")
	}
	// parseIntParam
	if n, ok := ParseIntParam(httptest.NewRecorder(), "42", []any{"path", "id"}); !ok || n != 42 {
		t.Fatalf("ParseIntParam valid = %d %v", n, ok)
	}
	rec = httptest.NewRecorder()
	if _, ok := ParseIntParam(rec, "abc", []any{"path", "id"}); ok {
		t.Fatal("ParseIntParam invalid should fail")
	}
	if errs := decode422(t, rec); errs[0]["type"] != "int_parsing" {
		t.Fatalf("errs = %v", errs)
	}
}

func TestValidationErrorShape(t *testing.T) {
	rec := httptest.NewRecorder()
	ValidationError(rec, "json_invalid", []any{"body", 0}, "JSON decode error", pyjson.New(), "Expecting value")
	if rec.Code != 422 {
		t.Fatalf("status = %d", rec.Code)
	}
	want := `{"detail":[{"type":"json_invalid","loc":["body",0],"msg":"JSON decode error","input":{},"ctx":{"error":"Expecting value"}}]}`
	if got := rec.Body.String(); got != want {
		t.Fatalf("body = %s\nwant  = %s", got, want)
	}
}
