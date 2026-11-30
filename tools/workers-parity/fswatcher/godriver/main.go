// fswatcher 对拍 Go 侧驱动：真 fswatcher.Runner（真 inotify）
// 对假 Redis 桥，流程与 run_python.py 镜像：等同步完成 → 往
// libA/sub1 与 libB 各写一个文件 → 等两次桥载荷 → 输出 status。
//
// Env: DATABASE_URL, REDIS_ADDR, MEDIA_DIR；FS_WATCH_MAX_SUBDIRS
// 与 FS_EVENT_DEBOUNCE_SEC / FS_EVENT_MIN_INTERVAL_SEC 由
// rerun.sh 导出（与 Python 侧 patch 值一致）。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/fswatcher"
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
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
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
	runner := fswatcher.New(pg, drivechanges.NewRedisBridge(redis),
		fswatcher.ConfigFromEnv(os.Getenv), slog.Default())
	go func() { _ = runner.Run(ctx) }()

	conn, err := net.Dial("tcp", redisAddr)
	if err != nil {
		fatal("dial redis: %v", err)
	}
	defer conn.Close()
	rd := bufio.NewReader(conn)
	captures := func() [][2]any {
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
	has := func(caps [][2]any, lib int64) bool {
		for _, c := range caps {
			if c[0] == lib && c[1] == "fs-event" {
				return true
			}
		}
		return false
	}
	waitFor := func(pred func() bool, what string) {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if pred() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		fatal("timeout: %s (status=%v captures=%v)", what, runner.Status(), captures())
	}

	waitFor(func() bool {
		w, _ := runner.Status()["watched_libraries"].([]int64)
		seen := map[int64]bool{}
		for _, id := range w {
			seen[id] = true
		}
		return seen[1] && seen[2]
	}, "sync")
	media := os.Getenv("MEDIA_DIR")
	if err := os.WriteFile(filepath.Join(media, "libA", "sub1", "new-a.mkv"),
		[]byte(strings.Repeat("x", 64)), 0o644); err != nil {
		fatal("write a: %v", err)
	}
	waitFor(func() bool { return has(captures(), 1) }, "libA capture")
	if err := os.WriteFile(filepath.Join(media, "libB", "new-b.mkv"),
		[]byte(strings.Repeat("x", 64)), 0o644); err != nil {
		fatal("write b: %v", err)
	}
	waitFor(func() bool { return has(captures(), 2) }, "libB capture")
	time.Sleep(500 * time.Millisecond)

	st := runner.Status()
	stats, _ := st["stats"].(map[string]int64)
	out := map[string]any{
		"captures":        captures(),
		"watched":         st["watched_libraries"],
		"degraded":        st["degraded"],
		"triggers":        stats["triggers"],
		"errors":          stats["errors"],
		"events_positive": stats["events"] > 0,
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
	cancel()
}
