package biz

import (
	"context"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

// pinyin_variants.go — 多音字异读首字母变体列
// pinyin_initials_variants（2027-01-01）。
//
// 背景：pinyin_initials 只取每字第一读音，《长津湖》存 "zjh"、
// 用户按 chang 打 "cjh" 搜不到；《重庆森林》存 "zqsl"、应
// "cqsl"。变体列存空格分隔的异读首字母组合（有界封顶，见
// pinyin.InitialsVariants），搜索 ILIKE 与打分逐串命中；现有列
// 与投影口径不动。无多音字存 ""（空串≠NULL：NULL 只表示存量
// 未回填，回填普查以 NULL=0 为完成口径）。
//
// 生效：列 ensure 在 Bootstrap 同步段（请求/工人 SQL 直接引用
// 本列；readapi 与 enrich 启动另有同列 ensure，各二进制各自建
// 回，与 tvdb_id 同口径）；trigram 索引与存量回填进 deferred
// DDL（listen 就绪后后台跑，不挡启动）。存档见
// deploy/migrations/20270101_pinyin_initials_variants.sql，两处
// 须同步。

const pinyinVariantsColumnDDL = `ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS pinyin_initials_variants text`

const pinyinVariantsIndexDDL = `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_pinyin_initials_variants_trgm ON emby_items USING gin (pinyin_initials_variants gin_trgm_ops)`

// ensurePinyinVariantsColumn 幂等建变体列（列已存在时
// dbx.EnsureColumns 预检跳过 ALTER TABLE，不取表锁）。
func (s *Server) ensurePinyinVariantsColumn(ctx context.Context) error {
	_, err := dbx.EnsureColumns(ctx, s.pool, "emby_items",
		[]string{"pinyin_initials_variants"}, pinyinVariantsColumnDDL)
	return err
}

// ensurePinyinVariantsIndex 幂等建变体列 trigram 索引（与
// idx_item_pinyin_initials_trgm 同形；CONCURRENTLY 不能在事务
// 里跑，deferred DDL 后台执行，失败只记日志；invalid 残骸由
// dbx.EnsureIndex 识别清理重建）。
func (s *Server) ensurePinyinVariantsIndex(ctx context.Context) error {
	if err := s.ensurePinyinVariantsColumn(ctx); err != nil {
		return err
	}
	_, err := dbx.EnsureIndex(ctx, s.pool,
		"idx_item_pinyin_initials_variants_trgm", pinyinVariantsIndexDDL)
	return err
}

// pinyinVariantsBackfillLockKey 是回填单跑 advisory lock 键
// （多 biz 实例只有一个回填，其余跳过；下次启动再补残余）。
const pinyinVariantsBackfillLockKey = 727273

// pinyinVariantsBackfillBatch 是回填单批行数。
const pinyinVariantsBackfillBatch = 1000

// backfillPinyinVariants 存量回填：NULL 行分批（每批 1000、批间
// 歇 10ms）按 name 现算变体写回，直到 NULL 清零。不阻塞启动
// （deferred DDL 后台跑）；单批失败即返回错误由 deferred 记
// 日志，残余 NULL 下次启动续填。写入面新行恒落值（含空串），
// 故回填只清存量、收敛后每轮启动只剩一次空查。
//
// 分批走 keyset 游标（id > 上批末 id ORDER BY id）：每批只扫
// 游标之后的行，整趟 O(表) 一遍；旧写法每批从头
// WHERE variants IS NULL ORDER BY id 重扫已填前缀，批数越多
// 重扫越贵（O(批数 × 已扫行数)）。一趟扫完后若本趟填过行，
// 再从头复扫一趟兜住游标之后才出现的 NULL（滚动部署期旧
// 二进制写入、批间被改回 NULL 等），直到整趟零命中才算清零
// ——与旧写法的收敛口径一致。
func (s *Server) backfillPinyinVariants(ctx context.Context) error {
	if err := s.ensurePinyinVariantsColumn(ctx); err != nil {
		return err
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx,
		`SELECT pg_try_advisory_lock($1)`, pinyinVariantsBackfillLockKey).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		s.log.Info("pinyin variants backfill skipped: another instance holds lock")
		return nil
	}
	defer func() {
		_, _ = conn.Exec(context.Background(),
			`SELECT pg_advisory_unlock($1)`, pinyinVariantsBackfillLockKey)
	}()

	total := 0
	for {
		// 一趟 keyset 扫描：游标从最小 id 起，只向前推进。
		pass := 0
		var cursor int64
		hasCursor := false
		for {
			// 首批无游标、后续批 id > 游标：两种静态 SQL 形，
			// 保证 keyset 条件能走主键索引（参数化 OR 形会让
			// 规划器放弃索引范围扫）。
			q := `
				SELECT id, coalesce(name, '') FROM emby_items
				WHERE pinyin_initials_variants IS NULL
				ORDER BY id LIMIT $1`
			args := []any{pinyinVariantsBackfillBatch}
			if hasCursor {
				q = `
				SELECT id, coalesce(name, '') FROM emby_items
				WHERE pinyin_initials_variants IS NULL AND id > $1
				ORDER BY id LIMIT $2`
				args = []any{cursor, pinyinVariantsBackfillBatch}
			}
			rows, err := s.pool.Query(ctx, q, args...)
			if err != nil {
				return err
			}
			var ids []int64
			var vals []string
			for rows.Next() {
				var id int64
				var name string
				if err := rows.Scan(&id, &name); err != nil {
					rows.Close()
					return err
				}
				ids = append(ids, id)
				vals = append(vals, pinyin.InitialsVariants(name))
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			// 只写仍为 NULL 的行：批间被写入面改名落了新值的行不覆盖。
			if _, err := s.pool.Exec(ctx, `
				UPDATE emby_items i SET pinyin_initials_variants = v.val
				FROM unnest($1::bigint[], $2::text[]) AS v(id, val)
				WHERE i.id = v.id AND i.pinyin_initials_variants IS NULL`,
				ids, vals); err != nil {
				return err
			}
			cursor = ids[len(ids)-1]
			hasCursor = true
			pass += len(ids)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
		total += pass
		if pass == 0 {
			break
		}
		// 本趟填过行：复扫一趟兜游标之后才出现的 NULL，
		// 整趟零命中（pass==0）才收工。
	}
	if total > 0 {
		s.log.Info("pinyin variants backfill done", "rows", total)
	}
	return nil
}
