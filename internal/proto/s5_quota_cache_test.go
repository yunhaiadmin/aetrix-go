package proto

// quota 判定落缓存回归（A 单 P2③）：error 判定此前只删判定
// 缓存不写回，新进程/重启后首请求必重打两腿探针。现 error
// 以 10 秒短负缓存落 Redis 判定键，判定入口期内直接
// fail-open 零探针。

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// quotaFakeRedis 是最小 RESP 服务端（GET/SET/DEL），记录
// SET 的 EX 秒数供断言 TTL 口径。
type quotaFakeRedis struct {
	mu   sync.Mutex
	data map[string]string
	ex   map[string]int
}

func (f *quotaFakeRedis) serve(t *testing.T) *workers.RedisMini {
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
	r, err := workers.RedisFromURL("redis://" + ln.Addr().String() + "/0")
	if err != nil {
		t.Fatalf("RedisFromURL: %v", err)
	}
	return r
}

func (f *quotaFakeRedis) handle(conn net.Conn) {
	defer conn.Close()
	rd := bufio.NewReader(conn)
	for {
		args, err := readQuotaRESPArgs(rd)
		if err != nil || len(args) == 0 {
			return
		}
		f.mu.Lock()
		switch strings.ToUpper(args[0]) {
		case "GET":
			v, ok := f.data[args[1]]
			f.mu.Unlock()
			if !ok {
				_, _ = conn.Write([]byte("$-1\r\n"))
			} else {
				_, _ = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(v), v)
			}
		case "SET":
			f.data[args[1]] = args[2]
			for i := 3; i+1 < len(args); i++ {
				if strings.EqualFold(args[i], "EX") {
					f.ex[args[1]], _ = strconv.Atoi(args[i+1])
				}
			}
			f.mu.Unlock()
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "DEL":
			n := 0
			for _, k := range args[1:] {
				if _, ok := f.data[k]; ok {
					delete(f.data, k)
					n++
				}
			}
			f.mu.Unlock()
			_, _ = fmt.Fprintf(conn, ":%d\r\n", n)
		default:
			f.mu.Unlock()
			_, _ = conn.Write([]byte("-ERR unknown\r\n"))
		}
	}
}

func readQuotaRESPArgs(rd *bufio.Reader) ([]string, error) {
	line, err := rd.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, errors.New("bad resp")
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
			return nil, errors.New("bad resp bulk")
		}
		size, err := strconv.Atoi(hdr[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := readFullQuota(rd, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

func readFullQuota(rd *bufio.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := rd.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

type quotaFailTransport struct{ calls *atomic.Int64 }

func (tr quotaFailTransport) RoundTrip(*http.Request) (*http.Response, error) {
	tr.calls.Add(1)
	return nil, errors.New("probe upstream down")
}

// TestQuotaErrorVerdictCachedAndConsumed 探针 error 落判定
// 缓存（EX=10），随后判定入口命中缓存零探针。
func TestQuotaErrorVerdictCachedAndConsumed(t *testing.T) {
	fake := &quotaFakeRedis{data: map[string]string{}, ex: map[string]int{}}
	s := &Server{s5Redis: fake.serve(t)}
	var calls atomic.Int64
	oldClient := probeHTTPClient
	probeHTTPClient = &http.Client{Transport: quotaFailTransport{calls: &calls}}
	defer func() { probeHTTPClient = oldClient }()

	ctx := context.Background()
	if v := s.probeUserCopyQuota(ctx, 42, "fid-err-cache"); v != "error" {
		t.Fatalf("上游故障判定应为 error，实际 %q", v)
	}
	key := "rb:d:playback:" + usercopyQuotaCacheKey(42, "fid-err-cache")
	fake.mu.Lock()
	got, ex := fake.data[key], fake.ex[key]
	fake.mu.Unlock()
	if got != "error" {
		t.Fatalf("error 判定未落缓存: key=%q value=%q", key, got)
	}
	if ex != int(quotaErrorNegTTL.Seconds()) {
		t.Fatalf("error 判定缓存 TTL 应为 %v，实际 EX=%d", quotaErrorNegTTL, ex)
	}
	before := calls.Load()
	if v := s.probeUserCopyQuotaDecision(ctx, 42, "fid-err-cache"); v != "error" {
		t.Fatalf("缓存期内判定应为 error，实际 %q", v)
	}
	if calls.Load() != before {
		t.Fatalf("缓存期内不许重打探针: calls %d -> %d", before, calls.Load())
	}
}
