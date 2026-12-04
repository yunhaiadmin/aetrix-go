package fswatcher

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// fakeRESP 是最小 RESP 服务端（SET/GET），供状态发布测试。
type fakeRESP struct {
	mu   sync.Mutex
	data map[string]string
}

func (f *fakeRESP) serve(t *testing.T) string {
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

func (f *fakeRESP) handle(conn net.Conn) {
	defer conn.Close()
	rd := bufio.NewReader(conn)
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if !strings.HasPrefix(line, "*") {
			return
		}
		n, _ := strconv.Atoi(line[1:])
		args := make([]string, 0, n)
		for i := 0; i < n; i++ {
			hdr, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			size, _ := strconv.Atoi(strings.TrimRight(hdr, "\r\n")[1:])
			buf := make([]byte, size+2)
			total := 0
			for total < len(buf) {
				m, err := rd.Read(buf[total:])
				if err != nil {
					return
				}
				total += m
			}
			args = append(args, string(buf[:size]))
		}
		if len(args) == 0 {
			return
		}
		switch strings.ToUpper(args[0]) {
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
			_, _ = conn.Write([]byte("-ERR\r\n"))
		}
	}
}

// TestPublishStatusRoundTrip：发布后读方（RedisMini.Get）能拿到
// 与 Status() 同形状的快照（biz fs-watch/status 的组装前提）。
func TestPublishStatusRoundTrip(t *testing.T) {
	fr := &fakeRESP{data: map[string]string{}}
	addr := fr.serve(t)
	mini, err := workers.RedisFromURL("redis://" + addr + "/0")
	if err != nil || mini == nil {
		t.Fatalf("RedisFromURL: %v", err)
	}
	r := New(nil, nil, Config{}, slog.Default())
	r.SetStatusRedis(mini)
	r.PublishStatus(context.Background())

	raw, ok, err := mini.Get(context.Background(), workers.FSWatchStatusKey)
	if err != nil || !ok {
		t.Fatalf("published key missing: ok=%v err=%v", ok, err)
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		t.Fatalf("snapshot not JSON: %v", err)
	}
	for _, key := range []string{"available", "running", "sync_running", "debounce_sec",
		"min_interval_sec", "reconcile_interval_sec", "watched_libraries", "degraded",
		"pending_retries", "stats", "ts"} {
		if _, present := snap[key]; !present {
			t.Errorf("snapshot missing key %q", key)
		}
	}
	if snap["available"] != true {
		t.Errorf("available = %v, want true", snap["available"])
	}
	// 节流：5 秒内第二次发布不重复写（键值 ts 不变）。
	ts1 := snap["ts"]
	r.PublishStatus(context.Background())
	raw2, _, _ := mini.Get(context.Background(), workers.FSWatchStatusKey)
	var snap2 map[string]any
	_ = json.Unmarshal([]byte(raw2), &snap2)
	if snap2["ts"] != ts1 {
		t.Error("second publish within throttle window must be skipped")
	}
	// 未注入 Redis 时发布是无操作（不 panic）。
	r2 := New(nil, nil, Config{}, slog.Default())
	r2.PublishStatus(context.Background())
}
