package biz

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
)

// fakeRedisServe 起一个只认 PING/AUTH/SELECT/GET 的最小 RESP 服务，
// 供 renderMetrics 的 readapi 命中计数接线测试使用。
func fakeRedisServe(t *testing.T, vals map[string]string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					cmd, err := readFakeRESPArray(r)
					if err != nil {
						return
					}
					if len(cmd) == 0 {
						continue
					}
					switch strings.ToUpper(cmd[0]) {
					case "PING":
						_, _ = conn.Write([]byte("+PONG\r\n"))
					case "AUTH", "SELECT":
						_, _ = conn.Write([]byte("+OK\r\n"))
					case "GET":
						if len(cmd) < 2 {
							_, _ = conn.Write([]byte("$-1\r\n"))
							continue
						}
						if v, ok := vals[cmd[1]]; ok {
							_, _ = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(v), v)
						} else {
							_, _ = conn.Write([]byte("$-1\r\n"))
						}
					default:
						_, _ = conn.Write([]byte("+OK\r\n"))
					}
				}
			}(c)
		}
	}()
	return "redis://" + ln.Addr().String() + "/0"
}

func readFakeRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("unexpected %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if !strings.HasPrefix(hdr, "$") {
			return nil, fmt.Errorf("unexpected bulk %q", hdr)
		}
		l, err := strconv.Atoi(hdr[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, l+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		out = append(out, string(buf[:l]))
	}
	return out, nil
}

func TestRenderMetricsReadapiDatePlayedHeadCounters(t *testing.T) {
	dsn := fakeRedisServe(t, map[string]string{
		"items:list:stats:played_head_hits":   "9",
		"items:list:stats:played_head_misses": "3",
	})
	t.Setenv("REDIS_URL", dsn)
	out := (&Server{}).renderMetrics(context.Background())
	for _, want := range []string{
		"aetrix_readapi_items_dateplayed_head_hits_total 9",
		"aetrix_readapi_items_dateplayed_head_misses_total 3",
		"aetrix_readapi_items_dateplayed_head_hit_ratio 0.75",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("metrics 缺 %q:\n%s", want, out)
		}
	}
}
