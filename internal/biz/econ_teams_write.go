package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是第 6 步 S7 的团队写面（teams.purchase / create_member /
// remove_member / rename_team / activate_team 与管理端 config /
// activate）。试算口径与 econ_teams.go 的 preview 同源，但
// purchase 的 premium 门禁走团长口径（get_owned_team），与
// preview 的 get_user_team 口径不同——按 Python 原样分别实现。

type teamErr struct {
	code string
	msg  string
}

func (e *teamErr) Error() string { return e.msg }

var teamLineNames = map[string]string{
	"global":  "Global 国际版",
	"premium": "Premium 高级版",
}

// ownedTeam 对齐 teams.get_owned_team（未解散、id desc 首行）。
func (s *Server) ownedTeam(ctx context.Context, q bizcfg.Querier, userID int64) (*teamRow, error) {
	t, err := scanTeam(q.QueryRow(ctx,
		`SELECT `+teamCols+` FROM teams
		 WHERE owner_id = $1 AND status != 'dissolved'
		 ORDER BY id DESC LIMIT 1`, userID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// switchCreditFull 是 switchCredit 的 tx 版，并回旧订阅行 id。
func (s *Server) switchCreditFull(ctx context.Context, q bizcfg.Querier,
	userID int64, plan *planRow) (string, string, *int64, error) {
	now := shanghaiNowNaive()
	query := `SELECT id, plan_id, start_date, end_date FROM user_subscriptions
		WHERE user_id = $1 AND status = 'active' AND end_date > $2`
	args := []any{userID, now}
	if plan.RealmID != nil {
		query += ` AND realm_id = $3`
		args = append(args, *plan.RealmID)
	}
	query += ` ORDER BY end_date DESC LIMIT 1`
	var subID, subPlanID int64
	var start, end *time.Time
	err := q.QueryRow(ctx, query, args...).Scan(&subID, &subPlanID, &start, &end)
	if err == pgx.ErrNoRows {
		return "0.00", "new", nil, nil
	}
	if err != nil {
		return "0.00", "", nil, err
	}
	if subPlanID == plan.ID {
		return "0.00", "renew", nil, nil
	}
	if start == nil || end == nil {
		return "0.00", "switch", &subID, nil
	}
	totalSeconds := end.Sub(*start).Seconds()
	remainingSeconds := end.Sub(now).Seconds()
	if totalSeconds <= 0 || remainingSeconds <= 0 {
		return "0.00", "switch", &subID, nil
	}
	var paidSum string
	err = q.QueryRow(ctx,
		`SELECT coalesce(sum(amount), 0)::text FROM subscription_orders
		 WHERE subscription_id = $1 AND status = 'paid'`, subID).Scan(&paidSum)
	if err != nil {
		return "0.00", "", nil, err
	}
	paidAmount := paidSum
	if r, _ := ratParse(paidAmount); r == nil || r.Sign() <= 0 {
		var oldPrice *string
		if err := q.QueryRow(ctx,
			`SELECT price::text FROM subscription_plans WHERE id = $1`,
			subPlanID).Scan(&oldPrice); err != nil {
			return "0.00", "", nil, err
		}
		if oldPrice != nil {
			paidAmount = *oldPrice
		} else {
			paidAmount = "0"
		}
	}
	pr, _ := ratParse(paidAmount)
	rem, _ := ratParse(pyFloatStr(remainingSeconds))
	tot, _ := ratParse(pyFloatStr(totalSeconds))
	credit := new(big.Rat).Quo(new(big.Rat).Mul(pr, rem), tot)
	creditText := ratFormat(ratQuantize(credit, 2), 2)
	if cr, _ := ratParse(creditText); cr.Sign() < 0 {
		creditText = "0.00"
	}
	return creditText, "switch", &subID, nil
}

type teamQuote struct {
	ListPriceFen    int64
	SwitchCreditFen int64
	TotalFen        int64
	SwitchType      string
	TrafficBytes    int64
	SubAccountLimit int64
	OldSubID        *int64
}

// teamQuoteFull 对齐 teams._quote_full（团长口径 premium 门）。
func (s *Server) teamQuoteFull(ctx context.Context, q bizcfg.Querier,
	userID int64, line string, trafficGB, months int64) (*teamQuote, error) {
	cfg := s.teamConfig(ctx)
	if line != "global" && line != "premium" {
		return nil, &teamErr{code: "bad_line", msg: "线路不正确"}
	}
	if line == "premium" && !cfg.PremiumEnabled {
		owned, err := s.ownedTeam(ctx, q, userID)
		if err != nil {
			return nil, err
		}
		ownedLine := ""
		if owned != nil && owned.PlanLine != nil {
			ownedLine = *owned.PlanLine
		}
		if owned == nil || ownedLine != "premium" {
			return nil, &teamErr{code: "premium_line_paused", msg: "Premium 线路暂停服务"}
		}
	}
	minGB := cfg.GlobalMinGB
	if line == "premium" {
		minGB = cfg.PremiumMinGB
	}
	if trafficGB < minGB {
		return nil, &teamErr{code: "traffic_below_min",
			msg: fmt.Sprintf("%s起订 %s GB", teamLineNames[line], thousandsSep(minGB))}
	}
	if trafficGB > cfg.MaxGB {
		return nil, &teamErr{code: "traffic_above_max",
			msg: fmt.Sprintf("流量上限 %s GB", thousandsSep(cfg.MaxGB))}
	}
	if months < 1 || months > 12 {
		return nil, &teamErr{code: "bad_months", msg: "时长须在 1–12 个月之间"}
	}
	unit := teamUnitPrice(line, trafficGB, cfg)
	monthlyFen := quantizeInt(new(big.Rat).Quo(
		new(big.Rat).Mul(unit, new(big.Rat).SetInt64(trafficGB)),
		new(big.Rat).SetInt64(1000)))
	listFen := monthlyFen * months
	sentinel := &planRow{ID: -1}
	creditText, switchType, oldSubID, err := s.switchCreditFull(ctx, q, userID, sentinel)
	if err != nil {
		return nil, err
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
	divisor := cfg.Divisor
	if divisor <= 0 {
		divisor = 100
	}
	return &teamQuote{
		ListPriceFen:    listFen,
		SwitchCreditFen: creditFen,
		TotalFen:        totalFen,
		SwitchType:      switchType,
		TrafficBytes:    trafficGB * 1024 * 1024 * 1024,
		SubAccountLimit: trafficGB / divisor,
		OldSubID:        oldSubID,
	}, nil
}

type teamOrderRowFull struct {
	ID             int64
	OrderID        string
	UserID         int64
	TeamID         *int64
	Line           *string
	TrafficGB      *int64
	Months         *int64
	Streams        *int64
	ListPriceFen   *int64
	CreditFen      *int64
	AmountFen      *int64
	Status         string
	IdempotencyKey *string
	CreatedAt      *time.Time
}

const teamOrderCols = `id, order_id, user_id, team_id, line, traffic_gb, months, streams, list_price_fen, credit_fen, amount_fen, status, idempotency_key, created_at`

func scanTeamOrder(row interface{ Scan(...any) error }) (*teamOrderRowFull, error) {
	o := &teamOrderRowFull{}
	var status *string
	err := row.Scan(&o.ID, &o.OrderID, &o.UserID, &o.TeamID, &o.Line,
		&o.TrafficGB, &o.Months, &o.Streams, &o.ListPriceFen, &o.CreditFen,
		&o.AmountFen, &status, &o.IdempotencyKey, &o.CreatedAt)
	if status != nil {
		o.Status = *status
	}
	return o, err
}

func (s *Server) teamOrderByOrderID(ctx context.Context, q bizcfg.Querier,
	orderID string, userID int64) (*teamOrderRowFull, error) {
	o, err := scanTeamOrder(q.QueryRow(ctx,
		`SELECT `+teamOrderCols+` FROM team_orders
		 WHERE order_id = $1 AND user_id = $2`, orderID, userID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return o, nil
}

// teamPurchaseResult 对齐 teams._purchase_result。
func (s *Server) teamPurchaseResult(ctx context.Context, order *teamOrderRowFull) (*PyObj, error) {
	var team *teamRow
	if order.TeamID != nil {
		t, err := s.teamByID(ctx, *order.TeamID)
		if err != nil {
			return nil, err
		}
		team = t
	}
	balance, err := s.walletBalance(ctx, s.pool, order.UserID)
	if err != nil {
		return nil, err
	}
	balRat, _ := ratParse(balance)
	balanceFen := quantizeInt(new(big.Rat).Mul(balRat, new(big.Rat).SetInt64(100)))
	out := newPyObj()
	out.Set("order", teamOrderPayload(order.OrderID, order.TeamID, order.Line,
		order.TrafficGB, order.Months, order.Streams, order.ListPriceFen,
		order.CreditFen, order.AmountFen, &order.Status, order.CreatedAt))
	if team == nil {
		out.Set("team", nil)
	} else {
		payload, err := s.teamPayload(ctx, team)
		if err != nil {
			return nil, err
		}
		out.Set("team", payload)
	}
	out.Set("balance_after_fen", balanceFen)
	return out, nil
}

// hTeamsPurchase POST /api/user/teams/purchase
func (s *Server) hTeamsPurchase(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "teams_purchase_full_user_by_id_opt_failed")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("line"),
		{name: "traffic_gb", kind: kindInt},
		intField("months", 1, true),
		intField("streams", 0, true),
		optStrField("name", -1),
		strField("idempotency_key", 1, 60),
	})
	if !ok {
		return
	}
	line, _ := fields["line"].(string)
	trafficGB, _ := fields["traffic_gb"].(int64)
	months, _ := fields["months"].(int64)
	streams, _ := fields["streams"].(int64)
	var namePtr *string
	if v, present := fields["name"]; present && v != nil {
		n, _ := v.(string)
		namePtr = &n
	}
	idemRaw, _ := fields["idempotency_key"].(string)

	fail := func(err error) {
		if te, isTE := err.(*teamErr); isTE {
			writeTeamError(w, te.code, te.msg)
			return
		}
		writeInternalError(w, "teams_purchase_operation_failed")
	}

	if isSubAccount(full) {
		writeTeamError(w, "forbidden_sub_account", "子账号不能购买团队套餐")
		return
	}
	cfg := s.teamConfig(ctx)
	if !cfg.PurchaseEnabled {
		writeTeamError(w, "team_purchase_disabled", "团队购买暂未开放")
		return
	}
	if !s.walletConfig(ctx, s.pool).Enabled {
		writeTeamError(w, "wallet_disabled", "钱包功能暂未开放")
		return
	}
	key := strings.TrimSpace(idemRaw)
	if key == "" || len([]rune(key)) > 60 {
		writeTeamError(w, "bad_idempotency_key", "缺少有效的确认标识")
		return
	}
	if streams < 0 {
		writeTeamError(w, "bad_streams", "同时播放路数不正确")
		return
	}
	orderID := "TM" + key
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "teams_purchase_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	if err := lockUserRow(ctx, tx, u.ID); err != nil {
		writeInternalError(w, "teams_purchase_lock_user_row_failed")
		return
	}
	existing, err := s.teamOrderByOrderID(ctx, tx, orderID, u.ID)
	if err != nil {
		writeInternalError(w, "teams_purchase_team_order_lookup_failed")
		return
	}
	if existing != nil {
		tx.Rollback(ctx)
		out, err := s.teamPurchaseResult(ctx, existing)
		if err != nil {
			writeInternalError(w, "teams_purchase_team_purchase_result_failed")
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	// DV-84：买家已是他人团队的成员时没有自有团队，旧流程会
	// 一路走到建团后插入 team_members 的 owner 行，撞
	// uq_team_member_user 唯一约束未捕获回 500。先按成员行
	// 拦截回业务报错（插入点另有兜底防竞态）。
	var otherTeamID int64
	merr := tx.QueryRow(ctx,
		`SELECT tm.team_id FROM team_members tm
		 JOIN teams t ON t.id = tm.team_id
		 WHERE tm.user_id = $1 AND t.owner_id <> $1 LIMIT 1`,
		u.ID).Scan(&otherTeamID)
	if merr == nil {
		writeTeamError(w, "already_team_member",
			"你已是其他团队的成员，无法购买团队套餐")
		return
	}
	if merr != pgx.ErrNoRows {
		writeInternalError(w, "teams_purchase_member_check_failed")
		return
	}
	quote, qerr := s.teamQuoteFull(ctx, tx, u.ID, line, trafficGB, months)
	if qerr != nil {
		fail(qerr)
		return
	}
	payableText := fenToYuanText(quote.TotalFen)
	balanceText, err := s.walletBalance(ctx, tx, u.ID)
	if err != nil {
		writeInternalError(w, "teams_purchase_wallet_balance_failed")
		return
	}
	payRat, _ := ratParse(payableText)
	balRat, _ := ratParse(balanceText)
	if payRat != nil && balRat != nil && payRat.Cmp(balRat) > 0 {
		shortfall := decMoney2(ratFormat(ratQuantize(
			new(big.Rat).Sub(payRat, balRat), 2), 2))
		writeTeamError(w, "insufficient_balance",
			fmt.Sprintf("钱包余额不足，还差 $%s（团队套餐需 $%s，当前余额 $%s）",
				shortfall, decMoney2(payableText), decMoney2(balanceText)))
		return
	}
	if payRat != nil && payRat.Sign() > 0 {
		note := fmt.Sprintf("团队套餐 %s", teamLineNames[line])
		_, _, derr := s.walletDebitFull(ctx, tx, u.ID, payableText,
			"team_purchase", &orderID, &note, nil, key, false)
		if derr != nil {
			if derr == errWalletTxDead {
				tx.Rollback(ctx)
				again, _ := s.teamOrderByOrderID(ctx, s.pool, orderID, u.ID)
				if again != nil {
					out, err := s.teamPurchaseResult(ctx, again)
					if err == nil {
						writeJSON(w, http.StatusOK, out)
						return
					}
				}
				writeInternalError(w, "teams_purchase_dead_tx_recovery_failed")
				return
			}
			if _, isIns := derr.(*walletErr); isIns {
				writeTeamError(w, "insufficient_balance", "钱包余额不足")
				return
			}
			writeInternalError(w, "teams_purchase_deduct_balance_failed")
			return
		}
	}
	now := shanghaiNowNaive()
	days := int64(0)
	if months == 12 {
		days = 365
	} else {
		days = months * 30
	}
	team, err := s.ownedTeam(ctx, tx, u.ID)
	if err != nil {
		writeInternalError(w, "teams_purchase_owned_team_failed")
		return
	}
	if team == nil {
		var teamID int64
		// plan_streams 生产为 NOT NULL 无默认（Python ORM default=0），
		// INSERT 必须显式给值；紧随的 UPDATE 本就把它设为 streams，
		// 这里先给同一值，同事务内等价。
		err = tx.QueryRow(ctx,
			`INSERT INTO teams (name, owner_id, status, plan_streams,
			  created_at, updated_at)
			 VALUES ('', $1, 'pending_activation', $3, $2, $2) RETURNING id`,
			u.ID, now, streams).Scan(&teamID)
		if err != nil {
			writeInternalError(w, "teams_purchase_insert_teams_failed")
			return
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO team_members (team_id, user_id, role, joined_at)
			 VALUES ($1, $2, 'owner', $3)`, teamID, u.ID, now); err != nil {
			// DV-84 兜底：前置拦截后仍撞成员唯一约束（竞态下
			// 成员行在拦截后落库）→ 同一业务报错，不回 500。
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" &&
				(pgErr.ConstraintName == "" ||
					pgErr.ConstraintName == "uq_team_member_user") {
				writeTeamError(w, "already_team_member",
					"你已是其他团队的成员，无法购买团队套餐")
				return
			}
			writeInternalError(w, "teams_purchase_insert_owner_member_failed")
			return
		}
		team = &teamRow{ID: teamID, OwnerID: u.ID, Status: "pending_activation"}
	}
	wasActive := team.Status == "active" && team.PlanExpiresAt != nil &&
		team.PlanExpiresAt.After(now)
	var started, expires *time.Time
	anchorDay := team.PlanPeriodAnchorDay
	status := team.Status
	if wasActive {
		e := team.PlanExpiresAt.AddDate(0, 0, int(days))
		expires = &e
		started = team.PlanStartedAt
	} else {
		s := now
		e := now.AddDate(0, 0, int(days))
		started = &s
		expires = &e
		d := int64(now.Day())
		anchorDay = &d
		if status != "active" {
			status = "pending_activation"
		}
	}
	name := strPtrVal(team.Name)
	if namePtr != nil && strings.TrimSpace(*namePtr) != "" {
		name = truncateRunes(strings.TrimSpace(*namePtr), 100)
	}
	_, err = tx.Exec(ctx,
		`UPDATE teams SET name = $2, status = $3, plan_line = $4,
		 plan_traffic_gb = $5, plan_traffic_bytes = $6,
		 plan_member_limit = $7, plan_streams = $8, plan_price_fen = $9,
		 plan_started_at = $10, plan_expires_at = $11,
		 plan_period_anchor_day = $12, updated_at = $13 WHERE id = $1`,
		team.ID, name, status, line, trafficGB, quote.TrafficBytes,
		quote.SubAccountLimit, streams, quote.ListPriceFen, started,
		expires, anchorDay, now)
	if err != nil {
		writeInternalError(w, "teams_purchase_update_teams_name_failed")
		return
	}
	var orderRowID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO team_orders
		 (order_id, user_id, team_id, line, traffic_gb, months, streams,
		  list_price_fen, credit_fen, amount_fen, status,
		  idempotency_key, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'paid', $11, $12)
		 RETURNING id`,
		orderID, u.ID, team.ID, line, trafficGB, months, streams,
		quote.ListPriceFen, quote.SwitchCreditFen, quote.TotalFen, key,
		now).Scan(&orderRowID)
	if err != nil {
		writeInternalError(w, "teams_purchase_insert_team_orders_failed")
		return
	}
	if quote.SwitchType == "switch" && quote.OldSubID != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE user_subscriptions SET end_date = $2 WHERE id = $1`,
			*quote.OldSubID, now); err != nil {
			writeInternalError(w, "teams_purchase_update_user_subscriptions_end_date_failed")
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		again, _ := s.teamOrderByOrderID(ctx, s.pool, orderID, u.ID)
		if again != nil {
			out, err := s.teamPurchaseResult(ctx, again)
			if err == nil {
				writeJSON(w, http.StatusOK, out)
				return
			}
		}
		writeInternalError(w, "teams_purchase_tx_commit_failed")
		return
	}
	saved, err := s.teamOrderByOrderID(ctx, s.pool, orderID, u.ID)
	if err != nil || saved == nil {
		writeInternalError(w, "teams_purchase_team_order_reload_failed")
		return
	}
	out, err := s.teamPurchaseResult(ctx, saved)
	if err != nil {
		writeInternalError(w, "teams_purchase_team_purchase_result_reload_failed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- 成员管理 ----------

// requireOwnedTeam 对齐 teams._require_owned_team。
func (s *Server) requireOwnedTeam(ctx context.Context, q bizcfg.Querier,
	full *fullUser) (*teamRow, *teamErr) {
	if isSubAccount(full) {
		return nil, &teamErr{code: "forbidden_sub_account", msg: "子账号不能管理团队成员"}
	}
	team, err := s.ownedTeam(ctx, q, full.ID)
	if err != nil {
		return nil, &teamErr{code: "internal", msg: "服务器内部错误"}
	}
	if team == nil {
		return nil, &teamErr{code: "no_team", msg: "请先开通团队套餐"}
	}
	return team, nil
}

// hTeamsCreateMember POST /api/user/teams/members
func (s *Server) hTeamsCreateMember(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "teams_create_member_full_user_by_id_opt_failed")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("username"),
		reqStrField("password"),
	})
	if !ok {
		return
	}
	username, _ := fields["username"].(string)
	password, _ := fields["password"].(string)
	team, terr := s.requireOwnedTeam(ctx, s.pool, full)
	if terr != nil {
		writeTeamError(w, terr.code, terr.msg)
		return
	}
	uname := strings.TrimSpace(username)
	if !usernameRe.MatchString(uname) {
		writeTeamError(w, "invalid_username", "用户名需为 3–32 位字母、数字或下划线")
		return
	}
	// 团队成员密码 8–64 字节（集中校验 checkPasswordBytes；
	// 原 len(password) < 6 下限 6 字节、无上限）。
	if err := checkPasswordBytes(password); err != nil {
		writeTeamError(w, "weak_password", err.Error())
		return
	}
	if matches := s.findUsersByUsernameCI(ctx, uname); len(matches) > 0 {
		writeTeamError(w, "username_taken", "该用户名已被占用")
		return
	}
	if conflictID, _ := s.usernameConflict(ctx, s.pool, uname, nil); conflictID != 0 {
		writeTeamError(w, "username_taken", "该用户名已被占用")
		return
	}
	limit := int64PtrVal(team.PlanMemberLimit)
	var activeCount int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM team_members tm
		 JOIN web_users wu ON wu.id = tm.user_id
		 WHERE tm.team_id = $1 AND tm.role = 'member' AND wu.is_active`,
		team.ID).Scan(&activeCount); err != nil {
		// L-066：计数门禁 fail-closed，计数失败不得按 0 放行。
		s.log.Error("biz: team member count failed", "err", err, "team_id", team.ID)
		writeInternalError(w, "teams_create_member_count_team_members_failed")
		return
	}
	if activeCount >= limit {
		writeTeamError(w, "limit_reached",
			fmt.Sprintf("团队成员已达上限（%d 个子账号）", limit))
		return
	}
	hash, herr2 := webauth.HashPassword(password)
	if herr2 != nil {
		writeInternalError(w, "teams_create_member_hash_password_failed")
		return
	}
	// public_id 对齐 models.new_public_id：10 位去混淆字母表，查库防碰撞。
	publicID := ""
	for attempt := 0; attempt < 20 && publicID == ""; attempt++ {
		candidate := randomFromAlphabet(
			"ABCDEFGHJKMNPQRSTUVWXYZ23456789", 10)
		var taken bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM web_users WHERE public_id = $1)`,
			candidate).Scan(&taken); err != nil {
			writeInternalError(w, "teams_create_member_exists_user_failed")
			return
		}
		if !taken {
			publicID = candidate
		}
	}
	if publicID == "" {
		writeInternalError(w, "teams_create_member_generate_public_id_failed")
		return
	}
	now := shanghaiNowNaive()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "teams_create_member_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	var memberID int64
	// is_staff 必须显式给 false：生产该列可空无默认（Python ORM
	// default=False 从不落空），漏写会落 NULL，登录读侧扫 bool
	// 报错把成员当不存在 → 401（2026-12-03 生产实测）。
	err = tx.QueryRow(ctx,
		`INSERT INTO web_users (username, password_hash, parent_user_id,
		 is_active, is_staff, created_at, updated_at, public_id)
		 VALUES ($1, $2, $3, true, false, $4, $4, $5) RETURNING id`,
		uname, hash, full.ID, now, publicID).Scan(&memberID)
	if err != nil {
		writeInternalError(w, "teams_create_member_insert_user_failed")
		return
	}
	var memberRowID int64
	if err := tx.QueryRow(ctx,
		`INSERT INTO team_members (team_id, user_id, role, joined_at)
		 VALUES ($1, $2, 'member', $3) RETURNING id`,
		team.ID, memberID, now).Scan(&memberRowID); err != nil {
		writeInternalError(w, "teams_create_member_insert_team_members_failed")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "teams_create_member_tx_commit_failed")
		return
	}
	memberRow := &teamMemberRow{ID: memberRowID, TeamID: team.ID,
		UserID: memberID, Role: "member", JoinedAt: &now}
	payload, err := s.memberPayload(ctx, team, memberRow, shanghaiNowNaive())
	if err != nil {
		writeInternalError(w, "teams_create_member_member_payload_failed")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// hTeamsRemoveMember DELETE /api/user/teams/members/{member_user_id}
func (s *Server) hTeamsRemoveMember(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "teams_remove_member_full_user_by_id_opt_failed")
		return
	}
	memberID, err := strconv.ParseInt(params["member_user_id"], 10, 64)
	if err != nil {
		writeTeamError(w, "member_not_found", "成员不存在")
		return
	}
	team, terr := s.requireOwnedTeam(ctx, s.pool, full)
	if terr != nil {
		writeTeamError(w, terr.code, terr.msg)
		return
	}
	var rowID int64
	err = s.pool.QueryRow(ctx,
		`SELECT id FROM team_members
		 WHERE team_id = $1 AND user_id = $2 AND role = 'member'`,
		team.ID, memberID).Scan(&rowID)
	if err == pgx.ErrNoRows {
		writeTeamError(w, "member_not_found", "成员不存在")
		return
	}
	if err != nil {
		writeInternalError(w, "teams_remove_member_member_lookup_failed")
		return
	}
	if _, derr := s.disableSubAccount(ctx, full, memberID); derr != nil {
		if se, isSE := derr.(*subAccountError); isSE {
			writeTeamError(w, se.code, se.msg)
			return
		}
		writeInternalError(w, "teams_remove_member_disable_sub_account_failed")
		return
	}
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM team_members WHERE id = $1`, rowID); err != nil {
		writeInternalError(w, "teams_remove_member_delete_team_members_failed")
		return
	}
	out := newPyObj()
	out.Set("removed", true)
	out.Set("user_id", memberID)
	writeJSON(w, http.StatusOK, out)
}

// hTeamsRename PUT /api/user/teams/name
func (s *Server) hTeamsRename(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "teams_rename_full_user_by_id_opt_failed")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("name"),
	})
	if !ok {
		return
	}
	name, _ := fields["name"].(string)
	team, terr := s.requireOwnedTeam(ctx, s.pool, full)
	if terr != nil {
		writeTeamError(w, terr.code, terr.msg)
		return
	}
	cleaned := strings.TrimSpace(name)
	if cleaned == "" {
		writeTeamError(w, "bad_name", "团队名不能为空")
		return
	}
	cleaned = truncateRunes(cleaned, 100)
	now := shanghaiNowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE teams SET name = $2, updated_at = $3 WHERE id = $1`,
		team.ID, cleaned, now); err != nil {
		writeInternalError(w, "teams_rename_update_teams_name_failed")
		return
	}
	team.Name = &cleaned
	payload, err := s.teamPayload(ctx, team)
	if err != nil {
		writeInternalError(w, "teams_rename_team_payload_failed")
		return
	}
	out := newPyObj()
	out.Set("team", payload)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 管理端 ----------

// hAdminTeamActivate POST /api/admin/teams/{team_id}/activate
func (s *Server) hAdminTeamActivate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	teamID, err := strconv.ParseInt(params["team_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "团队不存在")
		return
	}
	team, err := s.teamByID(ctx, teamID)
	if err != nil || team == nil {
		writeDetail(w, http.StatusNotFound, "团队不存在")
		return
	}
	if team.Status == "active" {
		writeDetail(w, http.StatusBadRequest, "团队已开通播放权限")
		return
	}
	if team.Status != "pending_activation" {
		writeDetail(w, http.StatusBadRequest, "团队状态不允许开通")
		return
	}
	now := shanghaiNowNaive()
	started := team.PlanStartedAt
	if started == nil {
		started = &now
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE teams SET status = 'active', plan_started_at = $2,
		 updated_at = $3 WHERE id = $1`, teamID, started, now); err != nil {
		writeInternalError(w, "admin_team_activate_update_teams_status_failed")
		return
	}
	s.auditSync(ctx, admin.ID, "team_activate_playback", "team", &teamID,
		map[string]any{"owner_id": team.OwnerID,
			"plan_line": strPtrVal(team.PlanLine)}, clientIP(r))
	team, err = s.teamByID(ctx, teamID)
	if err != nil || team == nil {
		writeInternalError(w, "admin_team_activate_team_by_id_failed")
		return
	}
	payload, err := s.teamPayload(ctx, team)
	if err != nil {
		writeInternalError(w, "admin_team_activate_team_payload_failed")
		return
	}
	out := newPyObj()
	out.Set("team", payload)
	writeJSON(w, http.StatusOK, out)
}

// hAdminTeamsConfigPut PUT /api/admin/teams/config（边界五件之一）。
func (s *Server) hAdminTeamsConfigPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	payload, isObj := body, true
	_ = isObj
	_ = payload
	// payload 是整个请求体对象（config_service 的 team schema 键集）。
	known := map[string]bool{}
	for k := range teamConfigDefaults {
		known[k] = true
	}
	unknown := []string{}
	for _, k := range body.Keys {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		// sorted(unknown)
		for i := 0; i < len(unknown); i++ {
			for j := i + 1; j < len(unknown); j++ {
				if unknown[j] < unknown[i] {
					unknown[i], unknown[j] = unknown[j], unknown[i]
				}
			}
		}
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("未知配置项：%s", strings.Join(unknown, ", ")))
		return
	}
	if len(body.Keys) == 0 {
		writeDetail(w, http.StatusBadRequest, "没有要保存的配置项")
		return
	}
	values := []bizcfg.KeyValue{}
	for _, k := range body.Keys {
		v := body.Vals[k]
		if k == "team_global_price_anchors" {
			// anchors 先经 teams.validate_anchors 校验再落库
			// （json.dumps 归一文本）。
			var text string
			if str, isStr := v.(string); isStr {
				text = str
			} else {
				raw, jerr := json.Marshal(v)
				if jerr != nil {
					writeDetail(w, http.StatusBadRequest,
						"Global 单价锚点表格式不正确：应为非空数组，每项含 gb（正整数、严格递增）与 per_1000gb_fen（非负整数，美分）")
					return
				}
				text = string(raw)
			}
			parsed := parseAnchors(text)
			if parsed == nil {
				writeDetail(w, http.StatusBadRequest,
					"Global 单价锚点表格式不正确：应为非空数组，每项含 gb（正整数、严格递增）与 per_1000gb_fen（非负整数，美分）")
				return
			}
			parts := make([]string, 0, len(parsed))
			for _, a := range parsed {
				parts = append(parts, fmt.Sprintf(
					`{"gb": %d, "per_1000gb_fen": %d}`, a.GB, a.Price))
			}
			values = append(values, bizcfg.KeyValue{
				Key: k, Value: "[" + strings.Join(parts, ", ") + "]"})
			continue
		}
		values = append(values, bizcfg.KeyValue{Key: k, Value: v})
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "admin_teams_config_put_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	saved, serr := s.cfg.SaveConfig(ctx, tx, "team", values, nil)
	if serr != nil {
		var ve *bizcfg.ValueError
		if errors.As(serr, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeInternalError(w, "admin_teams_config_put_save_config_failed")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "admin_teams_config_put_tx_commit_failed")
		return
	}
	s.auditSync(ctx, admin.ID, "team_update_config", "system_config", nil,
		map[string]any{"keys": saved}, clientIP(r))
	out := newPyObj()
	out.Set("config", s.teamConfigPayload(ctx))
	out.Set("saved", saved)
	writeJSON(w, http.StatusOK, out)
}
