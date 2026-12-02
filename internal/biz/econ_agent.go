package biz

import (
	"context"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件是 S6 的代理中心用户面（api/agent_center.py 读端点）与
// 流量读面（api/traffic.py GET + traffic_quota.py 汇总口径）。
// 代理进货 POST / 流量兑换与购买 POST 归 S7。

// ---------- 代理服务层（backend/agents.py） ----------

type agentRow struct {
	ID        int64
	UserID    int64
	LevelID   *int64
	Balance   string
	IsActive  bool
	Note      *string
	CreatedAt *time.Time
}

const agentCols = `id, user_id, level_id, balance::text, is_active, note, created_at`

func scanAgent(row interface{ Scan(...any) error }) (*agentRow, error) {
	a := &agentRow{}
	err := row.Scan(&a.ID, &a.UserID, &a.LevelID, &a.Balance, &a.IsActive,
		&a.Note, &a.CreatedAt)
	return a, err
}

// activeAgent 对齐 agents.get_active_agent。
func (s *Server) activeAgent(ctx context.Context, userID int64) (*agentRow, error) {
	a, err := scanAgent(s.pool.QueryRow(ctx,
		`SELECT `+agentCols+` FROM agents WHERE user_id = $1`, userID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !a.IsActive {
		return nil, nil
	}
	return a, nil
}

type agentLevelRow struct {
	ID           int64
	Name         string
	DiscountRate string
	SortOrder    *int64
	IsActive     bool
	CreatedAt    *time.Time
}

const agentLevelCols = `id, name, discount_rate::text, sort_order, is_active, created_at`

func scanAgentLevel(row interface{ Scan(...any) error }) (*agentLevelRow, error) {
	l := &agentLevelRow{}
	err := row.Scan(&l.ID, &l.Name, &l.DiscountRate, &l.SortOrder, &l.IsActive,
		&l.CreatedAt)
	return l, err
}

func (s *Server) agentLevelByID(ctx context.Context, id *int64) (*agentLevelRow, error) {
	if id == nil {
		return nil, nil
	}
	l, err := scanAgentLevel(s.pool.QueryRow(ctx,
		`SELECT `+agentLevelCols+` FROM agent_levels WHERE id = $1`, *id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return l, err
}

// agentProfile 对齐 agent_center._agent_profile。
func (s *Server) agentProfile(ctx context.Context, a *agentRow) (*PyObj, error) {
	level, err := s.agentLevelByID(ctx, a.LevelID)
	if err != nil {
		return nil, err
	}
	o := newPyObj()
	o.Set("id", a.ID)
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
	return o, nil
}

// agentSummary 对齐 agents.agent_summary。
func (s *Server) agentSummary(ctx context.Context, agentID int64) (*PyObj, error) {
	var qty int64
	var cost string
	err := s.pool.QueryRow(ctx,
		`SELECT coalesce(sum(quantity), 0), coalesce(sum(total_cost), 0)::text
		 FROM agent_purchases WHERE agent_id = $1`, agentID).Scan(&qty, &cost)
	if err != nil {
		return nil, err
	}
	var salesCount int64
	var face, salesCost string
	err = s.pool.QueryRow(ctx,
		`SELECT count(id), coalesce(sum(face_value), 0)::text,
		        coalesce(sum(unit_cost), 0)::text
		 FROM agent_sales WHERE agent_id = $1`, agentID).Scan(&salesCount, &face, &salesCost)
	if err != nil {
		return nil, err
	}
	o := newPyObj()
	o.Set("purchase_quantity", qty)
	o.Set("purchase_cost_total", decMoneyFloat(cost))
	o.Set("sales_count", salesCount)
	o.Set("sales_face_total", decMoneyFloat(face))
	o.Set("sales_cost_total", decMoneyFloat(salesCost))
	return o, nil
}

// salesBuckets 对齐 agents.sales_buckets。
func (s *Server) salesBuckets(ctx context.Context, agentID *int64) (daily, monthly []any, err error) {
	query := `SELECT created_at, face_value::text FROM agent_sales`
	args := []any{}
	if agentID != nil {
		query += ` WHERE agent_id = $1`
		args = append(args, *agentID)
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type salePoint struct {
		at   time.Time
		face string
	}
	var points []salePoint
	for rows.Next() {
		var at *time.Time
		var face *string
		if err := rows.Scan(&at, &face); err != nil {
			return nil, nil, err
		}
		if at == nil {
			continue
		}
		f := "0"
		if face != nil {
			f = *face
		}
		points = append(points, salePoint{at: *at, face: f})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	now := shanghaiNowNaive()
	type bucket struct {
		period string
		count  int64
		face   *big.Rat
	}
	newBucket := func(period string) *bucket {
		return &bucket{period: period, face: new(big.Rat)}
	}
	var dailyB []*bucket
	dailyIdx := map[string]*bucket{}
	for i := 29; i >= 0; i-- {
		day := now.AddDate(0, 0, -i).Format("2006-01-02")
		b := newBucket(day)
		dailyB = append(dailyB, b)
		dailyIdx[day] = b
	}
	var monthlyB []*bucket
	monthlyIdx := map[string]*bucket{}
	year, month := now.Year(), int(now.Month())
	for i := 0; i < 12; i++ {
		key := pad4(year) + "-" + pad2(month)
		b := newBucket(key)
		monthlyB = append(monthlyB, b)
		monthlyIdx[key] = b
		month--
		if month == 0 {
			year, month = year-1, 12
		}
	}
	for _, p := range points {
		dayKey := p.at.Format("2006-01-02")
		if b, ok := dailyIdx[dayKey]; ok {
			b.count++
			if r, ok2 := ratParse(p.face); ok2 {
				b.face.Add(b.face, r)
			}
		}
		monthKey := p.at.Format("2006-01")
		if b, ok := monthlyIdx[monthKey]; ok {
			b.count++
			if r, ok2 := ratParse(p.face); ok2 {
				b.face.Add(b.face, r)
			}
		}
	}
	render := func(bs []*bucket) []any {
		out := []any{}
		for _, b := range bs {
			o := newPyObj()
			o.Set("period", b.period)
			o.Set("count", b.count)
			o.Set("face_total", decFloat(ratFormat(ratQuantize(b.face, 2), 2)))
			out = append(out, o)
		}
		return out
	}
	return render(dailyB), render(monthlyB), nil
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

func pad4(n int) string {
	s := strconv.Itoa(n)
	for len(s) < 4 {
		s = "0" + s
	}
	return s
}

// ---------- 代理 DTO（agents_admin 的 _log/_purchase/_sale_dto） ----------

func agentLogDTO(id, agentID int64, kind, amount, balanceAfter string,
	note *string, refID *int64, createdAt *time.Time) *PyObj {
	o := newPyObj()
	o.Set("id", id)
	o.Set("agent_id", agentID)
	o.Set("kind", kind)
	o.Set("amount", decFloat(amount))
	o.Set("balance_after", decFloat(balanceAfter))
	n := ""
	if note != nil {
		n = *note
	}
	o.Set("note", n)
	o.Set("ref_id", intPtrOrNil(refID))
	o.Set("created_at", pyISOPtr(createdAt))
	return o
}

func agentPurchaseDTO(id, agentID int64, planID *int64, planName *string,
	realmID *int64, codeType *int64, quantity *int64,
	face, rate, unit, total string, createdAt *time.Time) *PyObj {
	o := newPyObj()
	o.Set("id", id)
	o.Set("agent_id", agentID)
	o.Set("plan_id", intPtrOrNil(planID))
	pn := ""
	if planName != nil {
		pn = *planName
	}
	o.Set("plan_name", pn)
	o.Set("realm_id", intPtrOrNil(realmID))
	o.Set("code_type", intPtrOrNil(codeType))
	o.Set("quantity", intPtrOrNil(quantity))
	o.Set("face_value", decFloat(face))
	o.Set("discount_rate", decFloat(rate))
	o.Set("unit_cost", decFloat(unit))
	o.Set("total_cost", decFloat(total))
	o.Set("created_at", pyISOPtr(createdAt))
	return o
}

// ---------- 代理中心端点 ----------

func (s *Server) requireAgent(w http.ResponseWriter, r *http.Request) (*webUser, *agentRow, bool) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return nil, nil, false
	}
	a, err := s.activeAgent(r.Context(), u.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return nil, nil, false
	}
	if a == nil {
		writeDetail(w, http.StatusForbidden, "你不是代理")
		return nil, nil, false
	}
	return u, a, true
}

// hAgentMe GET /api/user/agent/me
func (s *Server) hAgentMe(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	a, err := s.activeAgent(ctx, u.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	if a == nil {
		out.Set("is_agent", false)
		out.Set("agent", nil)
		writeJSON(w, http.StatusOK, out)
		return
	}
	profile, err := s.agentProfile(ctx, a)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out.Set("is_agent", true)
	out.Set("agent", profile)
	writeJSON(w, http.StatusOK, out)
}

// hAgentProducts GET /api/user/agent/products
func (s *Server) hAgentProducts(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, a, ok := s.requireAgent(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	level, err := s.agentLevelByID(ctx, a.LevelID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if level == nil {
		// Python list_products 直接取 level.discount_rate：等级
		// 缺失时 AttributeError → 500（_agent_profile 才有兜底）。
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rateText := level.DiscountRate
	rateFloat := decFloat(rateText)
	rows, err := s.pool.Query(ctx,
		`SELECT `+planCols+` FROM subscription_plans
		 WHERE is_active = true ORDER BY sort_order, id`)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	products := []any{}
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		face := decMoney2(p.Price)
		if fr, _ := ratParse(face); fr == nil || fr.Sign() <= 0 {
			continue
		}
		// discounted_unit_price = money(face × rate)。
		fr, _ := ratParse(face)
		rr, _ := ratParse(rateText)
		unit := ratFormat(ratQuantize(new(big.Rat).Mul(fr, rr), 2), 2)
		o := newPyObj()
		o.Set("plan_id", p.ID)
		o.Set("name", p.Name)
		desc := ""
		if p.Description != nil {
			desc = *p.Description
		}
		o.Set("description", desc)
		o.Set("duration_days", intPtrOrNil(p.DurationDays))
		o.Set("realm_id", intPtrOrNil(p.RealmID))
		o.Set("face_value", decFloat(face))
		o.Set("unit_cost", decFloat(unit))
		o.Set("discount_rate", rateFloat)
		products = append(products, o)
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("products", products)
	writeJSON(w, http.StatusOK, out)
}

// agentPageParams 解析 agent 簇的 limit/offset（FastAPI int 声明
// + pagination_params 钳制）。
func agentPageParams(w http.ResponseWriter, r *http.Request) (int64, int64, bool) {
	limit, ok := reqQueryInt(w, r, "limit", 50)
	if !ok {
		return 0, 0, false
	}
	offset, ok := reqQueryInt(w, r, "offset", 0)
	if !ok {
		return 0, 0, false
	}
	limit, offset = paginationClamp(limit, offset)
	return limit, offset, true
}

// hAgentCodes GET /api/user/agent/codes
func (s *Server) hAgentCodes(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, a, ok := s.requireAgent(w, r)
	if !ok {
		return
	}
	limit, offset, ok := agentPageParams(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM registration_codes WHERE agent_id = $1`,
		a.ID).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+regCodeCols+` FROM registration_codes
		 WHERE agent_id = $1 ORDER BY id DESC LIMIT $2 OFFSET $3`,
		a.ID, limit, offset)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	var codes []*regCodeRow
	for rows.Next() {
		c, err := scanRegCode(rows)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		codes = append(codes, c)
	}
	if err := rows.Err(); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	names := s.realmNamesAll(ctx)
	creatorSet := map[int64]bool{}
	agentSet := map[int64]bool{}
	for _, c := range codes {
		if c.createdBy != nil {
			creatorSet[*c.createdBy] = true
		}
		if c.agentID != nil {
			agentSet[*c.agentID] = true
		}
	}
	creators := s.usernameMap(ctx, creatorSet)
	agentNames := map[int64]string{}
	for id := range agentSet {
		agentNames[id] = s.resolveAgentName(ctx, &id)
	}
	now := shanghaiNowNaive()
	state := r.URL.Query().Get("state")
	items := []any{}
	for _, c := range codes {
		creatorName := ""
		if c.createdBy != nil {
			creatorName = creators[*c.createdBy]
		}
		agentName := ""
		if c.agentID != nil {
			agentName = agentNames[*c.agentID]
		}
		dto := s.codeDTO(c, now, names, s.codeUsedByList(ctx, c.usedBy),
			creatorName, agentName)
		if state != "" {
			if st, _ := dto.Vals["state"].(string); st != state {
				continue
			}
		}
		items = append(items, dto)
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("codes", items)
	writeJSON(w, http.StatusOK, out)
}

// hAgentLedger GET /api/user/agent/ledger
func (s *Server) hAgentLedger(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, a, ok := s.requireAgent(w, r)
	if !ok {
		return
	}
	limit, offset, ok := agentPageParams(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_balance_logs WHERE agent_id = $1`,
		a.ID).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, agent_id, kind, amount::text, balance_after::text,
		        note, ref_id, created_at
		 FROM agent_balance_logs WHERE agent_id = $1
		 ORDER BY id DESC LIMIT $2 OFFSET $3`, a.ID, limit, offset)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id, agentID int64
		var kind, amount, balanceAfter string
		var note *string
		var refID *int64
		var createdAt *time.Time
		if err := rows.Scan(&id, &agentID, &kind, &amount, &balanceAfter,
			&note, &refID, &createdAt); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		items = append(items, agentLogDTO(id, agentID, kind, amount,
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

// hAgentPurchases GET /api/user/agent/purchases
func (s *Server) hAgentPurchases(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, a, ok := s.requireAgent(w, r)
	if !ok {
		return
	}
	limit, offset, ok := agentPageParams(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_purchases WHERE agent_id = $1`,
		a.ID).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, agent_id, plan_id, plan_name, realm_id, code_type,
		        quantity, face_value::text, discount_rate::text,
		        unit_cost::text, total_cost::text, created_at
		 FROM agent_purchases WHERE agent_id = $1
		 ORDER BY id DESC LIMIT $2 OFFSET $3`, a.ID, limit, offset)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id, agentID int64
		var planID, realmID, codeType, quantity *int64
		var planName *string
		var face, rate, unit, totalCost string
		var createdAt *time.Time
		if err := rows.Scan(&id, &agentID, &planID, &planName, &realmID,
			&codeType, &quantity, &face, &rate, &unit, &totalCost,
			&createdAt); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		items = append(items, agentPurchaseDTO(id, agentID, planID,
			planName, realmID, codeType, quantity, face, rate, unit,
			totalCost, createdAt))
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

// agentSaleDTO 组装 _sale_dto（code/buyer 名由调用方批量查）。
func agentSaleDTO(id, agentID int64, codeID *int64, code string,
	purchaseID *int64, buyerID *int64, buyerName, face, unit string,
	createdAt *time.Time) *PyObj {
	o := newPyObj()
	o.Set("id", id)
	o.Set("agent_id", agentID)
	o.Set("code_id", intPtrOrNil(codeID))
	o.Set("code", code)
	o.Set("purchase_id", intPtrOrNil(purchaseID))
	o.Set("buyer_user_id", intPtrOrNil(buyerID))
	o.Set("buyer_username", buyerName)
	o.Set("face_value", decFloat(face))
	o.Set("unit_cost", decFloat(unit))
	o.Set("created_at", pyISOPtr(createdAt))
	return o
}

type agentSaleRow struct {
	ID         int64
	AgentID    int64
	CodeID     *int64
	PurchaseID *int64
	BuyerID    *int64
	Face       string
	Unit       string
	CreatedAt  *time.Time
}

const agentSaleCols = `id, agent_id, code_id, purchase_id, buyer_user_id, face_value::text, unit_cost::text, created_at`

func scanAgentSale(row interface{ Scan(...any) error }) (*agentSaleRow, error) {
	s := &agentSaleRow{}
	err := row.Scan(&s.ID, &s.AgentID, &s.CodeID, &s.PurchaseID, &s.BuyerID,
		&s.Face, &s.Unit, &s.CreatedAt)
	return s, err
}

// agentSaleDTOs 批量组装 _sale_dto 列表（code 与 buyer 名各一次查）。
func (s *Server) agentSaleDTOs(ctx context.Context, sales []*agentSaleRow) []any {
	codeIDs := []int64{}
	buyerIDs := []int64{}
	for _, sl := range sales {
		if sl.CodeID != nil {
			codeIDs = append(codeIDs, *sl.CodeID)
		}
		if sl.BuyerID != nil {
			buyerIDs = append(buyerIDs, *sl.BuyerID)
		}
	}
	codeMap := map[int64]string{}
	if len(codeIDs) > 0 {
		rows, err := s.pool.Query(ctx,
			`SELECT id, code FROM registration_codes WHERE id = ANY($1)`, codeIDs)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id int64
				var code string
				if err := rows.Scan(&id, &code); err == nil {
					codeMap[id] = code
				}
			}
		}
	}
	buyerNames := s.usernamesByID(ctx, s.pool, buyerIDs)
	out := []any{}
	for _, sl := range sales {
		code := ""
		if sl.CodeID != nil {
			code = codeMap[*sl.CodeID]
		}
		buyer := ""
		if sl.BuyerID != nil {
			buyer = buyerNames[*sl.BuyerID]
		}
		out = append(out, agentSaleDTO(sl.ID, sl.AgentID, sl.CodeID, code,
			sl.PurchaseID, sl.BuyerID, buyer, sl.Face, sl.Unit, sl.CreatedAt))
	}
	return out
}

// hAgentSales GET /api/user/agent/sales
func (s *Server) hAgentSales(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, a, ok := s.requireAgent(w, r)
	if !ok {
		return
	}
	limit, offset, ok := agentPageParams(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_sales WHERE agent_id = $1`,
		a.ID).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+agentSaleCols+` FROM agent_sales
		 WHERE agent_id = $1 ORDER BY id DESC LIMIT $2 OFFSET $3`,
		a.ID, limit, offset)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	var sales []*agentSaleRow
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
	out := newPyObj()
	out.Set("total", total)
	out.Set("sales", s.agentSaleDTOs(ctx, sales))
	writeJSON(w, http.StatusOK, out)
}

// hAgentStats GET /api/user/agent/stats
func (s *Server) hAgentStats(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, a, ok := s.requireAgent(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	summary, err := s.agentSummary(ctx, a.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	daily, monthly, err := s.salesBuckets(ctx, &a.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("summary", summary)
	out.Set("daily", daily)
	out.Set("monthly", monthly)
	writeJSON(w, http.StatusOK, out)
}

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
