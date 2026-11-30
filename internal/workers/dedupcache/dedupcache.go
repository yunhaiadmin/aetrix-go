// Package dedupcache 是 items_dedup_cache.bump_library_item_versions
// 的 Go 口径：列表去重缓存的数据版本号 bump（system_configs 键
// items_dedup_version_lib_<id> = 毫秒时间戳）。merge_versions 与
// dynamic_library 的写路径共用，全仓只许这一套。
package dedupcache

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// VersionKey 对应 items_dedup_cache._version_key。
func VersionKey(libraryID int64) string {
	return fmt.Sprintf("items_dedup_version_lib_%d", libraryID)
}

const bumpDescription = "列表去重缓存数据版本号（写路径自动 bump，勿手改）"

// BumpTx 对应 bump_library_item_versions(force=True)：在调用方事务
// 内暂存 upsert（不提交），毫秒时间戳。force=False 的 30s 进程内
// 防抖只影响刮削逐条提交的热路径，S3 两处调用方均传 force=True，
// 故此处只实现 force 形态。返回实际写入的库数。
func BumpTx(ctx context.Context, tx pgx.Tx, libraryIDs []int64, now time.Time) (int, error) {
	seen := map[int64]bool{}
	libs := []int64{}
	for _, id := range libraryIDs {
		if id != 0 && !seen[id] {
			seen[id] = true
			libs = append(libs, id)
		}
	}
	sort.Slice(libs, func(i, j int) bool { return libs[i] < libs[j] })
	if len(libs) == 0 {
		return 0, nil
	}
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	for _, id := range libs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO system_configs (key, value, description)
			VALUES ($1, $2, $3)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
			VersionKey(id), ts, bumpDescription); err != nil {
			return 0, err
		}
	}
	return len(libs), nil
}
