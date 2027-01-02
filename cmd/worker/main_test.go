package main

// main_test.go — FYMS 借鉴③静态守卫：worker 三处纯加速索引
// ensure 必须登记为非阻塞 deferred（Runner 先起、后台串行建），
// 不许悄悄回到注册前同步建挡住整个 worker 启动。正确性依赖的
// ensure（projchange 触发器、列 ensure）保留同步不在此列。

import (
	"os"
	"strings"
	"testing"
)

func TestWorkerIndexEnsuresAreDeferred(t *testing.T) {
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	src := string(raw)
	for _, want := range []string{
		`sup.RegisterDeferred("list_projection_index"`,
		`sup.RegisterDeferred("item_sort_projection_index"`,
		`sup.RegisterDeferred("enrich_image_backfill_index"`,
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("main.go 缺少 deferred 登记 %q", want)
		}
	}
	// 旧同步形态（注册前直接对 Runner 池调用）不许回来。
	for _, banned := range []string{
		"listprojection.EnsureIndexes(ctx, pool)",
		"itemproj.EnsureIndexes(ctx, pool)",
		"enrich.EnsureImageBackfillIndex(ctx, pool)",
	} {
		if strings.Contains(src, banned) {
			t.Fatalf("main.go 出现同步索引 ensure %q，应走 RegisterDeferred", banned)
		}
	}
}
