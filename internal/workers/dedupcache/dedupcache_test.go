package dedupcache

// dedupcache_test.go —— 防抖 bump 口径（FYMS 代际键借鉴①补齐
// Python force=False 的 30 秒防抖）：窗口内同库只 bump 一次、
// 窗口后首批必 bump、多库分别计、空集不 bump、写失败不吞窗口
// （下批可重试）、防抖状态有界。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type fakeExecer struct {
	keys []string
	err  error
}

func (f *fakeExecer) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	if f.err != nil {
		return pgconn.CommandTag{}, f.err
	}
	f.keys = append(f.keys, args[0].(string))
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestBumpDebouncedWindowAndMultiLib(t *testing.T) {
	ctx := context.Background()
	d := NewDebouncer(30 * time.Second)
	q := &fakeExecer{}
	t0 := time.UnixMilli(1_700_000_000_000)

	// 首批：两库都 bump（去重 + 0 号库忽略）。
	n, err := d.BumpDebounced(ctx, q, []int64{2, 1, 2, 0}, t0)
	if err != nil || n != 2 {
		t.Fatalf("首批 n=%d err=%v，want 2/nil", n, err)
	}
	if len(q.keys) != 2 || q.keys[0] != VersionKey(1) || q.keys[1] != VersionKey(2) {
		t.Fatalf("首批 keys=%v", q.keys)
	}

	// 窗口内同库：不 bump；新库照常 bump。
	n, err = d.BumpDebounced(ctx, q, []int64{1, 3}, t0.Add(10*time.Second))
	if err != nil || n != 1 {
		t.Fatalf("窗口内 n=%d err=%v，want 1/nil（只新库 3）", n, err)
	}
	if q.keys[len(q.keys)-1] != VersionKey(3) {
		t.Fatalf("窗口内 keys=%v", q.keys)
	}

	// 窗口边界（恰 30 秒）：到期必 bump。
	n, err = d.BumpDebounced(ctx, q, []int64{1}, t0.Add(30*time.Second))
	if err != nil || n != 1 {
		t.Fatalf("窗口后 n=%d err=%v，want 1/nil", n, err)
	}

	// 空集：零写。
	before := len(q.keys)
	n, err = d.BumpDebounced(ctx, q, nil, t0.Add(time.Hour))
	if err != nil || n != 0 || len(q.keys) != before {
		t.Fatalf("空集 n=%d err=%v keys=%d→%d", n, err, before, len(q.keys))
	}
}

func TestBumpDebouncedFailureDoesNotConsumeWindow(t *testing.T) {
	ctx := context.Background()
	d := NewDebouncer(30 * time.Second)
	t0 := time.UnixMilli(1_700_000_000_000)
	bad := &fakeExecer{err: errors.New("db down")}
	if _, err := d.BumpDebounced(ctx, bad, []int64{7}, t0); err == nil {
		t.Fatal("写失败应回错误")
	}
	// 失败不记窗口：紧接着的下一批仍可 bump。
	good := &fakeExecer{}
	n, err := d.BumpDebounced(ctx, good, []int64{7}, t0.Add(time.Second))
	if err != nil || n != 1 {
		t.Fatalf("失败后重试 n=%d err=%v，want 1/nil", n, err)
	}
}

func TestDebouncerStateBounded(t *testing.T) {
	ctx := context.Background()
	d := NewDebouncer(30 * time.Second)
	d.maxLibs = 4
	q := &fakeExecer{}
	t0 := time.UnixMilli(1_700_000_000_000)
	for lib := int64(1); lib <= 10; lib++ {
		if _, err := d.BumpDebounced(ctx, q, []int64{lib}, t0); err != nil {
			t.Fatal(err)
		}
	}
	if len(d.last) > d.maxLibs {
		t.Fatalf("防抖状态无界：len(last)=%d > %d", len(d.last), d.maxLibs)
	}
	// 过期条目被清：窗口后新库进来不被旧状态挡。
	if _, err := d.BumpDebounced(ctx, q, []int64{99}, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(d.last) > 1 {
		t.Fatalf("过期条目未清：len(last)=%d", len(d.last))
	}
}
