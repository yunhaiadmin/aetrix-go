package workers

// 工人心跳发布回归（2026-12-17 线上巡检修复）：进程起来就写
// aetrix:worker:heartbeat，值与 Python worker_registry 契约同构
// （updated_at 秒级、runners 名单），管理端顶栏与健康页都读它。

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type hbRESP struct {
	mu   sync.Mutex
	data map[string]string
	ttls map[string]string
}

func (f *hbRESP) serve(t *testing.T) string {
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

func (f *hbRESP) get(key string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.data[key]
	return v, ok
}

func (f *hbRESP) handle(conn net.Conn) {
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
			l, _ := strconv.Atoi(strings.TrimPrefix(strings.TrimRight(hdr, "\r\n"), "$"))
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
		case "SET":
			// RedisMini.SetEX 发的是 SET key value EX ttl
			f.mu.Lock()
			if f.data == nil {
				f.data, f.ttls = map[string]string{}, map[string]string{}
			}
			f.data[args[1]] = args[2]
			if len(args) >= 5 {
				f.ttls[args[1]] = args[4]
			}
			f.mu.Unlock()
			conn.Write([]byte("+OK\r\n"))
		default:
			conn.Write([]byte("+OK\r\n"))
		}
	}
}

func TestStartHeartbeatPublishesContract(t *testing.T) {
	fake := &hbRESP{}
	addr := fake.serve(t)
	redis, err := RedisFromURL("redis://" + addr + "/0")
	if err != nil || redis == nil {
		t.Fatalf("RedisFromURL: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := time.Now().Add(-time.Hour)
	StartHeartbeat(ctx, redis, []string{"probe", "enrich"}, started, nil)

	raw, ok := fake.get(HeartbeatKey)
	if !ok {
		t.Fatalf("%s 未写入（管理端会报无心跳）", HeartbeatKey)
	}
	var hb struct {
		UpdatedAt int64    `json:"updated_at"`
		StartedAt int64    `json:"started_at"`
		PID       int      `json:"pid"`
		Runners   []string `json:"runners"`
	}
	if err := json.Unmarshal([]byte(raw), &hb); err != nil {
		t.Fatalf("心跳不是合法 JSON（管理端解析会失败）：%v", err)
	}
	if d := time.Since(time.Unix(hb.UpdatedAt, 0)); d < -5*time.Second || d > time.Minute {
		t.Fatalf("updated_at=%d 不是「刚刚」（%v 前）", hb.UpdatedAt, d)
	}
	if hb.StartedAt != started.Unix() {
		t.Fatalf("started_at=%d, want %d", hb.StartedAt, started.Unix())
	}
	if hb.PID <= 0 {
		t.Fatalf("pid=%d 不合法", hb.PID)
	}
	if len(hb.Runners) != 2 || hb.Runners[0] != "probe" {
		t.Fatalf("runners=%v, want [probe enrich]", hb.Runners)
	}
	fake.mu.Lock()
	ttl := fake.ttls[HeartbeatKey]
	fake.mu.Unlock()
	if ttl != strconv.Itoa(HeartbeatTTLSeconds) {
		t.Fatalf("TTL=%q, want %d（进程没了要能自动过期）", ttl, HeartbeatTTLSeconds)
	}
}

// 没配 Redis 时不发布、不 panic（API 侧会如实报「Redis 未配置」）。
func TestStartHeartbeatWithoutRedis(t *testing.T) {
	StartHeartbeat(context.Background(), nil, nil, time.Now(), nil)
}
