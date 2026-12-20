package biz

// 手动扫描/重刮入队载荷序列化回归（2026-12-19 线上自检发现）。
//
// 事故：pushScanRequestFull / pushScanRequest 用 dumpPyJSON 序列化
// PyObj，library_id 直接塞 Go int64，dumpPyJSON 走 default 分支
// fmt.Sprint + 引号 → {"library_id": "14"}；scanqueue worker 按
// int64 反序列化失败，把载荷当坏载荷 ACK 丢弃，点了扫描不生效，
// 还残留 aetrix:scan:dedup。修复：library_id 用 PyNum 输出 JSON
// 整数，同时 dumpPyJSON 补齐 Go 整数类型的数字渲染。

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// scanFakeRESP 是最小 RESP 服务端：PING / SADD / EXPIRE / LLEN / RPUSH
// / SREM，记录 RPUSH 载荷与 SREM 成员。
type scanFakeRESP struct {
	mu        sync.Mutex
	rpush     []string
	srem      []string
	failRPUSH bool
}

func (f *scanFakeRESP) serve(t *testing.T) string {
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

func (f *scanFakeRESP) handle(conn net.Conn) {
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
		case "PING":
			fmt.Fprint(conn, "+PONG\r\n")
		case "SADD":
			fmt.Fprint(conn, ":1\r\n")
		case "EXPIRE":
			fmt.Fprint(conn, ":1\r\n")
		case "LLEN":
			fmt.Fprint(conn, ":1\r\n")
		case "RPUSH":
			f.mu.Lock()
			fail := f.failRPUSH
			if !fail && len(args) > 2 {
				f.rpush = append(f.rpush, args[2])
			}
			f.mu.Unlock()
			if fail {
				fmt.Fprint(conn, "-ERR rpush failed\r\n")
			} else {
				fmt.Fprint(conn, ":1\r\n")
			}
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

// scanQueuePayload 是 scanqueue worker 的载荷结构（前四个标准键）。
type scanQueuePayload struct {
	LibraryID    int64   `json:"library_id"`
	Trigger      string  `json:"trigger"`
	ForceFull    bool    `json:"force_full"`
	EnqueuedAt   float64 `json:"enqueued_at"`
	ScrapePolicy string  `json:"scrape_policy,omitempty"`
}

func TestPushScanRequestFullPayloadIsJSONInt(t *testing.T) {
	fake := &scanFakeRESP{}
	t.Setenv("REDIS_URL", "redis://"+fake.serve(t)+"/0")
	created, task, err := pushScanRequestFull(14, "manual", false)
	if err != nil {
		t.Fatalf("pushScanRequestFull: %v", err)
	}
	if !created {
		t.Fatal("首次入队 created 应为 true")
	}
	if got := pyIntOf(task.Vals["library_id"]); got != 14 {
		t.Fatalf("task.library_id=%d, want 14", got)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.rpush) != 1 {
		t.Fatalf("应 RPUSH 1 条，got %d", len(fake.rpush))
	}
	raw := fake.rpush[0]
	if !json.Valid([]byte(raw)) {
		t.Fatalf("载荷不是合法 JSON: %s", raw)
	}
	if strings.Contains(raw, `"library_id": "`) || strings.Contains(raw, `"library_id":"`) {
		t.Fatalf("library_id 被序列化成字符串: %s", raw)
	}
	var got scanQueuePayload
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("scanqueue 载荷反序列化失败: %v（raw=%s）", err, raw)
	}
	if got.LibraryID != 14 || got.Trigger != "manual" || got.ForceFull {
		t.Fatalf("载荷字段不符: %+v", got)
	}
	if got.EnqueuedAt <= 0 {
		t.Fatalf("enqueued_at 应为正数: %v", got.EnqueuedAt)
	}
}

func TestPushScanRequestRescrapePayloadIsJSONInt(t *testing.T) {
	fake := &scanFakeRESP{}
	t.Setenv("REDIS_URL", "redis://"+fake.serve(t)+"/0")
	created, err := pushScanRequest(7, "rescrape", "all")
	if err != nil {
		t.Fatalf("pushScanRequest: %v", err)
	}
	if !created {
		t.Fatal("首次入队 created 应为 true")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.rpush) != 1 {
		t.Fatalf("应 RPUSH 1 条，got %d", len(fake.rpush))
	}
	var got scanQueuePayload
	if err := json.Unmarshal([]byte(fake.rpush[0]), &got); err != nil {
		t.Fatalf("scanqueue 载荷反序列化失败: %v（raw=%s）", err, fake.rpush[0])
	}
	if got.LibraryID != 7 || got.Trigger != "rescrape" || got.ScrapePolicy != "all" {
		t.Fatalf("载荷字段不符: %+v（raw=%s）", got, fake.rpush[0])
	}
}

func TestPushScanRequestClearsDedupOnRPushFailure(t *testing.T) {
	fake := &scanFakeRESP{failRPUSH: true}
	t.Setenv("REDIS_URL", "redis://"+fake.serve(t)+"/0")
	if _, _, err := pushScanRequestFull(21, "manual", false); err == nil {
		t.Fatal("RPUSH 失败应回错")
	}
	fake.mu.Lock()
	if len(fake.srem) != 1 || fake.srem[0] != "21" {
		t.Fatalf("RPUSH 失败应 SREM dedup 21，got %v", fake.srem)
	}
	fake.mu.Unlock()
	if _, err := pushScanRequest(22, "rescrape", ""); err == nil {
		t.Fatal("RPUSH 失败应回错")
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.srem) != 2 || fake.srem[1] != "22" {
		t.Fatalf("rescrape RPUSH 失败应 SREM dedup 22，got %v", fake.srem)
	}
}

func TestDumpPyJSONRendersGoIntegers(t *testing.T) {
	obj := newPyObj().
		WithKV("i", 14).
		WithKV("i64", int64(9007199254740993)).
		WithKV("u64", uint64(42)).
		WithKV("s", "14")
	got := dumpPyJSON(obj)
	want := `{"i": 14, "i64": 9007199254740993, "u64": 42, "s": "14"}`
	if got != want {
		t.Fatalf("dumpPyJSON=%s, want %s", got, want)
	}
}
