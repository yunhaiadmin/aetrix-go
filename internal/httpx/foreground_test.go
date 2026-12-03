package httpx

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// fakeRedis 是最小 RESP 服务端（SET/GET/PING），供写方→读方贯通
// 测试在进程内起一个真 Redis 协议对端（不依赖外部 Redis）。
type fakeRedis struct {
	mu   sync.Mutex
	data map[string]string
}

func fgOKHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
}

func (f *fakeRedis) serve(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(conn)
		}
	}()
	return ln.Addr().String()
}

func (f *fakeRedis) handle(conn net.Conn) {
	defer conn.Close()
	rd := bufio.NewReader(conn)
	for {
		args, err := readRESPArgs(rd)
		if err != nil {
			return
		}
		if len(args) == 0 {
			return
		}
		switch strings.ToUpper(args[0]) {
		case "PING":
			_, _ = conn.Write([]byte("+PONG\r\n"))
		case "SET":
			f.mu.Lock()
			f.data[args[1]] = args[2]
			f.mu.Unlock()
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "GET":
			f.mu.Lock()
			v, ok := f.data[args[1]]
			f.mu.Unlock()
			if !ok {
				_, _ = conn.Write([]byte("$-1\r\n"))
			} else {
				_, _ = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(v), v)
			}
		default:
			_, _ = conn.Write([]byte("-ERR unknown\r\n"))
		}
	}
}

func readRESPArgs(rd *bufio.Reader) ([]string, error) {
	line, err := rd.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("bad resp line %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("bad bulk hdr %q", hdr)
		}
		size, err := strconv.Atoi(hdr[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		total := 0
		for total < len(buf) {
			m, err := rd.Read(buf[total:])
			if err != nil {
				return nil, err
			}
			total += m
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

// TestForegroundWriteThenRead 是审计 PR-E 的核心断言：写方落键后，
// 工人读方（workers.ForegroundActive，读方未改动）能读到活跃——
// 证明「让路」从永不触发变为可触发。
func TestForegroundWriteThenRead(t *testing.T) {
	fr := &fakeRedis{data: map[string]string{}}
	addr := fr.serve(t)
	mini, err := workers.RedisFromURL("redis://" + addr + "/0")
	if err != nil || mini == nil {
		t.Fatalf("RedisFromURL: %v", err)
	}
	ctx := context.Background()

	if workers.ForegroundActive(ctx, mini, time.Minute) {
		t.Fatal("no write yet: ForegroundActive must be false")
	}

	h := ForegroundActivity(mini, fgOKHandler())
	// /emby/ 路径打点。
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/emby/Items", nil))
	if !workers.ForegroundActive(ctx, mini, time.Minute) {
		t.Fatal("after /emby/ request: ForegroundActive must be true (write side reaches read side)")
	}
	v, ok, err := mini.Get(ctx, workers.ForegroundKey)
	if err != nil || !ok {
		t.Fatalf("key must exist: ok=%v err=%v", ok, err)
	}
	if ts, perr := strconv.ParseFloat(v, 64); perr != nil || ts <= 0 {
		t.Fatalf("value must be wall-clock seconds float, got %q", v)
	}

	// 裸 Emby 路由（Go both() 挂载）也打点：清键后重打。
	fr.mu.Lock()
	fr.data = map[string]string{}
	fr.mu.Unlock()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/Users/u1/Items", nil))
	if !workers.ForegroundActive(ctx, mini, time.Minute) {
		t.Fatal("after bare Emby request: ForegroundActive must be true")
	}

	// /api/ 路径不打点（EA 面没有 /api/ Emby 路由）。
	fr.mu.Lock()
	fr.data = map[string]string{}
	fr.mu.Unlock()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if workers.ForegroundActive(ctx, mini, time.Minute) {
		t.Fatal("/api/health must not note foreground activity")
	}
}

func TestForegroundNilWriterAndPath(t *testing.T) {
	// writer 为 nil：不 panic、请求照常放行。
	h := ForegroundActivity(nil, fgOKHandler())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/emby/Items", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("nil writer: got %d", rec.Code)
	}
	cases := map[string]bool{
		"/emby/Items":          true,
		"/emby/System/Info":    true,
		"/Users/u/Items":       true,
		"/Videos/1/stream.mkv": true,
		"/api/health":          false,
		"/api/user/me":         false,
		"/":                    false,
	}
	for p, want := range cases {
		if got := ForegroundPath(p); got != want {
			t.Errorf("ForegroundPath(%q) = %v, want %v", p, got, want)
		}
	}
}
