// Go 侧驱动：与 run_python.py 同一场景、同一脚本化口径
// （RandFloat=0.5、RandIntN=0 即步长 1、假时钟 1000 起 +4000），
// 事件日志写 JSON lines 供 compare.py 逐项核对。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
)

type fakeClock struct {
	mu  sync.Mutex
	now float64
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Unix(1_700_000_000+int64(c.now), 0)
}
func (c *fakeClock) Mono() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Unix(int64(c.now), 0).UTC()
}
func (c *fakeClock) Advance(sec float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now += sec
}

func mintCount(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return 0
	}
	return len(strings.Split(s, "\n"))
}

// benchMain 基准：100 SA premint 全程耗时（与 bench_python.py 同口径）。
func benchMain() {
	cfg := driveauth.Config{
		SADir:             os.Getenv("SA_DIR"),
		TokenURL:          os.Getenv("TOKEN_URL"),
		CooldownBaseSec:   600,
		CooldownJitterSec: 300,
	}
	pool := driveauth.New(cfg)
	started := time.Now()
	result := pool.Premint(context.Background(), 2, 0)
	fmt.Printf("go premint: total=%d ok=%d failed=%d wall=%.3fs\n",
		result.Total, result.OK, result.Failed, time.Since(started).Seconds())
}

func saOf(token string) string {
	parts := strings.SplitN(token, "-", 3)
	if len(parts) == 3 {
		return parts[2]
	}
	return ""
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "bench" {
		benchMain()
		return
	}
	ctx := context.Background()
	clock := &fakeClock{now: 1000}
	cfg := driveauth.Config{
		SADir:    os.Getenv("SA_DIR"),
		TokenURL: os.Getenv("TOKEN_URL"),
		// 与 Python 默认一致（drive_auth._env_float 缺省 600/300；
		// 手工组装 Config 时必须显式给，否则冷却跨度为 0 不生效）。
		CooldownBaseSec:   600,
		CooldownJitterSec: 300,
		Now:               clock.Mono,
		WallNow:           clock.Now,
		RandFloat:         func() float64 { return 0.5 },
		RandIntN:          func(n int) int { return 0 },
	}
	pool := driveauth.New(cfg)
	mintLog := os.Getenv("MINT_LOG")
	out := os.Getenv("OUT")
	const driveURL = "https://www.googleapis.com/drive/v3/files?pageSize=1"

	var events []map[string]any
	log := func(step string, kw map[string]any) {
		e := map[string]any{"step": step}
		for k, v := range kw {
			e[k] = v
		}
		events = append(events, e)
	}

	before := mintCount(mintLog)
	tokA := pool.GetBearerToken(ctx, "fileA")
	log("bearer_fileA_1", map[string]any{"sa": saOf(tokA), "minted": mintCount(mintLog) - before})

	before = mintCount(mintLog)
	tokA2 := pool.GetBearerToken(ctx, "fileA")
	log("bearer_fileA_2", map[string]any{"sa": saOf(tokA2), "minted": mintCount(mintLog) - before, "same_token": tokA2 == tokA})

	before = mintCount(mintLog)
	tokB := pool.GetBearerToken(ctx, "fileB")
	log("bearer_fileB", map[string]any{"sa": saOf(tokB), "minted": mintCount(mintLog) - before})

	emailA := saOf(tokA)
	status := 403
	registered := pool.NoteCooldown(emailA, &status, "downloadQuotaExceeded")
	log("cooldown", map[string]any{"registered": registered})

	before = mintCount(mintLog)
	tokC := pool.GetBearerToken(ctx, "fileC")
	log("bearer_fileC", map[string]any{"sa": saOf(tokC), "minted": mintCount(mintLog) - before, "avoids_cooled": saOf(tokC) != emailA})

	invalidated := pool.NoteUnauthorized(driveURL, "Bearer "+tokA)
	log("unauthorized", map[string]any{"invalidated": invalidated})

	before = mintCount(mintLog)
	tokA3 := pool.GetBearerToken(ctx, "fileA")
	log("bearer_fileA_3", map[string]any{"sa": saOf(tokA3), "minted": mintCount(mintLog) - before})

	clock.Advance(4000)
	before = mintCount(mintLog)
	tokA4 := pool.GetBearerToken(ctx, "fileA")
	log("bearer_fileA_4", map[string]any{"sa": saOf(tokA4), "minted": mintCount(mintLog) - before})

	before = mintCount(mintLog)
	result := pool.Premint(ctx, 2, 0)
	log("premint", map[string]any{"total": result.Total, "ok": result.OK, "failed": result.Failed, "minted": mintCount(mintLog) - before})

	f, err := os.Create(out)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	for _, e := range events {
		line, _ := json.Marshal(e)
		fmt.Fprintln(f, string(line))
	}
	fmt.Printf("go driveauth: %d events -> %s\n", len(events), out)
}
