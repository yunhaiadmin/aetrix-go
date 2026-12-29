package biz

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
)

// 本文件是第 6 步 S7 的后台引擎与提醒管理端点：
//   - 到期提醒引擎（reminders.run_expiry_reminders / collect_due）
//   - 余额自动续费引擎（auto_renew.process_auto_renewals，DV-82）
//   - 调度循环（reminders 调度线：提醒 → 券预订清理 → 自动续费）
//   - 管理端 PUT settings / POST run

// ---------- 到期提醒 ----------

func (s *Server) remindersEnabled(ctx context.Context) bool {
	raw := s.ecfgDirect(ctx, s.pool, "expiry_reminder_enabled", "")
	if strings.TrimSpace(raw) == "" {
		return true
	}
	return strings.ToLower(strings.TrimSpace(raw)) == "true"
}

// tgAllowedExpiry 判断到期提醒能否走 Telegram：tg_notify_expiry 未关
// （缺省/NULL 视为开）且用户已绑定 telegram_id。站内信 in_app 通道已
// 退役（2026-12-19），没有绑定 Telegram 就没有可用触达渠道。
func (s *Server) tgAllowedExpiry(ctx context.Context, userID int64) bool {
	var allowed *bool
	var tgID *int64
	err := s.pool.QueryRow(ctx,
		`SELECT tg_notify_expiry, telegram_id FROM web_users WHERE id = $1`,
		userID).Scan(&allowed, &tgID)
	if err != nil || tgID == nil {
		return false
	}
	if allowed == nil {
		return true
	}
	return *allowed
}

type dueItem struct {
	subscriptionID int64
	userID         int64
	realmID        *int64
	realmName      string
	planName       string
	endDate        time.Time
	kind           string
	daysLeft       int64
}

// reminderFailBackoff 是发送全渠道失败后的重试退避窗。现场
// 2026-12-23：用户拉黑 bot 后 expired 提醒每小时失败重试（图+文
// 两次 API 调用）无限循环。失败留 kind+"_failed" 退避标记
// （subscription_reminders，sent_at 记失败时刻），窗内不再 due；
// 过窗重试，成功清标记；续费清全部提醒记录时一并清掉。
const reminderFailBackoff = 24 * time.Hour

func reminderFailedKind(kind string) string { return kind + "_failed" }

// collectDueItems 对齐 reminders.collect_due（全量扫描版，
// 结果与键集分页版一致）。suppressedBackoff 是本轮被失败退避
// 压住的 due 数（供 summary 带原因计数，不静默）。
func (s *Server) collectDueItems(ctx context.Context, now time.Time,
	thresholds []int64) (reminders, expired []dueItem, suppressedBackoff int64, err error) {
	realmNames := s.realmNamesAll(ctx)
	rows, err := s.pool.Query(ctx,
		`SELECT `+subCols+` FROM user_subscriptions
		 WHERE status = 'active' AND end_date IS NOT NULL
		 ORDER BY id ASC`)
	if err != nil {
		return nil, nil, 0, err
	}
	subs := []*subRow{}
	for rows.Next() {
		sb, err := scanSub(rows)
		if err != nil {
			rows.Close()
			return nil, nil, 0, err
		}
		subs = append(subs, sb)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}
	sent := map[int64]map[string]bool{}
	failedAt := map[int64]map[string]time.Time{}
	sentRows, err := s.pool.Query(ctx,
		`SELECT subscription_id, kind, sent_at FROM subscription_reminders`)
	if err != nil {
		return nil, nil, 0, err
	}
	for sentRows.Next() {
		var sid int64
		var kind string
		var sentAt *time.Time
		if err := sentRows.Scan(&sid, &kind, &sentAt); err != nil {
			sentRows.Close()
			return nil, nil, 0, err
		}
		if base, ok := strings.CutSuffix(kind, "_failed"); ok {
			if sentAt != nil {
				if failedAt[sid] == nil {
					failedAt[sid] = map[string]time.Time{}
				}
				failedAt[sid][base] = *sentAt
			}
			continue
		}
		if sent[sid] == nil {
			sent[sid] = map[string]bool{}
		}
		sent[sid][kind] = true
	}
	sentRows.Close()
	if err := sentRows.Err(); err != nil {
		return nil, nil, 0, err
	}
	inBackoff := func(sid int64, kind string) bool {
		at, ok := failedAt[sid][kind]
		return ok && now.Sub(at) < reminderFailBackoff
	}
	live := map[string]map[int64]bool{}
	keyOf := func(uid int64, realm *int64) string {
		if realm == nil {
			return strconv.FormatInt(uid, 10) + "|null"
		}
		return strconv.FormatInt(uid, 10) + "|" + strconv.FormatInt(*realm, 10)
	}
	liveRows, err := s.pool.Query(ctx,
		`SELECT id, user_id, realm_id FROM user_subscriptions
		 WHERE status = 'active' AND end_date > $1`, now)
	if err != nil {
		return nil, nil, 0, err
	}
	for liveRows.Next() {
		var id, uid int64
		var realm *int64
		if err := liveRows.Scan(&id, &uid, &realm); err != nil {
			liveRows.Close()
			return nil, nil, 0, err
		}
		k := keyOf(uid, realm)
		if live[k] == nil {
			live[k] = map[int64]bool{}
		}
		live[k][id] = true
	}
	liveRows.Close()
	if err := liveRows.Err(); err != nil {
		return nil, nil, 0, err
	}
	planIDs := []int64{}
	seenPlan := map[int64]bool{}
	for _, sb := range subs {
		if sb.PlanID != nil && !seenPlan[*sb.PlanID] {
			seenPlan[*sb.PlanID] = true
			planIDs = append(planIDs, *sb.PlanID)
		}
	}
	planNames := map[int64]string{}
	if len(planIDs) > 0 {
		prows, err := s.pool.Query(ctx,
			`SELECT id, name FROM subscription_plans WHERE id = ANY($1)`,
			planIDs)
		if err != nil {
			return nil, nil, 0, err
		}
		for prows.Next() {
			var id int64
			var name *string
			if err := prows.Scan(&id, &name); err != nil {
				prows.Close()
				return nil, nil, 0, err
			}
			if name != nil {
				planNames[id] = *name
			}
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			return nil, nil, 0, err
		}
	}
	var maxThreshold int64
	for _, t := range thresholds {
		if t > maxThreshold {
			maxThreshold = t
		}
	}
	horizon := now.AddDate(0, 0, int(maxThreshold))
	asc := append([]int64{}, thresholds...)
	sort.Slice(asc, func(i, j int) bool { return asc[i] < asc[j] })
	for _, sb := range subs {
		if sb.EndDate == nil {
			continue
		}
		end := *sb.EndDate
		others := false
		for id := range live[keyOf(sb.UserID, sb.RealmID)] {
			if id != sb.ID {
				others = true
				break
			}
		}
		if others {
			continue
		}
		planName := "会员"
		if sb.PlanID != nil {
			if n, ok := planNames[*sb.PlanID]; ok && n != "" {
				planName = n
			}
		}
		realmName := ""
		if sb.RealmID != nil {
			realmName = realmNames[*sb.RealmID]
		}
		info := dueItem{subscriptionID: sb.ID, userID: sb.UserID,
			realmID: sb.RealmID, realmName: realmName, planName: planName,
			endDate: end}
		secondsLeft := end.Sub(now).Seconds()
		kinds := sent[sb.ID]
		if secondsLeft <= 0 {
			if !kinds["expired"] {
				if inBackoff(sb.ID, "expired") {
					suppressedBackoff++
					continue
				}
				info.kind = "expired"
				info.daysLeft = 0
				expired = append(expired, info)
			}
			continue
		}
		if end.After(horizon) {
			continue
		}
		daysLeft := int64(secondsLeft / 86400)
		var tightest *int64
		for _, t := range asc {
			if daysLeft <= t {
				tt := t
				tightest = &tt
				break
			}
		}
		if tightest != nil && !kinds[strconv.FormatInt(*tightest, 10)+"d"] {
			kind := strconv.FormatInt(*tightest, 10) + "d"
			if inBackoff(sb.ID, kind) {
				suppressedBackoff++
				continue
			}
			info.kind = kind
			info.daysLeft = daysLeft
			reminders = append(reminders, info)
		}
	}
	return reminders, expired, suppressedBackoff, nil
}

func (s *Server) reminderText(ctx context.Context, item dueItem) (string, string) {
	realmPart := ""
	if item.realmName != "" {
		realmPart = "（" + item.realmName + "）"
	}
	endText := item.endDate.Format("2006-01-02")
	url := strings.TrimRight(strings.TrimSpace(
		s.ecfgDirect(ctx, s.pool, "site_url", "")), "/")
	tail := "\n请前往「钱包」页续费，以免播放中断。"
	if url != "" {
		tail = "\n续费入口：" + url + "/wallet"
	}
	if item.daysLeft <= 0 {
		return "⚠️ 会员已到期" + realmPart,
			"你的「" + item.planName + "」已于 " + endText + " 到期。\n" +
				"到期后非会员将无法播放，第三方播放器上的账号也会一并受限。" + tail
	}
	return fmt.Sprintf("⏳ 会员还有 %d 天到期%s", item.daysLeft, realmPart),
		fmt.Sprintf("你的「%s」将于 %s 到期（剩余 %d 天）。\n", item.planName,
			endText, item.daysLeft) +
			"提前续费不会浪费剩余时长，新时长会在当前到期日之后叠加。" + tail
}

func (s *Server) recordReminder(ctx context.Context, item dueItem) bool {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO subscription_reminders
		 (subscription_id, user_id, realm_id, kind, sent_at)
		 VALUES ($1, $2, $3, $4, $5)`,
		item.subscriptionID, item.userID, item.realmID, item.kind,
		shanghaiNowNaive())
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return false
		}
		return false
	}
	return true
}

func (s *Server) retractReminder(ctx context.Context, subscriptionID int64, kind string) {
	_, _ = s.pool.Exec(ctx,
		`DELETE FROM subscription_reminders
		 WHERE subscription_id = $1 AND kind = $2`, subscriptionID, kind)
}

// markReminderFailed 全渠道发送失败后留退避标记（upsert 刷新
// 失败时刻）；正式去重记录已由 retractReminder 撤回，提醒本身
// 不算发出。标记不进管理端已发计数/最近列表（查询侧过滤）。
func (s *Server) markReminderFailed(ctx context.Context, item dueItem) {
	_, _ = s.pool.Exec(ctx,
		`INSERT INTO subscription_reminders
		 (subscription_id, user_id, realm_id, kind, sent_at)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (subscription_id, kind)
		 DO UPDATE SET sent_at = EXCLUDED.sent_at`,
		item.subscriptionID, item.userID, item.realmID,
		reminderFailedKind(item.kind), shanghaiNowNaive())
}

// runExpiryReminders 对齐 reminders.run_expiry_reminders。
// 返回 summary 对象与 (reminded, expiredNotified) 供审计判定。
func (s *Server) runExpiryReminders(ctx context.Context, dryRun bool) (*PyObj, int64, int64) {
	now := shanghaiNowNaive()
	out := newPyObj()
	enabled := s.remindersEnabled(ctx)
	out.Set("enabled", enabled)
	out.Set("dry_run", dryRun)
	out.Set("thresholds", []any{})
	out.Set("reminded", int64(0))
	out.Set("expired_notified", int64(0))
	out.Set("skipped", int64(0))
	out.Set("skipped_no_channel", int64(0))
	out.Set("skipped_backoff", int64(0))
	out.Set("failed", int64(0))
	out.Set("due", []any{})
	if !enabled {
		return out, 0, 0
	}
	thresholds := s.reminderThresholds(ctx)
	reminders, expired, suppressedBackoff, err := s.collectDueItems(ctx, now, thresholds)
	if err != nil {
		s.log.Warn("到期提醒收集失败", "error", err)
		return out, 0, 0
	}
	out.Set("skipped_backoff", suppressedBackoff)
	th := []any{}
	for _, t := range thresholds {
		th = append(th, t)
	}
	out.Set("thresholds", th)
	due := []any{}
	all := append(append([]dueItem{}, reminders...), expired...)
	for _, item := range all {
		d := newPyObj()
		d.Set("user_id", item.userID)
		d.Set("subscription_id", item.subscriptionID)
		d.Set("kind", item.kind)
		d.Set("days_left", item.daysLeft)
		due = append(due, d)
	}
	out.Set("due", due)
	if dryRun {
		return out, 0, 0
	}
	var reminded, expiredNotified, skipped, skippedNoChannel, failed int64
	for _, item := range all {
		isExpired := item.kind == "expired"
		// 站内信 in_app 通道已退役（2026-12-19）：tg_notify_expiry 关时
		// 已无可用触达渠道，直接跳过（不占去重记录、不计 failed）。
		if !s.tgAllowedExpiry(ctx, item.userID) {
			skipped++
			skippedNoChannel++
			continue
		}
		if !s.recordReminder(ctx, item) {
			skipped++
			continue
		}
		title, content := s.reminderText(ctx, item)
		// Slice C：TG 渠道先走状态卡图（paidBot.SendExpiryReminderCard）。
		// 接手时 TG 只走该路（发图成功，或发图失败后文字回落）；未接手
		// （总开关/卡开关关、未绑定/封禁、Bot 未注入）时走原有 notify
		// Telegram 文字路径。
		tgHandled, tgOK := false, false
		if s.bot != nil {
			tgHandled, tgOK = s.bot.SendExpiryReminderCard(ctx, item.userID, title, content)
		}
		anyOK := tgOK
		if !tgHandled {
			eventType := notify.EventSubscriptionReminder
			if isExpired {
				eventType = notify.EventSubscriptionExpired
			}
			subID := item.subscriptionID
			result := s.notify.NotifyAdminEvent(ctx, eventType, item.userID,
				title, content, notify.AdminEventOptions{
					RelatedID: &subID, Channels: []string{"telegram"}})
			for _, v := range result {
				if v {
					anyOK = true
					break
				}
			}
		}
		if !anyOK {
			s.retractReminder(ctx, item.subscriptionID, item.kind)
			s.markReminderFailed(ctx, item)
			failed++
			continue
		}
		s.retractReminder(ctx, item.subscriptionID, reminderFailedKind(item.kind))
		if isExpired {
			expiredNotified++
		} else {
			reminded++
		}
	}
	out.Set("reminded", reminded)
	out.Set("expired_notified", expiredNotified)
	out.Set("skipped", skipped)
	out.Set("skipped_no_channel", skippedNoChannel)
	out.Set("failed", failed)
	if skipped > 0 || failed > 0 || suppressedBackoff > 0 {
		// 跳过/失败必须可见：2026-12-23 现场 3 人未绑 TG 静默跳过、
		// 1 人拉黑 bot 每小时失败重试，summary 计数从不进日志，
		// 事后无法区分按设计不发与真漏发。只记计数不记人。
		s.log.Info("到期提醒跳过/失败汇总",
			"skipped_no_channel", skippedNoChannel,
			"skipped_backoff", suppressedBackoff,
			"failed", failed)
	}
	return out, reminded, expiredNotified
}

// reminderStatusObj 对齐 reminders.reminder_status（与 GET 面板
// 同口径组装，供 PUT settings 复用）。
func (s *Server) reminderStatusObj(ctx context.Context) (*PyObj, error) {
	now := shanghaiNowNaive()
	enabled := s.remindersEnabled(ctx)
	thresholds := s.reminderThresholds(ctx)
	var pendingReminders, pendingExpired int64
	if enabled {
		reminders, expired, _, err := s.collectDueItems(ctx, now, thresholds)
		if err != nil {
			return nil, err
		}
		pendingReminders = int64(len(reminders))
		pendingExpired = int64(len(expired))
	}
	var totalSent int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM subscription_reminders
		 WHERE kind NOT LIKE '%\_failed'`).Scan(&totalSent); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, kind, sent_at FROM subscription_reminders
		 WHERE kind NOT LIKE '%\_failed'
		 ORDER BY sent_at DESC LIMIT 10`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type rec struct {
		id, userID int64
		kind       string
		sentAt     *time.Time
	}
	recs := []rec{}
	ids := map[int64]bool{}
	for rows.Next() {
		var rc rec
		if err := rows.Scan(&rc.id, &rc.userID, &rc.kind, &rc.sentAt); err != nil {
			return nil, err
		}
		recs = append(recs, rc)
		ids[rc.userID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	names := s.usernameMap(ctx, ids)
	recent := []any{}
	for _, rc := range recs {
		name, ok := names[rc.userID]
		if !ok {
			name = "用户 " + strconv.FormatInt(rc.userID, 10)
		}
		o := newPyObj()
		o.Set("id", rc.id)
		o.Set("username", name)
		o.Set("kind", rc.kind)
		o.Set("sent_at", pyISOPtr(rc.sentAt))
		recent = append(recent, o)
	}
	th := []any{}
	for _, t := range thresholds {
		th = append(th, t)
	}
	out := newPyObj()
	out.Set("enabled", enabled)
	out.Set("thresholds", th)
	out.Set("interval_seconds", int64(envx.Int64Min(os.Getenv("REMINDER_INTERVAL"), 3600, 300)))
	out.Set("pending_reminders", pendingReminders)
	out.Set("pending_expired", pendingExpired)
	out.Set("total_sent", totalSent)
	out.Set("recent", recent)
	return out, nil
}

// hAdminReminderSettings PUT /api/admin/economy/expiry-reminders/settings
func (s *Server) hAdminReminderSettings(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	settingsRaw, present := body.Get("settings")
	if !present {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "settings"},
			msg: "Field required", typ: "missing"}})
		return
	}
	settingsObj, isObj := settingsRaw.(*PyObj)
	if !isObj {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "settings"},
			msg: "Input should be a valid dictionary", typ: "dict_type"}})
		return
	}
	changed := map[string]string{}
	var text string
	hasDays := false
	if v, present := settingsObj.Get("expiry_reminder_days"); present {
		hasDays = true
		if v == nil {
			text = ""
		} else {
			text = strings.TrimSpace(pyValueStr(v))
		}
		changed["expiry_reminder_days"] = text
	}
	if hasDays {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			writeInternalError(w, "admin_reminder_settings_tx_begin_failed")
			return
		}
		defer tx.Rollback(ctx)
		_, err = s.cfg.SaveConfig(ctx, tx, "reminders",
			[]bizcfg.KeyValue{{Key: "expiry_reminder_days", Value: text}}, nil)
		if err != nil {
			var ve *bizcfg.ValueError
			if errors.As(err, &ve) {
				writeDetail(w, http.StatusBadRequest, ve.Msg)
				return
			}
			writeInternalError(w, "admin_reminder_settings_save_config_failed")
			return
		}
		if err := tx.Commit(ctx); err != nil {
			writeInternalError(w, "admin_reminder_settings_tx_commit_failed")
			return
		}
	}
	status, err := s.reminderStatusObj(ctx)
	if err != nil {
		writeInternalError(w, "admin_reminder_settings_reminder_status_obj_failed")
		return
	}
	changedAny := map[string]any{}
	for k, v := range changed {
		changedAny[k] = v
	}
	s.auditSync(ctx, admin.ID, "update_expiry_reminder_settings",
		"system_config", nil, changedAny, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	changedObj := newPyObj()
	for k, v := range changed {
		changedObj.Set(k, v)
	}
	out.Set("settings", changedObj)
	out.Set("status", status)
	writeJSON(w, http.StatusOK, out)
}

// hAdminReminderRun POST /api/admin/economy/expiry-reminders/run
func (s *Server) hAdminReminderRun(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	dryRun := false
	if raw := r.URL.Query().Get("dry_run"); raw != "" {
		switch strings.ToLower(raw) {
		case "true", "1", "yes", "on":
			dryRun = true
		case "false", "0", "no", "off":
			dryRun = false
		default:
			writeFieldErrors(w, []fieldError{{loc: []any{"query", "dry_run"},
				msg: "Input should be a valid boolean", typ: "bool_parsing"}})
			return
		}
	}
	summary, reminded, expiredNotified := s.runExpiryReminders(ctx, dryRun)
	if !dryRun && (reminded > 0 || expiredNotified > 0) {
		s.auditSync(ctx, admin.ID, "run_expiry_reminders",
			"subscription", nil,
			map[string]any{"reminded": reminded,
				"expired_notified": expiredNotified}, clientIP(r))
	}
	writeJSON(w, http.StatusOK, summary)
}

// ---------- 自动续费（DV-82：Python 含真实扣款，1:1 复刻） ----------

func monthsListPrice(plan *planRow, months int64) string {
	monthly := planMonthlyPrice(plan)
	r, _ := ratParse(monthly)
	factor := months
	if months == 12 {
		factor = 11
	}
	r.Mul(r, new(big.Rat).SetInt64(factor))
	return ratFormat(ratQuantize(r, 2), 2)
}

// grantMonthsEnd 按自然月算到期日：从 start 起加 months 个自然月，
// 锚点日逐月滚动、月末钳制（与 internal/period.Bounds 的 anchorIn
// 同口径）：1 月 31 日 +1 月 = 2 月 28 日（平年）/29 日（闰年）；
// 2 月 29 日 +1 月 = 3 月 29 日；3 月 1 日 +12 月 = 次年 3 月 1 日。
// 时分秒与时区跟 start 走。Go 的 AddDate 会把 1 月 31 日 +1 月
// 归一成 3 月 3 日，不能直接用。
func grantMonthsEnd(start time.Time, months int64) time.Time {
	if months <= 0 {
		return start
	}
	y, m, d := start.Date()
	total := int(m) - 1 + int(months)
	ty := y + total/12
	tm := time.Month(total%12 + 1)
	last := time.Date(ty, tm+1, 0, 0, 0, 0, 0, start.Location()).Day()
	if d > last {
		d = last
	}
	return time.Date(ty, tm, d, start.Hour(), start.Minute(), start.Second(), start.Nanosecond(), start.Location())
}

// monthsGrantDays 按自然月换算授予天数：start 与
// grantMonthsEnd(start, months) 之间的日历天数。旧口径 1 月=30 天、
// 年=365 天会在闰月/闰年悄悄丢天（1 月 31 日买 1 月到期算成
// 3 月 2 日；3 月 1 日买年付到期算成次年 2 月 29 日、丢 1 天）。
// 调用方再用返回的天数 AddDate(0, 0, days) 恰好落回自然月到期日。
// 注意：签名带 start——只凭月数算不出天数（同为 1 个月，1 月 31 日
// 起是 28 天、2 月 29 日起是 29 天），批 10 用例的调用行需同步
// 改成 monthsGrantDays(start, months)。
func monthsGrantDays(start time.Time, months int64) int64 {
	end := grantMonthsEnd(start, months)
	sy, sm, sd := start.Date()
	ey, em, ed := end.Date()
	from := time.Date(sy, sm, sd, 0, 0, 0, 0, time.UTC)
	to := time.Date(ey, em, ed, 0, 0, 0, 0, time.UTC)
	return int64(to.Sub(from).Hours() / 24)
}

func (s *Server) lastPurchaseMonths(ctx context.Context, q bizcfg.Querier,
	sub *subRow, plan *planRow) int64 {
	var daysGranted *int64
	err := q.QueryRow(ctx,
		`SELECT days_granted FROM subscription_orders
		 WHERE subscription_id = $1 AND status = 'paid'
		 ORDER BY id DESC LIMIT 1`, sub.ID).Scan(&daysGranted)
	if err == nil && daysGranted != nil && *daysGranted != 0 {
		months := int64(math.Round(float64(*daysGranted) * 12 / 365))
		if months < 1 {
			months = 1
		}
		if months > 12 {
			months = 12
		}
		return months
	}
	return planBaseMonths(plan)
}

// renewReason* 是 renewOne 的失败分级原因（批 9a，§4 H3）：
// 用户侧原因（余额不足、用户停用、套餐缺失、重复订单）与系统侧
// 原因（DB/事务/扣款/履约出错）分开，日志与轮次汇总共用同一口径，
// 不得再归一成裸 "skipped"。
const (
	renewReasonPlanMissing         = "plan_missing"
	renewReasonUserInactive        = "user_missing_or_inactive"
	renewReasonDuplicateOrder      = "duplicate_order"
	renewReasonInsufficientBalance = "insufficient_balance"
	renewReasonTxBeginFailed       = "tx_begin_failed"
	renewReasonPlanLookupFailed    = "plan_lookup_failed"
	renewReasonOrderLookupFailed   = "order_lookup_failed"
	renewReasonBalanceLookupFailed = "balance_lookup_failed"
	renewReasonClosedOrderFailed   = "closed_order_failed"
	renewReasonDebitFailed         = "debit_failed"
	renewReasonOrderInsertFailed   = "order_insert_failed"
	renewReasonFulfillFailed       = "fulfill_failed"
	renewReasonCommitFailed        = "commit_failed"
)

// renewSkipped 记一条分级跳过日志并返回 skipped：系统侧原因记
// Error，用户侧原因记 Warn，均带订阅 id 与原因。
func (s *Server) renewSkipped(sub *subRow, reason string, system bool, err error) (string, string, []pendingNotify) {
	args := []any{"subscription_id", sub.ID, "user_id", sub.UserID, "reason", reason}
	if err != nil {
		args = append(args, "error", err)
	}
	if system {
		s.log.Error("自动续费跳过：系统错误", args...)
	} else {
		s.log.Warn("自动续费跳过", args...)
	}
	return "skipped", reason, nil
}

// renewOne 处理一条订阅的自动续费（独立事务）。
// 返回 outcome、失败分级 reason 与待发通知。outcome 为
// renewed/failed/skipped；reason 为空只在 renewed 时。
func (s *Server) renewOne(ctx context.Context, sub *subRow, now time.Time) (string, string, []pendingNotify) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return s.renewSkipped(sub, renewReasonTxBeginFailed, true, err)
	}
	defer tx.Rollback(ctx)
	var plan *planRow
	if sub.PlanID != nil {
		plan, err = s.planByIDQ(ctx, tx, *sub.PlanID)
		if err != nil {
			return s.renewSkipped(sub, renewReasonPlanLookupFailed, true, err)
		}
	}
	user := s.fullUserByIDOpt(ctx, sub.UserID)
	if plan == nil {
		return s.renewSkipped(sub, renewReasonPlanMissing, false, nil)
	}
	if user == nil || !user.IsActive {
		return s.renewSkipped(sub, renewReasonUserInactive, false, nil)
	}
	orderID := fmt.Sprintf("AR%d-%s", sub.ID,
		(*sub.EndDate).Format("200601021504"))
	existing, err := s.subOrderByOrderID(ctx, tx, orderID)
	if err != nil {
		return s.renewSkipped(sub, renewReasonOrderLookupFailed, true, err)
	}
	if existing != nil {
		return s.renewSkipped(sub, renewReasonDuplicateOrder, false, nil)
	}
	months := s.lastPurchaseMonths(ctx, tx, sub, plan)
	price := monthsListPrice(plan, months)
	// 续费按自然月授予：锚点取当前订阅到期日（履约从该日顺延，
	// 天数往返后恰好落回自然月到期日）。已过期才续费的订阅
	// （end_date < now，窗口外补偿路径）履约从 now 起新开，天数
	// 仍按旧到期日算、最多多给约 3 天（窗口宽），不另行处理。
	days := monthsGrantDays(*sub.EndDate, months)
	// 自动续费落单展示名随订阅线路大类（存量空 line_category 按
	// 国际线路规范化）：国内直连叫「移动直连版 / 移动家庭版」。
	lineCategory := s.subLineCategoryOrDefault(ctx, tx, sub.ID, sub.PlanID)
	itemName := planDisplayName(plan.Name, lineCategory, plan.Entitlements)
	balance, err := s.walletBalance(ctx, tx, user.ID)
	if err != nil {
		return s.renewSkipped(sub, renewReasonBalanceLookupFailed, true, err)
	}
	priceRat, _ := ratParse(price)
	balanceRat, _ := ratParse(balance)
	pricePositive := priceRat.Sign() > 0
	if pricePositive && balanceRat.Cmp(priceRat) < 0 {
		_, err := tx.Exec(ctx,
			`INSERT INTO subscription_orders
			 (order_id, user_id, plan_id, item_name, amount, list_price,
			  discount_amount, payment_method, status, days_granted,
			  created_at)
			 VALUES ($1, $2, $3, $4, $5, $5, 0, 'auto_renew', 'closed',
			  $6, $7)`,
			orderID, user.ID, plan.ID, itemName, price, days, now)
		if err != nil {
			return s.renewSkipped(sub, renewReasonClosedOrderFailed, true, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return s.renewSkipped(sub, renewReasonClosedOrderFailed, true, err)
		}
		subID := sub.ID
		s.log.Warn("自动续费失败：余额不足",
			"subscription_id", sub.ID, "user_id", user.ID,
			"reason", renewReasonInsufficientBalance,
			"price", price, "balance", balance)
		return "failed", renewReasonInsufficientBalance, []pendingNotify{{
			EventType: "economy.subscription_auto_renew_failed",
			UserID:    user.ID,
			Title:     "⚠️ 自动续费失败：余额不足",
			Content: fmt.Sprintf("「%s」自动续费需要 $%s，当前余额 $%s，"+
				"请充值后等待下一次自动续费或手动续费。",
				plan.Name, decMoney2(price), decMoney2(balance)),
			RelatedID: &subID,
		}}
	}
	if pricePositive {
		note := fmt.Sprintf("自动续费「%s」%d 个月", plan.Name, months)
		_, _, err := s.walletDebitFull(ctx, tx, user.ID, price,
			"subscription_purchase", &orderID, &note, nil,
			"auto-renew-"+orderID, false)
		if err != nil {
			return s.renewSkipped(sub, renewReasonDebitFailed, true, err)
		}
	}
	var newOrderID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO subscription_orders
		 (order_id, user_id, plan_id, item_name, amount, list_price,
		  discount_amount, payment_method, status, days_granted,
		  created_at)
		 VALUES ($1, $2, $3, $4, $5, $5, 0, 'auto_renew', 'pending',
		  $6, $7) RETURNING id`,
		orderID, user.ID, plan.ID, itemName, price, days, now).Scan(&newOrderID)
	if err != nil {
		return s.renewSkipped(sub, renewReasonOrderInsertFailed, true, err)
	}
	daysPtr := days
	order := &subOrderRow{
		ID: newOrderID, OrderID: orderID, UserID: user.ID,
		PlanID: plan.ID, ItemName: &itemName, Amount: price,
		Status: "pending", DaysGranted: &daysPtr,
	}
	pending, err := s.fulfillOrder(ctx, tx, order)
	if err != nil {
		return s.renewSkipped(sub, renewReasonFulfillFailed, true, err)
	}
	if order.SubscriptionID != nil && *order.SubscriptionID != sub.ID {
		_, _ = tx.Exec(ctx,
			`UPDATE user_subscriptions SET auto_renew = true
			 WHERE id = $1`, *order.SubscriptionID)
	}
	if err := tx.Commit(ctx); err != nil {
		return s.renewSkipped(sub, renewReasonCommitFailed, true, err)
	}
	return "renewed", "", pending
}

// listMissedAutoRenewals 是窗口外补偿清单的查询口径（批 9a，§4 H3）：
// auto_renew 开、status 仍 active、end_date 已落到续费窗口
// （到期前 1 天～到期后 3 天）之外——即本应续费但未续的订阅，
// 供人工复核与补偿。limit<=0 默认 100，上限 1000。
func (s *Server) listMissedAutoRenewals(ctx context.Context, now time.Time, limit int64) ([]*subRow, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+subCols+` FROM user_subscriptions
		 WHERE auto_renew = true AND status = 'active'
		  AND end_date < $1
		 ORDER BY end_date ASC LIMIT $2`,
		now.AddDate(0, 0, -3), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*subRow
	for rows.Next() {
		sb, err := scanSub(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sb)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// processAutoRenewals 对齐 auto_renew.process_auto_renewals。
// 批 9a（§4 H3）：候选扫描出错记 Error 日志；每轮必打一条汇总
// 日志（renewed/failed/skipped、各原因计数、窗口外错过数），
// 全 skipped 的轮次也不许零日志。
// 注意：签名保持 4 返回值——G9c 对拍夹具
// （autorenew_parity_fixture_test.go，另一批的文件）按此签名调用，
// 扫描错误以 Error 日志＋零计数向上传递，不静默。
func (s *Server) processAutoRenewals(ctx context.Context, now time.Time) (int64, int64, int64, []pendingNotify) {
	var renewed, failed, skipped int64
	cfg := s.walletConfig(ctx, s.pool)
	if !cfg.Enabled || !cfg.AutoRenewEnabled {
		return 0, 0, 0, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+subCols+` FROM user_subscriptions
		 WHERE auto_renew = true AND status = 'active'
		  AND end_date <= $1 AND end_date >= $2
		 ORDER BY end_date ASC`,
		now.Add(24*time.Hour), now.AddDate(0, 0, -3))
	if err != nil {
		s.log.Error("自动续费候选查询失败", "error", err)
		return 0, 0, 0, nil
	}
	subs := []*subRow{}
	scanFailed := false
	for rows.Next() {
		sb, err := scanSub(rows)
		if err != nil {
			s.log.Error("自动续费候选扫描失败", "error", err)
			scanFailed = true
			break
		}
		subs = append(subs, sb)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.log.Error("自动续费候选扫描失败", "error", err)
		return 0, 0, 0, nil
	}
	if scanFailed {
		return 0, 0, 0, nil
	}
	reasons := map[string]int64{}
	var pendings []pendingNotify
	for _, sub := range subs {
		outcome, reason, pending := s.renewOne(ctx, sub, now)
		if reason != "" {
			reasons[reason]++
		}
		switch outcome {
		case "renewed":
			renewed++
		case "failed":
			failed++
		default:
			skipped++
		}
		pendings = append(pendings, pending...)
	}
	// 窗口外补偿清单：错过窗口、本应续费但未续的订阅（查询口径见
	// listMissedAutoRenewals），每轮汇总记一条，不得静默丢掉。
	missed, merr := s.listMissedAutoRenewals(ctx, now, 100)
	if merr != nil {
		s.log.Warn("自动续费窗口外清单查询失败", "error", merr)
	}
	missedIDs := make([]int64, 0, len(missed))
	for _, m := range missed {
		missedIDs = append(missedIDs, m.ID)
	}
	s.log.Info("自动续费轮次汇总",
		"renewed", renewed, "failed", failed, "skipped", skipped,
		"missed", len(missed), "missed_subscription_ids", missedIDs,
		"reasons", reasons)
	return renewed, failed, skipped, pendings
}

// ---------- 调度循环 ----------

// startLedgerScheduler 对齐 reminders.start_reminder_scheduler 的
// 调度线：每轮依次跑到期提醒、券预订清理、自动续费。
// 仅任务角色（BIZ_START_TASKS=1）启动。
func (s *Server) startLedgerScheduler(ctx context.Context) {
	interval := envx.Int64Min(os.Getenv("REMINDER_INTERVAL"), 3600, 300)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error("ledger scheduler panic", "panic", r)
			}
		}()
		timer := time.NewTimer(time.Duration(interval) * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						s.log.Warn("ledger scheduler round panic", "panic", r)
					}
				}()
				rctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
				defer cancel()
				_, reminded, expiredNotified := s.runExpiryReminders(rctx, false)
				if reminded > 0 || expiredNotified > 0 {
					s.log.Info("到期提醒周期完成",
						"reminded", reminded, "expired", expiredNotified)
				}
				tx, err := s.pool.Begin(rctx)
				if err == nil {
					summary, serr := s.couponSweepStale(rctx, tx, nil)
					if serr == nil {
						if err := tx.Commit(rctx); err == nil &&
							summary.Scanned > 0 {
							s.log.Info("优惠券预订清理",
								"scanned", summary.Scanned,
								"closed", summary.ClosedOrders,
								"consumed", summary.Consumed,
								"released", summary.Released)
						}
					} else {
						tx.Rollback(rctx)
					}
				}
				renewed, failed, skipped, pendings := s.processAutoRenewals(rctx, shanghaiNowNaive())
				s.sendFulfillNotifications(rctx, pendings)
				if renewed > 0 || failed > 0 {
					s.log.Info("自动续费周期完成",
						"renewed", renewed, "failed", failed,
						"skipped", skipped)
				}
				// 批 9a H8：返利失败重试队列随账本调度线每轮重放。
				resolved, retryFailed, rerr := s.retryRebateFailures(rctx, 100)
				if rerr != nil {
					s.log.Warn("返利失败重试轮次出错", "error", rerr)
				} else if resolved > 0 || retryFailed > 0 {
					s.log.Info("返利失败重试完成",
						"resolved", resolved, "failed", retryFailed)
				}
			}()
			timer.Reset(time.Duration(interval) * time.Second)
		}
	}()
}

var _ = pgx.ErrNoRows
