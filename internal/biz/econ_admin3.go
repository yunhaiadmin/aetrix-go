package biz

// S6 管理端其余读面：邀请管理（admin_invitation）、福利配置
// （welfare_admin）、到期提醒状态（reminders_admin GET）、追剧订阅
// （admin_series_follows GET）、管理端团队读面（admin_teams GET 族）、
// 管理端代理读面（agents_admin GET 族）。
// 逐条对齐 cedar-ref 对应 Python 实现。

import (
	"bytes"
	"context"
	"encoding/csv"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// ==================== 邀请管理 ====================

// hAdminInviteOverview GET /api/admin/invite/overview
func (s *Server) hAdminInviteOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	var relations, inviters, paidInvitees, trialGrants int64
	var creditedSum, pendingSum string
	var pendingCount int64
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM invitation_records`).Scan(&relations)
	if err == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT count(DISTINCT inviter_id) FROM invitation_records`).Scan(&inviters)
	}
	if err == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT count(DISTINCT r.invitee_id) FROM invitation_records r
			 JOIN subscription_orders o
			   ON o.user_id = r.invitee_id AND o.status = 'paid'`).Scan(&paidInvitees)
	}
	if err == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT coalesce(sum(rebate_amount),0)::text FROM invite_rebate_accruals
			 WHERE status = 'credited'`).Scan(&creditedSum)
	}
	if err == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT coalesce(sum(rebate_amount),0)::text, count(*) FROM invite_rebate_accruals
			 WHERE status = 'pending'`).Scan(&pendingSum, &pendingCount)
	}
	if err == nil {
		err = s.pool.QueryRow(ctx, `SELECT count(*) FROM invite_trial_grants`).Scan(&trialGrants)
	}
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	var conv any = int64(0)
	if relations > 0 {
		conv = pyRoundN(float64(paidInvitees)/float64(relations), 4)
	}
	// burst_alerts：近 7 天单邀请人拉新 ≥20。
	since := time.Now().AddDate(0, 0, -7)
	burstRows, err := s.pool.Query(ctx,
		`SELECT inviter_id, count(*) FROM invitation_records
		 WHERE created_at >= $1 GROUP BY inviter_id
		 HAVING count(*) >= 20 ORDER BY count(*) DESC LIMIT 20`, since)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	type burst struct {
		uid   int64
		count int64
	}
	bursts := []burst{}
	for burstRows.Next() {
		var b burst
		if err := burstRows.Scan(&b.uid, &b.count); err != nil {
			burstRows.Close()
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		bursts = append(bursts, b)
	}
	burstRows.Close()
	if err := burstRows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	burstIDs := map[int64]bool{}
	for _, b := range bursts {
		burstIDs[b.uid] = true
	}
	burstNames := s.usernameMap(ctx, burstIDs)
	alerts := []any{}
	for _, b := range bursts {
		name, ok := burstNames[b.uid]
		if !ok {
			name = "未知"
		}
		o := newPyObj()
		o.Set("inviter_id", b.uid)
		o.Set("inviter_username", name)
		o.Set("invited_count", b.count)
		alerts = append(alerts, o)
	}
	cfgSnap := s.rebateConfigSnapshot(ctx)
	policy := s.trialPolicyPayload(ctx)
	rebate := newPyObj()
	rebate.Set("credited", decMoney2(creditedSum))
	rebate.Set("pending", decMoney2(pendingSum))
	rebate.Set("pending_count", pendingCount)
	out := newPyObj()
	out.Set("relations", relations)
	out.Set("inviters", inviters)
	out.Set("paid_invitees", paidInvitees)
	out.Set("conversion_rate", conv)
	out.Set("rebate", rebate)
	out.Set("trial_grants", trialGrants)
	out.Set("rebate_config", cfgSnap)
	out.Set("trial_policy", policy)
	out.Set("burst_alerts", alerts)
	out.Set("burst_rule", "近 7 天单个邀请人拉新 ≥ 20 人")
	writeJSON(w, http.StatusOK, out)
}

// hAdminInviteRebates GET /api/admin/invite/rebates
func (s *Server) hAdminInviteRebates(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	status := r.URL.Query().Get("status")
	limit, ok := reqQueryInt(w, r, "limit", 100)
	if !ok {
		return
	}
	limit = clampInt64(limit, 1, 200)
	q := `SELECT id, inviter_id, invitee_id, source, source_ref,
	        paid_amount::text, rebate_amount::text, percent, status,
	        created_at, credited_at
	 FROM invite_rebate_accruals`
	args := []any{}
	if status == "pending" || status == "credited" {
		q += ` WHERE status = $1`
		args = append(args, status)
	}
	q += ` ORDER BY id DESC LIMIT ` + strconv.FormatInt(limit, 10)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	type acc struct {
		id, inviter, invitee  int64
		source                *string
		sourceRef             *string
		paid, rebate          string
		percent               *int64
		status                string
		createdAt, creditedAt *time.Time
	}
	accs := []acc{}
	ids := map[int64]bool{}
	for rows.Next() {
		var a acc
		if err := rows.Scan(&a.id, &a.inviter, &a.invitee, &a.source,
			&a.sourceRef, &a.paid, &a.rebate, &a.percent, &a.status,
			&a.createdAt, &a.creditedAt); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		accs = append(accs, a)
		ids[a.inviter] = true
		ids[a.invitee] = true
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	names := s.usernameMap(ctx, ids)
	items := []any{}
	for _, a := range accs {
		inviteeName, ok := names[a.invitee]
		if !ok {
			inviteeName = "未知"
		}
		dto := accrualDTO(a.id, a.inviter, a.invitee, inviteeName, a.source,
			a.sourceRef, a.paid, a.rebate, a.percent, a.status,
			a.createdAt, a.creditedAt)
		inviterName, ok := names[a.inviter]
		if !ok {
			inviterName = "未知"
		}
		dto.Set("inviter_username", inviterName)
		items = append(items, dto)
	}
	out := newPyObj()
	out.Set("total", int64(len(items)))
	out.Set("rebates", items)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 推广者汇总（invite_promoter.summary_rows） ----------

type promoterRow struct {
	UserID       int64
	Username     string
	Invited      int64
	PaidInvitees int64
	TotalPaid    string
	Credited     string
	Pending      string
	Total        string
	RatePercent  int64
	RateSource   string
	Override     *int64
	Disabled     bool
	Note         string
	UpdatedAt    *time.Time
	paidRat      *big.Rat
	totalRat     *big.Rat
}

func (s *Server) promoterSummaryRows(ctx context.Context) ([]*promoterRow, error) {
	invited := map[int64]int64{}
	rows, err := s.pool.Query(ctx,
		`SELECT inviter_id, count(*) FROM invitation_records GROUP BY inviter_id`)
	if err != nil {
		return nil, err
	}
	userSet := map[int64]bool{}
	for rows.Next() {
		var uid, n int64
		if err := rows.Scan(&uid, &n); err != nil {
			rows.Close()
			return nil, err
		}
		invited[uid] = n
		userSet[uid] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	paidInv := map[int64]int64{}
	rows, err = s.pool.Query(ctx,
		`SELECT r.inviter_id, count(DISTINCT r.invitee_id)
		 FROM invitation_records r JOIN subscription_orders o
		   ON o.user_id = r.invitee_id AND o.status = 'paid'
		 GROUP BY r.inviter_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var uid, n int64
		if err := rows.Scan(&uid, &n); err != nil {
			rows.Close()
			return nil, err
		}
		paidInv[uid] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type accAgg struct {
		paid     *big.Rat
		credited string
		pending  string
	}
	aggs := map[int64]*accAgg{}
	rows, err = s.pool.Query(ctx,
		`SELECT inviter_id, status, coalesce(sum(paid_amount),0)::text,
		        coalesce(sum(rebate_amount),0)::text
		 FROM invite_rebate_accruals
		 WHERE status IN ('pending','credited') GROUP BY inviter_id, status`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var uid int64
		var st, paidSum, rebateSum string
		if err := rows.Scan(&uid, &st, &paidSum, &rebateSum); err != nil {
			rows.Close()
			return nil, err
		}
		a := aggs[uid]
		if a == nil {
			a = &accAgg{paid: new(big.Rat)}
			aggs[uid] = a
		}
		a.paid.Add(a.paid, mustRat(decMoney2(paidSum)))
		if st == "credited" {
			a.credited = decMoney2(rebateSum)
		} else {
			a.pending = decMoney2(rebateSum)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type profile struct {
		override  *int64
		disabled  bool
		note      *string
		updatedAt *time.Time
	}
	profiles := map[int64]*profile{}
	rows, err = s.pool.Query(ctx,
		`SELECT user_id, rebate_percent_override, is_disabled, note, updated_at
		 FROM invite_promoter_profiles`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p profile
		var uid int64
		if err := rows.Scan(&uid, &p.override, &p.disabled, &p.note,
			&p.updatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		profiles[uid] = &p
		userSet[uid] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	names := s.usernameMap(ctx, userSet)
	snap := s.rebateConfigSnapshot(ctx)
	globalPercent, _ := func() (int64, bool) {
		v, ok := snap.Get("percent")
		if !ok {
			return 5, false
		}
		n, isInt := v.(int64)
		return n, isInt
	}()
	out := []*promoterRow{}
	for uid := range userSet {
		name, ok := names[uid]
		if !ok {
			name = "未知"
		}
		a := aggs[uid]
		paidStr, credStr, pendStr := "0.00", "0.00", "0.00"
		var paidRat *big.Rat
		if a != nil {
			paidRat = a.paid
			paidStr = ratFormat(a.paid, 2)
			if a.credited != "" {
				credStr = a.credited
			}
			if a.pending != "" {
				pendStr = a.pending
			}
		} else {
			paidRat = new(big.Rat)
		}
		totalRat := new(big.Rat).Add(mustRat(credStr), mustRat(pendStr))
		pr := &promoterRow{
			UserID: uid, Username: name, Invited: invited[uid],
			PaidInvitees: paidInv[uid], TotalPaid: paidStr,
			Credited: credStr, Pending: pendStr,
			Total: ratFormat(totalRat, 2), paidRat: paidRat, totalRat: totalRat,
		}
		if p := profiles[uid]; p != nil {
			pr.Override = p.override
			pr.Disabled = p.disabled
			if p.note != nil {
				pr.Note = *p.note
			}
			pr.UpdatedAt = p.updatedAt
		}
		if pr.Override != nil {
			pr.RatePercent = clampInt64(*pr.Override, 0, 100)
			pr.RateSource = "promoter"
		} else {
			pr.RatePercent = globalPercent
			pr.RateSource = "global"
		}
		out = append(out, pr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UserID < out[j].UserID })
	return out, nil
}

func promoterDTO(p *promoterRow, mode string) *PyObj {
	o := newPyObj()
	o.Set("user_id", p.UserID)
	o.Set("username", p.Username)
	o.Set("invited_count", p.Invited)
	o.Set("paid_invitees", p.PaidInvitees)
	o.Set("total_paid", p.TotalPaid)
	o.Set("rebate_credited", p.Credited)
	o.Set("rebate_pending", p.Pending)
	o.Set("rebate_total", p.Total)
	o.Set("rate_percent", p.RatePercent)
	o.Set("rate_source", p.RateSource)
	o.Set("rate_mode", mode)
	o.Set("rebate_percent_override", intPtrOrNil(p.Override))
	o.Set("is_disabled", p.Disabled)
	o.Set("note", p.Note)
	o.Set("updated_at", pyISOPtr(p.UpdatedAt))
	return o
}

func sortPromoters(rows []*promoterRow, sortKey, order string) {
	key := sortKey
	if key != "total_paid" && key != "rebate_total" && key != "invited_count" &&
		key != "paid_invitees" {
		key = "total_paid"
	}
	reverse := order != "asc"
	sort.SliceStable(rows, func(i, j int) bool {
		var cmp int
		switch key {
		case "total_paid":
			cmp = rows[i].paidRat.Cmp(rows[j].paidRat)
		case "rebate_total":
			cmp = rows[i].totalRat.Cmp(rows[j].totalRat)
		case "invited_count":
			cmp = int(rows[i].Invited - rows[j].Invited)
		default:
			cmp = int(rows[i].PaidInvitees - rows[j].PaidInvitees)
		}
		if reverse {
			return cmp > 0
		}
		return cmp < 0
	})
}

// hAdminInvitePromoters GET /api/admin/invite/promoters
func (s *Server) hAdminInvitePromoters(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	page, ok := reqQueryInt(w, r, "page", 1)
	if !ok {
		return
	}
	pageSize, ok := reqQueryInt(w, r, "page_size", 20)
	if !ok {
		return
	}
	rows, err := s.promoterSummaryRows(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	search := strings.ToLower(strings.TrimSpace(q.Get("search")))
	if search != "" {
		filtered := rows[:0]
		for _, p := range rows {
			if strings.Contains(strings.ToLower(p.Username), search) {
				filtered = append(filtered, p)
			}
		}
		rows = filtered
	}
	sortPromoters(rows, q.Get("sort"), q.Get("order"))
	total := int64(len(rows))
	pageOut := maxInt64(page, 1)
	sizeOut := clampInt64(pageSize, 1, 200)
	start := (pageOut - 1) * sizeOut
	var pageRows []*promoterRow
	if start < int64(len(rows)) {
		end := start + sizeOut
		if end > int64(len(rows)) {
			end = int64(len(rows))
		}
		pageRows = rows[start:end]
	}
	snap := s.rebateConfigSnapshot(ctx)
	items := []any{}
	for _, p := range pageRows {
		items = append(items, promoterDTO(p, func() string {
			v, _ := snap.Get("mode")
			m, _ := v.(string)
			return m
		}()))
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("page", pageOut)
	out.Set("page_size", sizeOut)
	out.Set("promoters", items)
	writeJSON(w, http.StatusOK, out)
}

// hAdminInvitePromotersExport GET /api/admin/invite/promoters/export
func (s *Server) hAdminInvitePromotersExport(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	rows, err := s.promoterSummaryRows(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	search := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("search")))
	if search != "" {
		filtered := rows[:0]
		for _, p := range rows {
			if strings.Contains(strings.ToLower(p.Username), search) {
				filtered = append(filtered, p)
			}
		}
		rows = filtered
	}
	sortPromoters(rows, r.URL.Query().Get("sort"), r.URL.Query().Get("order"))
	var buf bytes.Buffer
	buf.WriteString("\ufeff")
	cw := csv.NewWriter(&buf)
	cw.UseCRLF = true
	_ = cw.Write([]string{"推广者ID", "用户名", "邀请人数", "付费人数",
		"累计付费（美元）", "返利已入账（美元）", "返利待入账（美元）",
		"返利合计（美元）", "生效费率（%）", "费率来源", "状态", "备注"})
	for _, p := range rows {
		source := "全局"
		if p.RateSource == "promoter" {
			source = "专属"
		}
		status := "正常"
		if p.Disabled {
			status = "已停用"
		}
		_ = cw.Write([]string{
			strconv.FormatInt(p.UserID, 10), p.Username,
			strconv.FormatInt(p.Invited, 10),
			strconv.FormatInt(p.PaidInvitees, 10),
			p.TotalPaid, p.Credited, p.Pending, p.Total,
			strconv.FormatInt(p.RatePercent, 10), source, status, p.Note,
		})
	}
	cw.Flush()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="invite-promoters.csv"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// hAdminInviteTrialCodes GET /api/admin/invite/trial-codes
func (s *Server) hAdminInviteTrialCodes(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	status := r.URL.Query().Get("status")
	limit, ok := reqQueryInt(w, r, "limit", 100)
	if !ok {
		return
	}
	limit = clampInt64(limit, 1, 200)
	now := time.Now()
	q := `SELECT ` + trialCodeCols + ` FROM invite_trial_codes`
	args := []any{}
	switch status {
	case "pending":
		q += ` WHERE status = 'pending' AND (expires_at IS NULL OR expires_at > $1)`
		args = append(args, now)
	case "used":
		q += ` WHERE status = 'used'`
	case "expired":
		q += ` WHERE (status = 'expired' OR (status = 'pending' AND expires_at <= $1))`
		args = append(args, now)
	}
	q += ` ORDER BY id DESC LIMIT ` + strconv.FormatInt(limit, 10)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	codes := []*trialCodeRow{}
	ids := map[int64]bool{}
	for rows.Next() {
		tc, err := scanTrialCode(rows)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		codes = append(codes, tc)
		ids[tc.CreatorID] = true
		if tc.UsedBy != nil {
			ids[*tc.UsedBy] = true
		}
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	names := s.usernameMap(ctx, ids)
	items := []any{}
	for _, tc := range codes {
		creatorName, ok := names[tc.CreatorID]
		var creatorPtr *string
		if ok {
			creatorPtr = &creatorName
		} else {
			unknown := "未知"
			creatorPtr = &unknown
		}
		var claimerPtr *string
		if tc.UsedBy != nil {
			if n, ok := names[*tc.UsedBy]; ok {
				claimerPtr = &n
			}
		}
		items = append(items, trialCodeDTO(tc, creatorPtr, claimerPtr, now))
	}
	out := newPyObj()
	out.Set("total", int64(len(items)))
	out.Set("codes", items)
	writeJSON(w, http.StatusOK, out)
}

// hAdminInviteTrialPolicy GET /api/admin/invite/trial-policy
func (s *Server) hAdminInviteTrialPolicy(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	policy := s.trialPolicyPayload(r.Context())
	out := newPyObj()
	out.Set("policy", policy)
	writeJSON(w, http.StatusOK, out)
}

// ==================== 福利配置（welfare_admin） ====================

var welfareConfigKeys = []struct{ key, def string }{
	{"recharge_ratio", "1.2"},
	{"recharge_quick_amounts", "5,10,20,50,100"},
	{"bot_group_ids", ""},
	{"bot_rate_limit_seconds", "3"},
	{"bot_group_rate_limit", "20"},
	{"bot_rankpush_enabled", "true"},
	{"bot_update_digest_enabled", "true"},
	{"bot_update_digest_interval_minutes", "30"},
	{"bot_update_digest_chat_id", ""},
	{"bot_playrank_enabled", "false"},
	{"bot_playrank_time", "21:30"},
	{"bot_playrank_top_n", "5"},
	{"bot_playrank_users_enabled", "true"},
	{"bot_playrank_series_enabled", "true"},
	{"bot_playrank_movies_enabled", "true"},
	{"bot_playrank_poster_enabled", "true"},
	{"tg_notify_store_arrival_enabled", "true"},
	{"tg_notify_transfer_done_enabled", "true"},
	{"tg_notify_new_request_enabled", "true"},
	{"tg_notify_merge_window_sec", "60"},
	{"tg_notify_group_arrival_enabled", "true"},
	{"bot_channel_guard_enabled", "true"},
	{"bot_channel_whitelist", ""},
	{"bot_leave_action", "none"},
}

// hAdminWelfareConfigGet GET /api/admin/welfare/config
func (s *Server) hAdminWelfareConfigGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	keys := make([]string, 0, len(welfareConfigKeys))
	for _, kd := range welfareConfigKeys {
		keys = append(keys, kd.key)
	}
	vals := map[string]*string{}
	rows, err := s.pool.Query(ctx,
		`SELECT key, value FROM system_configs WHERE key = ANY($1)`, keys)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var v *string
		if err := rows.Scan(&k, &v); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		vals[k] = v
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	for _, kd := range welfareConfigKeys {
		if v, ok := vals[kd.key]; ok {
			if v == nil {
				out.Set(kd.key, nil)
			} else {
				out.Set(kd.key, *v)
			}
		} else {
			out.Set(kd.key, kd.def)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// hAdminWelfareConfigPut PUT /api/admin/welfare/config
func (s *Server) hAdminWelfareConfigPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	keySet := map[string]bool{}
	for _, kd := range welfareConfigKeys {
		keySet[kd.key] = true
	}
	values := []bizcfg.KeyValue{}
	updated := []any{}
	for _, name := range body.Keys {
		if !keySet[name] {
			continue
		}
		v, _ := body.Get(name)
		values = append(values, bizcfg.KeyValue{Key: name, Value: nativeCfgValue(v)})
		updated = append(updated, name)
	}
	ctx := r.Context()
	if len(values) > 0 {
		if _, err := s.saveConfigTx(ctx, "welfare", values, nil); err != nil {
			writeConfigErr(w, err)
			return
		}
	}
	details := newPyObj()
	details.Set("updated", updated)
	s.adminAuditSys(ctx, r, admin.ID, "welfare_config_update", details)
	out := newPyObj()
	out.Set("success", true)
	out.Set("updated", updated)
	writeJSON(w, http.StatusOK, out)
}

// ==================== 到期提醒状态 ====================

func (s *Server) reminderThresholds(ctx context.Context) []int64 {
	raw := s.ecfgDirect(ctx, s.pool, "expiry_reminder_days", "")
	text := strings.TrimSpace(raw)
	if text == "" {
		return []int64{7, 3, 1}
	}
	days := []int64{}
	seen := map[int64]bool{}
	for _, part := range strings.Split(strings.ReplaceAll(text, "，", ","), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		v, perr := parsePyIntStrict(part)
		if perr != nil {
			continue
		}
		if v >= 1 && v <= 365 && !seen[v] {
			seen[v] = true
			days = append(days, v)
		}
	}
	if len(days) == 0 {
		return []int64{7, 3, 1}
	}
	sort.Slice(days, func(i, j int) bool { return days[i] > days[j] })
	return days
}

// collectDueCounts 对齐 reminders.collect_due 的两桶计数。
func (s *Server) collectDueCounts(ctx context.Context, now time.Time, thresholds []int64) (int64, int64, error) {
	maxT := thresholds[0]
	for _, t := range thresholds {
		if t > maxT {
			maxT = t
		}
	}
	horizon := now.Add(time.Duration(maxT) * 24 * time.Hour)
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, realm_id, end_date FROM user_subscriptions
		 WHERE status = 'active' AND end_date IS NOT NULL ORDER BY id ASC`)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	type sub struct {
		id, userID int64
		realmID    *int64
		end        time.Time
	}
	subs := []sub{}
	for rows.Next() {
		var sb sub
		if err := rows.Scan(&sb.id, &sb.userID, &sb.realmID, &sb.end); err != nil {
			return 0, 0, err
		}
		subs = append(subs, sb)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	// 接续：同 (user, realm) 的 active 且 end>now 订阅 id 集。
	liveRows, err := s.pool.Query(ctx,
		`SELECT id, user_id, realm_id FROM user_subscriptions
		 WHERE status = 'active' AND end_date > $1`, now)
	if err != nil {
		return 0, 0, err
	}
	live := map[string]map[int64]bool{}
	keyOf := func(uid int64, realm *int64) string {
		if realm == nil {
			return strconv.FormatInt(uid, 10) + "|null"
		}
		return strconv.FormatInt(uid, 10) + "|" + strconv.FormatInt(*realm, 10)
	}
	for liveRows.Next() {
		var id, uid int64
		var realm *int64
		if err := liveRows.Scan(&id, &uid, &realm); err != nil {
			liveRows.Close()
			return 0, 0, err
		}
		k := keyOf(uid, realm)
		if live[k] == nil {
			live[k] = map[int64]bool{}
		}
		live[k][id] = true
	}
	liveRows.Close()
	if err := liveRows.Err(); err != nil {
		return 0, 0, err
	}
	sent := map[int64]map[string]bool{}
	sentRows, err := s.pool.Query(ctx,
		`SELECT subscription_id, kind FROM subscription_reminders`)
	if err != nil {
		return 0, 0, err
	}
	for sentRows.Next() {
		var sid int64
		var kind string
		if err := sentRows.Scan(&sid, &kind); err != nil {
			sentRows.Close()
			return 0, 0, err
		}
		if sent[sid] == nil {
			sent[sid] = map[string]bool{}
		}
		sent[sid][kind] = true
	}
	sentRows.Close()
	if err := sentRows.Err(); err != nil {
		return 0, 0, err
	}
	asc := append([]int64{}, thresholds...)
	sort.Slice(asc, func(i, j int) bool { return asc[i] < asc[j] })
	var nRemind, nExpired int64
	for _, sb := range subs {
		others := false
		for id := range live[keyOf(sb.userID, sb.realmID)] {
			if id != sb.id {
				others = true
				break
			}
		}
		if others {
			continue
		}
		secondsLeft := sb.end.Sub(now).Seconds()
		kinds := sent[sb.id]
		if secondsLeft <= 0 {
			if !kinds["expired"] {
				nExpired++
			}
			continue
		}
		if sb.end.After(horizon) {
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
			nRemind++
		}
	}
	return nRemind, nExpired, nil
}

// hAdminExpiryReminders GET /api/admin/economy/expiry-reminders
func (s *Server) hAdminExpiryReminders(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	raw := s.ecfgDirect(ctx, s.pool, "expiry_reminder_enabled", "")
	enabled := true
	if strings.TrimSpace(raw) != "" {
		enabled = strings.ToLower(strings.TrimSpace(raw)) == "true"
	}
	thresholds := s.reminderThresholds(ctx)
	var pendingReminders, pendingExpired int64
	if enabled {
		nr, ne, err := s.collectDueCounts(ctx, time.Now(), thresholds)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		pendingReminders, pendingExpired = nr, ne
	}
	var totalSent int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM subscription_reminders`).Scan(&totalSent); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, kind, sent_at FROM subscription_reminders
		 ORDER BY sent_at DESC LIMIT 10`)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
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
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		recs = append(recs, rc)
		ids[rc.userID] = true
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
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
	out.Set("interval_seconds", int64(envIntOr("REMINDER_INTERVAL", 3600, 300)))
	out.Set("pending_reminders", pendingReminders)
	out.Set("pending_expired", pendingExpired)
	out.Set("total_sent", totalSent)
	out.Set("recent", recent)
	writeJSON(w, http.StatusOK, out)
}

// ==================== 追剧订阅 ====================

// hAdminSeriesFollows GET /api/admin/series-follows
func (s *Server) hAdminSeriesFollows(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	status := q.Get("status")
	if status != "" && status != "active" && status != "cancelled" {
		writeDetail(w, http.StatusBadRequest, "status 只支持 active / cancelled")
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 50, -1<<62, 1<<62)
	if !ok {
		return
	}
	offset, ok := queryIntBounded(w, r, "offset", 0, -1<<62, 1<<62)
	if !ok {
		return
	}
	limit, offset = paginationClamp(limit, offset)
	userID, ok := reqQueryInt(w, r, "user_id", 0)
	if !ok {
		return
	}
	hasUser := q.Get("user_id") != ""
	where := []string{}
	args := []any{}
	if status != "" {
		args = append(args, status)
		where = append(where, "status = $"+strconv.Itoa(len(args)))
	}
	if hasUser && userID != 0 {
		args = append(args, userID)
		where = append(where, "user_id = $"+strconv.Itoa(len(args)))
	}
	if kw := strings.TrimSpace(q.Get("q")); kw != "" {
		pat := "%" + kw + "%"
		args = append(args, pat)
		n := len(args)
		where = append(where,
			"(user_id IN (SELECT id FROM web_users WHERE username LIKE $"+strconv.Itoa(n)+")"+
				" OR series_item_id IN (SELECT id FROM emby_items WHERE name LIKE $"+strconv.Itoa(n)+"))")
	}
	wc := ""
	if len(where) > 0 {
		wc = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_series_follows`+wc, args...).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, series_item_id, status, created_at, updated_at
		 FROM emby_series_follows`+wc+`
		 ORDER BY created_at DESC, id DESC LIMIT $`+
			strconv.Itoa(len(args)+1)+` OFFSET $`+strconv.Itoa(len(args)+2),
		append(args, limit, offset)...)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	type follow struct {
		id, userID, itemID   int64
		status               string
		createdAt, updatedAt *time.Time
	}
	follows := []follow{}
	userIDs := map[int64]bool{}
	itemIDs := map[int64]bool{}
	for rows.Next() {
		var f follow
		if err := rows.Scan(&f.id, &f.userID, &f.itemID, &f.status,
			&f.createdAt, &f.updatedAt); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		follows = append(follows, f)
		userIDs[f.userID] = true
		itemIDs[f.itemID] = true
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	names := s.usernameMap(ctx, userIDs)
	type itemInfo struct {
		name string
		year *int64
	}
	items := map[int64]itemInfo{}
	if len(itemIDs) > 0 {
		ids := make([]int64, 0, len(itemIDs))
		for id := range itemIDs {
			ids = append(ids, id)
		}
		irows, err := s.pool.Query(ctx,
			`SELECT id, name, production_year FROM emby_items WHERE id = ANY($1)`, ids)
		if err == nil {
			defer irows.Close()
			for irows.Next() {
				var id int64
				var nm *string
				var yr *int64
				if err := irows.Scan(&id, &nm, &yr); err == nil {
					ii := itemInfo{year: yr}
					if nm != nil {
						ii.name = *nm
					}
					items[id] = ii
				}
			}
		}
	}
	outItems := []any{}
	for _, f := range follows {
		o := newPyObj()
		o.Set("id", f.id)
		o.Set("user_id", f.userID)
		o.Set("username", names[f.userID])
		o.Set("series_item_id", f.itemID)
		ii := items[f.itemID]
		o.Set("series_name", ii.name)
		o.Set("series_year", intPtrOrNil(ii.year))
		o.Set("status", f.status)
		o.Set("created_at", pyISOPtr(f.createdAt))
		o.Set("updated_at", pyISOPtr(f.updatedAt))
		outItems = append(outItems, o)
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("items", outItems)
	writeJSON(w, http.StatusOK, out)
}

// ==================== 管理端团队读面 ====================

// hAdminTeamsConfig GET /api/admin/teams/config
func (s *Server) hAdminTeamsConfig(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	cfg := s.teamConfigPayload(r.Context())
	out := newPyObj()
	out.Set("config", cfg)
	writeJSON(w, http.StatusOK, out)
}

// hAdminTeamsList GET /api/admin/teams
func (s *Server) hAdminTeamsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	limit, ok := queryIntBounded(w, r, "limit", 50, -1<<62, 1<<62)
	if !ok {
		return
	}
	offset, ok := queryIntBounded(w, r, "offset", 0, -1<<62, 1<<62)
	if !ok {
		return
	}
	limit, offset = paginationClamp(limit, offset)
	q := r.URL.Query()
	where := []string{}
	args := []any{}
	if st := q.Get("status"); st != "" {
		args = append(args, st)
		where = append(where, "t.status = $"+strconv.Itoa(len(args)))
	}
	from := "teams t"
	if raw := q.Get("q"); raw != "" {
		from += " JOIN web_users u ON u.id = t.owner_id"
		args = append(args, "%"+strings.TrimSpace(raw)+"%")
		n := strconv.Itoa(len(args))
		where = append(where, "(t.name ILIKE $"+n+" OR u.username ILIKE $"+n+")")
	}
	wc := ""
	if len(where) > 0 {
		wc = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM `+from+wc, args...).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT t.id, t.name, t.owner_id, t.status, t.plan_line,
		        t.plan_traffic_gb, t.plan_traffic_bytes, t.plan_member_limit,
		        t.plan_streams, t.plan_price_fen, t.plan_started_at,
		        t.plan_expires_at, t.plan_period_anchor_day, t.created_at
		 FROM `+from+wc+
			` ORDER BY t.id DESC LIMIT $`+strconv.Itoa(len(args)+1)+
			` OFFSET $`+strconv.Itoa(len(args)+2),
		append(args, limit, offset)...)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	teams := []*teamRow{}
	for rows.Next() {
		t, err := scanTeam(rows)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		teams = append(teams, t)
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	items := []any{}
	for _, t := range teams {
		p, err := s.teamPayload(ctx, t)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		items = append(items, p)
	}
	out := newPyObj()
	out.Set("items", items)
	out.Set("total", total)
	out.Set("limit", limit)
	out.Set("offset", offset)
	writeJSON(w, http.StatusOK, out)
}

// hAdminTeamDetail GET /api/admin/teams/{team_id}
func (s *Server) hAdminTeamDetail(w http.ResponseWriter, r *http.Request, p map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	teamID, err := strconv.ParseInt(p["team_id"], 10, 64)
	if err != nil {
		validationError(w, "int_parsing", []any{"path", "team_id"},
			"Input should be a valid integer, unable to parse string as an integer", nil, "")
		return
	}
	t, err := s.teamByID(ctx, teamID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if t == nil {
		writeDetail(w, http.StatusNotFound, "团队不存在")
		return
	}
	payload, err := s.teamPayload(ctx, t)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	mrows, err := s.pool.Query(ctx,
		`SELECT id, team_id, user_id, role, joined_at FROM team_members
		 WHERE team_id = $1 ORDER BY id ASC`, t.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer mrows.Close()
	members := []*teamMemberRow{}
	for mrows.Next() {
		m := &teamMemberRow{}
		var role *string
		if err := mrows.Scan(&m.ID, &m.TeamID, &m.UserID, &role,
			&m.JoinedAt); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		if role != nil {
			m.Role = *role
		}
		members = append(members, m)
	}
	if err := mrows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	now := shanghaiNowNaive()
	memberItems := []any{}
	for _, m := range members {
		mp, err := s.memberPayload(ctx, t, m, now)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		memberItems = append(memberItems, mp)
	}
	orows, err := s.pool.Query(ctx,
		`SELECT order_id, team_id, line, traffic_gb, months, streams,
		        list_price_fen, credit_fen, amount_fen, status, created_at
		 FROM team_orders WHERE team_id = $1 ORDER BY id DESC`, t.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer orows.Close()
	orderItems := []any{}
	for orows.Next() {
		var orderID string
		var teamID *int64
		var line, status *string
		var gb, months, streams, listFen, creditFen, amountFen *int64
		var createdAt *time.Time
		if err := orows.Scan(&orderID, &teamID, &line, &gb, &months,
			&streams, &listFen, &creditFen, &amountFen, &status,
			&createdAt); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		orderItems = append(orderItems, teamOrderPayload(orderID, teamID,
			line, gb, months, streams, listFen, creditFen, amountFen,
			status, createdAt))
	}
	if err := orows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("team", payload)
	out.Set("members", memberItems)
	out.Set("orders", orderItems)
	writeJSON(w, http.StatusOK, out)
}

// ==================== 管理端代理读面 ====================

func (s *Server) adminAgentDTO(ctx context.Context, a *agentRow) (*PyObj, error) {
	level, err := s.agentLevelByID(ctx, a.LevelID)
	if err != nil {
		return nil, err
	}
	names := s.usernameMap(ctx, map[int64]bool{a.UserID: true})
	o := newPyObj()
	o.Set("id", a.ID)
	o.Set("user_id", a.UserID)
	o.Set("username", names[a.UserID])
	o.Set("level_id", intPtrOrNil(a.LevelID))
	levelName := ""
	var rate float64
	if level != nil {
		levelName = level.Name
		rate = decFloat(level.DiscountRate)
	}
	o.Set("level_name", levelName)
	o.Set("discount_rate", rate)
	o.Set("balance", decMoneyFloat(a.Balance))
	o.Set("is_active", a.IsActive)
	note := ""
	if a.Note != nil {
		note = *a.Note
	}
	o.Set("note", note)
	o.Set("created_at", pyISOPtr(a.CreatedAt))
	summary, err := s.agentSummary(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	for _, k := range summary.Keys {
		v, _ := summary.Get(k)
		o.Set(k, v)
	}
	return o, nil
}

func (s *Server) adminAgentOr404(w http.ResponseWriter, ctx context.Context, agentID int64) (*agentRow, bool) {
	a, err := scanAgent(s.pool.QueryRow(ctx,
		`SELECT `+agentCols+` FROM agents WHERE id = $1`, agentID))
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "代理不存在")
		return nil, false
	}
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return nil, false
	}
	return a, true
}

func agentAdminPage(w http.ResponseWriter, r *http.Request) (int64, int64, bool) {
	limit, ok := queryIntBounded(w, r, "limit", 50, -1<<62, 1<<62)
	if !ok {
		return 0, 0, false
	}
	offset, ok := queryIntBounded(w, r, "offset", 0, -1<<62, 1<<62)
	if !ok {
		return 0, 0, false
	}
	limit, offset = paginationClamp(limit, offset)
	return limit, offset, true
}

func parseAgentPathID(w http.ResponseWriter, p map[string]string) (int64, bool) {
	id, err := strconv.ParseInt(p["agent_id"], 10, 64)
	if err != nil {
		validationError(w, "int_parsing", []any{"path", "agent_id"},
			"Input should be a valid integer, unable to parse string as an integer", nil, "")
		return 0, false
	}
	return id, true
}

// hAdminAgentLevels GET /api/admin/agents/levels
func (s *Server) hAdminAgentLevels(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx,
		`SELECT `+agentLevelCols+` FROM agent_levels ORDER BY sort_order, id`)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		l, err := scanAgentLevel(rows)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		var count int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM agents WHERE level_id = $1`, l.ID).Scan(&count); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		o := newPyObj()
		o.Set("id", l.ID)
		o.Set("name", l.Name)
		o.Set("discount_rate", decFloat(l.DiscountRate))
		var so int64
		if l.SortOrder != nil {
			so = *l.SortOrder
		}
		o.Set("sort_order", so)
		o.Set("is_active", l.IsActive)
		o.Set("agent_count", count)
		o.Set("created_at", pyISOPtr(l.CreatedAt))
		items = append(items, o)
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("levels", items)
	writeJSON(w, http.StatusOK, out)
}

// hAdminAgentsList GET /api/admin/agents
func (s *Server) hAdminAgentsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	limit, offset, ok := agentAdminPage(w, r)
	if !ok {
		return
	}
	var total int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM agents`).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+agentCols+` FROM agents ORDER BY id DESC LIMIT $1 OFFSET $2`,
		limit, offset)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	agents := []*agentRow{}
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	items := []any{}
	for _, a := range agents {
		dto, err := s.adminAgentDTO(ctx, a)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		items = append(items, dto)
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("agents", items)
	writeJSON(w, http.StatusOK, out)
}

// hAdminAgentLedger GET /api/admin/agents/{agent_id}/ledger
func (s *Server) hAdminAgentLedger(w http.ResponseWriter, r *http.Request, p map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	agentID, ok := parseAgentPathID(w, p)
	if !ok {
		return
	}
	if _, ok := s.adminAgentOr404(w, ctx, agentID); !ok {
		return
	}
	limit, offset, ok := agentAdminPage(w, r)
	if !ok {
		return
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_balance_logs WHERE agent_id = $1`, agentID).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, agent_id, kind, amount::text, balance_after::text,
		        note, ref_id, created_at
		 FROM agent_balance_logs WHERE agent_id = $1
		 ORDER BY id DESC LIMIT $2 OFFSET $3`, agentID, limit, offset)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id, aid int64
		var kind, amount, balanceAfter string
		var note *string
		var refID *int64
		var createdAt *time.Time
		if err := rows.Scan(&id, &aid, &kind, &amount, &balanceAfter,
			&note, &refID, &createdAt); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		items = append(items, agentLogDTO(id, aid, kind, amount,
			balanceAfter, note, refID, createdAt))
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("logs", items)
	writeJSON(w, http.StatusOK, out)
}

// hAdminAgentPurchases GET /api/admin/agents/{agent_id}/purchases
func (s *Server) hAdminAgentPurchases(w http.ResponseWriter, r *http.Request, p map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	agentID, ok := parseAgentPathID(w, p)
	if !ok {
		return
	}
	if _, ok := s.adminAgentOr404(w, ctx, agentID); !ok {
		return
	}
	limit, offset, ok := agentAdminPage(w, r)
	if !ok {
		return
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_purchases WHERE agent_id = $1`, agentID).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, agent_id, plan_id, plan_name, realm_id, code_type,
		        quantity, face_value::text, discount_rate::text,
		        unit_cost::text, total_cost::text, created_at
		 FROM agent_purchases WHERE agent_id = $1
		 ORDER BY id DESC LIMIT $2 OFFSET $3`, agentID, limit, offset)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id, aid int64
		var planID, realmID, codeType, quantity *int64
		var planName *string
		var face, rate, unit, totalCost string
		var createdAt *time.Time
		if err := rows.Scan(&id, &aid, &planID, &planName, &realmID,
			&codeType, &quantity, &face, &rate, &unit, &totalCost,
			&createdAt); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		items = append(items, agentPurchaseDTO(id, aid, planID, planName,
			realmID, codeType, quantity, face, rate, unit, totalCost, createdAt))
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("purchases", items)
	writeJSON(w, http.StatusOK, out)
}

// agentSalesPage 共用：某代理或全站销售分页。
func (s *Server) agentSalesPage(w http.ResponseWriter, r *http.Request, agentID *int64) {
	ctx := r.Context()
	limit, offset, ok := agentAdminPage(w, r)
	if !ok {
		return
	}
	where := ""
	args := []any{}
	if agentID != nil {
		where = " WHERE agent_id = $1"
		args = append(args, *agentID)
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_sales`+where, args...).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+agentSaleCols+` FROM agent_sales`+where+
			` ORDER BY id DESC LIMIT $`+strconv.Itoa(len(args)+1)+
			` OFFSET $`+strconv.Itoa(len(args)+2),
		append(args, limit, offset)...)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	sales := []*agentSaleRow{}
	for rows.Next() {
		sl, err := scanAgentSale(rows)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		sales = append(sales, sl)
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	dtos := s.agentSaleDTOs(ctx, sales)
	items := []any{}
	items = append(items, dtos...)
	out := newPyObj()
	out.Set("total", total)
	out.Set("sales", items)
	writeJSON(w, http.StatusOK, out)
}

// hAdminAgentSales GET /api/admin/agents/{agent_id}/sales
func (s *Server) hAdminAgentSales(w http.ResponseWriter, r *http.Request, p map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	agentID, ok := parseAgentPathID(w, p)
	if !ok {
		return
	}
	if _, ok := s.adminAgentOr404(w, r.Context(), agentID); !ok {
		return
	}
	s.agentSalesPage(w, r, &agentID)
}

// hAdminAgentSalesAll GET /api/admin/agents/sales/all
func (s *Server) hAdminAgentSalesAll(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	s.agentSalesPage(w, r, nil)
}

// hAdminAgentOverview GET /api/admin/agents/overview/stats
func (s *Server) hAdminAgentOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	var agentCount, purchaseQty int64
	var purchaseCost, salesFace, salesCost, topped, poolSum string
	var salesCount int64
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agents WHERE is_active IS TRUE`).Scan(&agentCount)
	if err == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT coalesce(sum(quantity),0),
			        coalesce(sum(total_cost),0)::text FROM agent_purchases`).
			Scan(&purchaseQty, &purchaseCost)
	}
	if err == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT count(*), coalesce(sum(face_value),0)::text,
			        coalesce(sum(unit_cost),0)::text FROM agent_sales`).
			Scan(&salesCount, &salesFace, &salesCost)
	}
	if err == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT coalesce(sum(amount),0)::text FROM agent_balance_logs
			 WHERE kind = 'admin_adjust' AND amount > 0`).Scan(&topped)
	}
	if err == nil {
		err = s.pool.QueryRow(ctx,
			`SELECT coalesce(sum(balance),0)::text FROM agents`).Scan(&poolSum)
	}
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	daily, monthly, err := s.salesBuckets(ctx, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("agent_count", agentCount)
	out.Set("purchase_quantity", purchaseQty)
	out.Set("purchase_cost_total", decMoneyFloat(purchaseCost))
	out.Set("sales_count", salesCount)
	out.Set("sales_face_total", decMoneyFloat(salesFace))
	out.Set("sales_cost_total", decMoneyFloat(salesCost))
	out.Set("topped_up_total", decMoneyFloat(topped))
	out.Set("balance_pool_total", decMoneyFloat(poolSum))
	out.Set("daily", daily)
	out.Set("monthly", monthly)
	writeJSON(w, http.StatusOK, out)
}

var _ = pgx.ErrNoRows
