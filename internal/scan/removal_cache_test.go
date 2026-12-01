package scan

// removal_cache_test.go —— 2026-12-02 run 1604 清理段无界磨
// 回归：existsChecker 对同一目录只打一次 ListDir（含失败目录），
// 答案与逐次 MediaExists 在静态目录上全等。

import (
	"context"
	"testing"
)

func TestExistsCheckerDirListedOnce(t *testing.T) {
	f := &fakeRCD{dirs: map[string]*fakeDir{
		"root/fast": {entries: []rcListEntry{fileEntry("a.mkv", 1), fileEntry("b.mkv", 1)}},
	}}
	prov := newFakeProvider(t, f)
	chk := newExistsChecker(map[int64]Provider{9: prov})
	ctx := context.Background()

	if !chk.exists(ctx, "mount://9/root/fast/a.mkv") {
		t.Fatal("a.mkv 应存在")
	}
	if !chk.exists(ctx, "mount://9/root/fast/b.mkv") {
		t.Fatal("b.mkv 应存在")
	}
	if chk.exists(ctx, "mount://9/root/fast/gone.mkv") {
		t.Fatal("gone.mkv 应判定不存在")
	}
	calls, _ := f.stats()
	if calls != 1 {
		t.Fatalf("同目录 3 个文件应只列举 1 次, got %d", calls)
	}
}

func TestExistsCheckerFailedDirConservativeAndCached(t *testing.T) {
	f := &fakeRCD{dirs: map[string]*fakeDir{
		"root/bad": {fail: true},
	}}
	prov := newFakeProvider(t, f)
	chk := newExistsChecker(map[int64]Provider{9: prov})
	ctx := context.Background()

	// 列举失败 = 拿不准回 true（保守不删），且同轮不再重试。
	if !chk.exists(ctx, "mount://9/root/bad/x.mkv") {
		t.Fatal("列举失败应保守回 true")
	}
	if !chk.exists(ctx, "mount://9/root/bad/y.mkv") {
		t.Fatal("失败目录同轮应继续保守回 true")
	}
	calls, _ := f.stats()
	if calls != 1 {
		t.Fatalf("失败目录同轮应只列举 1 次, got %d", calls)
	}
}

func TestExistsCheckerUnknownMountAndEmpty(t *testing.T) {
	chk := newExistsChecker(map[int64]Provider{})
	ctx := context.Background()
	if !chk.exists(ctx, "mount://42/any/dir/a.mkv") {
		t.Fatal("未知挂载应保守回 true（与 MediaExists 同口径）")
	}
	if chk.exists(ctx, "") {
		t.Fatal("空路径应回 false（与 MediaExists 同口径）")
	}
}

func TestStallTokenRoundtrip(t *testing.T) {
	ctx := context.Background()
	if StallTokenFrom(ctx).Fired() {
		t.Fatal("未装配 token 不应报已触发")
	}
	tok := NewStallToken()
	if tok.Fired() {
		t.Fatal("新 token 不应已触发")
	}
	ctx = WithStallToken(ctx, tok)
	if StallTokenFrom(ctx) != tok {
		t.Fatal("ctx 往返应取回同一 token")
	}
	tok.Fire()
	if !StallTokenFrom(ctx).Fired() {
		t.Fatal("Fire 后应能读到")
	}
}
