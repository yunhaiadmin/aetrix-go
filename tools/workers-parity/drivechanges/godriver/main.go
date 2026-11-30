// godriver 是 drivechanges 对拍的 Go 侧驱动：用真 driveauth SA 池 +
// 真 drivechanges.Runner（PgStore + RedisBridge）对夹具库跑两轮
// PollOnce，轮间 FLUSHALL 假 Redis（模拟消费者把上一轮请求 ACK 完）。
// 每轮以 JSON 行输出 {round, stats, payloads}：payloads 是当轮 Redis
// 队列里的桥载荷（去掉 enqueued_at），供 compare.py 与 Python 侧的
// enqueue_targeted 捕获对账。
//
// Env: DATABASE_URL, FIXTURE_DIR, FAKE_BASE, REDIS_ADDR, SA_DIR,
// ROUNDS（默认 2）。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
)

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

// respDo 向假 Redis 发一条命令读一个回复（只用 FLUSHALL / LRANGE）。
func respDo(conn net.Conn, rd *bufio.Reader, args ...string) (any, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := conn.Write([]byte(b.String())); err != nil {
		return nil, err
	}
	return readReply(rd)
}

func readReply(rd *bufio.Reader) (any, error) {
	line, err := rd.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, fmt.Errorf("empty reply")
	}
	switch line[0] {
	case '+':
		return line[1:], nil
	case ':':
		var n int64
		_, err := fmt.Sscanf(line[1:], "%d", &n)
		return n, err
	case '-':
		return nil, fmt.Errorf("redis error: %s", line[1:])
	case '$':
		var n int
		if _, err := fmt.Sscanf(line[1:], "%d", &n); err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		total := 0
		for total < len(buf) {
			m, err := rd.Read(buf[total:])
			if err != nil {
				return nil, err
			}
			total += m
		}
		return string(buf[:n]), nil
	case '*':
		var n int
		if _, err := fmt.Sscanf(line[1:], "%d", &n); err != nil {
			return nil, err
		}
		out := make([]any, 0, n)
		for i := 0; i < n; i++ {
			v, err := readReply(rd)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	return nil, fmt.Errorf("unexpected reply %q", line)
}

type payloadView struct {
	LibraryID     int64    `json:"library_id"`
	Trigger       string   `json:"trigger"`
	ForceFull     bool     `json:"force_full"`
	LimitPrefixes []string `json:"limit_prefixes"`
	Targeted      bool     `json:"targeted"`
}

func main() {
	ctx := context.Background()
	fixture := os.Getenv("FIXTURE_DIR")
	fake := os.Getenv("FAKE_BASE")
	redisAddr := os.Getenv("REDIS_ADDR")
	rounds := 2
	if v := os.Getenv("ROUNDS"); v != "" {
		fmt.Sscanf(v, "%d", &rounds)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	pool := driveauth.New(driveauth.Config{
		SADir:         os.Getenv("SA_DIR"),
		RcloneConf:    fixture + "/rclone.conf",
		FallbackSADir: "/nonexistent-sa-dir",
		TokenURL:      fake + "/token",
		Log:           log,
	})
	// 基准高 QPS 变体：与生产接线一样给池挂 QPS 配置来源（这里直接
	// 读 env，生产读 system_configs 的 drive_api_qps 键）。
	if qps := os.Getenv("DRIVE_API_QPS"); qps != "" {
		var v float64
		fmt.Sscanf(qps, "%g", &v)
		pool.SetQPSProvider(func() (float64, bool) { return v, v > 0 })
	}
	pg, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		fatal("pgxpool: %v", err)
	}
	redis, err := workers.RedisFromURL("redis://" + redisAddr)
	if err != nil || redis == nil {
		fatal("redis: %v", err)
	}
	cfg := drivechanges.Config{
		IntervalSec:       300,
		JitterRatio:       0,
		DeadRetrySec:      86400,
		APIBase:           fake,
		RcloneConf:        fixture + "/rclone.conf",
		ParentConcurrency: 8,
	}
	runner := drivechanges.New(cfg, drivechanges.NewPgStore(pg, log), pool,
		drivechanges.NewRedisBridge(redis), log)

	conn, err := net.Dial("tcp", redisAddr)
	if err != nil {
		fatal("dial redis: %v", err)
	}
	defer conn.Close()
	rd := bufio.NewReader(conn)

	enc := json.NewEncoder(os.Stdout)
	for rnd := 1; rnd <= rounds; rnd++ {
		stats := runner.PollOnce(ctx)
		rawList, err := respDo(conn, rd, "LRANGE", drivechanges.ScanQueueKey, "0", "-1")
		if err != nil {
			fatal("lrange: %v", err)
		}
		var payloads []payloadView
		if arr, ok := rawList.([]any); ok {
			for _, item := range arr {
				s, _ := item.(string)
				var full struct {
					LibraryID     int64    `json:"library_id"`
					Trigger       string   `json:"trigger"`
					ForceFull     bool     `json:"force_full"`
					EnqueuedAt    float64  `json:"enqueued_at"`
					LimitPrefixes []string `json:"limit_prefixes"`
					Targeted      bool     `json:"targeted"`
				}
				if err := json.Unmarshal([]byte(s), &full); err != nil {
					fatal("payload parse: %v (%s)", err, s)
				}
				if full.EnqueuedAt <= 0 {
					fatal("payload missing enqueued_at: %s", s)
				}
				pv := payloadView{full.LibraryID, full.Trigger, full.ForceFull,
					full.LimitPrefixes, full.Targeted}
				if pv.LimitPrefixes == nil {
					pv.LimitPrefixes = []string{}
				}
				sort.Strings(pv.LimitPrefixes)
				payloads = append(payloads, pv)
			}
		}
		if payloads == nil {
			payloads = []payloadView{}
		}
		_ = enc.Encode(map[string]any{
			"round":    rnd,
			"stats":    stats,
			"payloads": payloads,
		})
		if rnd < rounds {
			if _, err := respDo(conn, rd, "FLUSHALL"); err != nil {
				fatal("flushall: %v", err)
			}
		}
	}
	_ = time.Now
}
