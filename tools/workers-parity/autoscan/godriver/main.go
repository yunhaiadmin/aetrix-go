// autoscan 对拍 Go 侧驱动：真 autoscan.Runner + 真 Redis 桥对
// 假 Redis 跑三个场景，输出与 run_python.py 同形的 JSON 行。
//
// Env: DATABASE_URL, REDIS_ADDR（如 127.0.0.1:18763）。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/autoscan"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
)

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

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
	LibraryID int64  `json:"library_id"`
	Trigger   string `json:"trigger"`
}

func main() {
	ctx := context.Background()
	pg, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		fatal("pool: %v", err)
	}
	defer pg.Close()
	redisAddr := os.Getenv("REDIS_ADDR")
	redis, err := workers.RedisFromURL("redis://" + redisAddr)
	if err != nil {
		fatal("redis: %v", err)
	}
	runner := autoscan.New(pg, workers.NewSysConfig(pg),
		drivechanges.NewRedisBridge(redis), redis,
		autoscan.ConfigFromEnv(os.Getenv), slog.Default())

	conn, err := net.Dial("tcp", redisAddr)
	if err != nil {
		fatal("dial redis: %v", err)
	}
	defer conn.Close()
	rd := bufio.NewReader(conn)

	queuePayloads := func() [][2]any {
		raw, err := respDo(conn, rd, "LRANGE", drivechanges.ScanQueueKey, "0", "-1")
		if err != nil {
			fatal("lrange: %v", err)
		}
		var out [][2]any
		for _, v := range raw.([]any) {
			var p payloadView
			if err := json.Unmarshal([]byte(v.(string)), &p); err != nil {
				fatal("payload: %v", err)
			}
			out = append(out, [2]any{p.LibraryID, p.Trigger})
		}
		return out
	}
	lastRun := func() any {
		var v *string
		err := pg.QueryRow(ctx,
			`SELECT value FROM system_configs WHERE key='auto_scan_last_run'`).Scan(&v)
		if err != nil || v == nil {
			return nil
		}
		return *v
	}
	emit := func(scene string, caps [][2]any) {
		if caps == nil {
			caps = [][2]any{}
		}
		b, _ := json.Marshal(map[string]any{
			"scene": scene, "captures": caps, "last_run": lastRun()})
		fmt.Println(string(b))
	}

	if err := runner.RunOnce(ctx); err != nil {
		fatal("round1: %v", err)
	}
	emit("round1", queuePayloads())
	if _, err := respDo(conn, rd, "FLUSHALL"); err != nil {
		fatal("flush: %v", err)
	}
	if err := runner.RunOnce(ctx); err != nil {
		fatal("round2: %v", err)
	}
	emit("round2", queuePayloads())

	// 忙场景：删 last_run + 队列里塞一条占位（queue 非空 = 忙）。
	if _, err := pg.Exec(ctx,
		`DELETE FROM system_configs WHERE key='auto_scan_last_run'`); err != nil {
		fatal("drop last_run: %v", err)
	}
	if _, err := drivechanges.NewRedisBridge(redis).PushScanRequestWhole(
		ctx, 99, "manual", false); err != nil {
		fatal("busy seed push: %v", err)
	}
	before := len(queuePayloads())
	if err := runner.RunOnce(ctx); err != nil {
		fatal("busy: %v", err)
	}
	after := queuePayloads()
	emit("busy", after[before:])
}
