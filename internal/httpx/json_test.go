package httpx

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestWriteJSONShape(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, 200, map[string]any{"a": "<b>&"})
	if got, want := rec.Body.String(), `{"a":"<b>&"}`; got != want {
		t.Errorf("body = %q, want %q (no HTML escape, no trailing NL)", got, want)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestWriteJSONEncodeErrorEnvelope(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, 200, make(chan int))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("code = %d, want 500 envelope", rec.Code)
	}
}

func TestWriteDetailNon5xxUnchanged(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteDetail(rec, 404, "不存在")
	if got, want := rec.Body.String(), `{"detail":"不存在"}`; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestBearerVariants(t *testing.T) {
	mk := func(h string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		if h != "" {
			r.Header.Set("Authorization", h)
		}
		return r
	}
	if tok, ok := BearerToken(mk("bearer abc ")); !ok || tok != "abc " {
		t.Errorf("BearerToken no-trim = %q,%v", tok, ok)
	}
	if tok, ok := BearerToken(mk("Basic abc")); ok || tok != "" {
		t.Errorf("BearerToken wrong scheme = %q,%v", tok, ok)
	}
	if tok := BearerTokenTrimmed(mk("Bearer  abc ")); tok != "abc" {
		t.Errorf("BearerTokenTrimmed = %q", tok)
	}
	if tok := BearerReplaceAll(mk("Bearer Bearer abc")); tok != "abc" {
		t.Errorf("BearerReplaceAll = %q", tok)
	}
}

func TestStripNulls(t *testing.T) {
	in := map[string]any{"a": nil, "b": []any{map[string]any{"c": nil, "d": 1}}, "e": []map[string]any{{"f": nil, "g": 2}}}
	want := map[string]any{"b": []any{map[string]any{"d": 1}}, "e": []any{map[string]any{"g": 2}}}
	if got := StripNulls(in); !reflect.DeepEqual(got, want) {
		t.Errorf("StripNulls = %#v, want %#v", got, want)
	}
}
