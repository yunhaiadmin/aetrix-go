package proto

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// 分段计时日志（批 1 观测先行）：H1 /Studios 与 H4 /Persons 的
// 每段耗时与行数、冷/热缓存标识，必须是一行合法 JSON 且带 request_id。

func segmentsTestServer(t *testing.T) (*Server, *bytes.Buffer) {
	t.Helper()
	s := newTestServer(t)
	var buf bytes.Buffer
	s.log = slog.New(slog.NewJSONHandler(&buf, nil))
	return s, &buf
}

func parseLogLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	out := strings.TrimRight(buf.String(), "\n")
	if out == "" {
		t.Fatal("期望一条分段日志，实际无输出")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("分段日志不是合法 JSON：%v，行：%s", err, out)
	}
	return m
}

func TestLogStudiosSegments(t *testing.T) {
	s, buf := segmentsTestServer(t)
	ctx := httpx.WithRequestID(context.Background(), "req-studios-1")
	s.logStudiosSegments(ctx, studiosSegments{
		StudioMenuMs: 120, StudioMenuCache: "hit", StudioMenuCount: 16064,
		NetworkMenuMs: 5, NetworkMenuCache: "hit", NetworkMenuCount: 626,
		StudioItemsMs: 3400, StudioItemsCache: "cold", StudioItemsCount: 16064,
		NetworkItemsMs: 80, NetworkItemsCache: "hot", NetworkItemsCount: 626,
		TotalMs: 3605, TotalCount: 16690,
	})
	m := parseLogLine(t, buf)
	if m["msg"] != "studios segments" {
		t.Fatalf("msg = %v, want studios segments", m["msg"])
	}
	if m["request_id"] != "req-studios-1" {
		t.Fatalf("request_id = %v, want req-studios-1", m["request_id"])
	}
	for k, want := range map[string]any{
		"studio_menu_ms": float64(120), "studio_menu_cache": "hit",
		"studio_menu_count": float64(16064),
		"network_menu_ms":   float64(5), "network_menu_cache": "hit",
		"network_menu_count": float64(626),
		"studio_items_ms":    float64(3400), "studio_items_cache": "cold",
		"studio_items_count": float64(16064),
		"network_items_ms":   float64(80), "network_items_cache": "hot",
		"network_items_count": float64(626),
		"total_ms":            float64(3605), "total_count": float64(16690),
	} {
		if m[k] != want {
			t.Fatalf("%s = %v, want %v（全部：%v）", k, m[k], want, m)
		}
	}
}

func TestLogPersonsSegments(t *testing.T) {
	s, buf := segmentsTestServer(t)
	ctx := httpx.WithRequestID(context.Background(), "req-persons-1")
	s.logPersonsSegments(ctx, personsSegments{
		QueryMs: 210, Rows: 48210, DTOMs: 35, PageRows: 100, Total: 48210, TotalMs: 245,
	})
	m := parseLogLine(t, buf)
	if m["msg"] != "persons segments" {
		t.Fatalf("msg = %v, want persons segments", m["msg"])
	}
	if m["request_id"] != "req-persons-1" {
		t.Fatalf("request_id = %v, want req-persons-1", m["request_id"])
	}
	for k, want := range map[string]any{
		"query_ms": float64(210), "rows": float64(48210),
		"dto_ms": float64(35), "page_rows": float64(100),
		"total": float64(48210), "total_ms": float64(245),
	} {
		if m[k] != want {
			t.Fatalf("%s = %v, want %v（全部：%v）", k, m[k], want, m)
		}
	}
}
