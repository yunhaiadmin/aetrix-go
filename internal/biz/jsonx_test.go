package biz

import (
	"encoding/json"
	"net/http/httptest"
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
