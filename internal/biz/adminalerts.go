package biz

// S5b · F14 系统告警管理面（api/admin_alerts.py +
// backend/system_alerts.py 的端点面）：规则、设置、告警列表、
// 确认与测试发送。检查器/调度器本体不在端点面，不在本片。
// 总开关保关口径（R-6）：缺省（无 env、无行）= 关。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

var alertAllEvents = []string{
	"probe_queue_high", "enrich_stalled", "disk_full",
	"sa_quota_low", "scan_failed", "api_error_high",
}

// 2026-12-19：站内信 in_app 已退役（用户端收件箱已删除），告警渠道
// 只保留实际在用的 email / telegram / webhook；存量规则里的 in_app
// 在展示与派发时剔除，剔空则收敛到 telegram。
var alertAllowedChannels = []string{"email", "telegram", "webhook"}
var alertAllowedSeverities = []string{"info", "warning", "critical"}

func alertIsTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

func (s *Server) alertConfigDirect(ctx context.Context, key string) string {
	v, err := s.configValueDirect(ctx, s.pool, key)
	if err != nil || v == nil {
		return ""
	}
	return *v
}

// alertEnabled 对齐 system_alerts.enabled：env 或行任一真即开，
// 读库异常回 False。
func (s *Server) alertEnabled(ctx context.Context) bool {
	if v, present := os.LookupEnv("SYSTEM_ALERTS_ENABLED"); present && alertIsTruthy(v) {
		return true
	}
	rowVal, err := s.configValueDirect(ctx, s.pool, "system_alerts_enabled")
	if err != nil {
		return false
	}
	if rowVal == nil {
		return false
	}
	return alertIsTruthy(*rowVal)
}

func (s *Server) alertCurrentInterval(ctx context.Context) int64 {
	interval := envx.Int64FloatFallback(os.Getenv("ALERT_CHECK_INTERVAL_SEC"), 600)
	if rowVal := s.alertConfigDirect(ctx, "alert_check_interval_sec"); strings.TrimSpace(rowVal) != "" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(rowVal), 64); err == nil {
			interval = int64(f)
		}
	}
	if interval < 60 {
		interval = 60
	}
	if interval > 86400 {
		interval = 86400
	}
	return interval
}

type alertRuleDefault struct {
	name      string
	threshold float64
	severity  string
	cooldown  int64
}

func alertDefaultRules() map[string]alertRuleDefault {
	return map[string]alertRuleDefault{
		"probe_queue_high": {"探测队列堆积", float64(envx.Int64FloatFallback(os.Getenv("ALERT_PROBE_QUEUE_HIGH"), 5000)), "warning", 21600},
		"enrich_stalled":   {"补全停滞", float64(envx.Int64FloatFallback(os.Getenv("ALERT_ENRICH_IDLE_SEC"), 7200)), "warning", 21600},
		"disk_full":        {"磁盘空间不足", envx.Float(os.Getenv("ALERT_DISK_FREE_PCT"), 10.0), "critical", 86400},
		"sa_quota_low":     {"SA 配额告警", 0, "warning", 3600},
		"scan_failed":      {"扫描失败", 0, "warning", 21600},
		"api_error_high":   {"API 错误率过高", envx.Float(os.Getenv("ALERT_API_ERROR_RATIO"), 0.05), "warning", 3600},
	}
}

func (s *Server) ensureDefaultAlertRules(ctx context.Context) {
	defaults := alertDefaultRules()
	for _, evt := range alertAllEvents {
		def := defaults[evt]
		var exists bool
		err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM alert_rules WHERE event_type = $1)`,
			evt).Scan(&exists)
		if err != nil || exists {
			continue
		}
		channels := []any{"telegram"}
		_, ierr := s.pool.Exec(ctx, `
			INSERT INTO alert_rules
			  (name, metric_name, condition, threshold, severity,
			   notification_channels, is_active, created_at,
			   event_type, recipients, cooldown_sec)
			VALUES ($1, $2, 'gte', $3, $4, $5::jsonb, true, $6, $7, $8, $9)`,
			def.name, "event:"+evt, def.threshold, def.severity,
			dumpPyJSON(channels), webauth.NowWall(), evt,
			`{"staff": true}`, def.cooldown)
		if ierr != nil {
			// 并发播种撞唯一性时重查跳过（Python IntegrityError 口径）。
			continue
		}
	}
}

type alertRuleRow struct {
	id          int64
	name        string
	eventType   *string
	threshold   *float64
	severity    *string
	channelsRaw []byte
	recipients  *string
	cooldown    *int64
	isActive    *bool
	createdAt   *time.Time
}

// activeAlertChannels 剔除已退役渠道（in_app），只留实际在用的渠道。
func activeAlertChannels(in []any) []any {
	out := []any{}
	for _, c := range in {
		if cs, ok := c.(string); ok && !notify.RetiredChannel(cs) {
			out = append(out, cs)
		}
	}
	return out
}

func (rule *alertRuleRow) toPyObj() *PyObj {
	channels := []any{}
	if len(rule.channelsRaw) > 0 {
		if v, err := ParsePyJSON(rule.channelsRaw); err == nil {
			if arr, isArr := v.([]any); isArr {
				channels = activeAlertChannels(arr)
			}
		}
	}
	if len(channels) == 0 {
		channels = []any{"telegram"}
	}
	recipients := newPyObj()
	recipients.Set("staff", true)
	if rule.recipients != nil && strings.TrimSpace(*rule.recipients) != "" {
		if v, err := ParsePyJSON([]byte(*rule.recipients)); err == nil {
			if obj, isObj := v.(*PyObj); isObj {
				recipients = obj
			}
		}
	}
	out := newPyObj()
	out.Set("id", rule.id)
	out.Set("name", rule.name)
	out.Set("event_type", rule.eventType)
	if rule.threshold != nil {
		out.Set("threshold", pyNumOfFloat(*rule.threshold))
	} else {
		out.Set("threshold", nil)
	}
	out.Set("severity", rule.severity)
	out.Set("channels", channels)
	out.Set("recipients", recipients)
	out.Set("cooldown_sec", rule.cooldown)
	out.Set("is_active", rule.isActive != nil && *rule.isActive)
	out.Set("created_at", isoOrNull(rule.createdAt))
	return out
}

const alertRuleCols = `id, name, event_type, threshold, severity,
	notification_channels, recipients, cooldown_sec, is_active, created_at`

func scanAlertRule(rows pgx.Rows) (*alertRuleRow, error) {
	rule := &alertRuleRow{}
	err := rows.Scan(&rule.id, &rule.name, &rule.eventType,
		&rule.threshold, &rule.severity, &rule.channelsRaw,
		&rule.recipients, &rule.cooldown, &rule.isActive, &rule.createdAt)
	return rule, err
}

func (s *Server) hAdminAlertRulesGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	s.ensureDefaultAlertRules(ctx)
	rows, err := s.pool.Query(ctx,
		`SELECT `+alertRuleCols+` FROM alert_rules
		 WHERE event_type IS NOT NULL ORDER BY id`)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_alert_rules_get_query_alert_rules_failed", "查询失败")
		return
	}
	rules := []any{}
	for rows.Next() {
		rule, serr := scanAlertRule(rows)
		if serr != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_alert_rules_get_scan_alert_rule_failed", "查询失败")
			return
		}
		rules = append(rules, rule.toPyObj())
	}
	rows.Close()
	out := newPyObj()
	out.Set("enabled", s.alertEnabled(ctx))
	events := []any{}
	for _, e := range alertAllEvents {
		events = append(events, e)
	}
	out.Set("events", events)
	channels := []any{}
	for _, c := range alertAllowedChannels {
		channels = append(channels, c)
	}
	out.Set("allowed_channels", channels)
	out.Set("rules", rules)
	writeJSON(w, http.StatusOK, out)
}

func sanitizeAlertRuleInput(severity string, channels []any, recipients *PyObj, cooldown int64) (string, []any, *PyObj, int64) {
	sevOK := false
	for _, sev := range alertAllowedSeverities {
		if severity == sev {
			sevOK = true
		}
	}
	if !sevOK {
		severity = "warning"
	}
	filtered := []any{}
	for _, c := range channels {
		if cs, isStr := c.(string); isStr {
			for _, allowed := range alertAllowedChannels {
				if cs == allowed {
					filtered = append(filtered, cs)
				}
			}
		}
	}
	if len(filtered) == 0 {
		filtered = []any{"telegram"}
	}
	recipientsOK := false
	if recipients != nil {
		if v, has := recipients.Get("staff"); has && pyTruthy(v) {
			recipientsOK = true
		}
		if v, has := recipients.Get("user_ids"); has && pyTruthy(v) {
			recipientsOK = true
		}
	}
	if !recipientsOK {
		recipients = newPyObj()
		recipients.Set("staff", true)
	}
	if cooldown == 0 {
		cooldown = 3600
	}
	if cooldown < 60 {
		cooldown = 60
	}
	if cooldown > 86400*7 {
		cooldown = 86400 * 7
	}
	return severity, filtered, recipients, cooldown
}

func (s *Server) hAdminAlertRuleUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ruleID, _ := strconv.ParseInt(params["rule_id"], 10, 64)
	ctx := r.Context()
	row := s.pool.QueryRow(ctx,
		`SELECT `+alertRuleCols+` FROM alert_rules
		 WHERE id = $1 AND event_type IS NOT NULL`, ruleID)
	rule := &alertRuleRow{}
	err := row.Scan(&rule.id, &rule.name, &rule.eventType, &rule.threshold,
		&rule.severity, &rule.channelsRaw, &rule.recipients,
		&rule.cooldown, &rule.isActive, &rule.createdAt)
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "规则不存在")
		return
	}
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_alert_rule_update_lookup_failed", "查询失败")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	name := ""
	if v, has := body.Get("name"); has && v != nil {
		name, _ = v.(string)
	}
	threshold := 0.0
	if v, has := body.Get("threshold"); has && v != nil {
		if f, ferr := pyFloatOfAny(v); ferr == nil {
			threshold = f
		}
	}
	severity := "warning"
	if v, has := body.Get("severity"); has && v != nil {
		severity, _ = v.(string)
	}
	channels := []any{}
	if v, has := body.Get("channels"); has && v != nil {
		if arr, isArr := v.([]any); isArr {
			channels = arr
		}
	}
	var recipients *PyObj
	if v, has := body.Get("recipients"); has && v != nil {
		recipients, _ = v.(*PyObj)
	}
	cooldown := int64(3600)
	if v, has := body.Get("cooldown_sec"); has && v != nil {
		if n, isInt := v.(int64); isInt {
			cooldown = n
		} else if pn, isPN := v.(PyNum); isPN {
			if n, perr := pn.Int64(); perr {
				cooldown = n
			}
		}
	}
	isActive := true
	if v, has := body.Get("is_active"); has && v != nil {
		isActive, _ = v.(bool)
	}
	sev, chans, recips, cd := sanitizeAlertRuleInput(severity, channels, recipients, cooldown)
	if threshold < 0 {
		threshold = 0
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_alert_rule_update_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	if name != "" {
		if _, err := tx.Exec(ctx,
			`UPDATE alert_rules SET name = $1 WHERE id = $2`,
			truncateRunesBiz(name, 100), ruleID); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_alert_rule_update_update_alert_rules_name_failed", "保存失败")
			return
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE alert_rules SET threshold = $1, severity = $2,
		  notification_channels = $3::jsonb, recipients = $4,
		  cooldown_sec = $5, is_active = $6 WHERE id = $7`,
		threshold, sev, dumpPyJSON(chans), dumpPyJSON(recips), cd,
		isActive, ruleID); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_alert_rule_update_update_alert_rules_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_alert_rule_update_tx_commit_failed", "保存失败")
		return
	}
	clean := newPyObj()
	clean.Set("severity", sev)
	clean.Set("channels", chans)
	clean.Set("recipients", recips)
	clean.Set("cooldown_sec", cd)
	details := newPyObj()
	details.Set("event_type", rule.eventType)
	for _, k := range clean.Keys {
		v, _ := clean.Get(k)
		details.Set(k, v)
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "update_alert_rule",
		strPtr("alert_rule"), &ruleID, details, strPtr(clientIP(r)))
	updated := &alertRuleRow{}
	uerr := s.pool.QueryRow(ctx,
		`SELECT `+alertRuleCols+` FROM alert_rules WHERE id = $1`, ruleID).Scan(
		&updated.id, &updated.name, &updated.eventType, &updated.threshold,
		&updated.severity, &updated.channelsRaw, &updated.recipients,
		&updated.cooldown, &updated.isActive, &updated.createdAt)
	if uerr != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_alert_rule_update_reload_failed", "查询失败")
		return
	}
	writeJSON(w, http.StatusOK, updated.toPyObj())
}

func (s *Server) hAdminAlertSettingsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	out := newPyObj()
	out.Set("enabled", s.alertEnabled(ctx))
	source := "db"
	if _, present := os.LookupEnv("SYSTEM_ALERTS_ENABLED"); present {
		source = "env"
	}
	out.Set("enabled_source", source)
	value := s.alertConfigDirect(ctx, "system_alerts_enabled")
	if value == "" {
		value = "0"
	}
	out.Set("enabled_value", value)
	out.Set("check_interval_sec", s.alertCurrentInterval(ctx))
	out.Set("webhook_url", s.alertConfigDirect(ctx, "webhook_alert_url"))
	out.Set("webhook_secret_set", s.alertConfigDirect(ctx, "webhook_alert_secret") != "")
	writeJSON(w, http.StatusOK, out)
}

var alertSettingsDescriptions = map[string]string{
	"system_alerts_enabled":    "系统告警总开关（1=开，0=关）",
	"alert_check_interval_sec": "系统告警检查间隔（秒），60~86400",
	"webhook_alert_url":        "告警 webhook 通知 URL（可选）",
	"webhook_alert_secret":     "告警 webhook HMAC 签名密钥（可选）",
}

func (s *Server) hAdminAlertSettingsPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	values := []bizcfg.KeyValue{}
	changed := newPyObj()
	webhookTouched := false
	if v, has := body.Get("enabled"); has && v != nil {
		enabled, _ := v.(bool)
		values = append(values, bizcfg.KeyValue{Key: "system_alerts_enabled", Value: enabled})
		if enabled {
			changed.Set("system_alerts_enabled", "1")
		} else {
			changed.Set("system_alerts_enabled", "0")
		}
	}
	if v, has := body.Get("check_interval_sec"); has && v != nil {
		var iv int64
		switch t := v.(type) {
		case int64:
			iv = t
		case PyNum:
			n, _ := t.Int64()
			iv = n
		}
		if iv < 60 {
			iv = 60
		}
		if iv > 86400 {
			iv = 86400
		}
		values = append(values, bizcfg.KeyValue{Key: "alert_check_interval_sec", Value: iv})
		changed.Set("alert_check_interval_sec", iv)
	}
	if v, has := body.Get("webhook_url"); has && v != nil {
		sv, _ := v.(string)
		sv = strings.TrimSpace(sv)
		values = append(values, bizcfg.KeyValue{Key: "webhook_alert_url", Value: sv})
		changed.Set("webhook_alert_url", sv)
		webhookTouched = true
	}
	if v, has := body.Get("webhook_secret"); has && v != nil {
		sv, _ := v.(string)
		values = append(values, bizcfg.KeyValue{Key: "webhook_alert_secret", Value: sv})
		changed.Set("webhook_secret_set", sv != "")
		webhookTouched = true
	}
	if len(changed.Keys) > 0 {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_alert_settings_put_tx_begin_failed", "保存失败")
			return
		}
		defer tx.Rollback(ctx)
		_, serr := s.cfg.SaveConfig(ctx, tx, "alerts", values, alertSettingsDescriptions)
		if serr != nil {
			var ve *bizcfg.ValueError
			if errors.As(serr, &ve) {
				writeDetail(w, http.StatusBadRequest, ve.Msg)
				return
			}
			writeCodedError(w, http.StatusInternalServerError, "admin_alert_settings_put_save_config_failed", "保存失败")
			return
		}
		if err := tx.Commit(ctx); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_alert_settings_put_tx_commit_failed", "保存失败")
			return
		}
		s.cfg.Invalidate()
		if webhookTouched {
			s.notify.ReloadChannels(ctx)
		}
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "update_alert_settings",
		strPtr("system_config"), nil, changed, strPtr(clientIP(r)))
	out := newPyObj()
	out.Set("enabled", s.alertEnabled(ctx))
	out.Set("check_interval_sec", s.alertCurrentInterval(ctx))
	out.Set("changed", changed)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminAlertsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "open"
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		} else {
			validationError(w, "int_parsing", []any{"query", "limit"},
				"Input should be a valid integer, unable to parse string as an integer", raw, "")
			return
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	args := []any{}
	where := ""
	if status == "open" || status == "resolved" || status == "acknowledged" {
		args = append(args, status)
		where = " WHERE a.status = $1"
	}
	args = append(args, limit)
	rows, err := s.pool.Query(ctx,
		`SELECT a.id, a.rule_id, ar.event_type, a.severity, a.title,
		   a.message, a.status, a.notified_ok, a.created_at,
		   a.acknowledged_at, a.resolved_at
		 FROM alerts a LEFT JOIN alert_rules ar ON ar.id = a.rule_id`+
			where+` ORDER BY a.created_at DESC LIMIT $`+strconv.Itoa(len(args)),
		args...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_alerts_list_query_alerts_failed", "查询失败")
		return
	}
	alerts := []any{}
	for rows.Next() {
		var id int64
		var ruleID *int64
		var eventType, severity, title, message, statusVal *string
		var notifiedOK *bool
		var createdAt, ackAt, resolvedAt *time.Time
		if err := rows.Scan(&id, &ruleID, &eventType, &severity, &title,
			&message, &statusVal, &notifiedOK, &createdAt, &ackAt,
			&resolvedAt); err != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_alerts_list_scan_failed", "查询失败")
			return
		}
		item := newPyObj()
		item.Set("id", id)
		item.Set("rule_id", ruleID)
		item.Set("event_type", eventType)
		item.Set("severity", severity)
		item.Set("title", title)
		item.Set("message", message)
		item.Set("status", statusVal)
		item.Set("notified_ok", notifiedOK != nil && *notifiedOK)
		item.Set("created_at", isoOrNull(createdAt))
		item.Set("acknowledged_at", isoOrNull(ackAt))
		item.Set("resolved_at", isoOrNull(resolvedAt))
		alerts = append(alerts, item)
	}
	rows.Close()
	out := newPyObj()
	out.Set("alerts", alerts)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminAlertAck(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	alertID, _ := strconv.ParseInt(params["alert_id"], 10, 64)
	ctx := r.Context()
	// status 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
	var statusPtr *string
	var ackAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT status, acknowledged_at FROM alerts WHERE id = $1`,
		alertID).Scan(&statusPtr, &ackAt)
	status := ""
	if statusPtr != nil {
		status = *statusPtr
	}
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "告警不存在")
		return
	}
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_alert_ack_lookup_failed", "查询失败")
		return
	}
	if status == "open" {
		now := webauth.NowWall()
		if _, err := s.pool.Exec(ctx,
			`UPDATE alerts SET status = 'acknowledged', acknowledged_at = $1 WHERE id = $2`,
			now, alertID); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_alert_ack_update_alerts_failed", "操作失败")
			return
		}
		status = "acknowledged"
		ackAt = &now
		s.auditSync(ctx, admin.ID, "ack_alert", "alert", &alertID,
			map[string]any{}, clientIP(r))
	}
	out := newPyObj()
	out.Set("id", alertID)
	out.Set("status", status)
	out.Set("acknowledged_at", isoOrNull(ackAt))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminAlertTest(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	channel := "telegram"
	if body, ok := parseOptionalBody(r); ok && body != nil {
		if v, has := body.Get("channel"); has && v != nil {
			if sv, isStr := v.(string); isStr && sv != "" {
				channel = sv
			}
		}
	}
	allowed := false
	for _, c := range alertAllowedChannels {
		if channel == c {
			allowed = true
		}
	}
	if !allowed {
		channel = "telegram"
	}
	ctx := r.Context()
	title := "系统告警测试"
	content := "这是一条测试告警，说明告警渠道工作正常。"
	var results map[string]bool
	if channel == "webhook" {
		results = s.notify.Send(ctx, admin.ID, title, content, notify.SendOptions{
			Channels:    []string{"webhook"},
			MessageType: "alert.test",
			Data:        map[string]any{"event_type": "test", "severity": "info"},
		})
	} else {
		results = s.notify.Send(ctx, admin.ID, title, content, notify.SendOptions{
			Channels:    []string{channel},
			MessageType: "alert.test",
		})
	}
	okVal := results[channel]
	details := newPyObj()
	details.Set("channel", channel)
	details.Set("ok", okVal)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "send_test_alert",
		strPtr("system"), nil, details, strPtr(clientIP(r)))
	out := newPyObj()
	out.Set("ok", okVal)
	out.Set("channel", channel)
	writeJSON(w, http.StatusOK, out)
}

// parseOptionalBody 读可选 JSON body（TestAlertRequest 的 channel
// 有缺省，空 body 合法）。
func parseOptionalBody(r *http.Request) (*PyObj, bool) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if len(raw) == 0 {
		return nil, true
	}
	v, err := ParsePyJSON(raw)
	if err != nil {
		return nil, true
	}
	obj, isObj := v.(*PyObj)
	if !isObj {
		return nil, true
	}
	return obj, true
}
