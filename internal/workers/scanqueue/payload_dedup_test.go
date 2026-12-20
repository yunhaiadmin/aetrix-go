package scanqueue

// 坏载荷 ACK 时清 dedup 标记的回归（2026-12-19 线上自检发现）。
//
// 事故：管理端手动扫描载荷把 library_id 写成了字符串 "14"
// （pushScanRequestFull 用 dumpPyJSON 序列化 int64），worker 解析
// 失败后按 Python 口径 ACK 丢弃，但 ack 收到 libID=0 不执行 SREM，
// aetrix:scan:dedup 里的 14 残留到 1 小时 EXPIRE，期间该库的扫描
// 全被当成「已在队列」。

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

func TestPayloadLibraryID(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int64
	}{
		{"整数载荷", `{"library_id": 14, "trigger": "manual", "force_full": false}`, 14},
		{"历史字符串载荷", `{"library_id": "14", "trigger": "manual"}`, 14},
		{"带空格整数字符串", `{"library_id": " 14 "}`, 14},
		{"零值", `{"library_id": 0}`, 0},
		{"负数", `{"library_id": -3}`, 0},
		{"非数字串", `{"library_id": "abc"}`, 0},
		{"为空", `{"library_id": null}`, 0},
		{"缺键", `{"trigger": "manual"}`, 0},
		{"非法 JSON", `not-json`, 0},
		{"空串", ``, 0},
	}
	for _, c := range cases {
		if got := payloadLibraryID(c.raw); got != c.want {
			t.Fatalf("%s: payloadLibraryID=%d, want %d", c.name, got, c.want)
		}
	}
}

// dedupFakeRESP 记录 LREM/SREM，验证坏载荷 ACK 清 dedup。
type dedupFakeRESP struct {
	mu    sync.Mutex
	lrem  []string
	srem  []string
	conns int
}

func (f *dedupFakeRESP) serve(t *testing.T) string {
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

func (f *dedupFakeRESP) handle(conn net.Conn) {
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
			hdr = strings.TrimRight(hdr, "\r\n")
			l, _ := strconv.Atoi(strings.TrimPrefix(hdr, "$"))
			buf := make([]byte, l+2)
			if _, err := rd.Read(buf); err != nil {
				return
			}
			args = append(args, string(buf[:l]))
		}
		if len(args) == 0 {
			return
		}
		switch strings.ToUpper(args[0]) {
		case "LREM":
			f.mu.Lock()
			f.lrem = append(f.lrem, args[len(args)-1])
			f.mu.Unlock()
			fmt.Fprint(conn, ":1\r\n")
		case "SREM":
			f.mu.Lock()
			if len(args) > 2 {
				f.srem = append(f.srem, args[2])
			}
			f.mu.Unlock()
			fmt.Fprint(conn, ":1\r\n")
		default:
			fmt.Fprint(conn, "+OK\r\n")
		}
	}
}

func TestSkipBadPayloadClearsDedup(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantSREM   string
		wantNoSREM bool
	}{
		{"历史字符串载荷", `{"library_id": "14", "trigger": "manual", "force_full": false, "enqueued_at": 1766000000.0}`, "14", false},
		{"库不存在的整数载荷", `{"library_id": 9, "trigger": "manual"}`, "9", false},
		{"完全无法解析", `not-json`, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &dedupFakeRESP{}
			addr := fake.serve(t)
			redis, err := workers.RedisFromURL("redis://" + addr + "/0")
			if err != nil {
				t.Fatalf("RedisFromURL: %v", err)
			}
			r := &Runner{redis: redis, log: slog.Default()}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r.skipBadPayload(ctx, c.raw, fmt.Errorf("载荷 JSON 坏"))
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if len(fake.lrem) != 1 || fake.lrem[0] != c.raw {
				t.Fatalf("应 LREM 掉坏载荷 raw，got %v", fake.lrem)
			}
			if c.wantNoSREM {
				if len(fake.srem) != 0 {
					t.Fatalf("无法解析出库号时不应 SREM，got %v", fake.srem)
				}
				return
			}
			if len(fake.srem) != 1 || fake.srem[0] != c.wantSREM {
				t.Fatalf("应 SREM dedup %q，got %v", c.wantSREM, fake.srem)
			}
		})
	}
}
