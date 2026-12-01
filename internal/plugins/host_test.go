package plugins

import (
	"context"
	"log/slog"
	"testing"
)

func dummyHandler(status int) Handler {
	return func(ctx context.Context, req *Request) (int, any, error) {
		return status, map[string]any{}, nil
	}
}

func TestFindRouteExactBeatsPattern(t *testing.T) {
	h := &Host{
		log:           slog.Default(),
		routes:        map[routeKey]Handler{},
		metadata:      map[string]metaEntry{},
		metaState:     map[string]*metaState{},
		registered:    map[string]bool{},
		patternRoutes: nil,
	}
	h.addRoute("a.b", "user", "GET", "tickets/featured", dummyHandler(201))
	h.addRoute("a.b", "user", "GET", "tickets/{ticket_id}", dummyHandler(202))
	// 精确优先
	handler, params := h.findRoute("a.b", "user", "GET", "tickets/featured")
	if handler == nil {
		t.Fatal("no handler for exact")
	}
	st, _, _ := handler(context.Background(), &Request{})
	if st != 201 {
		t.Fatalf("exact status = %d, want 201", st)
	}
	if len(params) != 0 {
		t.Fatalf("exact params = %v", params)
	}
	// 模式捕获
	handler, params = h.findRoute("a.b", "user", "GET", "tickets/42")
	if handler == nil || params["ticket_id"] != "42" {
		t.Fatalf("pattern handler=%v params=%v", handler != nil, params)
	}
	st, _, _ = handler(context.Background(), &Request{})
	if st != 202 {
		t.Fatalf("pattern status = %d, want 202", st)
	}
	// 段数不等不命中、scope/method 不符不命中
	if handler, _ := h.findRoute("a.b", "user", "GET", "tickets/42/extra"); handler != nil {
		t.Fatal("segment count mismatch should not match")
	}
	if handler, _ := h.findRoute("a.b", "admin", "GET", "tickets/42"); handler != nil {
		t.Fatal("scope mismatch should not match")
	}
	if handler, _ := h.findRoute("a.b", "user", "POST", "tickets/42"); handler != nil {
		t.Fatal("method mismatch should not match")
	}
	if handler, _ := h.findRoute("x.y", "user", "GET", "tickets/42"); handler != nil {
		t.Fatal("plugin mismatch should not match")
	}
}
