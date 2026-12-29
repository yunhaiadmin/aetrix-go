package biz

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件是 S6 的团队面（backend/teams.py + api/teams.py +
// api/admin_teams.py 的读端点与 preview 试算）。购买/成员写/
// 改名/管理端开通与配置 PUT 归 S7（PUT /teams/config 在规格
// §2B-2 明列为 S7 管理侧写，本片不迁、报告待 parent 定）。
//
// 注意：团队归属判定按 Python teams.get_user_team 现行口径本地
// 实现（团长行 status != 'dissolved'、id desc 首行）——biz 既有
// getUserTeam（S2）口径不同（id asc、无状态过滤），不在本片
// 改动范围，分歧登记见规格 §19。

type teamRow struct {
	ID                  int64
	Name                *string
	OwnerID             int64
	Status              string
	PlanLine            *string
	PlanTrafficGB       *int64
	PlanTrafficBytes    *int64
	PlanMemberLimit     *int64
	PlanStreams         *int64
	PlanPriceFen        *int64
	PlanStartedAt       *time.Time
	PlanExpiresAt       *time.Time
	PlanPeriodAnchorDay *int64
	CreatedAt           *time.Time
}

const teamCols = `id, name, owner_id, status, plan_line, plan_traffic_gb, plan_traffic_bytes, plan_member_limit, plan_streams, plan_price_fen, plan_started_at, plan_expires_at, plan_period_anchor_day, created_at`

func scanTeam(row interface{ Scan(...any) error }) (*teamRow, error) {
	t := &teamRow{}
	var status *string
	err := row.Scan(&t.ID, &t.Name, &t.OwnerID, &status, &t.PlanLine,
		&t.PlanTrafficGB, &t.PlanTrafficBytes, &t.PlanMemberLimit,
		&t.PlanStreams, &t.PlanPriceFen, &t.PlanStartedAt, &t.PlanExpiresAt,
		&t.PlanPeriodAnchorDay, &t.CreatedAt)
	if status != nil {
		t.Status = *status
	}
	return t, err
}

func (s *Server) teamByID(ctx context.Context, id int64) (*teamRow, error) {
	t, err := scanTeam(s.pool.QueryRow(ctx,
		`SELECT `+teamCols+` FROM teams WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return t, err
}

// econGetUserTeam 对齐 teams.get_user_team（本地口径）：先团长
// （未解散、id desc 首行），再成员行（团队未解散）。
func (s *Server) econGetUserTeam(ctx context.Context, userID int64) (*teamRow, string, error) {
	t, err := scanTeam(s.pool.QueryRow(ctx,
		`SELECT `+teamCols+` FROM teams
		 WHERE owner_id = $1 AND status != 'dissolved'
		 ORDER BY id DESC LIMIT 1`, userID))
	if err == nil && t != nil {
		return t, "owner", nil
	}
	if err != nil && err != pgx.ErrNoRows {
		return nil, "", err
	}
	var teamID *int64
	var role *string
	err = s.pool.QueryRow(ctx,
		`SELECT team_id, role FROM team_members WHERE user_id = $1`, userID).
		Scan(&teamID, &role)
	if err == pgx.ErrNoRows {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if teamID == nil {
		return nil, "", nil
	}
	team, err := s.teamByID(ctx, *teamID)
	if err != nil || team == nil {
		return nil, "", err
	}
	if team.Status == "dissolved" {
		return nil, "", nil
	}
	r := ""
	if role != nil {
		r = *role
	}
	return team, r, nil
}

// econPlayEligibleTeam 对齐 teams.play_eligible_team。
func (s *Server) econPlayEligibleTeam(ctx context.Context, userID int64) (*teamRow, error) {
	team, _, err := s.econGetUserTeam(ctx, userID)
	if err != nil || team == nil {
		return nil, err
	}
	if team.Status != "active" {
		return nil, nil
	}
	if team.PlanExpiresAt == nil || !team.PlanExpiresAt.After(shanghaiNowNaive()) {
		return nil, nil
	}
	return team, nil
}

// teamPeriodOf 对齐 teams.team_period。
func teamPeriodOf(team *teamRow, now time.Time) (time.Time, time.Time) {
	anchor := int64(0)
	if team.PlanPeriodAnchorDay != nil {
		anchor = *team.PlanPeriodAnchorDay
	}
	if anchor == 0 {
		if team.PlanStartedAt != nil {
			anchor = int64(team.PlanStartedAt.Day())
		} else {
			anchor = 1
		}
	}
	ref := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return periodBounds(int(anchor), ref)
}

// teamPoolUserIDs 对齐 teams.team_pool_user_ids。
func (s *Server) teamPoolUserIDs(ctx context.Context, teamID int64) ([]int64, error) {
	team, err := s.teamByID(ctx, teamID)
	if err != nil || team == nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`SELECT user_id FROM team_members WHERE team_id = $1`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	seen := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
		seen[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !seen[team.OwnerID] {
		ids = append(ids, team.OwnerID)
	}
	return ids, nil
}

// ---------- 团队配置（teams.team_config / config_payload） ----------

type teamCfg struct {
	PurchaseEnabled bool
	PremiumEnabled  bool
	GlobalMinGB     int64
	PremiumMinGB    int64
	MaxGB           int64
	PremiumPrice    int64
	Anchors         []anchorKV
	Divisor         int64
}

type anchorKV struct {
	GB    int64
	Price int64
}

var defaultAnchors = []anchorKV{{10000, 100}, {20000, 98}, {1000000, 90}}

var teamConfigDefaults = map[string]string{
	"team_purchase_enabled":             "true",
	"team_premium_enabled":              "false",
	"team_global_min_traffic_gb":        "10000",
	"team_premium_min_traffic_gb":       "5000",
	"team_max_traffic_gb":               "1000000",
	"team_premium_price_per_1000gb_fen": "400",
	"team_global_price_anchors":         `[{"gb": 10000, "per_1000gb_fen": 100}, {"gb": 20000, "per_1000gb_fen": 98}, {"gb": 1000000, "per_1000gb_fen": 90}]`,
	"team_sub_account_divisor":          "100",
}

// parseAnchors 对齐 teams.parse_anchors（非法回 nil）。
func parseAnchors(raw string) []anchorKV {
	v, jerr := ParsePyJSON([]byte(raw))
	if jerr != nil {
		return nil
	}
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	out := []anchorKV{}
	prev := int64(0)
	for _, item := range arr {
		obj, ok := item.(*PyObj)
		if !ok {
			return nil
		}
		gb, okGB := strictJSONInt(obj.Vals["gb"])
		price, okPrice := strictJSONInt(obj.Vals["per_1000gb_fen"])
		if !okGB || gb <= prev || !okPrice || price < 0 {
			return nil
		}
		out = append(out, anchorKV{GB: gb, Price: price})
		prev = gb
	}
	return out
}

// teamConfig 对齐 teams.team_config（ttl=0 直查）。
func (s *Server) teamConfig(ctx context.Context) teamCfg {
	get := func(key string) string {
		return s.ecfgDirect(ctx, s.pool, key, teamConfigDefaults[key])
	}
	parseBool := func(key string, def bool) bool {
		text := strings.ToLower(strings.TrimSpace(get(key)))
		if text == "" {
			return def
		}
		return truthyStr(text)
	}
	parseInt := func(key string, def int64) int64 {
		n, err := parsePyIntStrict(get(key))
		if err != nil {
			return def
		}
		return n
	}
	anchors := parseAnchors(get("team_global_price_anchors"))
	if anchors == nil {
		anchors = defaultAnchors
	}
	divisor := parseInt("team_sub_account_divisor", 100)
	if divisor < 1 {
		divisor = 1
	}
	return teamCfg{
		PurchaseEnabled: parseBool("team_purchase_enabled", true),
		PremiumEnabled:  parseBool("team_premium_enabled", false),
		GlobalMinGB:     parseInt("team_global_min_traffic_gb", 10000),
		PremiumMinGB:    parseInt("team_premium_min_traffic_gb", 5000),
		MaxGB:           parseInt("team_max_traffic_gb", 1000000),
		PremiumPrice:    parseInt("team_premium_price_per_1000gb_fen", 400),
		Anchors:         anchors,
		Divisor:         divisor,
	}
}

// teamConfigPayload 对齐 teams.config_payload。
func (s *Server) teamConfigPayload(ctx context.Context) *PyObj {
	cfg := s.teamConfig(ctx)
	out := newPyObj()
	out.Set("team_purchase_enabled", cfg.PurchaseEnabled)
	out.Set("team_premium_enabled", cfg.PremiumEnabled)
	out.Set("team_global_min_traffic_gb", cfg.GlobalMinGB)
	out.Set("team_premium_min_traffic_gb", cfg.PremiumMinGB)
	out.Set("team_max_traffic_gb", cfg.MaxGB)
	out.Set("team_premium_price_per_1000gb_fen", cfg.PremiumPrice)
	anchors := []any{}
	for _, a := range cfg.Anchors {
		o := newPyObj()
		o.Set("gb", a.GB)
		o.Set("per_1000gb_fen", a.Price)
		anchors = append(anchors, o)
	}
	out.Set("team_global_price_anchors", anchors)
	out.Set("team_sub_account_divisor", cfg.Divisor)
	return out
}

// ---------- 团队载荷 ----------

// teamPayload 对齐 teams.team_payload。
func (s *Server) teamPayload(ctx context.Context, team *teamRow) (*PyObj, error) {
	var ownerName any
	var cnt int64
	err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM team_members tm
		 JOIN web_users wu ON wu.id = tm.user_id
		 WHERE tm.team_id = $1 AND tm.role = 'member' AND wu.is_active = true`,
		team.ID).Scan(&cnt)
	if err != nil {
		return nil, err
	}
	var name *string
	if err := s.pool.QueryRow(ctx,
		`SELECT username FROM web_users WHERE id = $1`, team.OwnerID).Scan(&name); err != nil {
		s.log.Warn("team owner name read failed", "team_id", team.ID, "error", err)
	}
	ownerName = strPtrOrNil(name)
	o := newPyObj()
	o.Set("id", team.ID)
	teamName := ""
	if team.Name != nil {
		teamName = *team.Name
	}
	o.Set("name", teamName)
	o.Set("owner_id", team.OwnerID)
	o.Set("owner_username", ownerName)
	o.Set("status", team.Status)
	o.Set("plan_line", strPtrOrNil(team.PlanLine))
	o.Set("plan_traffic_gb", intPtrOrNil(team.PlanTrafficGB))
	o.Set("plan_traffic_bytes", intPtrOrNil(team.PlanTrafficBytes))
	o.Set("plan_member_limit", intPtrOrNil(team.PlanMemberLimit))
	o.Set("plan_streams", intPtrOrNil(team.PlanStreams))
	o.Set("plan_price_fen", intPtrOrNil(team.PlanPriceFen))
	o.Set("plan_started_at", pyISOPtr(team.PlanStartedAt))
	o.Set("plan_expires_at", pyISOPtr(team.PlanExpiresAt))
	o.Set("member_count", cnt)
	o.Set("created_at", pyISOPtr(team.CreatedAt))
	return o, nil
}

type teamMemberRow struct {
	ID       int64
	TeamID   int64
	UserID   int64
	Role     string
	JoinedAt *time.Time
}

// memberPayload 对齐 teams.member_payload。
func (s *Server) memberPayload(ctx context.Context, team *teamRow, row *teamMemberRow, now time.Time) (*PyObj, error) {
	var username, publicID *string
	var isActive *bool
	err := s.pool.QueryRow(ctx,
		`SELECT username, public_id, is_active FROM web_users WHERE id = $1`,
		row.UserID).Scan(&username, &publicID, &isActive)
	if err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	var limit int64
	if team.PlanMemberLimit != nil {
		limit = *team.PlanMemberLimit
	}
	var quota int64
	if limit > 0 {
		var bytes int64
		if team.PlanTrafficBytes != nil {
			bytes = *team.PlanTrafficBytes
		}
		quota = bytes / limit
	}
	start, end := teamPeriodOf(team, now)
	var used int64
	err = s.pool.QueryRow(ctx,
		`SELECT coalesce(sum(relay_bytes + local_bytes), 0)
		 FROM user_traffic_usage_daily
		 WHERE user_id = $1 AND day >= $2 AND day < $3`,
		row.UserID, start.Format("2006-01-02"), end.Format("2006-01-02")).Scan(&used)
	if err != nil {
		return nil, err
	}
	o := newPyObj()
	o.Set("id", row.ID)
	o.Set("user_id", row.UserID)
	o.Set("username", strPtrOrNil(username))
	o.Set("public_id", strPtrOrNil(publicID))
	o.Set("role", row.Role)
	active := false
	if isActive != nil {
		active = *isActive
	}
	o.Set("is_active", active)
	o.Set("joined_at", pyISOPtr(row.JoinedAt))
	o.Set("expires_at", pyISOPtr(team.PlanExpiresAt))
	o.Set("traffic_quota_bytes", quota)
	o.Set("traffic_used_bytes", used)
	var pct any
	if quota != 0 {
		pct = pyRoundN(float64(used)*100.0/float64(quota), 1)
	}
	o.Set("traffic_used_pct", pct)
	o.Set("period_start", start.Format("2006-01-02"))
	o.Set("period_end", end.AddDate(0, 0, -1).Format("2006-01-02"))
	o.Set("reset_date", end.Format("2006-01-02"))
	return o, nil
}

// teamOrderPayload 对齐 teams.order_payload。
func teamOrderPayload(orderID string, teamID *int64, line *string,
	trafficGB, months, streams, listFen, creditFen, amountFen *int64,
	status *string, createdAt *time.Time) *PyObj {
	o := newPyObj()
	o.Set("order_id", orderID)
	o.Set("team_id", intPtrOrNil(teamID))
	o.Set("line", strPtrOrNil(line))
	o.Set("traffic_gb", intPtrOrNil(trafficGB))
	o.Set("months", intPtrOrNil(months))
	o.Set("streams", intPtrOrNil(streams))
	o.Set("list_price_fen", intPtrOrNil(listFen))
	o.Set("credit_fen", intPtrOrNil(creditFen))
	o.Set("amount_fen", intPtrOrNil(amountFen))
	o.Set("status", strPtrOrNil(status))
	o.Set("created_at", pyISOPtr(createdAt))
	return o
}

// ---------- TeamError ----------

var teamErrorStatus = map[string]int{
	"forbidden_sub_account":  403,
	"team_purchase_disabled": 403,
	"premium_line_paused":    403,
	"wallet_disabled":        403,
	"limit_reached":          403,
	"member_not_found":       404,
}

// writeTeamError 对齐 api/teams._raise_team_error：detail 为对象。
func writeTeamError(w http.ResponseWriter, code, message string) {
	status, ok := teamErrorStatus[code]
	if !ok {
		status = 400
	}
	detail := newPyObj()
	detail.Set("code", code)
	detail.Set("message", message)
	out := newPyObj()
	out.Set("detail", detail)
	writeJSON(w, status, out)
}

// ---------- 用户端端点 ----------

// hTeamsDetail GET /api/user/teams
func (s *Server) hTeamsDetail(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	team, role, err := s.econGetUserTeam(ctx, u.ID)
	if err != nil {
		writeInternalError(w, "teams_detail_econ_get_user_team_failed")
		return
	}
	out := newPyObj()
	out.Set("config", s.teamConfigPayload(ctx))
	if team == nil {
		out.Set("team", nil)
		out.Set("my_role", nil)
	} else {
		payload, err := s.teamPayload(ctx, team)
		if err != nil {
			writeInternalError(w, "teams_detail_team_payload_failed")
			return
		}
		out.Set("team", payload)
		out.Set("my_role", role)
	}
	writeJSON(w, http.StatusOK, out)
}

// hTeamsMembers GET /api/user/teams/members
func (s *Server) hTeamsMembers(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	q := r.URL.Query().Get("q")
	if len([]rune(q)) > 100 {
		writeFieldErrors(w, []fieldError{{
			typ: "string_too_long", loc: []any{"query", "q"},
			msg:   "String should have at most 100 characters",
			input: q, ctx: map[string]any{"max_length": 100},
		}})
		return
	}
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "all"
	}
	page, ok := queryIntBounded(w, r, "page", 1, 1, math.MaxInt64)
	if !ok {
		return
	}
	pageSize, ok := queryIntBounded(w, r, "page_size", 20, 1, 100)
	if !ok {
		return
	}
	ctx := r.Context()
	team, _, err := s.econGetUserTeam(ctx, u.ID)
	if err != nil {
		writeInternalError(w, "teams_members_econ_get_user_team_failed")
		return
	}
	if team == nil {
		writeTeamError(w, "no_team", "请先开通团队套餐")
		return
	}
	where := `tm.team_id = $1 AND tm.role = 'member'`
	args := []any{team.ID}
	if q != "" {
		args = append(args, "%"+strings.TrimSpace(q)+"%")
		where += fmt.Sprintf(` AND wu.username ILIKE $%d`, len(args))
	}
	if status == "active" {
		where += ` AND wu.is_active = true`
	} else if status == "disabled" {
		where += ` AND wu.is_active = false`
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM team_members tm
		 JOIN web_users wu ON wu.id = tm.user_id WHERE `+where,
		args...).Scan(&total); err != nil {
		writeInternalError(w, "teams_members_count_query_failed")
		return
	}
	args = append(args, pageSize, (page-1)*pageSize)
	rows, err := s.pool.Query(ctx,
		`SELECT tm.id, tm.team_id, tm.user_id, tm.role, tm.joined_at
		 FROM team_members tm JOIN web_users wu ON wu.id = tm.user_id
		 WHERE `+where+` ORDER BY tm.id ASC LIMIT $`+
			strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)),
		args...)
	if err != nil {
		writeInternalError(w, "teams_members_query_team_members_failed")
		return
	}
	defer rows.Close()
	var members []*teamMemberRow
	for rows.Next() {
		m := &teamMemberRow{}
		var role *string
		if err := rows.Scan(&m.ID, &m.TeamID, &m.UserID, &role, &m.JoinedAt); err != nil {
			writeInternalError(w, "teams_members_scan_failed")
			return
		}
		if role != nil {
			m.Role = *role
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "teams_members_rows_err_failed")
		return
	}
	now := shanghaiNowNaive()
	items := []any{}
	for _, m := range members {
		payload, err := s.memberPayload(ctx, team, m, now)
		if err != nil {
			writeInternalError(w, "teams_members_member_payload_failed")
			return
		}
		items = append(items, payload)
	}
	out := newPyObj()
	out.Set("items", items)
	out.Set("total", total)
	out.Set("page", page)
	out.Set("page_size", pageSize)
	writeJSON(w, http.StatusOK, out)
}

// teamUnitPrice 对齐 teams._unit_price_fen（Decimal 插值）。
func teamUnitPrice(line string, trafficGB int64, cfg teamCfg) *big.Rat {
	if line == "premium" {
		return new(big.Rat).SetInt64(cfg.PremiumPrice)
	}
	anchors := cfg.Anchors
	if trafficGB <= anchors[0].GB {
		return new(big.Rat).SetInt64(anchors[0].Price)
	}
	if trafficGB >= anchors[len(anchors)-1].GB {
		return new(big.Rat).SetInt64(anchors[len(anchors)-1].Price)
	}
	for i := 0; i+1 < len(anchors); i++ {
		low, high := anchors[i], anchors[i+1]
		if low.GB <= trafficGB && trafficGB <= high.GB {
			frac := new(big.Rat).SetFrac64(trafficGB-low.GB, high.GB-low.GB)
			diff := new(big.Rat).SetInt64(high.Price - low.Price)
			return new(big.Rat).Add(new(big.Rat).SetInt64(low.Price),
				new(big.Rat).Mul(diff, frac))
		}
	}
	return new(big.Rat).SetInt64(anchors[len(anchors)-1].Price)
}

// quantizeInt 对齐 Decimal.quantize(1, ROUND_HALF_UP) 后 int()。
func quantizeInt(r *big.Rat) int64 {
	return ratTruncInt(ratQuantize(r, 0))
}

// hTeamsPreview POST /api/user/teams/preview（纯试算）
func (s *Server) hTeamsPreview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("line"),
		intField("traffic_gb", 0, false),
		intField("months", 1, true),
		intField("streams", 0, true),
	})
	if !ok {
		return
	}
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	full, err := s.fullUserByID(ctx, s.pool, u.ID)
	if err != nil || full == nil {
		writeInternalError(w, "teams_preview_full_user_by_id_failed")
		return
	}
	if isSubAccount(full) {
		writeTeamError(w, "forbidden_sub_account", "子账号不能购买团队套餐")
		return
	}
	line := strFieldVal(fields, "line")
	trafficGB := intFieldVal(fields, "traffic_gb", 0)
	months := intFieldVal(fields, "months", 1)
	streams := intFieldVal(fields, "streams", 0)
	// _quote_full 的整数类型校验：pydantic 已挡 bool/小数（422），
	// 这里只复刻服务层顺序：线路 → premium 门 → 起订/上限/月数。
	cfg := s.teamConfig(ctx)
	if line != "global" && line != "premium" {
		writeTeamError(w, "bad_line", "线路不正确")
		return
	}
	if line == "premium" && !cfg.PremiumEnabled {
		// _quote_full：premium 未开时仅「已有 premium 团队」
		// 的团长可续费试算（get_user_team 口径，含成员身份）。
		ownedTeam, _, err := s.econGetUserTeam(ctx, u.ID)
		if err != nil {
			writeInternalError(w, "teams_preview_econ_get_user_team_failed")
			return
		}
		ownedLine := ""
		if ownedTeam != nil && ownedTeam.PlanLine != nil {
			ownedLine = *ownedTeam.PlanLine
		}
		if ownedTeam == nil || ownedLine != "premium" {
			writeTeamError(w, "premium_line_paused", "Premium 线路暂停服务")
			return
		}
	}
	minGB := cfg.GlobalMinGB
	lineName := "Global 国际版"
	if line == "premium" {
		minGB = cfg.PremiumMinGB
		lineName = "Premium 高级版"
	}
	if trafficGB < minGB {
		writeTeamError(w, "traffic_below_min",
			fmt.Sprintf("%s起订 %s GB", lineName, thousandsSep(minGB)))
		return
	}
	if trafficGB > cfg.MaxGB {
		writeTeamError(w, "traffic_above_max",
			fmt.Sprintf("流量上限 %s GB", thousandsSep(cfg.MaxGB)))
		return
	}
	if months < 1 || months > 12 {
		writeTeamError(w, "bad_months", "时长须在 1–12 个月之间")
		return
	}
	unit := teamUnitPrice(line, trafficGB, cfg)
	monthlyFen := quantizeInt(new(big.Rat).Quo(
		new(big.Rat).Mul(unit, new(big.Rat).SetInt64(trafficGB)),
		new(big.Rat).SetInt64(1000)))
	listFen := monthlyFen * months
	// _switch_credit（哨兵 plan：id=-1、realm=None）。
	sentinel := &planRow{ID: -1}
	creditText, switchType, _, _, err := s.switchCredit(ctx, u.ID, sentinel, "")
	if err != nil {
		writeInternalError(w, "teams_preview_switch_credit_failed")
		return
	}
	creditFen := int64(0)
	{
		mr, _ := ratParse(decMoney2(creditText))
		creditFen = quantizeInt(new(big.Rat).Mul(mr, new(big.Rat).SetInt64(100)))
	}
	totalFen := listFen - creditFen
	if totalFen < 0 {
		totalFen = 0
	}
	balance, err := s.walletBalance(ctx, s.pool, u.ID)
	if err != nil {
		writeInternalError(w, "teams_preview_wallet_balance_failed")
		return
	}
	balRat, _ := ratParse(balance)
	balanceFen := ratTruncInt(new(big.Rat).Mul(balRat, new(big.Rat).SetInt64(100)))
	sufficient := false
	{
		need := new(big.Rat).SetFrac64(totalFen, 100)
		sufficient = need.Cmp(balRat) <= 0
	}
	out := newPyObj()
	out.Set("line", line)
	out.Set("traffic_gb", trafficGB)
	out.Set("traffic_bytes", trafficGB*1073741824)
	out.Set("months", months)
	out.Set("unit_price_fen_per_1000gb", quantizeInt(unit))
	out.Set("monthly_price_fen", monthlyFen)
	out.Set("list_price_fen", listFen)
	out.Set("switch_credit_fen", creditFen)
	out.Set("switch_type", switchType)
	out.Set("total_fen", totalFen)
	out.Set("sub_account_limit", trafficGB/cfg.Divisor)
	out.Set("streams", streams)
	out.Set("purchase_enabled", cfg.PurchaseEnabled)
	out.Set("balance_fen", balanceFen)
	out.Set("balance_sufficient", sufficient)
	writeJSON(w, http.StatusOK, out)
}

// thousandsSep 对齐 Python f"{n:,}" 千分位。
func thousandsSep(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var parts []string
	for len(s) > 3 {
		parts = append([]string{s[len(s)-3:]}, parts...)
		s = s[:len(s)-3]
	}
	parts = append([]string{s}, parts...)
	out := strings.Join(parts, ",")
	if neg {
		return "-" + out
	}
	return out
}
