package biz

// 后台线程健康灯的心跳口径回归（2026-12-17 线上巡检修复）。
//
// 事故：健康页 workers 探针硬编码 status=ok / 「0 个 worker 存活」，而顶栏
// /services/status 读 Redis 键 aetrix:worker:heartbeat 报「aetrix-worker 无心跳」，
// 两个面自相矛盾。修法见 admindash.obsProbes / internal/workers.StartHeartbeat。
//
// 本测试用最小假 RESP 服务端钉住三条口径：
//   1. 有新鲜心跳 → ok，且把任务数与心跳秒数报出去；
//   2. 心跳过期（>60s）→ warn「滞后」，不再是绿灯；
//   3. 没有键 / 值不可解析 → warn，不再冒充「0 个 worker 存活」，
//      total 与 lag_seconds 都为空（健康页两格显「—」）；
//      心跳在、零任务启用才是真 0。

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
)

// hbFakeRESP 是最小 RESP 服务端（PING / GET），只服务本文件的探针用例。
type hbFakeRESP struct {
	mu   sync.Mutex
	data map[string]string
}

func (f *hbFakeRESP) serve(t *testing.T) string {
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

func (f *hbFakeRESP) set(key, val string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data == nil {
		f.data = map[string]string{}
	}
	f.data[key] = val
}

func (f *hbFakeRESP) handle(conn net.Conn) {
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
		case "GET":
			f.mu.Lock()
			v, ok := f.data[args[1]]
			f.mu.Unlock()
			if !ok {
				fmt.Fprint(conn, "$-1\r\n")
				continue
			}
			fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(v), v)
		default:
			fmt.Fprint(conn, "+OK\r\n")
		}
	}
}

func workersProbeOf(t *testing.T, s *Server) obsProbe {
	t.Helper()
	for _, p := range s.obsProbes(context.Background()) {
		if p.key == "workers" {
			return p
		}
	}
	t.Fatal("obsProbes 没有 workers 探针")
	return obsProbe{}
}

func TestWorkersProbeFollowsHeartbeat(t *testing.T) {
	cases := []struct {
		name       string
		hb         string
		wantStatus string
		wantInMsg  []string
		wantTotal  *int64 // nil = 不知道（没心跳），健康页显「—」
	}{
		{
			name: "新鲜心跳",
			hb: `{"updated_at":` + strconv.FormatInt(time.Now().Unix(), 10) +
				`,"pid":35,"runners":["probe","enrich"]}`,
			wantStatus: "ok",
			wantInMsg:  []string{"worker 存活", "2 个任务启用", "心跳"},
			wantTotal:  int64Ptr(2),
		},
		{
			name: "零任务驻留也算存活",
			hb: `{"updated_at":` + strconv.FormatInt(time.Now().Unix(), 10) +
				`,"runners":[]}`,
			wantStatus: "ok",
			wantInMsg:  []string{"worker 存活", "零任务启用"},
			wantTotal:  int64Ptr(0),
		},
		{
			name: "心跳滞后",
			hb: `{"updated_at":` + strconv.FormatInt(time.Now().Unix()-180, 10) +
				`,"runners":["probe"]}`,
			wantStatus: "warn",
			wantInMsg:  []string{"滞后"},
			wantTotal:  int64Ptr(1),
		},
		{
			name:       "没有心跳键",
			hb:         "",
			wantStatus: "warn",
			wantInMsg:  []string{"没在跑"},
			wantTotal:  nil,
		},
		{
			name:       "心跳不可解析",
			hb:         "not-json",
			wantStatus: "warn",
			wantInMsg:  []string{"不可解析"},
			wantTotal:  nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &hbFakeRESP{}
			addr := fake.serve(t)
			if c.hb != "" {
				fake.set("aetrix:worker:heartbeat", c.hb)
			}
			t.Setenv("REDIS_URL", "redis://"+addr+"/0")
			s := &Server{log: slog.Default()}
			p := workersProbeOf(t, s)
			if p.status != c.wantStatus {
				t.Fatalf("%s: status=%q, want %q（msg=%q）", c.name, p.status, c.wantStatus, p.message)
			}
			for _, want := range c.wantInMsg {
				if !strings.Contains(p.message, want) {
					t.Fatalf("%s: message=%q 缺 %q", c.name, p.message, want)
				}
			}
			if p.metrics == nil {
				t.Fatalf("%s: metrics 为空", c.name)
			}
			if c.wantTotal == nil {
				if p.metrics.Vals["total"] != nil || p.metrics.Vals["lag_seconds"] != nil {
					t.Fatalf("%s: 没心跳时 total/lag_seconds 应为空（显「—」），got total=%v lag=%v",
						c.name, p.metrics.Vals["total"], p.metrics.Vals["lag_seconds"])
				}
				return
			}
			got, ok := p.metrics.Vals["total"].(PyNum)
			if !ok {
				t.Fatalf("%s: metrics.total 类型=%T", c.name, p.metrics.Vals["total"])
			}
			n, _ := got.Int64()
			if n != *c.wantTotal {
				t.Fatalf("%s: metrics.total=%d, want %d", c.name, n, *c.wantTotal)
			}
		})
	}
}
