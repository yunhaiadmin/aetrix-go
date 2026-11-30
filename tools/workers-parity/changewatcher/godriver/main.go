// changewatcher 对拍 Go 侧驱动：真 changewatcher.Runner
// .CheckOnce 跑两轮（轮间变异与 mutate.py 等价），捕获取自
// Redis 桥队列载荷，输出与 run_python.py 同形 JSON 行。
//
// Env: DATABASE_URL, REDIS_ADDR, FIXTURE_DIR, MEDIA_DIR,
// FAKE_BASE, SA_DIR。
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

	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/changewatcher"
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
	LibraryID     int64    `json:"library_id"`
	Trigger       string   `json:"trigger"`
	LimitPrefixes []string `json:"limit_prefixes"`
}

type capture struct {
	LibraryID int64    `json:"library_id"`
	Trigger   string   `json:"trigger"`
	Prefixes  []string `json:"prefixes"`
}

func mutate(ctx context.Context, pg *pgxpool.Pool, fixture, media string) {
	if err := os.WriteFile(filepath.Join(media, "libA", "new1.mkv"),
		[]byte(strings.Repeat("x", 128)), 0o644); err != nil {
		fatal("mutate local: %v", err)
	}
	rcPath := filepath.Join(fixture, "rc_tree.json")
	raw, err := os.ReadFile(rcPath)
	if err != nil {
		fatal("mutate rc read: %v", err)
	}
	var rc map[string]any
	if err := json.Unmarshal(raw, &rc); err != nil {
		fatal("mutate rc parse: %v", err)
	}
	dirs := rc["dirs"].(map[string]any)
	dirs["剧集"] = append(dirs["剧集"].([]any), map[string]any{
		"name": "新剧集", "dir": true, "size": 0,
		"modtime": "2024-06-01T00:00:00.000Z", "id": ""})
	dirs["剧集/新剧集"] = []any{map[string]any{
		"name": "E01.mkv", "dir": false, "size": 200,
		"modtime": "2024-06-01T00:00:00.000Z", "id": "rc-f2"}}
	out, _ := json.Marshal(rc)
	if err := os.WriteFile(rcPath, out, 0o644); err != nil {
		fatal("mutate rc write: %v", err)
	}
	dvPath := filepath.Join(fixture, "drive_tree.json")
	raw, err = os.ReadFile(dvPath)
	if err != nil {
		fatal("mutate drive read: %v", err)
	}
	var dv map[string]any
	if err := json.Unmarshal(raw, &dv); err != nil {
		fatal("mutate drive parse: %v", err)
	}
	dv["files"] = append(dv["files"].([]any), map[string]any{
		"id": "f_new", "name": "新片.mkv", "parent": "fld_movie",
		"mime": "video/x-matroska", "size": "400",
		"modified": "2024-06-01T00:00:00.000Z"})
	out, _ = json.Marshal(dv)
	if err := os.WriteFile(dvPath, out, 0o644); err != nil {
		fatal("mutate drive write: %v", err)
	}
	if _, err := pg.Exec(ctx, `UPDATE chase_source_state
		SET last_snapshot_at = last_snapshot_at - interval '2 hours'
		WHERE last_snapshot_at IS NOT NULL`); err != nil {
		fatal("mutate state: %v", err)
	}
}

func main() {
	ctx := context.Background()
	fixture := os.Getenv("FIXTURE_DIR")
	media := os.Getenv("MEDIA_DIR")
	fake := os.Getenv("FAKE_BASE")
	redisAddr := os.Getenv("REDIS_ADDR")
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	pg, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		fatal("pgxpool: %v", err)
	}
	defer pg.Close()
	redis, err := workers.RedisFromURL("redis://" + redisAddr)
	if err != nil || redis == nil {
		fatal("redis: %v", err)
	}
	pool := driveauth.New(driveauth.Config{
		SADir:         os.Getenv("SA_DIR"),
		RcloneConf:    filepath.Join(fixture, "rclone.conf"),
		FallbackSADir: "/nonexistent-sa-dir",
		TokenURL:      fake + "/token",
		Log:           log,
	})
	runner := changewatcher.New(pg, drivechanges.NewRedisBridge(redis), pool,
		changewatcher.Config{Getenv: os.Getenv, DriveAPIBase: fake},
		log, func() bool { return false })

	if os.Getenv("BENCH") == "1" {
		t0 := time.Now()
		st := runner.CheckOnce(ctx)
		fmt.Printf("go CheckOnce baseline: %.1f ms (listed=%d new=%d scans=%d status=%s)\n",
			float64(time.Since(t0).Microseconds())/1000.0,
			st.Listed, st.New, st.Scans, st.Status)
		return
	}

	conn, err := net.Dial("tcp", redisAddr)
	if err != nil {
		fatal("dial redis: %v", err)
	}
	defer conn.Close()
	rd := bufio.NewReader(conn)
	captures := func() []capture {
		raw, err := respDo(conn, rd, "LRANGE", drivechanges.ScanQueueKey, "0", "-1")
		if err != nil {
			fatal("lrange: %v", err)
		}
		out := []capture{}
		for _, v := range raw.([]any) {
			var p payloadView
			if err := json.Unmarshal([]byte(v.(string)), &p); err != nil {
				fatal("payload: %v", err)
			}
			prefixes := p.LimitPrefixes
			if prefixes == nil {
				prefixes = []string{}
			}
			out = append(out, capture{p.LibraryID, p.Trigger, prefixes})
		}
		return out
	}

	for rnd := 1; rnd <= 2; rnd++ {
		runner.CheckOnce(ctx)
		b, _ := json.Marshal(map[string]any{
			"round": rnd, "captures": captures()})
		fmt.Println(string(b))
		if _, err := respDo(conn, rd, "FLUSHALL"); err != nil {
			fatal("flush: %v", err)
		}
		if rnd == 1 {
			mutate(ctx, pg, fixture, media)
		}
	}
}
