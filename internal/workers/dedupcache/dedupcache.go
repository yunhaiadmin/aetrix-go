// Package dedupcache 是 items_dedup_cache.bump_library_item_versions
// 的 Go 口径：列表去重缓存的数据版本号 bump（system_configs 键
// items_dedup_version_lib_<id> = 毫秒时间戳）。全仓只许这一套
// 失效系统（横切只许一套）：merge_versions / dynamic_library /
// 手动绑定 / 扫库终态 / 刮削批后 / 条目删除都走这里。读侧
// （readapi）以 2 秒进程内快照比对版本串，bump 后失效延迟
// ≤2 秒——已是 FYMS Redis 代际键的等价效果，不再叠 Redis 层
// （多一层只多一个故障面，收益为零）。
package dedupcache

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// VersionKey 对应 items_dedup_cache._version_key。
func VersionKey(libraryID int64) string {
	return fmt.Sprintf("items_dedup_version_lib_%d", libraryID)
}

const bumpDescription = "列表去重缓存数据版本号（写路径自动 bump，勿手改）"

// Execer 是 bump 的最小写面：pgx.Tx 与 pgxpool.Pool 都满足。
type Execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func normalizeLibs(libraryIDs []int64) []int64 {
	seen := map[int64]bool{}
	libs := []int64{}
	for _, id := range libraryIDs {
		if id != 0 && !seen[id] {
			seen[id] = true
			libs = append(libs, id)
		}
	}
	sort.Slice(libs, func(i, j int) bool { return libs[i] < libs[j] })
	return libs
}

func bump(ctx context.Context, q Execer, libs []int64, now time.Time) (int, error) {
	if len(libs) == 0 {
		return 0, nil
	}
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	for _, id := range libs {
		if _, err := q.Exec(ctx, `
			INSERT INTO system_configs (key, value, description)
			VALUES ($1, $2, $3)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
			VersionKey(id), ts, bumpDescription); err != nil {
			return 0, err
		}
	}
	return len(libs), nil
}

// BumpTx 对应 bump_library_item_versions(force=True)：在调用方事务
// 内暂存 upsert（不提交），毫秒时间戳。返回实际写入的库数。
func BumpTx(ctx context.Context, tx pgx.Tx, libraryIDs []int64, now time.Time) (int, error) {
	return bump(ctx, tx, normalizeLibs(libraryIDs), now)
}

// Bump 是无外层事务形态（pool 直写）：写路径本身不在事务里时用。
func Bump(ctx context.Context, q Execer, libraryIDs []int64, now time.Time) (int, error) {
	return bump(ctx, q, normalizeLibs(libraryIDs), now)
}

// DebounceWindow 是刮削热路径的防抖窗口（Python force=False 口径）。
const DebounceWindow = 30 * time.Second

// defaultMaxLibs 防抖状态上限：库数远小于此；超限时过期条目先
// 清，仍满则新库不记状态（照常 bump，只是失去防抖——正确性
// 优先于省一次写）。
const defaultMaxLibs = 1024

// Debouncer 是进程内防抖状态：同库窗口内只 bump 一次，窗口后
// 首批必 bump。并发安全。
type Debouncer struct {
	mu      sync.Mutex
	window  time.Duration
	maxLibs int
	last    map[int64]time.Time
}

// NewDebouncer 建防抖器（window ≤0 时取 DebounceWindow）。
func NewDebouncer(window time.Duration) *Debouncer {
	if window <= 0 {
		window = DebounceWindow
	}
	return &Debouncer{window: window, maxLibs: defaultMaxLibs, last: map[int64]time.Time{}}
}

// BumpDebounced 防抖 bump：只写到期（窗口外或从未 bump）的库；
// 写失败不记窗口，下一批可重试。返回实际写入的库数。
func (d *Debouncer) BumpDebounced(ctx context.Context, q Execer, libraryIDs []int64, now time.Time) (int, error) {
	libs := normalizeLibs(libraryIDs)
	if len(libs) == 0 {
		return 0, nil
	}
	d.mu.Lock()
	// 清过期条目，状态有界。
	for id, at := range d.last {
		if now.Sub(at) >= d.window {
			delete(d.last, id)
		}
	}
	var due []int64
	for _, id := range libs {
		if at, ok := d.last[id]; !ok || now.Sub(at) >= d.window {
			due = append(due, id)
		}
	}
	d.mu.Unlock()
	if len(due) == 0 {
		return 0, nil
	}
	n, err := bump(ctx, q, due, now)
	if err != nil {
		return 0, err
	}
	d.mu.Lock()
	for _, id := range due {
		if _, ok := d.last[id]; ok || len(d.last) < d.maxLibs {
			d.last[id] = now
		}
	}
	d.mu.Unlock()
	return n, nil
}

// shared 是进程级防抖器：刮削批后 bump 走它，保证同进程内
// 多个 Env 实例也共享同一防抖窗口。
var shared = NewDebouncer(DebounceWindow)

// BumpDebounced 进程级防抖 bump（刮削热路径入口）。
func BumpDebounced(ctx context.Context, q Execer, libraryIDs []int64, now time.Time) (int, error) {
	return shared.BumpDebounced(ctx, q, libraryIDs, now)
}
