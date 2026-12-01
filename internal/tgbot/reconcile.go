// reconcile.go 对齐 tg_bot/reconcile.py：群-号一致性对账
// （只报告、零处置）。
package tgbot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	reconcileMaxChecks   = 500
	reconcileDetailLimit = 10
	reconcileCacheTTL    = 600.0
)

// ReconcileResult 对齐 reconcile.ReconcileResult。
type ReconcileResult struct {
	Groups     []int64
	BoundTotal int
	Checked    int
	NotInGroup []*BotUser
	Unknown    []*BotUser
}

// Truncated 对齐 ReconcileResult.truncated。
func (r *ReconcileResult) Truncated() bool { return r.Checked < r.BoundTotal }

var reconcileCache = struct {
	sync.Mutex
	m map[int64]reconcileCacheEntry
}{m: map[int64]reconcileCacheEntry{}}

type reconcileCacheEntry struct {
	ts     float64
	result *ReconcileResult
}

// ClearReconcileCache 对齐 reconcile.clear_cache。
func ClearReconcileCache() {
	reconcileCache.Lock()
	defer reconcileCache.Unlock()
	reconcileCache.m = map[int64]reconcileCacheEntry{}
}

// CacheReconcileResult 对齐 reconcile.cache_result。
func CacheReconcileResult(adminTGID int64, result *ReconcileResult) {
	reconcileCache.Lock()
	defer reconcileCache.Unlock()
	reconcileCache.m[adminTGID] = reconcileCacheEntry{ts: monoNow(), result: result}
}

// CachedReconcileResult 对齐 reconcile.cached_result。
func CachedReconcileResult(adminTGID int64) *ReconcileResult {
	reconcileCache.Lock()
	defer reconcileCache.Unlock()
	hit, ok := reconcileCache.m[adminTGID]
	if !ok {
		return nil
	}
	if monoNow()-hit.ts > reconcileCacheTTL {
		delete(reconcileCache.m, adminTGID)
		return nil
	}
	return hit.result
}

// memberStatus 对齐 reconcile._member_status：checker 回
// (isMember *bool, status string)；任一群在群即真、全群明确
// 不在才假、有失败且无确认在群回 nil（未核验）。
func (b *Bot) memberStatus(ctx context.Context, groups []int64, tgID int64) *bool {
	sawError := false
	for _, chatID := range groups {
		isMember, _ := b.Sender.GetChatMember(ctx, chatID, tgID)
		if isMember != nil && *isMember {
			t := true
			return &t
		}
		if isMember == nil {
			sawError = true
		}
	}
	if sawError {
		return nil
	}
	f := false
	return &f
}

// RunReconcile 对齐 reconcile.run_reconcile。
func (b *Bot) RunReconcile(ctx context.Context) *ReconcileResult {
	cfg := b.ReadBotConfig(ctx)
	groups := SortedGroupIDs(ParseGroupIDs(cfg["bot_group_ids"]))
	result := &ReconcileResult{Groups: groups}
	if len(groups) == 0 {
		return result
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT `+webUserCols+` FROM web_users
		  WHERE telegram_id IS NOT NULL ORDER BY id ASC`)
	if err != nil {
		return result
	}
	defer rows.Close()
	var bound []*BotUser
	for rows.Next() {
		if u, err := scanBotUser(rows); err == nil {
			bound = append(bound, u)
		}
	}
	result.BoundTotal = len(bound)
	targets := bound
	if len(targets) > reconcileMaxChecks {
		targets = targets[:reconcileMaxChecks]
	}
	result.Checked = len(targets)
	for _, user := range targets {
		status := b.memberStatus(ctx, groups, *user.TelegramID)
		if status != nil && *status {
			continue
		}
		if status == nil {
			result.Unknown = append(result.Unknown, user)
		} else {
			result.NotInGroup = append(result.NotInGroup, user)
		}
	}
	return result
}

func reconcileNameList(users []*BotUser, limit int) string {
	shown := users
	if len(shown) > limit {
		shown = shown[:limit]
	}
	var parts []string
	for _, u := range shown {
		tg := ""
		if u.TelegramID != nil {
			tg = fmt.Sprintf("%d", *u.TelegramID)
		}
		parts = append(parts, fmt.Sprintf("%s（TG %s）", escHTML(u.Username), tg))
	}
	text := "—"
	if len(parts) > 0 {
		text = strings.Join(parts, "、")
	}
	if len(users) > len(shown) {
		text += fmt.Sprintf(" …等共 %d 人", len(users))
	}
	return text
}

const reconcileCoverageNote1 = "在群未绑号无法全量统计：Telegram Bot API 没有群成员枚举接口，只能逐人核验已知账号；没绑号的群成员 bot 无从枚举。"

// RenderReconcileReport 对齐 reconcile.render_report。
func (b *Bot) RenderReconcileReport(ctx context.Context, result *ReconcileResult) (string, map[string]any) {
	if len(result.Groups) == 0 {
		return Card(Title("群号一致性对账", nil), []string{
			Row("⚠️", "未配置名单群", "bot_group_ids 为空，没有可核验的群，本次无法对账"),
		}, reconcileCoverageNote1), BackMarkup()
	}
	rows := []string{
		Row("👥", "名单群", fmt.Sprintf("%d 个", len(result.Groups))),
		Row("🔗", "已绑号用户", result.BoundTotal),
		Row("🧾", "本次已核验", result.Checked),
		Row("🚪", "已绑但不在群", fmt.Sprintf("%d 人", len(result.NotInGroup))),
		Row("❓", "未核验", fmt.Sprintf("%d 人", len(result.Unknown))),
	}
	var notes []string
	if len(result.NotInGroup) > 0 {
		notes = append(notes, "不在群明细："+reconcileNameList(result.NotInGroup, reconcileDetailLimit))
	}
	if len(result.Unknown) > 0 {
		notes = append(notes, "未核验明细（接口失败，不算不在群）："+reconcileNameList(result.Unknown, reconcileDetailLimit))
	}
	notes = append(notes, reconcileCoverageNote1)
	if result.Truncated() {
		notes = append(notes, fmt.Sprintf(
			"覆盖说明：已绑号共 %d 人，单次最多核验 %d 人，本次只核验前 %d 人，结论仅覆盖这部分。",
			result.BoundTotal, reconcileMaxChecks, result.Checked))
	}
	if len(result.Unknown) > 0 {
		notes = append(notes, "覆盖说明：未核验者是 TG 接口失败，状态未知，不计入不在群。")
	}
	mk := map[string]any{"inline_keyboard": [][]map[string]any{HomeRow()}}
	return Card(Title("群号一致性对账", nil), rows, notes...), mk
}

var _ = time.Now
