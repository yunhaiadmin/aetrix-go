package enrich

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

// Querier 是 pgx 连接池与事务的共同面。
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// normalizeValue 把 pgx 扫描值归一为 item.go 约定的类型集。
func normalizeValue(v any) any {
	switch t := v.(type) {
	case int32:
		return int64(t)
	case int16:
		return int64(t)
	case []byte:
		return string(t)
	default:
		return v
	}
}

func scanItemRows(rows pgx.Rows) ([]*Item, error) {
	fields := rows.FieldDescriptions()
	var out []*Item
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		row := make(map[string]any, len(fields))
		for i, fd := range fields {
			row[string(fd.Name)] = normalizeValue(vals[i])
		}
		out = append(out, NewItemFromRow(row))
	}
	return out, rows.Err()
}

var itemSelectCols = strings.Join(ItemColumns, ", ")

// LoadItem 按 id 载入一条（不存在返回 nil）。
func LoadItem(ctx context.Context, q Querier, id int64) (*Item, error) {
	rows, err := q.Query(ctx, "SELECT "+itemSelectCols+" FROM emby_items WHERE id=$1", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := scanItemRows(rows)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return items[0], nil
}

// LoadItems 按 id 集合载入（保持入参顺序，缺失的跳过）。
func LoadItems(ctx context.Context, q Querier, ids []int64) ([]*Item, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, "SELECT "+itemSelectCols+" FROM emby_items WHERE id = ANY($1)", ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := scanItemRows(rows)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*Item, len(items))
	for _, it := range items {
		byID[it.ID()] = it
	}
	out := make([]*Item, 0, len(ids))
	for _, id := range ids {
		if it, ok := byID[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

// rowBound 一袋列值的自身绑定判据：物化列 identity_bound 在位时
// 以它为准（identity_gate._row_effective 口径），否则按原始字段
// 现算（is_bound_row）。
func rowBound(cols map[string]any) bool {
	if b, ok := cols["identity_bound"].(bool); ok {
		return b
	}
	return (&Item{cols: cols}).IsBoundRow()
}

// rowEffective 一袋列值作为 series 行「能替子行绑定」的判据：
// 已绑定且未软删（identity_gate._series_effective）。
func rowEffective(cols map[string]any) bool {
	return rowBound(cols) && cols["deleted_at"] == nil
}

// SaveItem 把与 orig 不同的列回写。身份物化列（identity_bound /
// has_identity）按 identity_gate 的 flush 钩子口径在同一语句内重算：
// 本包所有写身份列的 UPDATE 都必须经这里（Go 无 ORM 事件）。
// series 行有效判据翻转时在本函数内同一连接级联子行（旧实现把
// 级联留给调用方、实际无调用方，翻转从不级联——L-050）。
func SaveItem(ctx context.Context, q Querier, it *Item) error {
	var sets []string
	var args []any
	dirty := 0
	for _, col := range ItemColumns {
		if col == "id" || col == "identity_bound" || col == "has_identity" {
			continue
		}
		if !valuesEqual(it.cols[col], it.orig[col]) {
			dirty++
			args = append(args, it.cols[col])
			sets = append(sets, fmt.Sprintf("%s=$%d", col, len(args)))
		}
	}
	// 身份物化列恒随行重算（与 flush 钩子每次 flush 都维护同口径）：
	// identity_bound 恒为行自身判据；has_identity 按类型解析——
	// movie/series 看自身，season/episode 自身 OR 所属 series 有效
	// 判据（在此按 series_id 现查，查无此行 = 未绑定），其余恒真。
	// 子行分量此前只留给级联、级联又无调用方，已绑定剧的新集
	// has_identity 永远 NULL（L-050）。
	typ := it.Str("item_type")
	bound := it.IsBoundRow()
	has := bound
	switch typ {
	case "movie", "series":
	case "season", "episode":
		if sid := it.IntPtr("series_id"); sid != nil {
			srow, lerr := LoadItem(ctx, q, int64(*sid))
			if lerr != nil {
				return lerr
			}
			if srow != nil && rowEffective(srow.cols) {
				has = true
			}
		}
	default:
		has = true // 其余类型 has_identity 恒真（identity_gate 口径）
	}
	// series 有效判据翻转（绑定态或软删态变化）→ 写后级联子行
	// （identity_gate 的 after_flush 级联）。
	flip := typ == "series" &&
		rowEffective(it.orig) != (bound && it.Get("deleted_at") == nil)
	// 拼音派生列按当前 name 重算（models.fill_item_pinyin_fields 的
	// before_update 钩子，MB-06）：与现值不同才进写集。
	pyFull := pinyin.Full(it.Str("name"))
	pyInitials := pinyin.Initials(it.Str("name"))
	pyChanged := !valuesEqual(it.orig["pinyin_full"], pyFull) ||
		!valuesEqual(it.orig["pinyin_initials"], pyInitials)
	args = append(args, bound)
	sets = append(sets, fmt.Sprintf("identity_bound=$%d", len(args)))
	args = append(args, has)
	sets = append(sets, fmt.Sprintf("has_identity=$%d", len(args)))
	// 无任何脏列且身份列也没变：整行无变化，跳过写。（旧实现按
	// sets 长度判，单集/季只有一个脏列时 sets 恰为 2 会被误跳过——
	// 对拍 item 26 剧照落盘后 poster_path 没写回实证。）
	hasChanged := !valuesEqual(it.orig["has_identity"], has)
	if dirty == 0 && !hasChanged && !pyChanged &&
		valuesEqual(it.orig["identity_bound"], bound) {
		it.orig = cloneCols(it.cols)
		return nil
	}
	if pyChanged {
		args = append(args, pyFull)
		sets = append(sets, fmt.Sprintf("pinyin_full=$%d", len(args)))
		args = append(args, pyInitials)
		sets = append(sets, fmt.Sprintf("pinyin_initials=$%d", len(args)))
	}
	// date_modified 的 onupdate（MB-03）：随本次写回一并刷新，
	// 不单独触发写。
	now := time.Now()
	args = append(args, now)
	sets = append(sets, fmt.Sprintf("date_modified=$%d", len(args)))
	args = append(args, it.ID())
	sql := "UPDATE emby_items SET " + strings.Join(sets, ", ") +
		fmt.Sprintf(" WHERE id=$%d", len(args))
	if _, err := q.Exec(ctx, sql, args...); err != nil {
		return err
	}
	it.orig = cloneCols(it.cols)
	it.cols["identity_bound"] = bound
	it.orig["identity_bound"] = bound
	it.cols["has_identity"] = has
	it.orig["has_identity"] = has
	it.cols["pinyin_full"] = pyFull
	it.orig["pinyin_full"] = pyFull
	it.cols["pinyin_initials"] = pyInitials
	it.orig["pinyin_initials"] = pyInitials
	it.cols["date_modified"] = now
	it.orig["date_modified"] = now
	if flip {
		if err := CascadeSeriesIdentity(ctx, q, it.ID()); err != nil {
			return err
		}
	}
	return nil
}

func cloneCols(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// CascadeSeriesIdentity 对应 identity_gate 的 series 级联：series 行
// 判据（已绑定且未软删）变化时，其 season/episode 子行 has_identity
// 随之重算。oldBound/oldDeleted 是该 series 行写前的值；无变化时
// 调用方不应调用。
func CascadeSeriesIdentity(ctx context.Context, q Querier, seriesID int64) error {
	_, err := q.Exec(ctx, `
		UPDATE emby_items child
		SET has_identity = (child.identity_bound OR EXISTS (
			SELECT 1 FROM emby_items s
			WHERE s.id = child.series_id AND s.identity_bound
			  AND s.deleted_at IS NULL))
		WHERE child.series_id = $1
		  AND child.item_type IN ('season','episode')`, seriesID)
	return err
}

// Library 是 emby_libraries 中 enrich 需要的行。
type Library struct {
	ID                  int64
	Name                string
	MetadataLanguage    string
	PosterLanguage      string
	PosterTextlessFirst bool
	UpstreamSourceIDs   string
}

// LoadLibrary 载入媒体库行（不存在返回 nil）。
func LoadLibrary(ctx context.Context, q Querier, id int64) (*Library, error) {
	var lib Library
	var ml, pl, ups *string
	var textless *bool
	err := q.QueryRow(ctx, `
		SELECT id, COALESCE(name,''), metadata_language, poster_language,
		       poster_textless_first, upstream_source_ids
		FROM emby_libraries WHERE id=$1`, id).Scan(
		&lib.ID, &lib.Name, &ml, &pl, &textless, &ups)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if ml != nil {
		lib.MetadataLanguage = *ml
	}
	if pl != nil {
		lib.PosterLanguage = *pl
	}
	if textless != nil {
		lib.PosterTextlessFirst = *textless
	}
	if ups != nil {
		lib.UpstreamSourceIDs = *ups
	}
	return &lib, nil
}

// LibraryHasUpstream 对应 dirty/field_refill 巡检的 CMS 库判定：
// upstream_source_ids 非空（JSON 数组解析后非空）。
func (l *Library) HasUpstream() bool {
	if l == nil {
		return false
	}
	s := strings.TrimSpace(l.UpstreamSourceIDs)
	return s != "" && s != "[]" && s != "null"
}

// ---- enrich_stage_records（两段式段记录） ----

// UpsertStageRecord 对应两段式的 _upsert_stage_record：item_id 唯一，
// 后段覆盖前段；rule_pack 打戳两列与 evidence 内各一份由调用方放入
// evidence 后随本函数写入 version/hash 列。
func UpsertStageRecord(ctx context.Context, q Querier, itemID int64, stage, provider, externalID, confidence, evidenceJSON, rulePackVersion, rulePackHash string) error {
	_, err := q.Exec(ctx, `
		INSERT INTO enrich_stage_records
			(item_id, stage, provider, external_id, confidence,
			 evidence_json, rule_pack_version, rule_pack_hash, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (item_id) DO UPDATE SET
			stage=EXCLUDED.stage, provider=EXCLUDED.provider,
			external_id=EXCLUDED.external_id,
			confidence=EXCLUDED.confidence,
			evidence_json=EXCLUDED.evidence_json,
			rule_pack_version=EXCLUDED.rule_pack_version,
			rule_pack_hash=EXCLUDED.rule_pack_hash,
			updated_at=EXCLUDED.updated_at`,
		itemID, stage, nullStr(provider), nullStr(externalID),
		nullStr(confidence), nullStr(evidenceJSON),
		nullStr(rulePackVersion), nullStr(rulePackHash), time.Now())
	return err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---- identify_review 入队 ----

// ReviewReasonLowConfidence 对应 REVIEW_REASON_LOW_CONFIDENCE
// （IDENTIFY_REVIEW_REASONS 唯一允许值）。
const ReviewReasonLowConfidence = "no_confident_match"

// EnqueueReview 对应 identify_review.enqueue_review：同条目已有
// pending 行时刷新证据快照，不新增行。失败返回 error（两段式识别段
// 据此回滚整轮，与 Python 响亮失败同口径）。
func EnqueueReview(ctx context.Context, q Querier, it *Item, reason, evidenceJSON string) error {
	if reason != ReviewReasonLowConfidence {
		return fmt.Errorf("审查入队 reason=%q 不在允许集", reason)
	}
	now := time.Now()
	tag, err := q.Exec(ctx, `
		UPDATE emby_identify_review_tasks
		SET item_name=$2, item_type=$3, item_year=$4, evidence_json=$5,
		    updated_at=$6
		WHERE item_id=$1 AND status='pending'`,
		it.ID(), it.Str("name"), it.Str("item_type"),
		it.IntPtr("production_year"), evidenceJSON, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	_, err = q.Exec(ctx, `
		INSERT INTO emby_identify_review_tasks
			(item_id, item_name, item_type, item_year, reason, status,
			 evidence_json, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,'pending',$6,$7,$7)`,
		it.ID(), it.Str("name"), it.Str("item_type"),
		it.IntPtr("production_year"), reason, evidenceJSON, now)
	return err
}

// ---- 可见性治理入队 ----

// MaybeEnqueueVisibility 对应 visibility_governance.maybe_enqueue_unbound：
// 开关开 + movie/series + 未绑定 + 无 pending shelf 任务 → 建任务行
// + task_created 事件。enabled 由调用方按 env 判定传入。
func MaybeEnqueueVisibility(ctx context.Context, q Querier, it *Item, enabled bool) error {
	if !enabled {
		return nil
	}
	typ := it.Str("item_type")
	if typ != "movie" && typ != "series" {
		return nil
	}
	if it.IsBoundRow() {
		return nil
	}
	var exists bool
	err := q.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM emby_visibility_tasks
			WHERE item_id=$1 AND surface='shelf' AND status='pending')`,
		it.ID()).Scan(&exists)
	if err != nil || exists {
		return err
	}
	now := time.Now()
	var taskID int64
	err = q.QueryRow(ctx, `
		INSERT INTO emby_visibility_tasks
			(item_id, item_name, surface, status, reason, created_at, updated_at)
		VALUES ($1,$2,'shelf','pending',$3,$4,$4) RETURNING id`,
		it.ID(), it.Str("name"),
		"识别完成仍未绑定身份，自动入队复核", now).Scan(&taskID)
	if err != nil {
		return err
	}
	detail, _ := marshalSortedJSON(map[string]any{
		"surface": "shelf", "reason": "识别完成仍未绑定身份，自动入队复核",
	})
	_, err = q.Exec(ctx, `
		INSERT INTO emby_visibility_task_events
			(task_id, item_id, event_type, detail_json, created_at)
		VALUES ($1,$2,'task_created',$3,$4)`,
		taskID, it.ID(), detail, now)
	return err
}

// ---- 外挂字幕流 ----

// SubtitleStream 是一条外挂字幕的待写行（emby_media_streams）。
type SubtitleStream struct {
	Codec        string
	Language     string
	DisplayTitle string
	Title        string
	IsForced     bool
	ExternalPath string
}

// ReplaceExternalSubtitles 对应 _refresh_external_subtitle_streams：
// 删旧 external 字幕行 → 按 max(stream_index) 续号写入新行（字符串
// 按列宽截断，sanitize_stream_strings 口径）。
func ReplaceExternalSubtitles(ctx context.Context, q Querier, itemID int64, subs []SubtitleStream) error {
	if _, err := q.Exec(ctx, `
		DELETE FROM emby_media_streams
		WHERE item_id=$1 AND is_external`, itemID); err != nil {
		return err
	}
	var maxIdx *int64
	err := q.QueryRow(ctx, `
		SELECT max(stream_index) FROM emby_media_streams WHERE item_id=$1`,
		itemID).Scan(&maxIdx)
	if err != nil {
		return err
	}
	// Python 口径：next_index = 删后 max(stream_index)（缺省 0），
	// 新行 index = next_index + offset（offset 自 1），首行 is_default。
	base := int64(0)
	if maxIdx != nil {
		base = *maxIdx
	}
	next := base
	for i, s := range subs {
		next++
		_, err := q.Exec(ctx, `
			INSERT INTO emby_media_streams
				(item_id, stream_index, stream_type, codec, language,
				 display_title, title, is_default, is_forced, is_external,
				 external_path, created_at)
			VALUES ($1,$2,'Subtitle',$3,$4,$5,$6,$10,$7,true,$8,$9)`,
			itemID, next, truncStr(s.Codec, 30), truncStr(s.Language, 20),
			truncStr(s.DisplayTitle, 500), truncStr(s.Title, 500),
			s.IsForced, truncStr(s.ExternalPath, 1024), time.Now(), i == 0)
		if err != nil {
			return err
		}
		next++
	}
	return nil
}

// ExistingExternalSubtitles 读现有外挂字幕行（供对拍与幂等判定）。
func ExistingExternalSubtitles(ctx context.Context, q Querier, itemID int64) ([]SubtitleStream, error) {
	rows, err := q.Query(ctx, `
		SELECT COALESCE(codec,''), COALESCE(language,''),
		       COALESCE(display_title,''), COALESCE(title,''),
		       COALESCE(is_forced,false), COALESCE(external_path,'')
		FROM emby_media_streams
		WHERE item_id=$1 AND stream_type='Subtitle' AND is_external
		ORDER BY stream_index`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SubtitleStream
	for rows.Next() {
		var s SubtitleStream
		if err := rows.Scan(&s.Codec, &s.Language, &s.DisplayTitle,
			&s.Title, &s.IsForced, &s.ExternalPath); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func truncStr(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
