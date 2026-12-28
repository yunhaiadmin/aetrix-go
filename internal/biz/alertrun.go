package biz

// 系统告警求值引擎（工程攻坚批 12b）：adminalerts.go 只有规则
// CRUD，本文件补上求值/触发/派发。口径：
//   - 总开关 system_alerts_enabled 缺省关（R-6 保关）：关着时
//     引擎只空转检查、绝不触发，生产现状不变；
//   - 随任务角色启动（Bootstrap startTasks），每轮先抢
//     pg advisory lock，多实例只有一个求值；
//   - 检查间隔读 alert_check_interval_sec（60~86400，缺省 600）；
//   - 触发 = 指标越阈且距该规则上次告警超过 cooldown_sec；
//     先落 alerts 行（status=open）再按规则渠道通知 staff，
//     notified_ok 回写；
//   - 指标来源全部复用现成口径（healthdetail 同款查询），
//     取不到的指标跳过该规则并记 Warn，不假触发。

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// alertEngineState 是引擎进程内状态（metrics 暴露用）。
type alertEngineState struct {
	lastEvalUnix atomic.Int64
	rounds       atomic.Int64
	fired        atomic.Int64
	// api_error_high 差分基线（累计请求/5xx）。
	prevReqTotal atomic.Int64
	prevReqErr   atomic.Int64
}

// alertBreached 判指标是否越阈。disk_full 的值是剩余百分比，
// 低于阈值才触发；其余事件值 >= 阈值触发（scan_failed /
// sa_quota_low 阈值缺省 0，值>0 即触发由 >= 且值>0 保证——
// 值=0、阈值=0 时 0>=0 为真，必须额外要求值>0）。
func alertBreached(event string, value, threshold float64) bool {
	if event == "disk_full" {
		return value < threshold
	}
	if value <= 0 {
		return false
	}
	return value >= threshold
}

// alertCooldownElapsed 判冷却是否已过（从未触发恒真）。
func alertCooldownElapsed(lastFired *time.Time, cooldownSec int64, now time.Time) bool {
	if lastFired == nil {
		return true
	}
	return !now.Before(lastFired.Add(time.Duration(cooldownSec) * time.Second))
}

// apiErrorRatioDelta 由累计计数差分算窗口错误率；计数回退
// （进程重启）时按当前累计算。
func apiErrorRatioDelta(prevTotal, prevErr, curTotal, curErr int64) (float64, int64) {
	total := curTotal - prevTotal
	errs := curErr - prevErr
	if total < 0 || errs < 0 {
		total, errs = curTotal, curErr
	}
	if total <= 0 {
		return 0, 0
	}
	return float64(errs) / float64(total), total
}

// startAlertEngine 启动求值循环（任务角色）。ctx 取消即停。
// 常驻循环每轮单独 recover：单轮 panic 记日志并继续，不带崩进程、
// 也不让告警引擎静默停摆。
func (s *Server) startAlertEngine(ctx context.Context) {
	safego.Go(s.log, "alert-engine", func() {
		// 启动后先等 30 秒再首轮，避免与启动期 ensure/播种抢跑。
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
		for {
			var interval time.Duration
			safego.Run(s.log, "alert-engine-eval", func() {
				s.runAlertEvalOnce(ctx)
				interval = time.Duration(s.alertCurrentInterval(ctx)) * time.Second
			})
			if interval <= 0 {
				interval = 600 * time.Second
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	})
	s.log.Info("system alert engine started")
}

// runAlertEvalOnce 跑一轮求值（可单测/手动触发的最小单元）。
func (s *Server) runAlertEvalOnce(ctx context.Context) {
	if s.pool == nil {
		return
	}
	s.alertState.lastEvalUnix.Store(time.Now().Unix())
	s.alertState.rounds.Add(1)
	if !s.alertEnabled(ctx) {
		return // 总开关关：空转，不触发（生产保关口径）
	}
	// advisory lock 防多实例同轮重复触发。
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		s.log.Warn("alert eval acquire failed", "error", err)
		return
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx,
		`SELECT pg_try_advisory_lock(727272)`).Scan(&locked); err != nil || !locked {
		return
	}
	defer func() {
		_, _ = conn.Exec(context.Background(),
			`SELECT pg_advisory_unlock(727272)`)
	}()

	s.ensureDefaultAlertRules(ctx)
	rows, err := s.pool.Query(ctx,
		`SELECT `+alertRuleCols+` FROM alert_rules
		 WHERE event_type IS NOT NULL AND is_active = true ORDER BY id`)
	if err != nil {
		s.log.Warn("alert eval load rules failed", "error", err)
		return
	}
	rules := []*alertRuleRow{}
	for rows.Next() {
		rule, serr := scanAlertRule(rows)
		if serr != nil {
			rows.Close()
			s.log.Warn("alert eval scan rule failed", "error", serr)
			return
		}
		rules = append(rules, rule)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.log.Warn("alert eval rules rows failed", "error", err)
		return
	}

	now := webauth.NowWall()
	for _, rule := range rules {
		s.evalAlertRule(ctx, rule, now)
	}
}

func (s *Server) evalAlertRule(ctx context.Context, rule *alertRuleRow, now time.Time) {
	if rule.eventType == nil {
		return
	}
	event := *rule.eventType
	threshold := 0.0
	if rule.threshold != nil {
		threshold = *rule.threshold
	}
	value, detail, ok := s.alertMetricValue(ctx, event, threshold)
	if !ok {
		return // 指标取不到：跳过，不假触发
	}
	if !alertBreached(event, value, threshold) {
		return
	}
	cooldown := int64(3600)
	if rule.cooldown != nil {
		cooldown = *rule.cooldown
	}
	var lastFired *time.Time
	if err := s.pool.QueryRow(ctx,
		`SELECT max(created_at) FROM alerts WHERE rule_id = $1`,
		rule.id).Scan(&lastFired); err != nil {
		s.log.Warn("alert eval cooldown read failed",
			"event_type", event, "error", err)
		return
	}
	if !alertCooldownElapsed(lastFired, cooldown, now) {
		return
	}
	severity := "warning"
	if rule.severity != nil && *rule.severity != "" {
		severity = *rule.severity
	}
	title := rule.name
	message := fmt.Sprintf("%s：当前值 %s，阈值 %s。%s",
		rule.name, formatAlertValue(event, value),
		formatAlertValue(event, threshold), detail)
	var alertID int64
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO alerts (rule_id, severity, title, message, status,
		  notified_ok, created_at)
		VALUES ($1, $2, $3, $4, 'open', false, $5) RETURNING id`,
		rule.id, severity, title, message, now).Scan(&alertID); err != nil {
		s.log.Error("alert insert failed", "event_type", event, "error", err)
		return
	}
	s.alertState.fired.Add(1)
	notified := s.dispatchAlert(ctx, rule, title, message)
	if _, err := s.pool.Exec(ctx,
		`UPDATE alerts SET notified_ok = $1 WHERE id = $2`,
		notified, alertID); err != nil {
		s.log.Warn("alert notified_ok update failed",
			"alert_id", alertID, "error", err)
	}
	s.log.Info("系统告警触发",
		"event_type", event, "alert_id", alertID,
		"value", value, "threshold", threshold, "notified_ok", notified)
}

func formatAlertValue(event string, v float64) string {
	switch event {
	case "disk_full":
		return fmt.Sprintf("%.1f%%", v)
	case "api_error_high":
		return fmt.Sprintf("%.2f%%", v*100)
	case "enrich_stalled":
		return fmt.Sprintf("%.0f 秒", v)
	default:
		return fmt.Sprintf("%.0f", v)
	}
}

// dispatchAlert 按规则渠道通知收件人，任一渠道任一收件人成功
// 即 true。收件人：recipients.user_ids 优先，staff=true 时取
// is_staff 用户；都空时回落 staff。
func (s *Server) dispatchAlert(ctx context.Context, rule *alertRuleRow, title, message string) bool {
	channels := []string{}
	if len(rule.channelsRaw) > 0 {
		if v, err := ParsePyJSON(rule.channelsRaw); err == nil {
			if arr, isArr := v.([]any); isArr {
				for _, c := range arr {
					if cs, isStr := c.(string); isStr {
						channels = append(channels, cs)
					}
				}
			}
		}
	}
	// 剔除已退役的 in_app（站内信已下线），只派发实际在用的渠道。
	kept := channels[:0]
	for _, c := range channels {
		if !notify.RetiredChannel(c) {
			kept = append(kept, c)
		}
	}
	channels = kept
	if len(channels) == 0 {
		channels = []string{"telegram"}
	}
	recipients := s.alertRecipients(ctx, rule)
	if len(recipients) == 0 {
		s.log.Warn("alert dispatch: no recipients", "rule_id", rule.id)
		return false
	}
	ok := false
	for _, uid := range recipients {
		results := s.notify.Send(ctx, uid, title, message, notify.SendOptions{
			Channels:    channels,
			MessageType: "alert.system",
			Data: map[string]any{
				"event_type": strVal(rule.eventType),
				"severity":   strVal(rule.severity),
			},
		})
		for _, sent := range results {
			if sent {
				ok = true
			}
		}
	}
	return ok
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (s *Server) alertRecipients(ctx context.Context, rule *alertRuleRow) []int64 {
	ids := []int64{}
	staff := true
	if rule.recipients != nil && strings.TrimSpace(*rule.recipients) != "" {
		if v, err := ParsePyJSON([]byte(*rule.recipients)); err == nil {
			if obj, isObj := v.(*PyObj); isObj {
				if uv, has := obj.Get("user_ids"); has {
					if arr, isArr := uv.([]any); isArr {
						for _, item := range arr {
							switch n := item.(type) {
							case int64:
								ids = append(ids, n)
							case PyNum:
								if iv, ok := n.Int64(); ok {
									ids = append(ids, iv)
								}
							}
						}
					}
				}
				if sv, has := obj.Get("staff"); has {
					staff = pyTruthy(sv)
				}
			}
		}
	}
	if len(ids) > 0 {
		return ids
	}
	if !staff {
		return ids
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM web_users WHERE is_staff = true ORDER BY id`)
	if err != nil {
		s.log.Warn("alert recipients staff query failed", "error", err)
		return ids
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// alertMetricValue 取事件当前指标值。ok=false 表示取不到、跳过。
func (s *Server) alertMetricValue(ctx context.Context, event string, threshold float64) (float64, string, bool) {
	switch event {
	case "probe_queue_high":
		var n int64
		// L-084：只数 ClaimRows 当刻可认领的行（形态齐＋缺
		// codec/时长，或 codec 齐但从未探过且无内部流的补流行；
		// 谓词与 workers/probe pgstore shape/missingClause 同
		// 口径）。codec+duration 齐且探过/有内部流的 pending 是
		// 等 Triage 翻 done 的假排队，数进去只会假报警；无路径
		// 行等 Triage 翻 skipped、重试未到期行暂不可认领，
		// 同样不数。合并副本回补量级大，维持原口径不计入。
		err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM emby_items
			 WHERE item_type IN ('movie','episode') AND probe_status='pending'
			 AND deleted_at IS NULL AND merged_into_id IS NULL
			 AND file_path IS NOT NULL AND file_path <> ''
			 AND (probe_next_retry_at IS NULL OR probe_next_retry_at <= now())
			 AND (((video_codec IS NULL OR video_codec = '')
			       OR ((duration_ticks IS NULL OR duration_ticks <= 0) AND last_probed_at IS NULL))
			      OR (video_codec IS NOT NULL AND video_codec <> ''
			          AND last_probed_at IS NULL
			          AND NOT EXISTS (SELECT 1 FROM emby_media_streams ms
			                          WHERE ms.item_id = emby_items.id
			                            AND ms.is_external IS NOT TRUE)))`).Scan(&n)
		if err != nil {
			s.log.Warn("alert metric probe_queue_high failed", "error", err)
			return 0, "", false
		}
		return float64(n), fmt.Sprintf("待探测条目 %d 条。", n), true
	case "enrich_stalled":
		counts, err := s.enrichStatusCounts(ctx)
		if err != nil {
			s.log.Warn("alert metric enrich_stalled failed", "error", err)
			return 0, "", false
		}
		backlog := counts["pending"] + counts["enriching"]
		if backlog <= 0 {
			return 0, "", true
		}
		var lastDone *time.Time
		if err := s.pool.QueryRow(ctx,
			`SELECT max(last_scraped_at) FROM emby_items
			 WHERE enrich_status='done'
			 AND deleted_at IS NULL AND merged_into_id IS NULL`).Scan(&lastDone); err != nil {
			s.log.Warn("alert metric enrich idle failed", "error", err)
			return 0, "", false
		}
		if lastDone == nil {
			// 有积压但从无完成记录：按已达阈值计。
			return threshold, fmt.Sprintf("补全积压 %d 条且无完成记录。", backlog), true
		}
		idle := webauth.NowWall().Sub(*lastDone).Seconds()
		if idle < 0 {
			idle = 0
		}
		return idle, fmt.Sprintf("补全积压 %d 条，距上次完成 %.0f 秒。", backlog, idle), true
	case "disk_full":
		free, pct := diskFreeBytes()
		if free < 0 {
			return 0, "", false
		}
		return pct, fmt.Sprintf("磁盘剩余 %.1f%%。", pct), true
	case "sa_quota_low":
		since := nowNaive().Add(-time.Hour)
		var n int64
		err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM drive_api_error_events
			 WHERE created_at >= $1 AND (reason ILIKE '%quota%'
			   OR reason ILIKE '%rate%' OR reason ILIKE '%limit%')`,
			since).Scan(&n)
		if err != nil {
			s.log.Warn("alert metric sa_quota_low failed", "error", err)
			return 0, "", false
		}
		return float64(n), fmt.Sprintf("近 1 小时 Drive 配额/限流错误 %d 次。", n), true
	case "scan_failed":
		window := time.Duration(s.alertCurrentInterval(ctx)) * time.Second
		since := nowNaive().Add(-window)
		var n int64
		err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM emby_scan_runs
			 WHERE status='failed' AND finished_at >= $1`, since).Scan(&n)
		if err != nil {
			s.log.Warn("alert metric scan_failed failed", "error", err)
			return 0, "", false
		}
		return float64(n), fmt.Sprintf("近 %d 秒扫描失败 %d 轮。", int64(window.Seconds()), n), true
	case "api_error_high":
		snap := httpx.TimingSnapshotNow()
		var total, errs int64
		for key, e := range snap.Routes {
			total += e.Count
			// 键形 "METHOD path status"，状态码是末段。
			if i := strings.LastIndexByte(key, ' '); i >= 0 {
				if st := key[i+1:]; len(st) == 3 && st[0] == '5' {
					errs += e.Count
				}
			}
		}
		prevTotal := s.alertState.prevReqTotal.Swap(total)
		prevErr := s.alertState.prevReqErr.Swap(errs)
		ratio, windowTotal := apiErrorRatioDelta(prevTotal, prevErr, total, errs)
		if windowTotal < 20 {
			return 0, "", false // 样本太少不判定
		}
		return ratio, fmt.Sprintf("本窗请求 %d 次，5xx 占比 %.2f%%（biz 进程口径）。",
			windowTotal, ratio*100), true
	}
	s.log.Warn("alert metric unknown event", "event_type", event)
	return 0, "", false
}
