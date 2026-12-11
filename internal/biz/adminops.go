package biz

// S5b · F12 审计与治理的管理面（api/admin_ops.py 前半）：
//   - 卡码体系（registration-codes：列表/核销记录/统计/批次/
//     生成/改/删）——码的核销与经济写面在 S6/S7，本片只管理面；
//   - 白名单账号（whitelist-accounts）。
// 随机码原文不可对拍：夹具按形状/计数/终态对拍。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// ---- 卡码服务口径（backend/codes.py） ----

var codeTypeNames = map[int64]string{1: "注册码", 2: "续期码", 3: "白名单码"}
var codeTypePrefix = map[int64]string{1: "REG", 2: "REN", 3: "VIP"}

func normalizeCodeDays(days *int64) int64 {
	if days == nil || *days == 0 {
		return 30
	}
	if *days < 0 {
		return -1
	}
	return *days
}

func formatCodeDays(days int64) string {
	if days < 0 {
		return "永久"
	}
	return fmt.Sprintf("%d 天", days)
}

func isHoneypotCode(code string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(code)), "HONEY-")
}

var codeRandomAlphabets = map[string]struct {
	alphabet string
	length   int
}{
	"base32-16":  {"23456789ABCDEFGHJKLMNPQRSTUVWXYZ", 16},
	"base32-20":  {"23456789ABCDEFGHJKLMNPQRSTUVWXYZ", 20},
	"base32-24":  {"23456789ABCDEFGHJKLMNPQRSTUVWXYZ", 24},
	"base32-32":  {"23456789ABCDEFGHJKLMNPQRSTUVWXYZ", 32},
	"hex-20":     {"0123456789ABCDEF", 20},
	"hex-32":     {"0123456789ABCDEF", 32},
	"digits-12":  {"0123456789", 12},
	"digits-16":  {"0123456789", 16},
	"urlsafe-24": {"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", 24},
	"urlsafe-32": {"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", 32},
}

func randomFromAlphabet(alphabet string, n int) string {
	var sb strings.Builder
	max := big.NewInt(int64(len(alphabet)))
	for i := 0; i < n; i++ {
		idx, err := rand.Int(rand.Reader, max)
		if err != nil {
			return ""
		}
		sb.WriteByte(alphabet[idx.Int64()])
	}
	return sb.String()
}

// renderCode 对齐 codes.render_code。
func renderCode(codeType, days int64, algorithm string, decoy bool, index int) string {
	spec, ok := codeRandomAlphabets[algorithm]
	if !ok {
		spec = codeRandomAlphabets["base32-20"]
	}
	randomPart := randomFromAlphabet(spec.alphabet, spec.length)
	if decoy {
		return "HONEY-" + randomPart
	}
	tmpl := "{type}-{random}"
	out := strings.ReplaceAll(tmpl, "{type}", codeTypePrefix[codeType])
	daysText := strconv.FormatInt(days, 10)
	if days < 0 {
		daysText = "PERM"
	}
	out = strings.ReplaceAll(out, "{days}", daysText)
	out = strings.ReplaceAll(out, "{index}", strconv.Itoa(index))
	out = strings.ReplaceAll(out, "{random}", randomPart)
	if !strings.Contains(tmpl, "{random}") {
		out += "-" + randomPart
	}
	if runes := []rune(out); len(runes) > 64 {
		out = string(runes[:64])
	}
	return strings.ToUpper(out)
}

func newBatchID() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)
}

// decimalQuantize2 对齐 agents.money：Decimal(str(v)) 两位
// ROUND_HALF_UP（半值远离零）。返回 (十进制字符串, ok)。
func decimalQuantize2(text string) (string, bool) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(text))
	if !ok {
		return "", false
	}
	scaled := new(big.Rat).Mul(r, big.NewRat(100, 1))
	num := new(big.Int).Set(scaled.Num())
	den := scaled.Denom()
	// floor((2*num + den) / (2*den)) 对正数；负数对称（远离零）。
	half := new(big.Int).Set(den)
	twoNum := new(big.Int).Mul(num, big.NewInt(2))
	var q *big.Int
	if scaled.Sign() >= 0 {
		q = new(big.Int).Div(new(big.Int).Add(twoNum, half), new(big.Int).Mul(den, big.NewInt(2)))
	} else {
		q = new(big.Int).Div(new(big.Int).Sub(twoNum, half), new(big.Int).Mul(den, big.NewInt(2)))
	}
	neg := q.Sign() < 0
	abs := new(big.Int).Abs(q)
	intPart := new(big.Int).Div(abs, big.NewInt(100))
	fracPart := new(big.Int).Mod(abs, big.NewInt(100))
	sign := ""
	if neg {
		sign = "-"
	}
	return fmt.Sprintf("%s%s.%02d", sign, intPart.String(), fracPart.Int64()), true
}

// ---- 卡码行与 DTO ----

type regCodeRow struct {
	id             int64
	code           string
	maxUses        *int64
	useCount       *int64
	isActive       *bool
	note           *string
	usedBy         *string
	expiresAt      *time.Time
	createdBy      *int64
	createdAt      *time.Time
	realmID        *int64
	codeType       *int64
	days           *int64
	targetUsername *string
	source         *string
	rewardType     *string
	pointsValue    *int64
	balanceValue   *string
	discountPct    *int64
	batchID        *string
	batchName      *string
	startsAt       *time.Time
	perUserLimit   *int64
}

const regCodeCols = `id, code, max_uses, use_count, is_active, note,
	used_by, expires_at, created_by, created_at, realm_id, code_type,
	days, target_username, source, reward_type, points_value,
	balance_value::text, discount_pct,
	batch_id, batch_name, starts_at, per_user_limit`

func scanRegCode(rows pgx.Rows) (*regCodeRow, error) {
	c := &regCodeRow{}
	err := rows.Scan(&c.id, &c.code, &c.maxUses, &c.useCount, &c.isActive,
		&c.note, &c.usedBy, &c.expiresAt, &c.createdBy, &c.createdAt,
		&c.realmID, &c.codeType, &c.days, &c.targetUsername, &c.source,
		&c.rewardType, &c.pointsValue, &c.balanceValue, &c.discountPct,
		&c.batchID, &c.batchName,
		&c.startsAt, &c.perUserLimit)
	return c, err
}

func codeStateOf(c *regCodeRow, now time.Time) string {
	if c.isActive == nil || !*c.isActive {
		return "disabled"
	}
	if c.expiresAt != nil && c.expiresAt.Before(now) {
		return "expired"
	}
	if c.maxUses != nil && *c.maxUses != 0 && int64PtrVal(c.useCount) >= *c.maxUses {
		return "used_up"
	}
	return "active"
}

const codeStateSQL = `CASE WHEN is_active IS NOT TRUE THEN 'disabled'
	WHEN expires_at IS NOT NULL AND expires_at < $NOW THEN 'expired'
	WHEN max_uses IS NOT NULL AND max_uses > 0
		AND COALESCE(use_count, 0) >= max_uses THEN 'used_up'
	ELSE 'active' END`

func int64PtrVal(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// codeUsedByList 解析 used_by CSV → [{id, username}]（批量版：
// 只收查得到的用户）。
func (s *Server) codeUsedByList(ctx context.Context, csv *string) []any {
	out := []any{}
	if csv == nil {
		return out
	}
	ids := []int64{}
	for _, part := range strings.Split(*csv, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if n, err := strconv.ParseInt(part, 10, 64); err == nil {
			ids = append(ids, n)
		}
	}
	if len(ids) == 0 {
		return out
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, username FROM web_users WHERE id = ANY($1)`, ids)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			continue
		}
		item := newPyObj()
		item.Set("id", id)
		item.Set("username", name)
		out = append(out, item)
	}
	return out
}

func (s *Server) usernameOf(ctx context.Context, userID int64) string {
	var name string
	err := s.pool.QueryRow(ctx,
		`SELECT username FROM web_users WHERE id = $1`, userID).Scan(&name)
	if err != nil {
		return ""
	}
	return name
}

// codeDTO 组装 code_dto（realmNames/creatorNames/agentNames 由
// 调用方批量预取；usedByList 已解析）。
func (s *Server) codeDTO(c *regCodeRow, now time.Time, realmNames map[int64]string,
	usedByList []any, creatorName string) *PyObj {
	out := newPyObj()
	out.Set("id", c.id)
	out.Set("code", c.code)
	out.Set("realm_id", c.realmID)
	realmName := ""
	if c.realmID != nil {
		realmName = realmNames[*c.realmID]
	}
	out.Set("realm_name", realmName)
	codeType := int64(1)
	if c.codeType != nil && *c.codeType != 0 {
		codeType = *c.codeType
	}
	out.Set("code_type", codeType)
	typeName, known := codeTypeNames[codeType]
	if !known {
		typeName = "卡码"
	}
	out.Set("code_type_name", typeName)
	days := int64(30)
	if c.days != nil {
		days = *c.days
	}
	out.Set("days", days)
	out.Set("days_text", formatCodeDays(days))
	out.Set("is_permanent", days < 0)
	out.Set("is_decoy", isHoneypotCode(c.code))
	out.Set("target_username", strPtrVal(c.targetUsername))
	out.Set("source", strOrDefault(c.source, "admin"))
	out.Set("created_by", c.createdBy)
	out.Set("created_by_name", creatorName)
	out.Set("reward_type", strOrDefault(c.rewardType, "subscription"))
	if c.balanceValue != nil {
		// code_dto 的 balance_value 是 f"{v:.2f}" 字符串形态。
		if f, err := strconv.ParseFloat(*c.balanceValue, 64); err == nil {
			out.Set("balance_value", fmt.Sprintf("%.2f", f))
		} else {
			out.Set("balance_value", nil)
		}
	} else {
		out.Set("balance_value", nil)
	}
	out.Set("max_uses", c.maxUses)
	out.Set("use_count", int64PtrVal(c.useCount))
	out.Set("is_active", c.isActive != nil && *c.isActive)
	out.Set("state", codeStateOf(c, now))
	out.Set("note", c.note)
	out.Set("expires_at", isoOrNull(c.expiresAt))
	out.Set("used_by", usedByList)
	out.Set("created_at", isoOrNull(c.createdAt))
	out.Set("batch_id", c.batchID)
	out.Set("batch_name", c.batchName)
	out.Set("starts_at", isoOrNull(c.startsAt))
	out.Set("per_user_limit", c.perUserLimit)
	return out
}

func strOrDefault(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}

// codesScope 解析卡码面的 realm scope：参数 realm_id==0 → 全部
// （nil）；给了正数 → 该服；没给 → 当前服。
func (s *Server) codesScope(ctx context.Context, r *http.Request) (*int64, error) {
	raw := r.URL.Query().Get("realm_id")
	if raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, errInvalidQueryInt
		}
		if n == 0 {
			return nil, nil
		}
		return &n, nil
	}
	active, err := s.activeRealmID(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &active, nil
}

var errInvalidQueryInt = errors.New("invalid int query")

func (s *Server) realmNamesAll(ctx context.Context) map[int64]string {
	out := map[int64]string{}
	rows, err := s.pool.Query(ctx, `SELECT id, name FROM server_realms`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err == nil {
			out[id] = name
		}
	}
	return out
}

func (s *Server) realmLabelOf(ctx context.Context, realmID *int64, names map[int64]string) string {
	if realmID == nil {
		return ""
	}
	if n, ok := names[*realmID]; ok {
		return n
	}
	return fmt.Sprintf("#%d", *realmID)
}

// ---- 卡码端点 ----

func (s *Server) hAdminCodesList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	scope, err := s.codesScope(ctx, r)
	if err != nil {
		validationError(w, "int_parsing", []any{"query", "realm_id"},
			"Input should be a valid integer, unable to parse string as an integer",
			r.URL.Query().Get("realm_id"), "")
		return
	}
	q := r.URL.Query()
	now := webauth.NowWall()
	args := []any{}
	where := []string{}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	stateExpr := ""
	ensureStateExpr := func() string {
		if stateExpr == "" {
			stateExpr = strings.ReplaceAll(codeStateSQL, "$NOW", addArg(now))
		}
		return stateExpr
	}
	if scope != nil {
		where = append(where, "realm_id = "+addArg(*scope))
	}
	if raw := q.Get("code_type"); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil && n != 0 {
			where = append(where, "COALESCE(NULLIF(code_type, 0), 1) = "+addArg(n))
		}
	}
	if raw := q.Get("exclude_code_type"); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil && n != 0 {
			where = append(where, "COALESCE(NULLIF(code_type, 0), 1) != "+addArg(n))
		}
	}
	if kw := strings.TrimSpace(q.Get("keyword")); kw != "" {
		p := addArg("%" + kw + "%")
		where = append(where, fmt.Sprintf(
			"(code ILIKE %s OR note ILIKE %s OR target_username ILIKE %s)", p, p, p))
	}
	if raw := q.Get("source"); raw != "" {
		where = append(where, "source = "+addArg(raw))
	}
	if raw := q.Get("created_by"); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
			where = append(where, "created_by = "+addArg(n))
		}
	}
	if raw := q.Get("batch_id"); raw != "" {
		where = append(where, "batch_id = "+addArg(raw))
	}
	state := q.Get("state")
	if state != "" {
		switch state {
		case "active", "disabled", "expired", "used_up":
			where = append(where, "("+ensureStateExpr()+") = "+addArg(state))
		default:
			writeDetail(w, http.StatusBadRequest, "未知状态："+state)
			return
		}
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM registration_codes`+whereSQL, args...).Scan(&total); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_codes_list_count_registration_codes_failed", "查询失败")
		return
	}
	limit, offset := pgParams(r, 100, 300)
	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT `+regCodeCols+` FROM registration_codes`+whereSQL+
			` ORDER BY created_at DESC LIMIT $`+strconv.Itoa(len(pageArgs)-1)+
			` OFFSET $`+strconv.Itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_codes_list_query_registration_codes_failed", "查询失败")
		return
	}
	codes := []*regCodeRow{}
	for rows.Next() {
		c, serr := scanRegCode(rows)
		if serr != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_codes_list_scan_reg_code_failed", "查询失败")
			return
		}
		codes = append(codes, c)
	}
	rows.Close()
	names := s.realmNamesAll(ctx)
	creatorSet := map[int64]bool{}
	for _, c := range codes {
		if c.createdBy != nil {
			creatorSet[*c.createdBy] = true
		}
	}
	creators := s.usernameMap(ctx, creatorSet)
	items := []any{}
	for _, c := range codes {
		creatorName := ""
		if c.createdBy != nil {
			creatorName = creators[*c.createdBy]
		}
		items = append(items, s.codeDTO(c, now, names,
			s.codeUsedByList(ctx, c.usedBy), creatorName))
	}
	realmsArr := []any{}
	realmRows, rerr := s.listRealmsFull(ctx, nil)
	if rerr == nil {
		for _, rr := range realmRows {
			item := newPyObj()
			item.Set("id", rr.ID)
			item.Set("name", rr.Name)
			realmsArr = append(realmsArr, item)
		}
	}
	out := newPyObj()
	out.Set("total", total)
	if scope != nil {
		out.Set("realm_id", *scope)
	} else {
		out.Set("realm_id", nil)
	}
	scopeName := "全部服"
	if scope != nil {
		if n, ok := names[*scope]; ok {
			scopeName = n
		} else {
			scopeName = ""
		}
	}
	out.Set("realm_name", scopeName)
	out.Set("realms", realmsArr)
	out.Set("codes", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminCodeRedemptions(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	codeID, _ := strconv.ParseInt(params["code_id"], 10, 64)
	ctx := r.Context()
	var codeStr string
	err := s.pool.QueryRow(ctx,
		`SELECT code FROM registration_codes WHERE id = $1`, codeID).Scan(&codeStr)
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "卡码不存在")
		return
	}
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_redemptions_query_registration_codes_failed", "查询失败")
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT user_id, created_at FROM code_redemptions
		 WHERE code_kind = 'reg' AND code_id = $1 ORDER BY created_at ASC`, codeID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_redemptions_query_code_redemptions_failed", "查询失败")
		return
	}
	type redRow struct {
		userID    int64
		createdAt *time.Time
	}
	reds := []redRow{}
	for rows.Next() {
		var rr redRow
		if err := rows.Scan(&rr.userID, &rr.createdAt); err != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_code_redemptions_scan_code_redemptions_failed", "查询失败")
			return
		}
		reds = append(reds, rr)
	}
	rows.Close()
	idSet := map[int64]bool{}
	for _, rr := range reds {
		idSet[rr.userID] = true
	}
	names := s.usernameMap(ctx, idSet)
	items := []any{}
	for _, rr := range reds {
		item := newPyObj()
		item.Set("user_id", rr.userID)
		item.Set("username", names[rr.userID])
		item.Set("redeemed_at", isoOrNull(rr.createdAt))
		items = append(items, item)
	}
	out := newPyObj()
	out.Set("code_id", codeID)
	out.Set("code", codeStr)
	out.Set("total", int64(len(reds)))
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminCodesStats(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	scope, err := s.codesScope(ctx, r)
	if err != nil {
		validationError(w, "int_parsing", []any{"query", "realm_id"},
			"Input should be a valid integer, unable to parse string as an integer",
			r.URL.Query().Get("realm_id"), "")
		return
	}
	now := webauth.NowWall()
	stateExpr := strings.ReplaceAll(codeStateSQL, "$NOW", "$1")
	args := []any{now}
	where := ""
	if scope != nil {
		args = append(args, *scope)
		where = " WHERE realm_id = $2"
	}
	var total, active, disabled, expired, usedUp, decoyTotal, decoyTrig, daysGranted int64
	err = s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT COUNT(*),
		  COUNT(*) FILTER (WHERE (%[1]s) = 'active'),
		  COUNT(*) FILTER (WHERE (%[1]s) = 'disabled'),
		  COUNT(*) FILTER (WHERE (%[1]s) = 'expired'),
		  COUNT(*) FILTER (WHERE (%[1]s) = 'used_up'),
		  COUNT(*) FILTER (WHERE upper(code) LIKE 'HONEY-%%'),
		  COUNT(*) FILTER (WHERE upper(code) LIKE 'HONEY-%%' AND COALESCE(use_count, 0) > 0),
		  COALESCE(SUM(CASE WHEN NOT (upper(code) LIKE 'HONEY-%%')
		    AND COALESCE(days, 30) > 0
		    THEN COALESCE(days, 30) * COALESCE(use_count, 0) ELSE 0 END), 0)
		FROM registration_codes%[2]s`, stateExpr, where), args...).Scan(
		&total, &active, &disabled, &expired, &usedUp,
		&decoyTotal, &decoyTrig, &daysGranted)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_codes_stats_count_registration_codes_failed", "查询失败")
		return
	}
	byType := []any{}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT COALESCE(NULLIF(code_type, 0), 1) AS t,
		  COUNT(*), COALESCE(SUM(use_count), 0),
		  COUNT(*) FILTER (WHERE (%s) = 'active')
		FROM registration_codes%s GROUP BY t ORDER BY t`, stateExpr, where), args...)
	if err == nil {
		for rows.Next() {
			var t, cnt, used, avail int64
			if err := rows.Scan(&t, &cnt, &used, &avail); err != nil {
				continue
			}
			item := newPyObj()
			item.Set("code_type", t)
			name, known := codeTypeNames[t]
			if !known {
				name = "卡码"
			}
			item.Set("code_type_name", name)
			item.Set("total", cnt)
			item.Set("used", used)
			item.Set("available", avail)
			byType = append(byType, item)
		}
		rows.Close()
	}
	names := s.realmNamesAll(ctx)
	out := newPyObj()
	out.Set("total", total)
	out.Set("active", active)
	out.Set("disabled", disabled)
	out.Set("expired", expired)
	out.Set("used_up", usedUp)
	decoy := newPyObj()
	decoy.Set("total", decoyTotal)
	decoy.Set("triggered", decoyTrig)
	out.Set("decoy", decoy)
	out.Set("days_granted", daysGranted)
	if scope != nil {
		out.Set("realm_id", *scope)
		out.Set("realm_name", s.realmLabelOf(ctx, scope, names))
	} else {
		out.Set("realm_id", nil)
		out.Set("realm_name", "全部服")
	}
	out.Set("by_type", byType)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminCodeBatches(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	scope, err := s.codesScope(ctx, r)
	if err != nil {
		validationError(w, "int_parsing", []any{"query", "realm_id"},
			"Input should be a valid integer, unable to parse string as an integer",
			r.URL.Query().Get("realm_id"), "")
		return
	}
	now := webauth.NowWall()
	stateExpr := strings.ReplaceAll(codeStateSQL, "$NOW", "$1")
	args := []any{now}
	where := "batch_id IS NOT NULL"
	if scope != nil {
		args = append(args, *scope)
		where += " AND realm_id = $2"
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT batch_id, MAX(batch_name), COUNT(*),
		  COALESCE(SUM(use_count), 0),
		  COUNT(*) FILTER (WHERE (%s) = 'active'),
		  MAX(COALESCE(NULLIF(code_type, 0), 1)),
		  MAX(reward_type), MAX(realm_id), MAX(created_by),
		  MIN(created_at), MAX(created_at)
		FROM registration_codes WHERE %s
		GROUP BY batch_id ORDER BY MAX(created_at) DESC`, stateExpr, where), args...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_batches_query_registration_code_batches_failed", "查询失败")
		return
	}
	type batchRow struct {
		batchID    string
		batchName  *string
		total      int64
		used       int64
		active     int64
		codeType   int64
		rewardType *string
		realmID    *int64
		createdBy  *int64
		first      *time.Time
		last       *time.Time
	}
	all := []batchRow{}
	for rows.Next() {
		var b batchRow
		if err := rows.Scan(&b.batchID, &b.batchName, &b.total, &b.used,
			&b.active, &b.codeType, &b.rewardType, &b.realmID,
			&b.createdBy, &b.first, &b.last); err != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_code_batches_scan_registration_code_batches_failed", "查询失败")
			return
		}
		all = append(all, b)
	}
	rows.Close()
	limit, offset := pgParams(r, 100, 300)
	page := []batchRow{}
	if offset < len(all) {
		end := offset + limit
		if end > len(all) {
			end = len(all)
		}
		page = all[offset:end]
	}
	names := s.realmNamesAll(ctx)
	creatorSet := map[int64]bool{}
	for _, b := range page {
		if b.createdBy != nil {
			creatorSet[*b.createdBy] = true
		}
	}
	creators := s.usernameMap(ctx, creatorSet)
	items := []any{}
	for _, b := range page {
		item := newPyObj()
		item.Set("batch_id", b.batchID)
		item.Set("batch_name", b.batchName)
		item.Set("total", b.total)
		item.Set("used", b.used)
		item.Set("active", b.active)
		item.Set("code_type", b.codeType)
		typeName, known := codeTypeNames[b.codeType]
		if !known {
			typeName = "卡码"
		}
		item.Set("code_type_name", typeName)
		item.Set("reward_type", strOrDefault(b.rewardType, "subscription"))
		item.Set("realm_id", b.realmID)
		item.Set("realm_name", s.realmLabelOf(ctx, b.realmID, names))
		item.Set("created_by", b.createdBy)
		creatorName := ""
		if b.createdBy != nil {
			creatorName = creators[*b.createdBy]
		}
		item.Set("created_by_name", creatorName)
		item.Set("first_created_at", isoOrNull(b.first))
		item.Set("last_created_at", isoOrNull(b.last))
		items = append(items, item)
	}
	out := newPyObj()
	out.Set("total", int64(len(all)))
	if scope != nil {
		out.Set("realm_id", *scope)
	} else {
		out.Set("realm_id", nil)
	}
	out.Set("batches", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) batchRows(ctx context.Context, batchID string) ([]*regCodeRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+regCodeCols+` FROM registration_codes
		 WHERE batch_id = $1 ORDER BY id ASC`, batchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*regCodeRow{}
	for rows.Next() {
		c, serr := scanRegCode(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, c)
	}
	return out, nil
}

func (s *Server) hAdminCodeBatchDisable(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	batchID := params["batch_id"]
	rows, err := s.batchRows(ctx, batchID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_batch_disable_batch_rows_failed", "查询失败")
		return
	}
	if len(rows) == 0 {
		writeDetail(w, http.StatusNotFound, "批次不存在")
		return
	}
	changed := int64(0)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_batch_disable_tx_begin_failed", "操作失败")
		return
	}
	defer tx.Rollback(ctx)
	for _, c := range rows {
		if c.isActive != nil && *c.isActive {
			if _, err := tx.Exec(ctx,
				`UPDATE registration_codes SET is_active = false WHERE id = $1`,
				c.id); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_code_batch_disable_update_registration_codes_is_active_failed", "操作失败")
				return
			}
			changed++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_batch_disable_tx_commit_failed", "操作失败")
		return
	}
	details := newPyObj()
	details.Set("batch_id", batchID)
	details.Set("batch_name", rows[0].batchName)
	details.Set("total", int64(len(rows)))
	details.Set("disabled", changed)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "disable_registration_code_batch",
		strPtr("registration_code_batch"), nil, details, nil)
	out := newPyObj()
	out.Set("success", true)
	out.Set("batch_id", batchID)
	out.Set("total", int64(len(rows)))
	out.Set("disabled", changed)
	out.Set("message", fmt.Sprintf("已停用本批 %d 张卡码（共 %d 张）", changed, len(rows)))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminCodeBatchExport(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	batchID := params["batch_id"]
	rows, err := s.batchRows(r.Context(), batchID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_batch_export_batch_rows_failed", "查询失败")
		return
	}
	if len(rows) == 0 {
		writeDetail(w, http.StatusNotFound, "批次不存在")
		return
	}
	parts := make([]string, 0, len(rows))
	for _, c := range rows {
		parts = append(parts, c.code)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="batch-%s.txt"`, batchID))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(strings.Join(parts, "\n") + "\n"))
}

func intFieldVal(fields map[string]any, key string, def int64) int64 {
	if v := fields[key]; v != nil {
		if n, ok := v.(int64); ok {
			return n
		}
	}
	return def
}

func rangeCheck(w http.ResponseWriter, field string, val, lo, hi int64) bool {
	if val < lo {
		validationError(w, "greater_than_equal", []any{"body", field},
			fmt.Sprintf("Input should be greater than or equal to %d", lo), val, "")
		return false
	}
	if val > hi {
		validationError(w, "less_than_equal", []any{"body", field},
			fmt.Sprintf("Input should be less than or equal to %d", hi), val, "")
		return false
	}
	return true
}

func (s *Server) hAdminCodesGenerate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		intField("code_type", 2, true),
		intField("count", 1, true),
		{name: "days", kind: kindInt, optional: true},
		intField("max_uses", 1, true),
		intField("expires_days", 30, true),
		defStrField("algorithm", "base32-20", 0, -1),
		boolField("is_decoy", false),
		defStrField("target_username", "", 0, -1),
		defStrField("note", "", 0, -1),
		{name: "realm_id", kind: kindInt, optional: true},
		defStrField("reward_type", "subscription", 0, -1),
		intField("points_value", 0, true),
		defStrField("balance_value", "0", 0, 32),
		intField("discount_pct", 0, true),
		{name: "starts_at", kind: kindStr, optional: true},
		defStrField("batch_name", "", 0, 100),
		{name: "per_user_limit", kind: kindInt, optional: true},
	})
	if !ok2 {
		return
	}
	ctx := r.Context()
	codeType := intFieldVal(fields, "code_type", 2)
	count := intFieldVal(fields, "count", 1)
	maxUses := intFieldVal(fields, "max_uses", 1)
	expiresDays := intFieldVal(fields, "expires_days", 30)
	pointsValue := intFieldVal(fields, "points_value", 0)
	discountPct := intFieldVal(fields, "discount_pct", 0)
	algorithm := strFieldVal(fields, "algorithm")
	rewardType := strFieldVal(fields, "reward_type")
	if !rangeCheck(w, "code_type", codeType, 1, 3) ||
		!rangeCheck(w, "count", count, 1, 200) ||
		!rangeCheck(w, "max_uses", maxUses, 1, 1000) ||
		!rangeCheck(w, "expires_days", expiresDays, 1, 3650) ||
		!rangeCheck(w, "points_value", pointsValue, 0, 1<<62) ||
		!rangeCheck(w, "discount_pct", discountPct, 0, 100) {
		return
	}
	var daysPtr *int64
	if v := fields["days"]; v != nil {
		if n, isInt := v.(int64); isInt {
			daysPtr = &n
			if !rangeCheck(w, "days", n, -1, 36500) {
				return
			}
		}
	}
	var perUserLimit *int64
	if v := fields["per_user_limit"]; v != nil {
		if n, isInt := v.(int64); isInt {
			if !rangeCheck(w, "per_user_limit", n, 0, 1000) {
				return
			}
			if n != 0 {
				perUserLimit = &n
			}
		}
	}
	if _, known := codeRandomAlphabets[algorithm]; !known {
		writeDetail(w, http.StatusBadRequest, "随机算法不支持")
		return
	}
	if strings.ToLower(strings.TrimSpace(rewardType)) == "points" {
		writeDetail(w, http.StatusBadRequest, "能量卡码已下线，不能再生成")
		return
	}
	if codeType == 1 {
		writeDetail(w, http.StatusBadRequest, "注册码已停用，不能再生成")
		return
	}
	days := int64(30)
	if daysPtr != nil {
		days = *daysPtr
	}
	days = normalizeCodeDays(&days)
	if codeType == 3 {
		days = -1
	}
	targetUsername := strFieldVal(fields, "target_username")
	if targetUsername != "" {
		matches := s.findUsersByUsernameCI(ctx, targetUsername)
		if len(matches) == 0 {
			writeDetail(w, http.StatusBadRequest, "指名账号不存在："+targetUsername)
			return
		}
		if len(matches) > 1 {
			writeDetail(w, http.StatusBadRequest, "指名账号不唯一："+targetUsername)
			return
		}
	}
	var targetRealmID int64
	if v := fields["realm_id"]; v != nil {
		if n, isInt := v.(int64); isInt {
			targetRealmID = n
		}
	}
	if targetRealmID == 0 {
		active, err := s.activeRealmID(ctx, nil)
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_codes_generate_active_realm_id_failed", "查询失败")
			return
		}
		targetRealmID = active
	} else {
		realm, err := s.realmFullByID(ctx, nil, targetRealmID)
		if err != nil || realm == nil {
			writeDetail(w, http.StatusBadRequest,
				fmt.Sprintf("服不存在： #%d", targetRealmID))
			return
		}
	}
	now := webauth.NowWall()
	expiresAt := now.Add(time.Duration(expiresDays) * 24 * time.Hour)
	var startsAt *time.Time
	if v := fields["starts_at"]; v != nil {
		if sv, isStr := v.(string); isStr && sv != "" {
			if t, perr := parseISODateTime(sv); perr == nil {
				startsAt = &t
			} else {
				validationError(w, "datetime_from_date_parsing", []any{"body", "starts_at"},
					"Input should be a valid datetime or date", sv, "")
				return
			}
		}
	}
	if startsAt != nil && !startsAt.Before(expiresAt) {
		writeDetail(w, http.StatusBadRequest, "生效时间必须早于过期时间")
		return
	}
	batchName := strings.TrimSpace(strFieldVal(fields, "batch_name"))
	var batchNamePtr *string
	if batchName != "" {
		batchNamePtr = &batchName
	}
	batchID := newBatchID()
	isDecoy := boolFieldVal(fields, "is_decoy", false)
	note := strFieldVal(fields, "note")
	var notePtr *string
	if note != "" {
		notePtr = &note
	}
	var targetUsernamePtr *string
	if targetUsername != "" {
		targetUsernamePtr = &targetUsername
	}
	balanceText := "0"
	// 循环内校验（Python 在逐张循环里做 reward 校验——首张即触发）。
	if !containsStr([]string{"subscription", "points", "discount", "balance"}, rewardType) {
		writeDetail(w, http.StatusBadRequest, "reward_type 非法")
		return
	}
	if rewardType == "discount" && (discountPct < 1 || discountPct > 99) {
		writeDetail(w, http.StatusBadRequest,
			"折扣型卡码的 discount_pct 必须在 1-99 之间（85=八五折）")
		return
	}
	if rewardType == "balance" {
		if codeType == 3 {
			writeDetail(w, http.StatusBadRequest, "余额型卡码不能与白名单码组合")
			return
		}
		amount, okAmt := decimalQuantize2(strFieldVal(fields, "balance_value"))
		if !okAmt {
			writeDetail(w, http.StatusBadRequest, "余额型卡码的面额格式不正确")
			return
		}
		if f, _ := strconv.ParseFloat(amount, 64); f <= 0 {
			writeDetail(w, http.StatusBadRequest, "余额型卡码必须设置面额（balance_value > 0）")
			return
		}
		balanceText = amount
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_codes_generate_tx_begin_failed", "生成失败")
		return
	}
	defer tx.Rollback(ctx)
	type madeCode struct {
		id   int64
		code string
	}
	made := []madeCode{}
	for i := 0; i < int(count); i++ {
		var codeStr string
		inserted := false
		for attempt := 0; attempt < 20; attempt++ {
			codeStr = renderCode(codeType, days, algorithm, isDecoy, i)
			var newID int64
			err := tx.QueryRow(ctx, `
				INSERT INTO registration_codes
				  (code, max_uses, use_count, is_active, note, expires_at,
				   created_by, created_at, realm_id, code_type, days,
				   target_username, source, reward_type, points_value,
				   balance_value, discount_pct, batch_id, batch_name,
				   starts_at, per_user_limit)
				VALUES ($1, $2, 0, true, $3, $4, $5, $6, $7, $8, $9, $10,
				   'admin', $11, $12, $13::numeric, $14, $15, $16, $17, $18)
				ON CONFLICT (code) DO NOTHING RETURNING id`,
				codeStr, maxUses, notePtr, expiresAt, admin.ID, now,
				targetRealmID, codeType, days, targetUsernamePtr,
				rewardType, pointsValue, balanceText, discountPct,
				batchID, batchNamePtr, startsAt, perUserLimit).Scan(&newID)
			if err == nil {
				made = append(made, madeCode{id: newID, code: codeStr})
				inserted = true
				break
			}
			if err != pgx.ErrNoRows {
				writeCodedError(w, http.StatusInternalServerError, "admin_codes_generate_insert_registration_codes_failed", "生成失败")
				return
			}
		}
		if !inserted {
			writeCodedError(w, http.StatusInternalServerError, "admin_codes_generate_code_collision_failed", "卡码生成冲突，请重试")
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_codes_generate_tx_commit_failed", "生成失败")
		return
	}
	names := s.realmNamesAll(ctx)
	realmName := s.realmLabelOf(ctx, &targetRealmID, names)
	details := newPyObj()
	details.Set("count", count)
	details.Set("code_type", codeType)
	details.Set("days", days)
	details.Set("is_decoy", isDecoy)
	if targetUsernamePtr != nil {
		details.Set("target_username", *targetUsernamePtr)
	} else {
		details.Set("target_username", nil)
	}
	details.Set("realm_id", targetRealmID)
	details.Set("reward_type", rewardType)
	details.Set("batch_id", batchID)
	details.Set("batch_name", batchNamePtr)
	details.Set("starts_at", isoOrNull(startsAt))
	details.Set("per_user_limit", perUserLimit)
	var firstID *int64
	if len(made) > 0 {
		firstID = &made[0].id
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "generate_registration_codes",
		strPtr("registration_code"), firstID, details, nil)
	typeName := codeTypeNames[codeType]
	var message string
	if rewardType == "balance" {
		amount, _ := strconv.ParseFloat(balanceText, 64)
		message = fmt.Sprintf("已生成 %d 个%s（余额码，面额 $%.2f）", count, typeName, amount)
	} else {
		message = fmt.Sprintf("已生成 %d 个%s（「%s」的会员）", count, typeName, realmName)
	}
	codesArr := []any{}
	for _, mc := range made {
		item := newPyObj()
		item.Set("id", mc.id)
		item.Set("code", mc.code)
		item.Set("days_text", formatCodeDays(days))
		item.Set("expires_at", isoOrNull(&expiresAt))
		codesArr = append(codesArr, item)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", message)
	out.Set("realm_id", targetRealmID)
	out.Set("realm_name", realmName)
	out.Set("batch_id", batchID)
	out.Set("batch_name", batchNamePtr)
	out.Set("starts_at", isoOrNull(startsAt))
	out.Set("per_user_limit", perUserLimit)
	out.Set("codes", codesArr)
	writeJSON(w, http.StatusOK, out)
}

// containsStr 在 adminartwork.go 已定义（同包共用）。

// findUsersByUsernameCI 对齐 usernames.find_users_by_username_ci。
func (s *Server) findUsersByUsernameCI(ctx context.Context, name string) []int64 {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM web_users WHERE lower(username) = lower($1) ORDER BY id ASC`,
		strings.TrimSpace(name))
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			out = append(out, id)
		}
	}
	return out
}

// parseISODateTime 在 tg.go 已定义（同包共用）。

func (s *Server) regCodeByID(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, codeID int64) *regCodeRow {
	row := q.QueryRow(ctx, `SELECT `+regCodeCols+` FROM registration_codes WHERE id = $1`, codeID)
	c := &regCodeRow{}
	err := row.Scan(&c.id, &c.code, &c.maxUses, &c.useCount, &c.isActive,
		&c.note, &c.usedBy, &c.expiresAt, &c.createdBy, &c.createdAt,
		&c.realmID, &c.codeType, &c.days, &c.targetUsername, &c.source,
		&c.rewardType, &c.pointsValue, &c.balanceValue, &c.discountPct,
		&c.batchID, &c.batchName,
		&c.startsAt, &c.perUserLimit)
	if err != nil {
		return nil
	}
	return c
}

func (s *Server) hAdminCodeUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		optBoolField("is_active"),
		optStrField("note", -1),
		{name: "realm_id", kind: kindInt, optional: true},
	})
	if !ok2 {
		return
	}
	codeID, _ := strconv.ParseInt(params["code_id"], 10, 64)
	ctx := r.Context()
	row := s.regCodeByID(ctx, s.pool, codeID)
	if row == nil {
		writeDetail(w, http.StatusNotFound, "卡码不存在")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_update_tx_begin_failed", "操作失败")
		return
	}
	defer tx.Rollback(ctx)
	if v := fields["is_active"]; v != nil {
		if b, isBool := v.(bool); isBool {
			if _, err := tx.Exec(ctx,
				`UPDATE registration_codes SET is_active = $1 WHERE id = $2`,
				b, codeID); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_code_update_update_registration_codes_is_active_failed", "操作失败")
				return
			}
		}
	}
	if v := fields["note"]; v != nil {
		var noteVal *string
		if sv, isStr := v.(string); isStr && sv != "" {
			noteVal = &sv
		}
		if _, err := tx.Exec(ctx,
			`UPDATE registration_codes SET note = $1 WHERE id = $2`,
			noteVal, codeID); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_code_update_update_registration_codes_note_failed", "操作失败")
			return
		}
	}
	if v := fields["realm_id"]; v != nil {
		if n, isInt := v.(int64); isInt && n != int64PtrVal(row.realmID) {
			realm, rerr := s.realmFullByID(ctx, tx, n)
			if rerr != nil || realm == nil {
				writeDetail(w, http.StatusBadRequest, fmt.Sprintf("服不存在： #%d", n))
				return
			}
			if int64PtrVal(row.useCount) != 0 {
				writeDetail(w, http.StatusBadRequest, "该卡码已被使用，不能改归属服")
				return
			}
			if _, err := tx.Exec(ctx,
				`UPDATE registration_codes SET realm_id = $1 WHERE id = $2`,
				n, codeID); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_code_update_update_registration_codes_realm_id_failed", "操作失败")
				return
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_update_tx_commit_failed", "操作失败")
		return
	}
	updated := s.regCodeByID(ctx, s.pool, codeID)
	now := webauth.NowWall()
	details := newPyObj()
	details.Set("is_active", updated.isActive != nil && *updated.isActive)
	details.Set("note", updated.note)
	details.Set("realm_id", updated.realmID)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "update_registration_code",
		strPtr("registration_code"), &codeID, details, nil)
	names := s.realmNamesAll(ctx)
	creatorName := ""
	if updated.createdBy != nil {
		creatorName = s.usernameOf(ctx, *updated.createdBy)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("code", s.codeDTO(updated, now, names,
		s.codeUsedByList(ctx, updated.usedBy), creatorName))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminCodeDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	codeID, _ := strconv.ParseInt(params["code_id"], 10, 64)
	ctx := r.Context()
	var codeStr string
	err := s.pool.QueryRow(ctx,
		`SELECT code FROM registration_codes WHERE id = $1`, codeID).Scan(&codeStr)
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "卡码不存在")
		return
	}
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_code_delete_query_registration_codes_failed", "查询失败")
		return
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM registration_codes
		 WHERE id = $1 AND COALESCE(use_count, 0) = 0`, codeID)
	if err != nil || tag.RowsAffected() == 0 {
		writeDetail(w, http.StatusBadRequest, "该卡码已被使用，只能停用不能删除")
		return
	}
	s.auditSync(ctx, admin.ID, "delete_registration_code", "registration_code",
		&codeID, map[string]any{"code": codeStr}, "")
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "卡码已删除")
	writeJSON(w, http.StatusOK, out)
}

// ---- 白名单账号 ----

// whitelistStatus 对齐 codes._whitelist_status。
func (s *Server) whitelistStatus(ctx context.Context, userID int64, now time.Time) (bool, bool) {
	threshold := now.Add(18250 * 24 * time.Hour)
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM user_subscriptions
		 WHERE user_id = $1 AND status = 'active' AND end_date > $2)`,
		userID, threshold).Scan(&exists)
	if err != nil {
		return false, false
	}
	return exists, exists
}

func (s *Server) whitelistAccountRow(ctx context.Context, userID int64,
	traces map[int64]*whitelistTrace, now time.Time) *PyObj {
	username := s.usernameOf(ctx, userID)
	if username == "" {
		var exists bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`, userID).Scan(&exists); err != nil {
			s.log.Warn("whitelist user existence read failed", "user_id", userID, "error", err)
			return nil
		}
		if !exists {
			return nil
		}
	}
	trace, hasTrace := traces[userID]
	longterm, permanent := s.whitelistStatus(ctx, userID, now)
	out := newPyObj()
	out.Set("user_id", userID)
	out.Set("username", username)
	if hasTrace {
		var codeText string
		if err := s.pool.QueryRow(ctx,
			`SELECT code FROM registration_codes WHERE id = $1`,
			trace.codeID).Scan(&codeText); err != nil {
			s.log.Warn("whitelist code read failed", "code_id", trace.codeID, "error", err)
		}
		out.Set("code", codeText)
		out.Set("redeemed_at", isoOrNull(trace.redeemedAt))
	} else {
		out.Set("code", nil)
		out.Set("redeemed_at", nil)
	}
	out.Set("subscription_longterm", longterm)
	out.Set("is_permanent_active", permanent)
	return out
}

func (s *Server) hAdminWhitelistList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	traces, _ := s.whitelistTraces(ctx, nil)
	now := webauth.NowWall()
	ids := make([]int64, 0, len(traces))
	for id := range traces {
		ids = append(ids, id)
	}
	sortInt64s(ids)
	accounts := []any{}
	for _, id := range ids {
		if row := s.whitelistAccountRow(ctx, id, traces, now); row != nil {
			accounts = append(accounts, row)
		}
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("accounts", accounts)
	writeJSON(w, http.StatusOK, out)
}

func sortInt64s(v []int64) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

func (s *Server) hAdminWhitelistRevoke(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, _ := strconv.ParseInt(params["user_id"], 10, 64)
	ctx := r.Context()
	username := s.usernameOf(ctx, userID)
	var userExists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`, userID).Scan(&userExists); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_whitelist_revoke_exists_web_users_failed", "操作失败")
		return
	}
	if !userExists {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	now := webauth.NowWall()
	threshold := now.Add(18250 * 24 * time.Hour)
	newEnd := now.Add(-time.Second)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_whitelist_revoke_tx_begin_failed", "操作失败")
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		UPDATE user_subscriptions SET end_date = $1
		 WHERE user_id = $2 AND status = 'active' AND end_date > $3`,
		newEnd, userID, threshold); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_whitelist_revoke_update_user_subscriptions_end_date_failed", "操作失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_whitelist_revoke_tx_commit_failed", "操作失败")
		return
	}
	// Python 侧此处 entitlements.invalidate(user_id) 清进程缓存；
	// Go 侧权益全程直查订阅行，无对应缓存可清。
	traces, _ := s.whitelistTraces(ctx, nil)
	row := s.whitelistAccountRow(ctx, userID, traces, webauth.NowWall())
	s.auditSync(ctx, admin.ID, "revoke_whitelist_account", "web_user",
		&userID, map[string]any{"username": username}, "")
	out := newPyObj()
	out.Set("success", true)
	out.Set("account", row)
	writeJSON(w, http.StatusOK, out)
}
