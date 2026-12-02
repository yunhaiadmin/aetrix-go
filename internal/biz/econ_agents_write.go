package biz

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件是第 6 步 S7 的代理写面（agents.py + api/agent_center.py
// 的 purchase + api/agents_admin.py 的写端点）：进货发码
// purchase_codes、销售归属 record_sale、余额调整 adjust_balance、
// 管理端代理/等级写端点。DTO 复用 econ_agent.go 的 agentSummary /
// agentPurchaseDTO / agentLogDTO。

type agentError struct{ msg string }

func (e *agentError) Error() string { return e.msg }

// recordSale 对齐 agents.record_sale（核销事务内调用）。
func (s *Server) recordSale(ctx context.Context, q bizcfg.Querier, code *regCodeRow, buyerUserID int64) error {
	if code.agentID == nil {
		return nil
	}
	var purchaseID *int64
	face, unit := "0", "0"
	if code.agentPurchaseID != nil {
		var f, u *string
		err := q.QueryRow(ctx,
			`SELECT face_value::text, unit_cost::text FROM agent_purchases WHERE id = $1`,
			*code.agentPurchaseID).Scan(&f, &u)
		if err == nil && f != nil && u != nil {
			purchaseID = code.agentPurchaseID
			face, unit = *f, *u
		}
	}
	now := shanghaiNowNaive()
	_, err := q.Exec(ctx,
		`INSERT INTO agent_sales
		 (agent_id, code_id, purchase_id, buyer_user_id, face_value, unit_cost, created_at)
		 VALUES ($1, $2, $3, $4, $5::numeric, $6::numeric, $7)`,
		*code.agentID, code.id, purchaseID, buyerUserID,
		decMoney2(face), decMoney2(unit), now)
	return err
}

// agentByUserQ / agentByIDQ / levelByIDQ 是事务版行查。
func (s *Server) agentByUserQ(ctx context.Context, q bizcfg.Querier, userID int64) (*agentRow, error) {
	a, err := scanAgent(q.QueryRow(ctx,
		`SELECT `+agentCols+` FROM agents WHERE user_id = $1`, userID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return a, err
}

func (s *Server) agentByIDQ(ctx context.Context, q bizcfg.Querier, id int64) (*agentRow, error) {
	a, err := scanAgent(q.QueryRow(ctx,
		`SELECT `+agentCols+` FROM agents WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return a, err
}

func (s *Server) levelByIDQ(ctx context.Context, q bizcfg.Querier, id int64) (*agentLevelRow, error) {
	l, err := scanAgentLevel(q.QueryRow(ctx,
		`SELECT `+agentLevelCols+` FROM agent_levels WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return l, err
}

// agentAdjustBalance 对齐 agents.adjust_balance（不提交）。
// 返回 (logID, amount, balanceAfter, createdAt, error)。
func (s *Server) agentAdjustBalance(ctx context.Context, tx pgx.Tx,
	agent *agentRow, amountText, note string, operatorID int64) (int64, string, string, *time.Time, error) {
	amount := decMoney2(amountText)
	r, _ := ratParse(amount)
	if r == nil || r.Sign() == 0 {
		return 0, "", "", nil, &agentError{msg: "调整金额不能为 0"}
	}
	var tag interface{ RowsAffected() int64 }
	var err error
	if r.Sign() > 0 {
		tag, err = tx.Exec(ctx,
			`UPDATE agents SET balance = balance + $2::numeric WHERE id = $1`,
			agent.ID, amount)
	} else {
		neg := ratFormat(new(big.Rat).Neg(r), 2)
		tag, err = tx.Exec(ctx,
			`UPDATE agents SET balance = balance + $2::numeric
			 WHERE id = $1 AND balance >= $3::numeric`,
			agent.ID, amount, neg)
	}
	if err != nil {
		return 0, "", "", nil, err
	}
	if tag.RowsAffected() == 0 {
		return 0, "", "", nil, &agentError{msg: "代理余额不足，无法扣减"}
	}
	var balanceAfter string
	if err := tx.QueryRow(ctx,
		`SELECT balance::text FROM agents WHERE id = $1`, agent.ID).Scan(&balanceAfter); err != nil {
		return 0, "", "", nil, err
	}
	balanceAfter = decMoney2(balanceAfter)
	var notePtr *string
	if note != "" {
		notePtr = &note
	}
	now := shanghaiNowNaive()
	var logID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO agent_balance_logs
		 (agent_id, kind, amount, balance_after, note, operator_id, created_at)
		 VALUES ($1, 'admin_adjust', $2::numeric, $3::numeric, $4, $5, $6)
		 RETURNING id`,
		agent.ID, amount, balanceAfter, notePtr, operatorID, now).Scan(&logID)
	if err != nil {
		return 0, "", "", nil, err
	}
	return logID, amount, balanceAfter, &now, nil
}

type agentPurchaseRow struct {
	ID        int64
	AgentID   int64
	PlanID    int64
	PlanName  string
	RealmID   int64
	CodeType  int64
	Quantity  int64
	FaceValue string
	Rate      string
	UnitCost  string
	TotalCost string
	CreatedAt *time.Time
}

// purchaseCodes 对齐 agents.purchase_codes（不提交）。
func (s *Server) purchaseCodes(ctx context.Context, tx pgx.Tx,
	agent *agentRow, plan *planRow, codeType, quantity int64, note string) (*agentPurchaseRow, []*regCodeRow, error) {
	if !agent.IsActive {
		return nil, nil, &agentError{msg: "代理身份已取消，不能进货"}
	}
	var level *agentLevelRow
	var err error
	if agent.LevelID != nil {
		level, err = s.levelByIDQ(ctx, tx, *agent.LevelID)
		if err != nil {
			return nil, nil, err
		}
	}
	if level == nil || !level.IsActive {
		return nil, nil, &agentError{msg: "代理等级已停用，不能进货，请联系管理员"}
	}
	if !plan.IsActive {
		return nil, nil, &agentError{msg: "该套餐已停售，不能进货"}
	}
	if codeType != codeTypeRenew {
		return nil, nil, &agentError{msg: "代理只能进货续期码"}
	}
	if quantity < 1 || quantity > 100 {
		return nil, nil, &agentError{msg: "单次进货数量须在 1-100 之间"}
	}
	face := decMoney2(plan.Price)
	if r, _ := ratParse(face); r == nil || r.Sign() <= 0 {
		return nil, nil, &agentError{msg: "该套餐未定价，不能进货"}
	}
	unit := discountedUnitPrice(face, level.DiscountRate)
	total := decMoney2(ratFormat(ratQuantize(
		new(big.Rat).Mul(mustRat(unit), new(big.Rat).SetInt64(quantity)), 2), 2))
	targetRealm, err := s.codeRealmID(ctx, tx, plan.RealmID)
	if err != nil {
		return nil, nil, err
	}
	if r, _ := s.realmByID(ctx, tx, targetRealm); r == nil {
		return nil, nil, &agentError{msg: fmt.Sprintf("套餐归属服不存在: #%d", targetRealm)}
	}
	tag, err := tx.Exec(ctx,
		`UPDATE agents SET balance = balance - $2::numeric
		 WHERE id = $1 AND balance >= $2::numeric`, agent.ID, total)
	if err != nil {
		return nil, nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, nil, &agentError{msg: fmt.Sprintf(
			"进货余额不足：本次进货需 %s，请联系管理员补充余额", total)}
	}
	now := shanghaiNowNaive()
	var purchaseID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO agent_purchases
		 (agent_id, plan_id, plan_name, realm_id, code_type, quantity,
		  face_value, discount_rate, unit_cost, total_cost, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8::numeric,
		  $9::numeric, $10::numeric, $11) RETURNING id`,
		agent.ID, plan.ID, plan.Name, targetRealm, codeType, quantity,
		face, level.DiscountRate, unit, total, now).Scan(&purchaseID)
	if err != nil {
		return nil, nil, err
	}
	batchID := newBatchID()
	var created []*regCodeRow
	for index := int64(1); index <= quantity; index++ {
		raw := ""
		for attempt := 0; attempt < 20; attempt++ {
			candidate := renderCode(codeType, int64PtrVal(plan.DurationDays),
				"base32-20", false, int(index))
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS(SELECT 1 FROM registration_codes WHERE code = $1)`,
				candidate).Scan(&exists); err != nil {
				return nil, nil, err
			}
			if !exists {
				raw = candidate
				break
			}
		}
		if raw == "" {
			return nil, nil, &agentError{msg: "卡码生成冲突，请重试"}
		}
		var notePtr *string
		if note != "" {
			notePtr = &note
		}
		var codeID int64
		err := tx.QueryRow(ctx,
			`INSERT INTO registration_codes
			 (code, max_uses, use_count, is_active, note, expires_at,
			  created_by, created_at, realm_id, code_type, days, source,
			  reward_type, agent_id, agent_purchase_id, batch_id,
			  balance_value, discount_pct)
			 VALUES ($1, 1, 0, true, $2, NULL, $3, $4, $5, $6, $7, 'agent',
			  'subscription', $8, $9, $10, 0, 0) RETURNING id`,
			raw, notePtr, agent.UserID, now, targetRealm, codeType,
			plan.DurationDays, agent.ID, purchaseID, batchID).Scan(&codeID)
		if err != nil {
			return nil, nil, err
		}
		created = append(created, &regCodeRow{
			id: codeID, code: raw, days: plan.DurationDays,
		})
	}
	var balanceAfter string
	if err := tx.QueryRow(ctx,
		`SELECT balance::text FROM agents WHERE id = $1`, agent.ID).Scan(&balanceAfter); err != nil {
		return nil, nil, err
	}
	negTotal := ratFormat(new(big.Rat).Neg(mustRat(total)), 2)
	logNote := fmt.Sprintf("进货 %s × %d", plan.Name, quantity)
	if _, err := tx.Exec(ctx,
		`INSERT INTO agent_balance_logs
		 (agent_id, kind, amount, balance_after, note, operator_id, ref_id, created_at)
		 VALUES ($1, 'purchase', $2::numeric, $3::numeric, $4, $5, $6, $7)`,
		agent.ID, negTotal, decMoney2(balanceAfter), logNote,
		agent.UserID, purchaseID, now); err != nil {
		return nil, nil, err
	}
	return &agentPurchaseRow{
		ID: purchaseID, AgentID: agent.ID, PlanID: plan.ID,
		PlanName: plan.Name, RealmID: targetRealm, CodeType: codeType,
		Quantity: quantity, FaceValue: face, Rate: level.DiscountRate,
		UnitCost: unit, TotalCost: total, CreatedAt: &now,
	}, created, nil
}

// discountedUnitPrice 对齐 agents.discounted_unit_price。
func discountedUnitPrice(faceText, rateText string) string {
	fr, _ := ratParse(decMoney2(faceText))
	rr, _ := ratParse(rateText)
	if fr == nil || rr == nil {
		return "0.00"
	}
	return ratFormat(ratQuantize(new(big.Rat).Mul(fr, rr), 2), 2)
}

// ---------- 管理端 DTO ----------

// adminLevelDTO 对齐 agents_admin.level_dto。
func (s *Server) adminLevelDTO(ctx context.Context, l *agentLevelRow) *PyObj {
	var count int64
	_ = s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agents WHERE level_id = $1`, l.ID).Scan(&count)
	out := newPyObj()
	out.Set("id", l.ID)
	out.Set("name", l.Name)
	out.Set("discount_rate", decFloat(l.DiscountRate))
	out.Set("sort_order", int64PtrVal(l.SortOrder))
	out.Set("is_active", l.IsActive)
	out.Set("agent_count", count)
	out.Set("created_at", pyISOPtr(l.CreatedAt))
	return out
}

// adminAgentDTO 复用 econ_admin3.go 的 S6 实现（同口径）。

// parseRateRaw 对齐 _parse_rate（Decimal(str(raw))，(0,1]）。
// 返回 (rateText, ok)。
func parseRateRaw(v any) (string, bool) {
	var text string
	switch t := v.(type) {
	case PyNum:
		text = t.Raw
	case string:
		text = t
	default:
		return "", false
	}
	r, ok := ratParse(strings.TrimSpace(text))
	if !ok || r == nil {
		return "", false
	}
	if r.Sign() <= 0 || r.Cmp(new(big.Rat).SetInt64(1)) > 0 {
		return "", false
	}
	// Decimal(str(float)) 的文本形态：JSON 数字原文即 str(float) 近似；
	// 落库 Numeric(5,4) 由 PG 量化。
	return decNormalizeF(ratFormat(ratQuantize(r, 10), 10)), true
}

// ---------- 管理端写端点 ----------

// hAdminAgentAssign POST /api/admin/agents
func (s *Server) hAdminAgentAssign(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "user_id", kind: kindInt, optional: true},
		defStrField("username", "", 0, -1),
		{name: "level_id", kind: kindInt},
	})
	if !ok {
		return
	}
	levelID, _ := fields["level_id"].(int64)
	level, err := s.agentLevelByID(ctx, &levelID)
	if err != nil || level == nil {
		writeDetail(w, http.StatusNotFound, "代理等级不存在")
		return
	}
	var userID int64
	var username string
	if v, present := fields["user_id"]; present && v != nil {
		userID, _ = v.(int64)
		u := s.fullUserByIDOpt(ctx, userID)
		if u == nil {
			writeDetail(w, http.StatusNotFound, "用户不存在")
			return
		}
		username = u.Username
	} else {
		name, _ := fields["username"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			writeDetail(w, http.StatusBadRequest, "请提供 user_id 或 username")
			return
		}
		matches := s.findUsersByUsernameCI(ctx, name)
		if len(matches) == 0 {
			writeDetail(w, http.StatusNotFound, fmt.Sprintf("用户不存在：%s", name))
			return
		}
		if len(matches) > 1 {
			writeDetail(w, http.StatusBadRequest, fmt.Sprintf("用户名不唯一：%s", name))
			return
		}
		userID = matches[0]
		u := s.fullUserByIDOpt(ctx, userID)
		if u != nil {
			username = u.Username
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	existing, err := s.agentByUserQ(ctx, tx, userID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	now := shanghaiNowNaive()
	var agentID int64
	if existing == nil {
		err = tx.QueryRow(ctx,
			`INSERT INTO agents (user_id, level_id, balance, is_active, created_at)
			 VALUES ($1, $2, 0, true, $3) RETURNING id`,
			userID, levelID, now).Scan(&agentID)
	} else {
		agentID = existing.ID
		_, err = tx.Exec(ctx,
			`UPDATE agents SET level_id = $2, is_active = true WHERE id = $1`,
			agentID, levelID)
	}
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "assign_agent", "agent", &agentID,
		map[string]any{"user_id": userID, "username": username, "level_id": levelID},
		clientIP(r))
	agent, err := s.agentByIDQ(ctx, s.pool, agentID)
	if err != nil || agent == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	dto, err := s.adminAgentDTO(ctx, agent)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("agent", dto)
	writeJSON(w, http.StatusOK, out)
}

// hAdminAgentUpdate PATCH /api/admin/agents/{agent_id}
func (s *Server) hAdminAgentUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	agentID, err := strconv.ParseInt(params["agent_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "代理不存在")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "level_id", kind: kindInt, optional: true},
		optBoolField("is_active"),
		optStrField("note", -1),
	})
	if !ok {
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	agent, err := s.agentByIDQ(ctx, tx, agentID)
	if err != nil || agent == nil {
		writeDetail(w, http.StatusNotFound, "代理不存在")
		return
	}
	if v, present := fields["level_id"]; present && v != nil {
		lid, _ := v.(int64)
		level, err := s.levelByIDQ(ctx, tx, lid)
		if err != nil || level == nil {
			writeDetail(w, http.StatusNotFound, "代理等级不存在")
			return
		}
		if _, err := tx.Exec(ctx,
			`UPDATE agents SET level_id = $2 WHERE id = $1`, agentID, lid); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		agent.LevelID = &lid
	}
	if v, present := body.Vals["is_active"]; present && v != nil {
		if b, isBool := v.(bool); isBool {
			if _, err := tx.Exec(ctx,
				`UPDATE agents SET is_active = $2 WHERE id = $1`, agentID, b); err != nil {
				writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
				return
			}
			agent.IsActive = b
		}
	}
	if v, present := fields["note"]; present && v != nil {
		note, _ := v.(string)
		var notePtr *string
		if note != "" {
			notePtr = &note
		}
		if _, err := tx.Exec(ctx,
			`UPDATE agents SET note = $2 WHERE id = $1`, agentID, notePtr); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "update_agent", "agent", &agentID,
		map[string]any{"level_id": intPtrOrNil(agent.LevelID), "is_active": agent.IsActive},
		clientIP(r))
	agent, err = s.agentByIDQ(ctx, s.pool, agentID)
	if err != nil || agent == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	dto, err := s.adminAgentDTO(ctx, agent)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("agent", dto)
	writeJSON(w, http.StatusOK, out)
}

// hAdminAgentBalance POST /api/admin/agents/{agent_id}/balance
func (s *Server) hAdminAgentBalance(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	agentID, err := strconv.ParseInt(params["agent_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "代理不存在")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("amount"),
		defStrField("note", "", 0, -1),
	})
	if !ok {
		return
	}
	amountRaw, _ := fields["amount"].(string)
	amountRat, parseOK := ratParse(strings.TrimSpace(amountRaw))
	if !parseOK || amountRat == nil {
		writeDetail(w, http.StatusBadRequest, "金额非法")
		return
	}
	amountText := ratFormat(amountRat, 10)
	note, _ := fields["note"].(string)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	agent, err := s.agentByIDQ(ctx, tx, agentID)
	if err != nil || agent == nil {
		writeDetail(w, http.StatusNotFound, "代理不存在")
		return
	}
	logID, amount, balanceAfter, logCreatedAt, aerr := s.agentAdjustBalance(ctx, tx, agent, amountText, note, admin.ID)
	if aerr != nil {
		if ae, isAE := aerr.(*agentError); isAE {
			writeDetail(w, http.StatusBadRequest, ae.msg)
			return
		}
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "adjust_agent_balance", "agent", &agentID,
		map[string]any{"amount": strings.TrimSpace(amountRaw), "note": note}, clientIP(r))
	agent, err = s.agentByIDQ(ctx, s.pool, agentID)
	if err != nil || agent == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	dto, err := s.adminAgentDTO(ctx, agent)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	logObj := newPyObj()
	logObj.Set("id", logID)
	logObj.Set("amount", decFloat(decMoney2(amount)))
	logObj.Set("balance_after", decFloat(balanceAfter))
	logObj.Set("note", note)
	logObj.Set("created_at", pyISOPtr(logCreatedAt))
	out := newPyObj()
	out.Set("success", true)
	out.Set("agent", dto)
	out.Set("log", logObj)
	writeJSON(w, http.StatusOK, out)
}

// hAdminLevelCreate POST /api/admin/agents/levels
func (s *Server) hAdminLevelCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("name", 1, 50),
		{name: "discount_rate", kind: kindAny},
		intField("sort_order", 0, true),
	})
	if !ok {
		return
	}
	name := strings.TrimSpace(fields["name"].(string))
	if name == "" {
		writeDetail(w, http.StatusBadRequest, "等级名称不能为空")
		return
	}
	rateText, rateOK := parseRateRaw(fields["discount_rate"])
	if !rateOK {
		// _parse_rate 先解析后验界：解析失败与越界文案不同
		if _, parseOK := ratParse(rateRawText(fields["discount_rate"])); !parseOK {
			writeDetail(w, http.StatusBadRequest, "折扣率非法")
		} else {
			writeDetail(w, http.StatusBadRequest, "折扣率须在 (0, 1] 之间（0.8 = 八折进货）")
		}
		return
	}
	var dup bool
	_ = s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM agent_levels WHERE name = $1)`, name).Scan(&dup)
	if dup {
		writeDetail(w, http.StatusBadRequest, fmt.Sprintf("等级名称已存在：%s", name))
		return
	}
	sortOrder, _ := fields["sort_order"].(int64)
	now := shanghaiNowNaive()
	var levelID int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO agent_levels (name, discount_rate, sort_order, is_active, created_at)
		 VALUES ($1, $2::numeric, $3, true, $4) RETURNING id`,
		name, rateText, sortOrder, now).Scan(&levelID)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, fmt.Sprintf("等级名称已存在：%s", name))
		return
	}
	s.auditSync(ctx, admin.ID, "create_agent_level", "agent_level", &levelID,
		map[string]any{"name": name, "discount_rate": rateText}, clientIP(r))
	level, err := s.levelByIDQ(ctx, s.pool, levelID)
	if err != nil || level == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("level", s.adminLevelDTO(ctx, level))
	writeJSON(w, http.StatusOK, out)
}

// rateRawText 提取 discount_rate 的原始文本（供 _parse_rate 两段文案区分）。
func rateRawText(v any) string {
	switch t := v.(type) {
	case PyNum:
		return t.Raw
	case string:
		return t
	}
	return ""
}

// hAdminLevelUpdate PATCH /api/admin/agents/levels/{level_id}
func (s *Server) hAdminLevelUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	levelID, err := strconv.ParseInt(params["level_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "代理等级不存在")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		optStrField("name", 50),
		{name: "discount_rate", kind: kindAny, optional: true},
		{name: "sort_order", kind: kindInt, optional: true},
		optBoolField("is_active"),
	})
	if !ok {
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	level, err := s.levelByIDQ(ctx, tx, levelID)
	if err != nil || level == nil {
		writeDetail(w, http.StatusNotFound, "代理等级不存在")
		return
	}
	if v, present := fields["name"]; present && v != nil {
		name := strings.TrimSpace(v.(string))
		if name == "" {
			writeDetail(w, http.StatusBadRequest, "等级名称不能为空")
			return
		}
		var dup bool
		_ = tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM agent_levels WHERE name = $1 AND id != $2)`,
			name, levelID).Scan(&dup)
		if dup {
			writeDetail(w, http.StatusBadRequest, fmt.Sprintf("等级名称已存在：%s", name))
			return
		}
		if _, err := tx.Exec(ctx,
			`UPDATE agent_levels SET name = $2 WHERE id = $1`, levelID, name); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		level.Name = name
	}
	if v, present := fields["discount_rate"]; present && v != nil {
		rateText, rateOK := parseRateRaw(v)
		if !rateOK {
			if _, parseOK := ratParse(rateRawText(v)); !parseOK {
				writeDetail(w, http.StatusBadRequest, "折扣率非法")
			} else {
				writeDetail(w, http.StatusBadRequest, "折扣率须在 (0, 1] 之间（0.8 = 八折进货）")
			}
			return
		}
		if _, err := tx.Exec(ctx,
			`UPDATE agent_levels SET discount_rate = $2::numeric WHERE id = $1`,
			levelID, rateText); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		level.DiscountRate = rateText
	}
	if v, present := fields["sort_order"]; present && v != nil {
		so, _ := v.(int64)
		if _, err := tx.Exec(ctx,
			`UPDATE agent_levels SET sort_order = $2 WHERE id = $1`, levelID, so); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		level.SortOrder = &so
	}
	if v, present := body.Vals["is_active"]; present && v != nil {
		if b, isBool := v.(bool); isBool {
			if _, err := tx.Exec(ctx,
				`UPDATE agent_levels SET is_active = $2 WHERE id = $1`, levelID, b); err != nil {
				writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
				return
			}
			level.IsActive = b
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "update_agent_level", "agent_level", &levelID,
		map[string]any{"name": level.Name, "discount_rate": level.DiscountRate,
			"is_active": level.IsActive}, clientIP(r))
	level, err = s.levelByIDQ(ctx, s.pool, levelID)
	if err != nil || level == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("level", s.adminLevelDTO(ctx, level))
	writeJSON(w, http.StatusOK, out)
}

// hAdminLevelDelete DELETE /api/admin/agents/levels/{level_id}
func (s *Server) hAdminLevelDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	levelID, err := strconv.ParseInt(params["level_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "代理等级不存在")
		return
	}
	level, err := s.levelByIDQ(ctx, s.pool, levelID)
	if err != nil || level == nil {
		writeDetail(w, http.StatusNotFound, "代理等级不存在")
		return
	}
	var inUse int64
	_ = s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agents WHERE level_id = $1`, levelID).Scan(&inUse)
	if inUse > 0 {
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("该等级下还有 %d 个代理，不能删除；可先改等级或停用", inUse))
		return
	}
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM agent_levels WHERE id = $1`, levelID); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "delete_agent_level", "agent_level", &levelID,
		map[string]any{"name": level.Name}, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 用户进货 ----------

// hAgentPurchase POST /api/user/agent/purchase
func (s *Server) hAgentPurchase(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	if full := s.fullUserByIDOpt(ctx, u.ID); full != nil {
		if herr := forbidSubAccount(full); herr != nil {
			writeDetail(w, herr.status, herr.detail)
			return
		}
	}
	agent, err := s.activeAgent(ctx, u.ID)
	if err != nil || agent == nil {
		writeDetail(w, http.StatusForbidden, "你不是代理")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "plan_id", kind: kindInt},
		intField("code_type", 2, true),
		intField("quantity", 1, true),
		defStrField("note", "", 0, -1),
	})
	if !ok {
		return
	}
	quantity, _ := fields["quantity"].(int64)
	if quantity < 1 || quantity > 100 {
		typ, msg, ctxKey, ctxVal := "less_than_equal", "Input should be less than or equal to 100", "le", int64(100)
		if quantity < 1 {
			typ, msg, ctxKey, ctxVal = "greater_than_equal", "Input should be greater than or equal to 1", "ge", int64(1)
		}
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "quantity"},
			msg: msg, typ: typ, input: quantity, ctx: map[string]any{ctxKey: ctxVal}}})
		return
	}
	planID, _ := fields["plan_id"].(int64)
	plan, err := s.planByIDQ(ctx, s.pool, planID)
	if err != nil || plan == nil {
		writeDetail(w, http.StatusNotFound, "套餐不存在")
		return
	}
	codeType, _ := fields["code_type"].(int64)
	note, _ := fields["note"].(string)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	agentTx, err := s.agentByIDQ(ctx, tx, agent.ID)
	if err != nil || agentTx == nil {
		writeDetail(w, http.StatusForbidden, "你不是代理")
		return
	}
	purchase, created, aerr := s.purchaseCodes(ctx, tx, agentTx, plan, codeType, quantity, note)
	if aerr != nil {
		if ae, isAE := aerr.(*agentError); isAE {
			writeDetail(w, http.StatusBadRequest, ae.msg)
			return
		}
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("purchase", agentPurchaseDTO(purchase.ID, purchase.AgentID,
		&purchase.PlanID, &purchase.PlanName, &purchase.RealmID,
		&purchase.CodeType, &purchase.Quantity, purchase.FaceValue,
		purchase.Rate, purchase.UnitCost, purchase.TotalCost,
		purchase.CreatedAt))
	codesArr := make([]any, 0, len(created))
	for _, c := range created {
		co := newPyObj()
		co.Set("id", c.id)
		co.Set("code", c.code)
		co.Set("days_text", formatDays(c.days))
		co.Set("expires_at", nil)
		codesArr = append(codesArr, co)
	}
	out.Set("codes", codesArr)
	writeJSON(w, http.StatusOK, out)
}
