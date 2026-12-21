package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// PgStore 是 Store 的 pgx 实现。
type PgStore struct {
	pool *pgxpool.Pool
	cfg  Config
	log  *slog.Logger
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool, cfg Config, log *slog.Logger) *PgStore {
	if log == nil {
		log = slog.Default()
	}
	return &PgStore{pool: pool, cfg: cfg, log: log}
}

// StreamMetaColumnsDDL 是 emby_media_streams 杜比/色彩元数据列的
// 幂等建列语句（2026-12-12 杜比参数全链）。存档见
// deploy/migrations/20261212_stream_dolby_columns.sql，两处须同步。
const StreamMetaColumnsDDL = `ALTER TABLE emby_media_streams
	ADD COLUMN IF NOT EXISTS codec_tag text,
	ADD COLUMN IF NOT EXISTS color_primaries text,
	ADD COLUMN IF NOT EXISTS color_space text,
	ADD COLUMN IF NOT EXISTS color_transfer text,
	ADD COLUMN IF NOT EXISTS dv_version_major integer,
	ADD COLUMN IF NOT EXISTS dv_version_minor integer,
	ADD COLUMN IF NOT EXISTS dv_profile integer,
	ADD COLUMN IF NOT EXISTS dv_level integer,
	ADD COLUMN IF NOT EXISTS dv_rpu_present integer,
	ADD COLUMN IF NOT EXISTS dv_el_present integer,
	ADD COLUMN IF NOT EXISTS dv_bl_present integer,
	ADD COLUMN IF NOT EXISTS dv_bl_compat_id integer,
	ADD COLUMN IF NOT EXISTS hdr10plus boolean`

// EnsureStreamMetaColumns 幂等建杜比/色彩元数据列。本列被
// worker（probe/scan 写）、readapi（DTO 读）、biz（scan 写）三处
// SQL 引用，各二进制启动时各自建回；失败由调用方记日志不挡启动
// （与 ensureTvdbIDColumn 同口径）。列已全部存在时经 dbx 预检跳过
// ALTER TABLE（不取表锁）。
func EnsureStreamMetaColumns(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := dbx.EnsureColumns(ctx, pool, "emby_media_streams", []string{
		"codec_tag", "color_primaries", "color_space", "color_transfer",
		"dv_version_major", "dv_version_minor", "dv_profile", "dv_level",
		"dv_rpu_present", "dv_el_present", "dv_bl_present", "dv_bl_compat_id", "hdr10plus",
	}, StreamMetaColumnsDDL)
	return err
}

// marshalJSONNoEscape 对应 Python json.dumps(ensure_ascii=False)：
// 不转义 <、>、&（章节名落库 chapters_json 与 persist 文件的字节口径）。
func marshalJSONNoEscape(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

const itemColumns = `id, library_id, item_type, COALESCE(name,''), COALESCE(file_path,''),
	COALESCE(guid,''), COALESCE(size,0), COALESCE(container,''),
	COALESCE(duration_ticks,0), COALESCE(video_codec,''), COALESCE(audio_codec,''),
	COALESCE(width,0), COALESCE(height,0), COALESCE(bitrate,0), COALESCE(moov_position,''),
	file_mtime, COALESCE(chapters_json,''), probe_status, COALESCE(probe_attempts,0),
	COALESCE(probe_priority,0), probe_next_retry_at, probe_claimed_at,
	COALESCE(probe_last_error,''), last_probed_at, deleted_at, merged_into_id`

func scanItem(row pgx.Row) (*ItemRow, error) {
	var it ItemRow
	var fileMtime *float64
	var status *string
	err := row.Scan(&it.ID, &it.LibraryID, &it.ItemType, &it.Name, &it.FilePath,
		&it.GUID, &it.Size, &it.Container, &it.DurationTicks, &it.VideoCodec,
		&it.AudioCodec, &it.Width, &it.Height, &it.Bitrate, &it.MoovPosition,
		&fileMtime, &it.ChaptersJSON, &status, &it.ProbeAttempts, &it.ProbePriority,
		&it.ProbeNextRetryAt, &it.ProbeClaimedAt, &it.ProbeLastError,
		&it.LastProbedAt, &it.DeletedAt, &it.MergedIntoID)
	if err != nil {
		return nil, err
	}
	if fileMtime != nil {
		it.FileMtime = *fileMtime
		it.HasFileMtime = true
	}
	if status != nil {
		it.ProbeStatus = *status
	}
	return &it, nil
}

// LoadItem 读一行条目（不存在返回 (nil, nil)）。
func (s *PgStore) LoadItem(ctx context.Context, id int64) (*ItemRow, error) {
	it, err := scanItem(s.pool.QueryRow(ctx,
		`SELECT `+itemColumns+` FROM emby_items WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return it, err
}

// LoadMount 读挂载行（不存在返回 (nil, nil)）。
func (s *PgStore) LoadMount(ctx context.Context, id int64) (*MountRow, error) {
	var m MountRow
	err := s.pool.QueryRow(ctx,
		`SELECT id, COALESCE(name,''), mount_type, COALESCE(path,''),
			COALESCE(config,'{}'), COALESCE(is_enabled, true)
		 FROM storage_mounts WHERE id = $1`, id).
		Scan(&m.ID, &m.Name, &m.MountType, &m.Path, &m.Config, &m.IsEnabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// MountType 读挂载类型（不存在返回 found=false）。
func (s *PgStore) MountType(ctx context.Context, id int64) (string, bool, error) {
	var mt *string
	err := s.pool.QueryRow(ctx,
		`SELECT mount_type FROM storage_mounts WHERE id = $1`, id).Scan(&mt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if mt == nil {
		return "", true, nil
	}
	return *mt, true, nil
}

// ---------------------------------------------------------------- 认领

func likeEscape(prefix string) string {
	r := strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_")
	return r.Replace(prefix) + "%"
}

// shapeClause 是探测候选形态：目标类型、有路径、未软删。合并副本
// （merged_into_id 非空、deleted_at 仍空）同样是独立文件与独立
// MediaSource（PlaybackInfo 的副本源按版本组逐条返回），必须各自
// 探测写入 width/height/bitrate 与 emby_media_streams；只有软删行
// （含 announced 占位合并行，合并时同时写 deleted_at）排除在外。
const shapeClause = `(item_type = ANY($TYPES) AND file_path IS NOT NULL AND file_path <> ''
	AND deleted_at IS NULL)`

const missingClause = `((video_codec IS NULL OR video_codec = '')
	OR ((duration_ticks IS NULL OR duration_ticks <= 0) AND last_probed_at IS NULL))`

// hasInternalStreamsClause 内部流判定，ClaimRows/Triage 共用同一口径
// （外部字幕等 is_external 流不算内部流）。
const hasInternalStreamsClause = `EXISTS (SELECT 1 FROM emby_media_streams ms
	WHERE ms.item_id = emby_items.id AND ms.is_external IS NOT TRUE)`

// ClaimRows 对应 _claim_rows（PG 路径：SKIP LOCKED 选行＋同事务标
// probing；排序 priority DESC, id DESC，与 idx_item_probe 索引序一致，
// 认领只扫到 LIMIT 即停。主条目优先靠优先级分层保证：存量合并副本
// 回补 MergedPreprobePriority=50，低于主条目入队 100/预探 500；不加
// (merged_into_id IS NULL) tiebreak——那会让增量排序把同优先级整组
// （存量回补 5 万级）全组消费排序后才吐首行，每次认领白扫全组）。
// 第二分支（有 codec、无内部流、重探补流）允许 last_probed_at
// IS NULL：codec+duration 可由 NFO/扫描带入而从未探过，这类行
// missingClause 不命中、旧门又要求探过，永不认领（2026-12-12
// 生产 2943 条假死，enrich 按「从未探过」排队、Triage 标 done
// 乒乓）。已探过的仍受 since（进程启动时刻）新鲜度门约束，
// 探完 last_probed_at 落当前时刻，不在本进程内反复认领。
func (s *PgStore) ClaimRows(ctx context.Context, limit int, excludePrefixes []string, since time.Time) ([]ClaimedRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	now := time.Now()
	var sb strings.Builder
	args := []any{now, s.cfg.ItemTypesSorted, since}
	sb.WriteString(`
		WITH picked AS (
			SELECT id FROM emby_items
			WHERE probe_status = 'pending'
			  AND (probe_next_retry_at IS NULL OR probe_next_retry_at <= $1)
			  AND ` + strings.Replace(shapeClause, "$TYPES", "$2", 1) + `
			  AND (` + missingClause + `
			    OR (video_codec IS NOT NULL AND video_codec <> ''
			        AND (last_probed_at IS NULL OR last_probed_at < $3)
			        AND NOT ` + hasInternalStreamsClause + `))
			  `)
	for _, p := range excludePrefixes {
		args = append(args, likeEscape(p))
		fmt.Fprintf(&sb, " AND file_path NOT LIKE $%d ESCAPE '\\'", len(args))
	}
	args = append(args, limit)
	fmt.Fprintf(&sb, `
			ORDER BY probe_priority DESC, id DESC
			LIMIT $%d
			FOR UPDATE SKIP LOCKED
		)
		UPDATE emby_items it
		SET probe_status = 'probing', probe_claimed_at = $1
		FROM picked
		WHERE it.id = picked.id
		RETURNING it.id, it.file_path`, len(args))

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClaimedRow
	for rows.Next() {
		var cr ClaimedRow
		var fp *string
		if err := rows.Scan(&cr.ID, &fp); err != nil {
			return nil, err
		}
		if fp != nil {
			cr.FilePath = *fp
		}
		out = append(out, cr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// Release 对应 _release（retryAt=nil 时清重试时刻，与 Python 默认
// 口径一致）。
func (s *PgStore) Release(ctx context.Context, ids []int64, retryAt *time.Time) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE emby_items
		SET probe_status = 'pending', probe_claimed_at = NULL, probe_next_retry_at = $2
		WHERE id = ANY($1) AND probe_status = 'probing'`, ids, retryAt)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ReclaimStale 对应 reclaim_stale。
func (s *PgStore) ReclaimStale(ctx context.Context, ttlSec *float64) (int64, error) {
	var tag pgconn.CommandTag
	var err error
	if ttlSec == nil {
		tag, err = s.pool.Exec(ctx, `
			UPDATE emby_items
			SET probe_status = 'pending', probe_claimed_at = NULL, probe_next_retry_at = NULL
			WHERE probe_status = 'probing'`)
	} else {
		cutoff := time.Now().Add(-time.Duration(*ttlSec * float64(time.Second)))
		tag, err = s.pool.Exec(ctx, `
			UPDATE emby_items
			SET probe_status = 'pending', probe_claimed_at = NULL, probe_next_retry_at = NULL
			WHERE probe_status = 'probing'
			  AND (probe_claimed_at IS NULL OR probe_claimed_at < $1)`, cutoff)
	}
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ---------------------------------------------------------------- 整理

// Triage 对应 triage()：按 id 分段三连 UPDATE（skipped/done/queued）
// ＋最近播放提权；每段一事务。
func (s *PgStore) Triage(ctx context.Context, chunk int, pause time.Duration) (TriageStats, error) {
	var stats TriageStats
	if chunk <= 0 {
		chunk = TriageChunk
	}
	var maxID int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM emby_items`).Scan(&maxID)
	if err != nil {
		return stats, err
	}
	types := s.cfg.ItemTypesSorted
	shape := strings.Replace(shapeClause, "$TYPES", "$1", 1)
	for lo := int64(0); lo <= maxID; lo += int64(chunk) {
		hi := lo + int64(chunk)
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return stats, err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE emby_items
			SET probe_status = 'skipped', probe_claimed_at = NULL, probe_next_retry_at = NULL
			WHERE id >= $2 AND id < $3
			  AND (probe_status IS NULL OR probe_status = 'pending')
			  AND NOT `+shape, types, lo, hi)
		if err == nil {
			stats.Skipped += tag.RowsAffected()
			// 第二步标 done 须已有内部流或探过：从未探过且无内部流的
			// 行（codec+duration 由 NFO/扫描带入）是 ClaimRows 第二
			// 分支的补流目标，标 done 会抢在认领前架空补流，enrich
			// 按「从未探过」排回 pending 后每轮 Triage 再标 done
			// 乒乓（2026-12-12 step90 生产 2943 条被标 done、
			// last_probed_at 全 NULL）。
			tag, err = tx.Exec(ctx, `
				UPDATE emby_items
				SET probe_status = 'done', probe_claimed_at = NULL, probe_next_retry_at = NULL
				WHERE id >= $2 AND id < $3
				  AND (probe_status IS NULL OR probe_status = 'pending')
				  AND `+shape+`
				  AND NOT `+missingClause+`
				  AND (last_probed_at IS NOT NULL OR `+hasInternalStreamsClause+`)`, types, lo, hi)
		}
		if err == nil {
			stats.Done += tag.RowsAffected()
			// L-080：第三步同时收编 probe_status='skipped' 且 shape+missing
			// 的行。否则占位行先建无路径（triage 扫为 skipped）、后链接文件
			// 后永困 skipped——第一步只碰 NULL/pending，第二步同理，
			// ClaimRows 又只取 pending。同事务内第一步刚标 skipped 的行
			// 必 NOT shape、第二步刚标 done 的行必 NOT missing 且（探过
			// 或有内部流），与本步无交集；已探完的 skipped 行
			// （NOT missing）仍不动。
			// 同理收编 NULL/skipped 且从未探过、无内部流的行：第二步
			// 不再标 done 后，这类行若不入队会永困 NULL/skipped，
			// ClaimRows 只取 pending（missing 的已由前一分支覆盖，
			// 本分支实际新增 codec+duration 齐全的补流目标）。
			// 合并副本（merged_into_id 非空）同样被收编，但给低优先级
			// MergedPreprobePriority：线上存量 5 万级，不能让回补把新
			// 入库主条目的探测饿死；主条目仍用 PreprobePriority。
			// CASE 分支参数必须显式 ::int：无上下文时 PG 把 $4/$5 推成
			// text，赋值给 integer 列直接 42804，整轮 Triage 失败
			// （2026-12-21 step136 生产实证）。
			tag, err = tx.Exec(ctx, `
				UPDATE emby_items
				SET probe_status = 'pending',
				    probe_priority = CASE WHEN merged_into_id IS NULL THEN $4::int ELSE $5::int END,
				    probe_next_retry_at = NULL
				WHERE id >= $2 AND id < $3
				  AND (probe_status IS NULL OR probe_status = 'skipped')
				  AND `+shape+`
				  AND (`+missingClause+`
				    OR (last_probed_at IS NULL AND NOT `+hasInternalStreamsClause+`))`, types, lo, hi, PreprobePriority, MergedPreprobePriority)
		}
		if err == nil {
			stats.Queued += tag.RowsAffected()
			err = tx.Commit(ctx)
		}
		if err != nil {
			tx.Rollback(ctx)
			return stats, err
		}
		if pause > 0 {
			select {
			case <-ctx.Done():
				return stats, ctx.Err()
			case <-time.After(pause):
			}
		}
	}
	cutoff := time.Now().Add(-time.Duration(RecentPlayDays) * 24 * time.Hour)
	tag, err := s.pool.Exec(ctx, `
		UPDATE emby_items
		SET probe_priority = $1
		WHERE probe_status = 'pending'
		  AND (probe_priority IS NULL OR probe_priority < $1)
		  AND id IN (SELECT item_id FROM emby_user_media_data WHERE last_played_at >= $2)`,
		RecentPlayPriority, cutoff)
	if err == nil {
		stats.Boosted = tag.RowsAffected()
	}
	// 提权失败不影响整理（Python 同口径：吞掉异常）。
	return stats, nil
}

// ReviveQuotaFailed 对应 revive_quota_failed。
func (s *PgStore) ReviveQuotaFailed(ctx context.Context, limit int) (int64, error) {
	next := time.Now().Add(time.Duration(QuotaRetrySec) * time.Second)
	tag, err := s.pool.Exec(ctx, `
		UPDATE emby_items
		SET probe_status = 'pending', probe_attempts = 0, probe_next_retry_at = $2
		WHERE id IN (
			SELECT id FROM emby_items
			WHERE probe_status = 'failed' AND probe_last_error LIKE '%[quota]%'
			LIMIT $1
		)`, limit, next)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ---------------------------------------------------------------- 状态判定

// HasInternalStreams 对应 media_probe.has_internal_streams。
func (s *PgStore) HasInternalStreams(ctx context.Context, itemID int64) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM emby_media_streams
			WHERE item_id = $1 AND is_external IS NOT TRUE)`, itemID).Scan(&ok)
	return ok, err
}

// HasActivePlayback 查未结束会话（probe_worker._has_active_playback）。
func (s *PgStore) HasActivePlayback(ctx context.Context) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM emby_playback_sessions WHERE ended_at IS NULL)`).Scan(&ok)
	return ok, err
}

// StatusCounts 按 probe_status 分组计数（NULL 归 ""）。
func (s *PgStore) StatusCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(probe_status, ''), COUNT(*) FROM emby_items GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// ListInternalStreams 读内封轨道行（serialize 用），按 stream_index 序。
func (s *PgStore) ListInternalStreams(ctx context.Context, itemID int64) ([]StreamRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT stream_index, stream_type, codec, language, display_title, title,
			COALESCE(is_external, false), channels, bit_rate, frame_rate, video_range,
			profile, level, pixel_format, aspect_ratio, bit_depth, sample_rate,
			channel_layout, sample_format, codec_tag, color_primaries, color_space,
			color_transfer, dv_version_major, dv_version_minor, dv_profile, dv_level,
			dv_rpu_present, dv_el_present, dv_bl_present, dv_bl_compat_id, hdr10plus
		FROM emby_media_streams
		WHERE item_id = $1 AND is_external IS NOT TRUE
		ORDER BY stream_index`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StreamRow
	for rows.Next() {
		var r StreamRow
		if err := rows.Scan(&r.StreamIndex, &r.StreamType, &r.Codec, &r.Language,
			&r.DisplayTitle, &r.Title, &r.IsExternal, &r.Channels, &r.BitRate,
			&r.FrameRate, &r.VideoRange, &r.Profile, &r.Level, &r.PixelFormat,
			&r.AspectRatio, &r.BitDepth, &r.SampleRate, &r.ChannelLayout,
			&r.SampleFormat, &r.CodecTag, &r.ColorPrimaries, &r.ColorSpace,
			&r.ColorTransfer, &r.DvVersionMajor, &r.DvVersionMinor, &r.DvProfile,
			&r.DvLevel, &r.DvRpuPresent, &r.DvElPresent, &r.DvBlPresent,
			&r.DvBlCompatID, &r.Hdr10Plus); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- finish 家族

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// FinishSkipFilled 对应 process_item 的抢后复核收尾。
func (s *PgStore) FinishSkipFilled(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE emby_items
		SET probe_status = 'done', probe_attempts = 0,
			probe_next_retry_at = NULL, probe_claimed_at = NULL
		WHERE id = $1`, id)
	return err
}

// FinishFailed 对应 mark_failed。
func (s *PgStore) FinishFailed(ctx context.Context, id int64, reason string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE emby_items
		SET probe_status = 'failed', probe_next_retry_at = NULL,
			probe_claimed_at = NULL, probe_last_error = $2
		WHERE id = $1`, id, nullStr(clearClaimError(reason)))
	return err
}

func longRetryDelay() time.Duration {
	sec := int64(float64(QuotaRetrySec) * (0.7 + 0.6*rand.Float64()))
	return time.Duration(sec) * time.Second
}

// FinishLongRetry 对应 mark_long_retry。
func (s *PgStore) FinishLongRetry(ctx context.Context, id int64, reason, kind string) error {
	next := time.Now().Add(longRetryDelay())
	errText := clearClaimError(fmt.Sprintf("[%s] %s（约24h后重试）", kind, reason))
	_, err := s.pool.Exec(ctx, `
		UPDATE emby_items
		SET probe_status = 'pending', probe_next_retry_at = $2,
			probe_claimed_at = NULL, probe_last_error = $3
		WHERE id = $1`, id, next, nullStr(errText))
	return err
}

// FinishRetry 对应 mark_retry（含上限分流）。maxAttempts<=0 用配置
// PROBE_MAX_ATTEMPTS。返回落定后的 probe_status。
func (s *PgStore) FinishRetry(ctx context.Context, id int64, reason string, isTimeout bool, maxAttempts int) (string, error) {
	limit := maxAttempts
	if limit <= 0 {
		limit = s.cfg.MaxAttempts
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var attempts int
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(probe_attempts, 0) FROM emby_items WHERE id = $1 FOR UPDATE`, id).
		Scan(&attempts)
	if err != nil {
		return "", err
	}
	attempts++
	if attempts >= limit {
		suffix := fmt.Sprintf("%s（已达 %d 次上限）", reason, limit)
		if isTimeout {
			next := time.Now().Add(longRetryDelay())
			errText := clearClaimError(fmt.Sprintf("[timeout] %s（约24h后重试）", suffix))
			_, err = tx.Exec(ctx, `
				UPDATE emby_items
				SET probe_status = 'pending', probe_attempts = $2,
					probe_next_retry_at = $3, probe_claimed_at = NULL,
					probe_last_error = $4
				WHERE id = $1`, id, attempts, next, nullStr(errText))
			if err != nil {
				return "", err
			}
			if err := tx.Commit(ctx); err != nil {
				return "", err
			}
			return "pending", nil
		}
		_, err = tx.Exec(ctx, `
			UPDATE emby_items
			SET probe_status = 'failed', probe_attempts = $2,
				probe_next_retry_at = NULL, probe_claimed_at = NULL,
				probe_last_error = $3
			WHERE id = $1`, id, attempts, nullStr(clearClaimError(suffix)))
		if err != nil {
			return "", err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", err
		}
		return "failed", nil
	}
	delay := math.Min(s.cfg.RetryMaxSec, s.cfg.RetryBaseSec*math.Pow(2, float64(attempts-1)))
	delaySec := int64(delay * (0.8 + 0.4*rand.Float64()))
	next := time.Now().Add(time.Duration(delaySec) * time.Second)
	_, err = tx.Exec(ctx, `
		UPDATE emby_items
		SET probe_status = 'pending', probe_attempts = $2,
			probe_next_retry_at = $3, probe_claimed_at = NULL,
			probe_last_error = $4
		WHERE id = $1`, id, attempts, next, nullStr(clearClaimError(reason)))
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return "pending", nil
}

// ---------------------------------------------------------------- write_back

// stream 列宽（sanitize 用，与 emby_media_streams 的 String 列宽对齐，
// 取自 cedar-stack models.MediaStream）。
var streamColWidths = map[string]int{
	"stream_type": 10, "codec": 30, "language": 20,
	"display_title": 500, "title": 500, "frame_rate": 20,
	"video_range": 20, "profile": 30, "level": 30,
	"pixel_format": 30, "aspect_ratio": 20, "channel_layout": 30,
	"sample_format": 20, "codec_tag": 30, "color_primaries": 30,
	"color_space": 30, "color_transfer": 30,
	// external_path=1024（models._MEDIA_STREAM_STR_LIMITS 同源，
	// MB-09 补漏）：外挂字幕路径由用户文件名决定、长度不可控。
	"external_path": 1024,
}

func sanitizeStreamText(col, v string) string {
	if w, ok := streamColWidths[col]; ok {
		return truncateRunes(v, w)
	}
	return v
}

func sanitizePtr(col string, v *string) any {
	if v == nil {
		return nil
	}
	return sanitizeStreamText(col, *v)
}

// SanitizeStreamText 是 sanitizeStreamText 的导出形态：全仓唯一的
// 流字符串截断口径（models.sanitize_stream_strings 的移植），其他
// 写 emby_media_streams 的路径（scan / subtitlescan）写前截断一律
// 走这里，不许另写第二套（MB-09）。
func SanitizeStreamText(col, v string) string { return sanitizeStreamText(col, v) }

// SanitizeStreamPtr 同上，指针形态（nil 保持 nil）。
func SanitizeStreamPtr(col string, v *string) any { return sanitizePtr(col, v) }

// replaceStreamsTx 对应 media_probe.replace_streams（事务内执行）。
func replaceStreamsTx(ctx context.Context, tx pgx.Tx, itemID int64, streams []StreamInfo) error {
	if len(streams) == 0 {
		return nil
	}
	// 外挂行现状（撞号顺延用）。
	extRows, err := tx.Query(ctx, `
		SELECT id, stream_index FROM emby_media_streams
		WHERE item_id = $1 AND is_external IS TRUE
		ORDER BY stream_index`, itemID)
	if err != nil {
		return err
	}
	type extRow struct {
		id    int64
		index int
	}
	var exts []extRow
	for extRows.Next() {
		var e extRow
		if err := extRows.Scan(&e.id, &e.index); err != nil {
			extRows.Close()
			return err
		}
		exts = append(exts, e)
	}
	extRows.Close()
	if err := extRows.Err(); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM emby_media_streams
		WHERE item_id = $1 AND is_external IS NOT TRUE`, itemID); err != nil {
		return err
	}
	used := map[int]bool{}
	var valid []StreamInfo
	for _, st := range streams {
		if st.StreamType == "Video" || st.StreamType == "Audio" || st.StreamType == "Subtitle" {
			valid = append(valid, st)
			used[st.StreamIndex] = true
		}
	}
	nextFree := 0
	for idx := range used {
		if idx+1 > nextFree {
			nextFree = idx + 1
		}
	}
	for _, e := range exts {
		if used[e.index] {
			if _, err := tx.Exec(ctx, `
				UPDATE emby_media_streams SET stream_index = $2 WHERE id = $1`,
				e.id, nextFree); err != nil {
				return err
			}
			nextFree++
		}
	}
	for _, st := range valid {
		// created_at 是 Python 侧 ORM 默认值（无 server default），
		// 显式写入保持行形态一致。is_default/is_forced/is_external
		// 三列不在 Python _PROBE_STREAM_COLS 白名单内、探针行恒为
		// ORM 默认 False（MB-08）；显式写 false 与 Python 行形态
		// 对齐，避免 NULL 与 False 混杂。
		_, err := tx.Exec(ctx, `
			INSERT INTO emby_media_streams (
				item_id, stream_index, stream_type, codec, language,
				display_title, title, channels, bit_rate, frame_rate,
				video_range, profile, level, pixel_format, aspect_ratio,
				bit_depth, sample_rate, channel_layout, sample_format,
				codec_tag, color_primaries, color_space, color_transfer,
				dv_version_major, dv_version_minor, dv_profile, dv_level,
				dv_rpu_present, dv_el_present, dv_bl_present, dv_bl_compat_id,
				hdr10plus,
				is_default, is_forced, is_external, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,false,false,false,$33)`,
			itemID, st.StreamIndex,
			sanitizeStreamText("stream_type", st.StreamType),
			sanitizePtr("codec", st.Codec),
			sanitizePtr("language", strPtrOf(st.Language)),
			sanitizePtr("display_title", st.DisplayTitle),
			sanitizePtr("title", st.Title),
			st.Channels, st.BitRate,
			sanitizePtr("frame_rate", st.FrameRate),
			sanitizePtr("video_range", st.VideoRange),
			sanitizePtr("profile", st.Profile),
			sanitizePtr("level", st.Level),
			sanitizePtr("pixel_format", st.PixelFormat),
			sanitizePtr("aspect_ratio", st.AspectRatio),
			st.BitDepth, st.SampleRate,
			sanitizePtr("channel_layout", st.ChannelLayout),
			sanitizePtr("sample_format", st.SampleFormat),
			sanitizePtr("codec_tag", st.CodecTag),
			sanitizePtr("color_primaries", st.ColorPrimaries),
			sanitizePtr("color_space", st.ColorSpace),
			sanitizePtr("color_transfer", st.ColorTransfer),
			st.DvVersionMajor, st.DvVersionMinor, st.DvProfile, st.DvLevel,
			st.DvRpuPresent, st.DvElPresent, st.DvBlPresent, st.DvBlCompatID,
			st.Hdr10Plus,
			time.Now())
		if err != nil {
			return err
		}
	}
	return nil
}

func strPtrOf(s string) *string { return &s }

// syncChapterSegmentsTx 对应 media_segments.sync_chapter_segments：
// 只动 source='chapter' 行；未 suppressed 的旧行全删，被 suppressed
// 的类型不重建。
func syncChapterSegmentsTx(ctx context.Context, tx pgx.Tx, itemID int64, chapters []Chapter, durationTicks int64) error {
	rows, err := tx.Query(ctx, `
		SELECT segment_type FROM emby_media_segments
		WHERE item_id = $1 AND source = 'chapter' AND COALESCE(is_suppressed, false)`, itemID)
	if err != nil {
		return err
	}
	suppressed := map[string]bool{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		suppressed[t] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM emby_media_segments
		WHERE item_id = $1 AND source = 'chapter' AND NOT COALESCE(is_suppressed, false)`,
		itemID); err != nil {
		return err
	}
	for _, seg := range DeriveChapterSegments(chapters, durationTicks) {
		if suppressed[seg.Type] {
			continue
		}
		detail := truncateRunes("章节名："+seg.ChapterName, 255)
		now := time.Now()
		// is_suppressed 显式写 false（MB-10）：Python derive 的
		// MediaSegment 不设该列、ORM 默认 False；与 proto 的
		// upsert 路径口径一致，避免 NULL 行。
		_, err := tx.Exec(ctx, `
			INSERT INTO emby_media_segments
				(item_id, segment_type, start_ticks, end_ticks, source, source_detail,
				 is_suppressed, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'chapter', $5, false, $6, $6)
			ON CONFLICT (item_id, segment_type, source) DO UPDATE
			SET start_ticks = EXCLUDED.start_ticks,
			    end_ticks = EXCLUDED.end_ticks,
			    source_detail = EXCLUDED.source_detail,
			    updated_at = EXCLUDED.updated_at`,
			itemID, seg.Type, seg.StartTicks, seg.EndTicks, detail, now)
		if err != nil {
			return err
		}
	}
	return nil
}

// applyProbeToItemTx 在事务内把一次探测结果写到一行条目（write_back
// 的标量＋轨道＋章节部分，不含收尾状态——收尾由 applyWriteBackTx
// 统一做；兄弟行同步复用本函数）。
func (s *PgStore) applyProbeToItemTx(ctx context.Context, tx pgx.Tx, itemID int64, info *ProbeInfo, oldDuration int64) error {
	var sets []string
	var args []any
	args = append(args, itemID)
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if info.VideoCodec != "" {
		add("video_codec", info.VideoCodec)
	}
	if info.AudioCodec != "" {
		add("audio_codec", info.AudioCodec)
	}
	if info.Width > 0 {
		add("width", info.Width)
	}
	if info.Height > 0 {
		add("height", info.Height)
	}
	if info.Bitrate > 0 {
		add("bitrate", info.Bitrate)
	}
	if info.Size > 0 {
		add("size", info.Size)
	}
	if info.DurationTicks > 0 {
		add("duration_ticks", info.DurationTicks)
	}
	if info.MoovPosition != "" {
		add("moov_position", info.MoovPosition)
	}
	if len(sets) > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE emby_items SET `+strings.Join(sets, ", ")+` WHERE id = $1`, args...); err != nil {
			return err
		}
	}
	// 章节与轨道的写失败在 Python 侧是 try/except 吞掉只记日志
	// （write_back docstring：不影响条目级信息落库）——同口径容忍。
	if len(info.Chapters) > 0 {
		data, err := marshalJSONNoEscape(info.Chapters)
		if err != nil {
			s.log.Warn("probe chapters marshal failed", "item", itemID, "error", err)
		} else if _, err := tx.Exec(ctx,
			`UPDATE emby_items SET chapters_json = $2 WHERE id = $1`,
			itemID, data); err != nil {
			s.log.Warn("probe chapters write failed", "item", itemID, "error", err)
		} else {
			dur := oldDuration
			if info.DurationTicks > 0 {
				dur = info.DurationTicks
			}
			if err := syncChapterSegmentsTx(ctx, tx, itemID, info.Chapters, dur); err != nil {
				s.log.Warn("probe chapter segments sync failed", "item", itemID, "error", err)
			}
		}
	}
	if err := replaceStreamsTx(ctx, tx, itemID, info.Streams); err != nil {
		s.log.Warn("probe streams write failed", "item", itemID, "error", err)
	}
	return nil
}

// finishProbedTx 是 write_back 的收尾（主行与兄弟行共用）。
func finishProbedTx(ctx context.Context, tx pgx.Tx, itemID int64, degraded bool) error {
	status := "done"
	if degraded {
		status = "degraded"
	}
	_, err := tx.Exec(ctx, `
		UPDATE emby_items
		SET last_probed_at = $2, probe_attempts = 0, probe_next_retry_at = NULL,
			probe_status = $3, probe_claimed_at = NULL, probe_last_error = NULL
		WHERE id = $1`, itemID, time.Now(), status)
	return err
}

// ApplyWriteBack 对应 media_probe.write_back（单事务）。
func (s *PgStore) ApplyWriteBack(ctx context.Context, id int64, info *ProbeInfo) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var libraryID *int64
	var filePath string
	var oldDuration int64
	err = tx.QueryRow(ctx, `
		SELECT library_id, COALESCE(file_path,''), COALESCE(duration_ticks,0)
		FROM emby_items WHERE id = $1 FOR UPDATE`, id).
		Scan(&libraryID, &filePath, &oldDuration)
	if err != nil {
		return err
	}
	if err := s.applyProbeToItemTx(ctx, tx, id, info, oldDuration); err != nil {
		return err
	}
	if err := finishProbedTx(ctx, tx, id, info.Degraded); err != nil {
		return err
	}
	// 同路径兄弟行同步（_backfill_sibling_rows）。
	sibRows, err := tx.Query(ctx, `
		SELECT id, COALESCE(duration_ticks,0) FROM emby_items
		WHERE library_id IS NOT DISTINCT FROM $1 AND file_path = $2 AND id <> $3
		  AND item_type IN ('episode','movie')
		  AND deleted_at IS NULL AND merged_into_id IS NULL
		  AND (probe_status IN ('pending','failed') OR probe_status IS NULL)`,
		libraryID, filePath, id)
	if err != nil {
		return err
	}
	type sib struct {
		id  int64
		dur int64
	}
	var sibs []sib
	for sibRows.Next() {
		var sb sib
		if err := sibRows.Scan(&sb.id, &sb.dur); err != nil {
			sibRows.Close()
			return err
		}
		sibs = append(sibs, sb)
	}
	sibRows.Close()
	if err := sibRows.Err(); err != nil {
		return err
	}
	for _, sb := range sibs {
		if err := s.applyProbeToItemTx(ctx, tx, sb.id, info, sb.dur); err != nil {
			return err
		}
		if err := finishProbedTx(ctx, tx, sb.id, info.Degraded); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ApplyRestore 对应 mediainfo_persist.deserialize 的写回（只填空）。
func (s *PgStore) ApplyRestore(ctx context.Context, id int64, media RestoreMedia, streams []StreamInfo, chapters []Chapter) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	cur, err := scanItem(tx.QueryRow(ctx,
		`SELECT `+itemColumns+` FROM emby_items WHERE id = $1 FOR UPDATE`, id))
	if err != nil {
		return err
	}
	var sets []string
	var args []any
	args = append(args, id)
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if cur.VideoCodec == "" && media.VideoCodec != "" {
		add("video_codec", media.VideoCodec)
	}
	if cur.AudioCodec == "" && media.AudioCodec != "" {
		add("audio_codec", media.AudioCodec)
	}
	if cur.Width == 0 && media.Width > 0 {
		add("width", media.Width)
	}
	if cur.Height == 0 && media.Height > 0 {
		add("height", media.Height)
	}
	if cur.Bitrate == 0 && media.Bitrate > 0 {
		add("bitrate", media.Bitrate)
	}
	if cur.DurationTicks == 0 && media.DurationTicks > 0 {
		add("duration_ticks", media.DurationTicks)
	}
	if cur.Container == "" && media.Container != "" {
		add("container", media.Container)
	}
	if cur.MoovPosition == "" && media.MoovPosition != "" {
		add("moov_position", media.MoovPosition)
	}
	if len(sets) > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE emby_items SET `+strings.Join(sets, ", ")+` WHERE id = $1`, args...); err != nil {
			return err
		}
	}
	var hasStreams bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM emby_media_streams
			WHERE item_id = $1 AND is_external IS NOT TRUE)`, id).Scan(&hasStreams); err != nil {
		return err
	}
	if !hasStreams && len(streams) > 0 {
		if err := replaceStreamsTx(ctx, tx, id, streams); err != nil {
			return err
		}
	}
	dur := cur.DurationTicks
	if dur == 0 {
		dur = media.DurationTicks
	}
	if cur.ChaptersJSON == "" && len(chapters) > 0 {
		data, err := marshalJSONNoEscape(chapters)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE emby_items SET chapters_json = $2 WHERE id = $1`,
			id, data); err != nil {
			return err
		}
		if err := syncChapterSegmentsTx(ctx, tx, id, chapters, dur); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE emby_items
		SET last_probed_at = $2, probe_attempts = 0, probe_next_retry_at = NULL,
			probe_status = 'done', probe_claimed_at = NULL
		WHERE id = $1`, id, time.Now()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
