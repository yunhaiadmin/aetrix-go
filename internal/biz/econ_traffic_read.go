package biz

import (
	"context"
	"net/http"
	"strings"
	"time"
)

// 本文件是流量读面（api/traffic.py GET + traffic_quota.py 汇总口径）。

// ---------- 流量（traffic_quota.py） ----------

// trafficConfigInt 对齐 traffic_quota._config_int：热读、>0 才认。
func (s *Server) trafficConfigInt(ctx context.Context, key string) *int64 {
	raw := s.ecfg(ctx, key, "")
	n, err := parsePyIntStrict(raw)
	if err != nil || n <= 0 {
		return nil
	}
	return &n
}

// periodBounds 对齐 traffic_quota.period_bounds（锚点日逐月滚动、
// 钳月末）。入出均为日期（零点墙钟）。
func periodBounds(anchorDay int, ref time.Time) (time.Time, time.Time) {
	anchorInMonth := func(year int, month time.Month) time.Time {
		last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
		d := anchorDay
		if d > last {
			d = last
		}
		return time.Date(year, month, d, 0, 0, 0, 0, time.UTC)
	}
	cur := anchorInMonth(ref.Year(), ref.Month())
	if cur.After(ref) {
		year, month := ref.Year(), ref.Month()-1
		if month == 0 {
			year, month = year-1, time.December
		}
		cur = anchorInMonth(year, month)
	}
	year, month := cur.Year(), cur.Month()+1
	if month == 13 {
		year, month = year+1, time.January
	}
	return cur, anchorInMonth(year, month)
}

// currentPeriod 对齐 traffic_quota.current_period：回 (start, end)。
func (s *Server) currentPeriod(ctx context.Context, userID int64, now time.Time) (time.Time, time.Time, error) {
	sub, err := s.activeSubscription(ctx, s.pool, userID, 0)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	anchor := 1
	if sub != nil && sub.StartDate != nil {
		anchor = sub.StartDate.Day()
	}
	ref := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	start, end := periodBounds(anchor, ref)
	return start, end, nil
}

// quotaBytesFor 对齐 traffic_quota.quota_bytes_for。
func (s *Server) quotaBytesFor(ctx context.Context, user *fullUser) (*int64, error) {
	effID := s.effectiveUserID(ctx, s.pool, user)
	declared, err := s.userEntitlement(ctx, s.pool, effID, "monthly_traffic_bytes")
	if err != nil {
		return nil, err
	}
	if declared != nil {
		return declared, nil
	}
	return s.trafficConfigInt(ctx, "traffic_default_monthly_bytes"), nil
}

// trafficDailySums 汇总某用户在 [start, end) 的日账三项。
func (s *Server) trafficDailySums(ctx context.Context, userIDs []int64,
	start, end time.Time) (relay, local, plays int64, err error) {
	if len(userIDs) == 0 {
		return 0, 0, 0, nil
	}
	err = s.pool.QueryRow(ctx,
		`SELECT coalesce(sum(relay_bytes), 0), coalesce(sum(local_bytes), 0),
		        coalesce(sum(direct_plays), 0)
		 FROM user_traffic_usage_daily
		 WHERE user_id = ANY($1) AND day >= $2 AND day < $3`,
		userIDs, start.Format("2006-01-02"), end.Format("2006-01-02")).
		Scan(&relay, &local, &plays)
	return relay, local, plays, err
}

// periodCreditBytes 对齐 traffic_quota.period_credit_bytes。
func (s *Server) periodCreditBytes(ctx context.Context, userID int64, periodStart time.Time) (int64, error) {
	var total int64
	err := s.pool.QueryRow(ctx,
		`SELECT coalesce(sum(bytes_credited), 0) FROM user_traffic_exchange_logs
		 WHERE user_id = $1 AND period_start = $2`,
		userID, periodStart.Format("2006-01-02")).Scan(&total)
	return total, err
}

// usageSummaryObj 组装 usage_summary 的两口径共用形状。
func usageSummaryObj(enabled bool, quota *int64, used, gross, relay, local,
	plays, credit, creditApplied int64, start, end time.Time) *PyObj {
	o := newPyObj()
	o.Set("enabled", enabled)
	o.Set("quota_bytes", intPtrOrNil(quota))
	o.Set("used_bytes", used)
	o.Set("gross_used_bytes", gross)
	o.Set("relay_bytes", relay)
	o.Set("local_bytes", local)
	o.Set("direct_plays", plays)
	o.Set("credit_bytes", credit)
	o.Set("credit_applied_bytes", creditApplied)
	var remaining any
	if enabled && quota != nil {
		r := *quota - used
		if r < 0 {
			r = 0
		}
		remaining = r
	}
	o.Set("remaining_bytes", remaining)
	usedPct := 0.0
	if enabled && quota != nil && *quota != 0 {
		usedPct = pyRoundN(float64(used)*100.0/float64(*quota), 1)
	}
	o.Set("used_pct", usedPct)
	exhausted := false
	if enabled && quota != nil && used >= *quota {
		exhausted = true
	}
	o.Set("exhausted", exhausted)
	o.Set("period_start", start.Format("2006-01-02"))
	o.Set("period_end", end.Format("2006-01-02"))
	o.Set("reset_date", end.Format("2006-01-02"))
	return o
}

// trafficUsageSummary 对齐 traffic_quota.usage_summary。
func (s *Server) trafficUsageSummary(ctx context.Context, user *fullUser, now time.Time) (*PyObj, error) {
	// 团队池口径优先（资格判定走 S6 本地口径，见 econ_teams.go）。
	team, err := s.econPlayEligibleTeam(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if team != nil {
		start, end := teamPeriodOf(team, now)
		poolIDs, err := s.teamPoolUserIDs(ctx, team.ID)
		if err != nil {
			return nil, err
		}
		relay, local, plays, err := s.trafficDailySums(ctx, poolIDs, start, end)
		if err != nil {
			return nil, err
		}
		used := relay + local
		return usageSummaryObj(team.PlanTrafficBytes != nil,
			team.PlanTrafficBytes, used, used, relay, local, plays,
			0, 0, start, end), nil
	}
	effID := s.effectiveUserID(ctx, s.pool, user)
	quota, err := s.quotaBytesFor(ctx, user)
	if err != nil {
		return nil, err
	}
	start, end, err := s.currentPeriod(ctx, effID, now)
	if err != nil {
		return nil, err
	}
	relay, local, plays, err := s.trafficDailySums(ctx, []int64{effID}, start, end)
	if err != nil {
		return nil, err
	}
	credit, err := s.periodCreditBytes(ctx, effID, start)
	if err != nil {
		return nil, err
	}
	gross := relay + local
	applied := credit
	if applied > gross {
		applied = gross
	}
	used := gross - applied
	return usageSummaryObj(quota != nil, quota, used, gross, relay, local,
		plays, credit, applied, start, end), nil
}

// exchangePackages 对齐 traffic_quota.exchange_packages。
func (s *Server) exchangePackages(ctx context.Context) []any {
	def := []any{
		exchangePackageObj("half", "半月包", 15, 50),
		exchangePackageObj("full", "整月包", 30, 100),
	}
	raw := s.ecfg(ctx, "traffic_exchange_packages", "")
	if strings.TrimSpace(raw) == "" {
		return def
	}
	v, jerr := ParsePyJSON([]byte(raw))
	if jerr != nil {
		return def
	}
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return def
	}
	seen := map[string]bool{}
	out := []any{}
	for _, item := range arr {
		obj, ok := item.(*PyObj)
		if !ok {
			return def
		}
		key := strings.TrimSpace(PyStr(obj.Vals["key"]))
		name := strings.TrimSpace(PyStr(obj.Vals["name"]))
		days, daysOK := strictJSONInt(obj.Vals["days"])
		pct, pctOK := strictJSONInt(obj.Vals["quota_percent"])
		if key == "" || seen[key] || name == "" || !daysOK || days < 1 || days > 365 ||
			!pctOK || pct < 1 || pct > 100 {
			return def
		}
		seen[key] = true
		out = append(out, exchangePackageObj(key, name, days, pct))
	}
	return out
}

func exchangePackageObj(key, name string, days, pct int64) *PyObj {
	o := newPyObj()
	o.Set("key", key)
	o.Set("name", name)
	o.Set("days", days)
	o.Set("quota_percent", pct)
	return o
}

// strictJSONInt 对齐 isinstance(x, int) and not bool 的 JSON 判定。
func strictJSONInt(v any) (int64, bool) {
	n, ok := v.(PyNum)
	if !ok {
		return 0, false
	}
	if strings.ContainsAny(n.Raw, ".eE") {
		return 0, false
	}
	return n.Int64()
}

// hTrafficGet GET /api/user/traffic
func (s *Server) hTrafficGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	full, err := s.fullUserByID(ctx, s.pool, u.ID)
	if err != nil || full == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	now := shanghaiNowNaive()
	summary, err := s.trafficUsageSummary(ctx, full, now)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	for _, k := range summary.Keys {
		out.Set(k, summary.Vals[k])
	}
	// exchange_rule_view（原始 user 口径，函数内做有效账号解析）。
	quota, err := s.quotaBytesFor(ctx, full)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	effID := s.effectiveUserID(ctx, s.pool, full)
	start, _, err := s.currentPeriod(ctx, effID, now)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	var credited int64
	if quota != nil && *quota != 0 {
		// exchange_rule_view 的 period_credit_bytes 用调用方传入
		// 的原始 user_id（不做有效账号解析——Python 现行口径）。
		credited, err = s.periodCreditBytes(ctx, u.ID, start)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
	}
	rule := newPyObj()
	rule.Set("packages", s.exchangePackages(ctx))
	rule.Set("quota_bytes", intPtrOrNil(quota))
	rule.Set("credited_bytes", credited)
	out.Set("exchange_rule", rule)
	cfg := s.walletConfig(ctx, s.pool)
	out.Set("balance_purchase_available", cfg.Enabled)
	var price int64
	if cfg.Enabled {
		price = cfg.TrafficPrice
	}
	out.Set("balance_price_per_100gb_fen", price)
	balance := "0.00"
	if cfg.Enabled {
		balance, err = s.walletBalance(ctx, s.pool, u.ID)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
	}
	out.Set("wallet_balance", balance)
	writeJSON(w, http.StatusOK, out)
}
