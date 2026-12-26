package scan

// empty_source_guard_test.go —— 空来源保护误报 partial 回归
// （2026-12-03 定案，DV-88）：
//
//   - Python scanner.py:2871 有定向扫描豁免（check_empty =
//     not prefixes）：定向轮（limit_prefixes）下来源 0 产出是
//     正常的，不能误判为不可用。Go 移植丢了这条豁免——
//     drive-changes 定向轮里不在变更范围内的来源 walkRels 为
//     空、返回 (0, nil)，被空来源判定当成「来源不可用」记
//     failed root → 整轮 partial。
//   - 生产实证：留存 83 条中招 run 全部 trigger=drive-changes、
//     全量扫描 0 条；被点名来源（含 mount://2 下 81,074 条记录
//     的大来源）全是健康的，rcd 根本没被要求列举它们。无数据
//     损失（定向轮本就不跑清理），纯误报＋文案误导排障。
//   - 本文件双向钉死：①定向轮范围外来源 0 产出 → 不判定、
//     不记 failed root、整轮不落 partial；②全量轮来源真空产
//     出（库里有记录）→ 仍记 failed root、仍落 partial（保护
//     不削弱）；③定向轮**范围内**来源 0 产出仍判定（精确判
//     据：只豁免完全不在范围内的来源，比 Python 的整轮豁免
//     更严，见 DV-88 登记）。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// emptySrcRow 只服务 CountVisibleUnder 的单值 COUNT 扫描。
type emptySrcRow struct {
	count int64
	err   error
}

func (r *emptySrcRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*int64) = r.count
	return nil
}

// emptySrcQuerier 记录 QueryRow 调用次数：豁免必须发生在计数
// 之前（范围外来源连计数都不该查——查了也只会得到大数字再误判）。
type emptySrcQuerier struct {
	count int64
	err   error
	calls int
}

func (q *emptySrcQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return nil, errors.New("emptySrcQuerier: 未预期 Query")
}

func (q *emptySrcQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	q.calls++
	return &emptySrcRow{count: q.count, err: q.err}
}

func (q *emptySrcQuerier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("emptySrcQuerier: 未预期 Exec")
}

func guardScanner() *Scanner { return &Scanner{Store: &Store{}} }

// ① 定向轮范围外来源：前缀落在别的挂载里，本来源根本不会被
// walk。库里有 81,074 条记录（生产同款量级）也不许判定。
func TestGuardEmptySourceTargetedOutOfScopeSkipped(t *testing.T) {
	src := Source{Kind: "mount", MountID: 2, SubPath: "/剧集/欧美剧"}
	snap := &Snapshot{Targeted: true, LimitPrefixes: []string{
		"mount://1/MoviePilot/剧集/动漫/某剧 (2026)/Season 1",
	}}
	q := &emptySrcQuerier{count: 81074}
	stats := NewScanStats()
	guardScanner().guardEmptySource(context.Background(), q, &Library{ID: 5}, snap, src, "mount://2/剧集/欧美剧", stats)
	if q.calls != 0 {
		t.Fatalf("范围外来源不应触发计数判定, QueryRow 调用 %d 次", q.calls)
	}
	if len(stats.FailedRoots) != 0 {
		t.Fatalf("范围外来源 0 产出不应记 failed root, got %v", stats.FailedRoots)
	}
	if status, _ := deriveScanOutcome(stats, snap); status != "success" {
		t.Fatalf("定向轮范围外 0 产出整轮应 success, got %s", status)
	}
}

// ② 全量轮来源真空产出：库里还有记录 → 保护照常触发。
func TestGuardEmptySourceFullScanStillFlags(t *testing.T) {
	src := Source{Kind: "mount", MountID: 2, SubPath: "/剧集/欧美剧"}
	snap := &Snapshot{}
	q := &emptySrcQuerier{count: 42}
	stats := NewScanStats()
	guardScanner().guardEmptySource(context.Background(), q, &Library{ID: 5}, snap, src, "mount://2/剧集/欧美剧", stats)
	if len(stats.FailedRoots) != 1 {
		t.Fatalf("全量轮真空产出应记 1 条 failed root, got %v", stats.FailedRoots)
	}
	if !strings.Contains(stats.FailedRoots[0], "本轮列出 0 个文件") ||
		!strings.Contains(stats.FailedRoots[0], "42 条记录") {
		t.Fatalf("failed root 文案不符: %q", stats.FailedRoots[0])
	}
	if status, _ := deriveScanOutcome(stats, snap); status != "partial" {
		t.Fatalf("全量轮真空产出整轮应 partial, got %s", status)
	}
}

// ③ 定向轮范围内来源：前缀就在本来源内、本轮真走了却 0 产出
// 且库里有记录 → 仍判定（精确判据，保护不因定向轮整体放行）。
func TestGuardEmptySourceTargetedInScopeStillFlags(t *testing.T) {
	src := Source{Kind: "mount", MountID: 1, SubPath: "/MoviePilot/剧集/动漫"}
	snap := &Snapshot{Targeted: true, LimitPrefixes: []string{
		"mount://1/MoviePilot/剧集/动漫/某剧 (2026)/Season 1",
	}}
	q := &emptySrcQuerier{count: 7}
	stats := NewScanStats()
	guardScanner().guardEmptySource(context.Background(), q, &Library{ID: 1}, snap, src, "mount://1/MoviePilot/剧集/动漫", stats)
	if len(stats.FailedRoots) != 1 {
		t.Fatalf("范围内来源 0 产出应记 failed root, got %v", stats.FailedRoots)
	}
	if status, _ := deriveScanOutcome(stats, snap); status != "partial" {
		t.Fatalf("范围内来源真空产出整轮应 partial, got %s", status)
	}
}

// 真空来源（库里本来就没条目）不受影响：不记 failed root。
func TestGuardEmptySourceTrulyEmptyNotFlagged(t *testing.T) {
	src := Source{Kind: "mount", MountID: 2, SubPath: "/剧集/欧美剧"}
	q := &emptySrcQuerier{count: 0}
	stats := NewScanStats()
	guardScanner().guardEmptySource(context.Background(), q, &Library{ID: 5}, &Snapshot{}, src, "mount://2/剧集/欧美剧", stats)
	if len(stats.FailedRoots) != 0 {
		t.Fatalf("真空来源不应记 failed root, got %v", stats.FailedRoots)
	}
}

// targetedOutOfScope 谓词全分支：只有「定向轮 × 前缀与本来源
// 完全不相干」为 true；前缀覆盖整源（返回 nil＝整源走）与前缀
// 落进来源（返回非空根）都在范围内。
func TestTargetedOutOfScope(t *testing.T) {
	mount2 := Source{Kind: "mount", MountID: 2, SubPath: "/剧集/欧美剧"}
	mount1Sub := Source{Kind: "mount", MountID: 1, SubPath: "/MoviePilot/剧集/动漫"}
	cases := []struct {
		name string
		src  Source
		snap *Snapshot
		want bool
	}{
		{"nil 快照", mount2, nil, false},
		{"非定向轮", mount2, &Snapshot{}, false},
		{"定向轮前缀在别的挂载", mount2, &Snapshot{Targeted: true, LimitPrefixes: []string{
			"mount://1/MoviePilot/剧集/动漫/某剧 (2026)/Season 1"}}, true},
		{"定向轮前缀在同挂载别来源", mount1Sub, &Snapshot{Targeted: true, LimitPrefixes: []string{
			"mount://1/MoviePilot/剧集/国产剧/某剧 (2026)/Season 1"}}, true},
		{"定向轮前缀落进本来源", mount1Sub, &Snapshot{Targeted: true, LimitPrefixes: []string{
			"mount://1/MoviePilot/剧集/动漫/某剧 (2026)/Season 1"}}, false},
		{"定向轮前缀恰等于来源根", mount1Sub, &Snapshot{Targeted: true, LimitPrefixes: []string{
			"mount://1/MoviePilot/剧集/动漫"}}, false},
		{"定向轮前缀覆盖整源", mount1Sub, &Snapshot{Targeted: true, LimitPrefixes: []string{
			"mount://1/MoviePilot"}}, false},
		{"定向轮多前缀一中一不中", mount1Sub, &Snapshot{Targeted: true, LimitPrefixes: []string{
			"mount://2/剧集/欧美剧/某剧 (2026)/Season 1",
			"mount://1/MoviePilot/剧集/动漫/某剧 (2026)/Season 1"}}, false},
	}
	for _, tc := range cases {
		if got := targetedOutOfScope(tc.src, tc.snap); got != tc.want {
			t.Fatalf("%s: targetedOutOfScope=%v want %v", tc.name, got, tc.want)
		}
	}
}

// scopeCountQuerier 按 CountVisibleUnder 传下来的 LIKE 模式精确匹配计数，
// 并记录实际查询的前缀，用于验证定向轮只数限前缀范围。
type scopeCountQuerier struct {
	counts   map[string]int64
	prefixes []string
}

func (q *scopeCountQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return nil, errors.New("scopeCountQuerier: 未预期 Query")
}

func (q *scopeCountQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if len(args) >= 2 {
		if p, ok := args[1].(string); ok {
			q.prefixes = append(q.prefixes, p)
			if n, ok := q.counts[p]; ok {
				return &emptySrcRow{count: n}
			}
		}
	}
	return &emptySrcRow{count: 0}
}

func (q *scopeCountQuerier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("scopeCountQuerier: 未预期 Exec")
}

// ④ 定向轮新空目录（2026-12-26 生产 24h 内 7 条 drive-changes partial
// 实证）：限前缀目录下尚无可见条目（0）而整源有 1337 条 —— 不能拿
// 整源数比，只查限前缀范围，0 对 0 不判定、整轮 success；前缀下
// 原有条目暂看不到（5 > 0）仍判定，保护不削弱。
func TestGuardEmptySourceTargetedCountsScopedPrefix(t *testing.T) {
	src := Source{Kind: "mount", MountID: 1, SubPath: "/MoviePilot/电影/外语电影"}
	label := "mount://1/MoviePilot/电影/外语电影"
	snap := &Snapshot{Targeted: true, LimitPrefixes: []string{
		"mount://1/MoviePilot/电影/外语电影/复仇大计 (2026)",
	}}
	wholeKey := "mount://1/MoviePilot/电影/外语电影/%"
	scopeKey := "mount://1/MoviePilot/电影/外语电影/复仇大计 (2026)/%"

	q := &scopeCountQuerier{counts: map[string]int64{wholeKey: 1337, scopeKey: 0}}
	stats := NewScanStats()
	guardScanner().guardEmptySource(context.Background(), q, &Library{ID: 10}, snap, src, label, stats)
	if len(stats.FailedRoots) != 0 {
		t.Fatalf("定向目录下 0 条可见条目不应误判来源不可用, got %v", stats.FailedRoots)
	}
	if status, _ := deriveScanOutcome(stats, snap); status != "success" {
		t.Fatalf("定向轮新空目录应落 success, got %s", status)
	}
	if len(q.prefixes) != 1 || q.prefixes[0] != scopeKey {
		t.Fatalf("应只查限前缀范围 %q, got %v", scopeKey, q.prefixes)
	}

	q2 := &scopeCountQuerier{counts: map[string]int64{wholeKey: 1337, scopeKey: 5}}
	stats2 := NewScanStats()
	guardScanner().guardEmptySource(context.Background(), q2, &Library{ID: 10}, snap, src, label, stats2)
	if len(stats2.FailedRoots) != 1 {
		t.Fatalf("定向范围内原有条目 0 产出应仍判定, got %v", stats2.FailedRoots)
	}
	if !strings.Contains(stats2.FailedRoots[0], "定向范围内") || !strings.Contains(stats2.FailedRoots[0], "5 条记录") {
		t.Fatalf("failed root 文案不符: %q", stats2.FailedRoots[0])
	}
	if status, _ := deriveScanOutcome(stats2, snap); status != "partial" {
		t.Fatalf("定向范围内真消失应落 partial, got %s", status)
	}

	// 限前缀恰等于来源根（覆盖整源）：仍按整源口径判定（原行为不变）。
	snapWhole := &Snapshot{Targeted: true, LimitPrefixes: []string{"mount://1/MoviePilot/电影/外语电影"}}
	q3 := &scopeCountQuerier{counts: map[string]int64{wholeKey: 1337}}
	stats3 := NewScanStats()
	guardScanner().guardEmptySource(context.Background(), q3, &Library{ID: 10}, snapWhole, src, label, stats3)
	if len(stats3.FailedRoots) != 1 || !strings.Contains(stats3.FailedRoots[0], "1337 条记录") {
		t.Fatalf("覆盖整源的定向前缀应按整源计数判定, got %v", stats3.FailedRoots)
	}
}

// 计数失败吞掉放行（Python 同口径）：不记 failed root、不 panic。
func TestGuardEmptySourceCountErrorSwallowed(t *testing.T) {
	src := Source{Kind: "mount", MountID: 2, SubPath: "/剧集/欧美剧"}
	q := &emptySrcQuerier{err: errors.New("boom")}
	stats := NewScanStats()
	guardScanner().guardEmptySource(context.Background(), q, &Library{ID: 5}, &Snapshot{}, src, "mount://2/剧集/欧美剧", stats)
	if len(stats.FailedRoots) != 0 {
		t.Fatalf("计数失败不应记 failed root, got %v", stats.FailedRoots)
	}
}
