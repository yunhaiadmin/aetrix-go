package parity

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// 桩服务：old 与 new 只在预设点上有差异，验证对拍工具能抓出差异、
// 也能放过仅易变字段不同的响应。
func stubOld() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"healthy","service":"em","timestamp":"2026-01-01T00:00:00.000001"}`)
	})
	mux.HandleFunc("GET /api/echo", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"a":1,"nested":{"b":"x"}}`)
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true}`)
	})
	return mux
}

func stubNew() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"healthy","service":"em","timestamp":"2026-01-01T00:00:09.999999"}`)
	})
	mux.HandleFunc("GET /api/echo", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"a":2,"nested":{"b":"x"}}`)
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"ok":true}`)
	})
	return mux
}

func TestRunDetectsDifferences(t *testing.T) {
	oldSrv := httptest.NewServer(stubOld())
	defer oldSrv.Close()
	newSrv := httptest.NewServer(stubNew())
	defer newSrv.Close()

	cases := []Case{
		{Name: "health (only timestamp differs)", Method: "GET", Path: "/api/health"},
		{Name: "echo value differs", Method: "GET", Path: "/api/echo"},
		{Name: "status differs", Method: "GET", Path: "/api/status"},
	}
	client := &http.Client{Timeout: 5 * time.Second}
	results := Run(context.Background(), client, oldSrv.URL, newSrv.URL, cases, map[string]bool{"timestamp": true})

	pass, fail := Summarize(results)
	if pass != 1 || fail != 2 {
		t.Fatalf("pass=%d fail=%d, want 1/2; results=%+v", pass, fail, results)
	}
	if !results[0].Pass {
		t.Errorf("health case should pass (timestamp ignored), details=%v", results[0].Details)
	}
	if results[1].Pass || len(results[1].Details) == 0 {
		t.Errorf("echo case should fail with diff details, got %+v", results[1])
	}
	if results[2].Pass {
		t.Errorf("status case should fail, got %+v", results[2])
	}
}

func TestRunIdenticalStubsAllPass(t *testing.T) {
	srv := httptest.NewServer(stubOld())
	defer srv.Close()
	cases := []Case{{Name: "health", Method: "GET", Path: "/api/health"}}
	client := &http.Client{Timeout: 5 * time.Second}
	results := Run(context.Background(), client, srv.URL, srv.URL, cases, map[string]bool{"timestamp": true})
	if pass, fail := Summarize(results); pass != 1 || fail != 0 {
		t.Fatalf("identical stubs: pass=%d fail=%d, want 1/0", pass, fail)
	}
}

func TestLoadCasesShapes(t *testing.T) {
	wrapped, err := LoadCases([]byte(`{"cases":[{"name":"a","method":"GET","path":"/x"}]}`))
	if err != nil || len(wrapped) != 1 || wrapped[0].Path != "/x" {
		t.Fatalf("wrapped shape: %v %+v", err, wrapped)
	}
	bare, err := LoadCases([]byte(`[{"name":"b","method":"POST","path":"/y","body":"{}"}]`))
	if err != nil || len(bare) != 1 || bare[0].Method != "POST" {
		t.Fatalf("bare shape: %v %+v", err, bare)
	}
}
