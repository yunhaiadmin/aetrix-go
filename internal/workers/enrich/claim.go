package enrich

// claim.go —— 认领与失败处置（_claim_batch / _claim_group_atomic /
// _mark_failed / _recover_crashed / _reclaim_stale / 三件重排）。
// 队列谓词与 enrich_queues.py + identity_gate.external_bound_sql 同口径。
// 组快照（A1）在 Go 无 ORM 事件，失效靠 TTL + 本包写路径 NoteStale
// 钩子（janitor 回捞 / 打回 pending 的写路径调用），偏差 D-S2-2。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	mathrand "math/rand"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
)

// 队列名（enrich_queues）。
const (
	QueueIdentify = "identify"
	QueueFill     = "fill"
)

// TwoQueueEnabled 是 ENRICH_TWO_QUEUE_ENABLED（启动读一次的等价：
// 每次读 env，进程内不变）。
func TwoQueueEnabled() bool { return envx.FlagZeroOnly(os.Getenv("ENRICH_TWO_QUEUE_ENABLED"), true) }

// QueueOf 是 enrich_queues.queue_of。
func QueueOf(it *Item) string {
	if it.IsBoundRow() {
		return QueueFill
	}
	return QueueIdentify
}

var externalIDKeys = []string{"tmdb", "imdb", "douban", "bangumi", "anilist", "tvmaze", "tvdb"}

// externalBoundSQL 是 identity_gate._external_bound_sql（横切一套，
// 认领 SQL 专用形态）：任一键「正形命中且空形不命中」。
func externalBoundSQL(col string) string {
	parts := make([]string, 0, len(externalIDKeys))
	for _, k := range externalIDKeys {
		parts = append(parts, fmt.Sprintf(
			`((%[1]s LIKE '%%"%[2]s": "%%' OR %[1]s LIKE '%%"%[2]s":"%%') AND NOT (%[1]s LIKE '%%"%[2]s": ""%%' OR %[1]s LIKE '%%"%[2]s":""%%'))`,
			col, k))
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

// identifyFilterSQL 是 enrich_queues.identify_filter。
func identifyFilterSQL() string {
	ws := `E' \t\n\r\f\v'`
	return fmt.Sprintf(`((tmdb_id IS NULL OR trim(tmdb_id, %[1]s)='') AND (imdb_id IS NULL OR trim(imdb_id, %[1]s)='') AND (external_ids IS NULL OR NOT %[2]s))`,
		ws, externalBoundSQL("external_ids"))
}

// parentReadySQL 是 _episode_parent_ready_clause。
const parentReadySQL = `(item_type<>'episode' OR (
	NOT EXISTS (SELECT 1 FROM emby_items s WHERE s.id=emby_items.series_id
		AND s.deleted_at IS NULL AND s.merged_into_id IS NULL
		AND s.enrich_status IN ('pending','enriching'))
	AND NOT EXISTS (SELECT 1 FROM emby_items p WHERE p.id=emby_items.parent_id
		AND p.item_type='season'
		AND p.deleted_at IS NULL AND p.merged_into_id IS NULL
		AND p.enrich_status IN ('pending','enriching'))))`

// claimPredicates 组装认领谓词（组聚合与组员查询共用）。
type claimPredicates struct {
	where string
	args  []any
}

func (e *Env) buildClaimPredicates(ctx context.Context, queue string, now time.Time, skipEp, ban bool) claimPredicates {
	conds := []string{"enrich_status='pending'"}
	args := []any{}
	add := func(cond string, a ...any) {
		conds = append(conds, cond)
		args = append(args, a...)
	}
	// due：到重试时间，或 repair 置顶立即抢。
	add(`(enrich_next_retry_at IS NULL OR enrich_next_retry_at<=$1 OR repair_requested_at IS NOT NULL)`, now)
	// 元数据锁定跳过（IS NOT TRUE 容忍 NULL）。
	conds = append(conds, "metadata_locked IS NOT TRUE")
	// 未播出集占位行不进认领（2026-12-09 日历 W5；建行时已置
	// enrich_status='done' 挡了一层，此处是纵深防御）。
	conds = append(conds, "is_announced IS NOT TRUE")
	// 人工解绑：fill 队列照常认领，其余排除。
	if queue != QueueFill {
		conds = append(conds, "manual_unbound IS NOT TRUE")
	}
	if skipEp {
		conds = append(conds, "item_type<>'episode'")
	}
	conds = append(conds, "merged_into_id IS NULL")
	if ban {
		add(fmt.Sprintf("enrich_priority<>$%d", len(args)+1), -20) // ENRICH_PRIORITY_DOUBAN_BACKFILL
	}
	switch queue {
	case QueueIdentify:
		conds = append(conds, identifyFilterSQL())
	case QueueFill:
		conds = append(conds, "NOT "+identifyFilterSQL())
	case "":
		// 单队列口径：无队列谓词。
	default:
		// 未知队列名不静默回落：谓词恒假，调用方在 ClaimBatch 先校验。
		conds = append(conds, "FALSE")
	}
	if envx.FlagZeroOnly(os.Getenv("ENRICH_CLAIM_EPISODE_PARENT_READY"), true) {
		conds = append(conds, parentReadySQL)
	}
	// 预刮削只保热门（2027-01-01 按需补立项，默认关）：开时认领
	// 只取热门——优先级达标（管理员手动/按需补触发）或近期入库
	// 或 repair 置顶；冷门 pending 留在队列等刷到按需补提优先级。
	// 热门判据全配置驱动（enrich_prescrape_hot_days/priority），
	// 不写死业务。组表候选池不含此谓词（候选可含冷门组），
	// 组员认领走本谓词把关，正确性不受影响。
	if e.Tuning != nil && e.Tuning.Flag(ctx, "enrich_prescrape_hot_only") {
		hotDays := e.Tuning.Int(ctx, "enrich_prescrape_hot_days")
		if hotDays < 1 {
			hotDays = 30
		}
		hotPriority := e.Tuning.Int(ctx, "enrich_prescrape_hot_priority")
		add(fmt.Sprintf("(enrich_priority>=$%d OR date_added>=$%d OR repair_requested_at IS NOT NULL)",
			len(args)+1, len(args)+2),
			hotPriority, now.AddDate(0, 0, -hotDays))
	}
	return claimPredicates{where: strings.Join(conds, " AND "), args: args}
}

// skipEpisodeNow 计算本轮是否跳过单集（配额制 / 禁令制）。
func (e *Env) skipEpisodeNow(ctx context.Context, now time.Time) bool {
	night := e.Tuning.Night(ctx)
	if e.Tuning.Flag(ctx, "enrich_episode_quota_mode") {
		if !night.Enabled || night.InWindow(now) {
			return false
		}
		quota := e.Tuning.Int(ctx, "enrich_episode_day_quota")
		effective := quota
		if e.Douban != nil && e.Douban.BanRemaining() > 0 {
			effective = int(float64(quota) * 0.5)
		}
		used := e.episodeQuotaUsedToday(ctx, now)
		return used >= effective
	}
	return night.Enabled && !night.InWindow(now)
}

// episodeQuotaUsedToday 是 enrich_episode_quota_used_today。
func (e *Env) episodeQuotaUsedToday(ctx context.Context, now time.Time) int {
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var n int
	err := e.Pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM emby_items
		WHERE item_type='episode' AND enrich_claimed_at IS NOT NULL
		  AND enrich_claimed_at>=$1`, dayStart).Scan(&n)
	if err != nil {
		return 0
	}
	return n
}

// ---- 组快照（A1） ----

type claimGroup struct {
	GID    int64
	Latest time.Time
	Lib    int64
	Gate   bool
}

type claimSnapshotKey struct {
	queue       string
	skipEpisode bool
	banHold     bool
}

type claimSnapshotEntry struct {
	gen      int
	builtAt  time.Time
	expires  time.Time
	groups   []claimGroup
	consumed map[int64]bool
	// mu 串行化同一快照的 consumed 读写（Python 靠 GIL，Go 须显式锁；
	// ClaimBatch 全程持锁，与 Python 的串行语义等价）。
	mu sync.Mutex
}

type claimState struct {
	mu               sync.Mutex
	groupsTableReady bool
	gen              int
	cache            map[claimSnapshotKey]*claimSnapshotEntry
	pendSince        *time.Time
	pendExtra        bool
	libraryTurn      *int64
}

func (e *Env) claimsState() *claimState {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.claims == nil {
		e.claims = &claimState{cache: map[claimSnapshotKey]*claimSnapshotEntry{}}
	}
	return e.claims
}

// NoteClaimGroupsStale 是 _note_claim_groups_stale 的等价钩子：本包写
// 路径（janitor 回捞、打回 pending）产生新待办时调用。跨进程的新待办
// 靠 TTL 兜底（与 Python 的跨进程口径一致）。
func (e *Env) NoteClaimGroupsStale() {
	cs := e.claimsState()
	minRefresh := envx.IntPlain(os.Getenv("ENRICH_CLAIM_GROUPS_MIN_REFRESH_SEC"), 60)
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if minRefresh <= 0 {
		cs.gen++
		cs.cache = map[claimSnapshotKey]*claimSnapshotEntry{}
		cs.pendSince = nil
		cs.pendExtra = false
		return
	}
	if cs.pendSince == nil {
		now := time.Now()
		cs.pendSince = &now
	} else {
		cs.pendExtra = true
	}
}

// claimGroupsSnapshot 是 _claim_groups_snapshot。
func (e *Env) claimGroupsSnapshot(key claimSnapshotKey, fetch func() []claimGroup) *claimSnapshotEntry {
	cs := e.claimsState()
	ttl := envx.IntPlain(os.Getenv("ENRICH_CLAIM_GROUPS_TTL_SEC"), 300)
	minRefresh := envx.IntPlain(os.Getenv("ENRICH_CLAIM_GROUPS_MIN_REFRESH_SEC"), 60)
	now := time.Now()
	cs.mu.Lock()
	if entry, ok := cs.cache[key]; ok && entry.gen == cs.gen && entry.expires.After(now) {
		if cs.pendSince == nil || !cs.pendSince.After(entry.builtAt) {
			cs.mu.Unlock()
			return entry
		}
		if cs.pendExtra && now.Before(cs.pendSince.Add(time.Duration(minRefresh)*time.Second)) {
			cs.mu.Unlock()
			return entry
		}
		// 失效已到期 → 落到重建。
	}
	cs.mu.Unlock()
	groups := fetch()
	built := time.Now()
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.pendSince != nil && !cs.pendSince.After(built) {
		cs.pendSince = nil
		cs.pendExtra = false
		cs.gen++
	}
	entry := &claimSnapshotEntry{
		gen:      cs.gen,
		builtAt:  built,
		expires:  built.Add(time.Duration(ttl) * time.Second),
		groups:   groups,
		consumed: map[int64]bool{},
	}
	cs.cache[key] = entry
	return entry
}

func (e *Env) libraryTurn() *int64 {
	cs := e.claimsState()
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.libraryTurn
}

func (e *Env) setLibraryTurn(lib int64) {
	cs := e.claimsState()
	cs.mu.Lock()
	defer cs.mu.Unlock()
	v := lib
	cs.libraryTurn = &v
}

// ---- 认领 ----

func newClaimToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// ClaimBatch 是 _claim_batch。queue 为 "" 表示单队列口径；
// "identify"/"fill" 为两队列口径。返回认领到的条目（已置 enriching）。
func (e *Env) ClaimBatch(ctx context.Context, limit int, queue string) ([]*Item, error) {
	if queue != "" && queue != QueueIdentify && queue != QueueFill {
		return nil, fmt.Errorf("unknown enrich queue: %q", queue)
	}
	if limit <= 0 {
		return nil, nil
	}
	now := time.Now()
	skipEp := e.skipEpisodeNow(ctx, now)
	ban := e.Douban != nil && e.Douban.BanRemaining() > 0
	pred := e.buildClaimPredicates(ctx, queue, now, skipEp, ban)
	token := newClaimToken()

	fetchGroups := func() []claimGroup {
		// 批 4：增量组表优先；kill-switch 关、parentReady 关或
		// 建表失败时回落下方旧现算 GROUP BY（口径一致）。
		if envx.FlagZeroOnly(os.Getenv("ENRICH_CLAIM_GROUPS_TABLE"), true) &&
			envx.FlagZeroOnly(os.Getenv("ENRICH_CLAIM_EPISODE_PARENT_READY"), true) &&
			e.ensureClaimGroupTable(ctx) {
			fetchLimit := 400
			if limit > fetchLimit {
				fetchLimit = limit
			}
			if groups, ok := e.fetchClaimGroupsFromTable(ctx, pred, queue, skipEp, ban, now, fetchLimit); ok {
				return groups
			}
		}
		order := []string{"MAX(enrich_priority) DESC"}
		args := append([]any{}, pred.args...)
		if hours := envx.IntPlain(os.Getenv("ENRICH_FRESH_FIRST_HOURS"), 48); hours > 0 {
			args = append(args, now.Add(-time.Duration(hours)*time.Hour))
			order = append(order, fmt.Sprintf("CASE WHEN MAX(date_added)>=$%d THEN 0 ELSE 1 END", len(args)))
		}
		if envx.FlagZeroOnly(os.Getenv("ENRICH_LIBRARY_FAIRNESS"), true) {
			if turn := e.libraryTurn(); turn != nil {
				args = append(args, *turn)
				order = append(order, fmt.Sprintf("CASE WHEN library_id=$%d THEN 1 ELSE 0 END", len(args)))
			} else {
				// 无轮转库时该项为恒定 0（Python case 恒走 else 分支）；
				// 裸 "0" 会被 PG 当排序序号拒绝，用 CASE 表达式。
				order = append(order, "CASE WHEN FALSE THEN 1 ELSE 0 END")
			}
		}
		order = append(order, "MAX(date_added) DESC")
		fetchLimit := 400
		if limit > fetchLimit {
			fetchLimit = limit
		}
		args = append(args, fetchLimit)
		q := fmt.Sprintf(`
			SELECT COALESCE(series_id, id) AS g, MAX(date_added) AS latest,
			       library_id AS lib,
			       MAX(CASE WHEN item_type IN ('series','season') THEN 1 ELSE 0 END) AS gate
			FROM emby_items WHERE %s
			GROUP BY COALESCE(series_id, id), library_id
			ORDER BY %s LIMIT $%d`, pred.where, strings.Join(order, ", "), len(args))
		rows, err := e.Pool.Query(ctx, q, args...)
		if err != nil {
			e.Log.Warn("enrich claim groups query failed", slog.Any("err", err))
			return nil
		}
		defer rows.Close()
		var out []claimGroup
		for rows.Next() {
			var g claimGroup
			var gate int
			// MAX(date_added) 可空口径：组内 date_added 全 NULL 时
			// 聚合为 NULL，指针中转扫，NULL 按零值时间落值（R7 硬化）。
			var latest *time.Time
			if err := rows.Scan(&g.GID, &latest, &g.Lib, &gate); err != nil {
				return out
			}
			if latest != nil {
				g.Latest = *latest
			}
			g.Gate = gate == 1
			out = append(out, g)
		}
		return out
	}

	reservePct := envx.IntPlain(os.Getenv("ENRICH_CLAIM_SERIES_RESERVE_PCT"), 50)
	if reservePct < 0 {
		reservePct = 0
	}
	if reservePct > 100 {
		reservePct = 100
	}
	reserveLimit := 0
	if reservePct > 0 {
		reserveLimit = int(math.Ceil(float64(limit*reservePct) / 100.0))
	}
	triedLimit := 400
	if limit > triedLimit {
		triedLimit = limit
	}

	var groups []claimGroup
	var consumed map[int64]bool
	useSnapshot := envx.IntPlain(os.Getenv("ENRICH_CLAIM_GROUPS_TTL_SEC"), 300) > 0
	if useSnapshot {
		key := claimSnapshotKey{queue: queue, skipEpisode: skipEp, banHold: ban}
		entry := e.claimGroupsSnapshot(key, fetchGroups)
		entry.mu.Lock()
		defer entry.mu.Unlock()
		groups = entry.groups
		consumed = entry.consumed
	} else {
		groups = fetchGroups()
		consumed = map[int64]bool{}
	}

	var claimedIDs []int64
	tried := map[int64]bool{}
	tryGroup := func(gid int64) {
		remaining := limit - len(claimedIDs)
		if remaining <= 0 {
			return
		}
		ids := e.claimGroupMembers(ctx, pred, gid, remaining, token, now)
		claimedIDs = append(claimedIDs, ids...)
		if len(ids) < remaining {
			consumed[gid] = true
		}
	}
	if reservePct > 0 {
		for _, g := range groups {
			if len(claimedIDs) >= reserveLimit || len(claimedIDs) >= limit {
				break
			}
			if !tried[g.GID] && len(tried) >= triedLimit {
				break
			}
			if !g.Gate || consumed[g.GID] {
				continue
			}
			tried[g.GID] = true
			tryGroup(g.GID)
		}
	}
	for _, g := range groups {
		if len(claimedIDs) >= limit {
			break
		}
		if !tried[g.GID] && len(tried) >= triedLimit {
			break
		}
		if consumed[g.GID] && !tried[g.GID] {
			continue
		}
		if tried[g.GID] {
			continue
		}
		tried[g.GID] = true
		tryGroup(g.GID)
	}

	if len(claimedIDs) == 0 {
		return nil, nil
	}
	items, err := LoadItems(ctx, e.Pool, claimedIDs)
	if err != nil {
		return nil, err
	}
	byID := map[int64]*Item{}
	for _, it := range items {
		byID[it.ID()] = it
	}
	out := make([]*Item, 0, len(claimedIDs))
	for _, id := range claimedIDs {
		if it, ok := byID[id]; ok {
			out = append(out, it)
		}
	}
	if len(out) > 0 && envx.FlagZeroOnly(os.Getenv("ENRICH_LIBRARY_FAIRNESS"), true) {
		e.setLibraryTurn(out[0].Int("library_id"))
	}
	return out, nil
}

// claimGroupMembers 是 _claim_group_members + _claim_group_atomic：
// 谓词实时、FOR UPDATE SKIP LOCKED 选行、带 pending 谓词的原子 UPDATE、
// 按候选顺序查回赢到的行 id。
func (e *Env) claimGroupMembers(ctx context.Context, pred claimPredicates, gid int64, remaining int, token string, now time.Time) []int64 {
	if remaining <= 0 {
		return nil
	}
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return nil
	}
	defer tx.Rollback(ctx)
	args := append([]any{}, pred.args...)
	args = append(args, gid, remaining)
	q := fmt.Sprintf(`
		SELECT id FROM emby_items WHERE %s AND (series_id=$%d OR id=$%d)
		ORDER BY CASE WHEN item_type IN ('series','movie') THEN 0 ELSE 1 END,
		         season_number, episode_number, date_added DESC
		LIMIT $%d FOR UPDATE SKIP LOCKED`, pred.where, len(args)-1, len(args)-1, len(args))
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil
	}
	var candIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil
		}
		candIDs = append(candIDs, id)
	}
	rows.Close()
	if rows.Err() != nil || len(candIDs) == 0 {
		return nil
	}
	tag, err := tx.Exec(ctx, `
		UPDATE emby_items SET enrich_status='enriching', enrich_claimed_at=$1,
		       enrich_claim_token=$2
		WHERE id=ANY($3) AND enrich_status='pending'`, now, token, candIDs)
	if err != nil {
		return nil
	}
	if err := tx.Commit(ctx); err != nil {
		return nil
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	// 查回赢到的行（token + id 集，主键直取），保持候选顺序。
	winRows, err := e.Pool.Query(ctx, `
		SELECT id FROM emby_items WHERE id=ANY($1) AND enrich_claim_token=$2`, candIDs, token)
	if err != nil {
		return candIDs
	}
	defer winRows.Close()
	won := map[int64]bool{}
	for winRows.Next() {
		var id int64
		if err := winRows.Scan(&id); err == nil {
			won[id] = true
		}
	}
	out := make([]int64, 0, len(candIDs))
	for _, id := range candIDs {
		if won[id] {
			out = append(out, id)
		}
	}
	return out
}

// ClaimStillOurs 是 _claim_still_ours（DB 版）：token 为空不校验。
func (e *Env) ClaimStillOurs(ctx context.Context, q Querier, itemID int64, token string) bool {
	if token == "" {
		return true
	}
	var status, rowToken *string
	err := q.QueryRow(ctx, `
		SELECT enrich_status, enrich_claim_token FROM emby_items WHERE id=$1`, itemID).Scan(&status, &rowToken)
	if err != nil {
		return false
	}
	return strDeref(status) == "enriching" && strDeref(rowToken) == token
}

// MarkFailed 是 _mark_failed。返回 "failed" / "retry" / "skip"。
func (e *Env) MarkFailed(ctx context.Context, itemID int64, attempts int, token, errText string) string {
	var status, rowToken *string
	err := e.Pool.QueryRow(ctx, `
		SELECT enrich_status, enrich_claim_token FROM emby_items WHERE id=$1`, itemID).Scan(&status, &rowToken)
	if err != nil {
		return "skip"
	}
	if token != "" && !(strDeref(status) == "enriching" && strDeref(rowToken) == token) {
		e.Log.Debug("补全记失败跳过（认领已失效）", slog.Int64("id", itemID))
		return "skip"
	}
	attempts++
	now := time.Now()
	if attempts >= e.Tuning.MaxAttempts(ctx) {
		lastErr := truncRunes(errText, 250)
		var lastErrArg any
		if lastErr != "" {
			lastErrArg = lastErr
		}
		_, err := e.Pool.Exec(ctx, `
			UPDATE emby_items SET enrich_attempts=$1, enrich_claimed_at=NULL,
			       enrich_claim_token=NULL, enrich_status='failed',
			       enrich_next_retry_at=NULL, enrich_last_error=$2
			WHERE id=$3`, attempts, lastErrArg, itemID)
		if err != nil {
			e.Log.Warn("补全记失败异常", slog.Int64("id", itemID), slog.Any("err", err))
			return "skip"
		}
		e.Log.Warn("补全重试超限转 failed", slog.Int64("id", itemID), slog.Int("attempts", attempts))
		return "failed"
	}
	backoff := e.Tuning.RetryBaseSec(ctx) * (1 << (attempts - 1))
	_, err = e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_attempts=$1, enrich_claimed_at=NULL,
		       enrich_claim_token=NULL, enrich_status='pending',
		       enrich_next_retry_at=$2
		WHERE id=$3`, attempts, now.Add(time.Duration(backoff)*time.Second), itemID)
	if err != nil {
		e.Log.Warn("补全记失败异常", slog.Int64("id", itemID), slog.Any("err", err))
		return "skip"
	}
	e.Log.Warn("补全失败待重试", slog.Int64("id", itemID), slog.Int("attempts", attempts), slog.Int("backoff_sec", backoff))
	return "retry"
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// RecoverCrashed 是 _recover_crashed（启动整体回收）。
func (e *Env) RecoverCrashed(ctx context.Context) (int, error) {
	tag, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_claimed_at=NULL,
		       enrich_claim_token=NULL
		WHERE enrich_status='enriching'`)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// ReclaimStale 是 _reclaim_stale（janitor 运行期租约回收）。
func (e *Env) ReclaimStale(ctx context.Context, leaseSec *int) (int, error) {
	lease := e.Tuning.ClaimLeaseSec(ctx)
	if leaseSec != nil {
		lease = *leaseSec
		if lease < 1 {
			lease = 1
		}
	}
	cutoff := time.Now().Add(-time.Duration(lease) * time.Second)
	tag, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_claimed_at=NULL,
		       enrich_claim_token=NULL
		WHERE enrich_status='enriching'
		  AND (enrich_claimed_at<=$1
		       OR (enrich_claimed_at IS NULL AND date_modified<=$1))`, cutoff)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() > 0 {
		e.NoteClaimGroupsStale()
	}
	return int(tag.RowsAffected()), nil
}

// ---- 失败重排三件 ----

// RequeueMountUnavailable 是 _requeue_mount_unavailable：attempts 不涨，
// next_retry = now + MOUNT_UNAVAILABLE_RETRY_SEC（缺省 1800）。
func (e *Env) RequeueMountUnavailable(ctx context.Context, itemID int64, token string) string {
	if !e.ClaimStillOurs(ctx, e.Pool, itemID, token) {
		return "skip"
	}
	retrySec := envx.IntPlain(os.Getenv("MOUNT_UNAVAILABLE_RETRY_SEC"), 1800)
	_, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_claimed_at=NULL,
		       enrich_claim_token=NULL, enrich_next_retry_at=$1
		WHERE id=$2`, time.Now().Add(time.Duration(retrySec)*time.Second), itemID)
	if err != nil {
		return "skip"
	}
	e.NoteClaimGroupsStale()
	return "mount_unavailable"
}

// RequeueDoubanBanned 是 _requeue_douban_banned：wait =
// max(60, ban_remaining + uniform(5,605)) 随机散开，attempts 不涨。
func (e *Env) RequeueDoubanBanned(ctx context.Context, itemID int64, token string) string {
	if !e.ClaimStillOurs(ctx, e.Pool, itemID, token) {
		return "skip"
	}
	banSec := 0.0
	if e.Douban != nil {
		banSec = e.Douban.BanRemaining().Seconds()
	}
	wait := banSec + 5 + mathrand.Float64()*600
	if wait < 60 {
		wait = 60
	}
	_, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_claimed_at=NULL,
		       enrich_claim_token=NULL, enrich_next_retry_at=$1
		WHERE id=$2`, time.Now().Add(time.Duration(wait)*time.Second), itemID)
	if err != nil {
		return "skip"
	}
	e.NoteClaimGroupsStale()
	return "retry"
}

// RequeueForDoubanBan 是 _requeue_for_douban_ban：降级 flag 开 → 进 -20
// 补刮队列（priority=-20、next_retry 清空）；关 → 旧冷却路。
func (e *Env) RequeueForDoubanBan(ctx context.Context, itemID int64, token string) string {
	if !e.BanDowngradeFlagOn(ctx) {
		return e.RequeueDoubanBanned(ctx, itemID, token)
	}
	if !e.ClaimStillOurs(ctx, e.Pool, itemID, token) {
		return "skip"
	}
	_, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_claimed_at=NULL,
		       enrich_claim_token=NULL, enrich_next_retry_at=NULL,
		       enrich_priority=-20
		WHERE id=$1`, itemID)
	if err != nil {
		return "skip"
	}
	e.NoteClaimGroupsStale()
	return "retry"
}

// 优先级常量（与 enrich_worker 同值）。
const (
	PriorityRepair         = 100
	PriorityRetryUnmatched = 50
	PriorityFieldRefill    = -10
	PriorityDoubanBackfill = -20
)
