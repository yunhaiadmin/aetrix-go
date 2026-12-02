package biz

// S5a：热搜管理（api/admin_search.py + emby_server/search_stats.py
// 服务面）。全部 get_current_admin；写口径审计 ip 取
// request.client.host（RemoteAddr），与 Python 各端点一致。

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// normalizeSearchTerm 对齐 search_stats.normalize_search_term：
// 空白折叠 + casefold + 截 100 字符。
func normalizeSearchTerm(raw string) string {
	term := strings.Join(strings.FieldsFunc(raw, func(r rune) bool {
		return unicode.IsSpace(r)
	}), " ")
	term = pyCasefold(term)
	runes := []rune(term)
	if len(runes) > 100 {
		runes = runes[:100]
	}
	return string(runes)
}

// pyCasefold 近似 Python str.casefold：ToLower + ß/连字展开
// （casefold 与 lower 的主要差异点）。
func pyCasefold(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch r {
		case 'ß':
			b.WriteString("ss")
		case 'ﬀ':
			b.WriteString("ff")
		case 'ﬁ':
			b.WriteString("fi")
		case 'ﬂ':
			b.WriteString("fl")
		case 'ﬃ':
			b.WriteString("ffi")
		case 'ﬄ':
			b.WriteString("ffl")
		case 'ﬅ', 'ﬆ':
			b.WriteString("st")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

type searchOverrideRow struct {
	ID          int64
	TermKey     string
	DisplayTerm string
	Mode        string
	PinOrder    int64
	CreatedAt   *time.Time
	UpdatedAt   *time.Time
}

func overrideOut(row *searchOverrideRow) *PyObj {
	o := newPyObj()
	o.Set("id", PyNum{Raw: itoa64(row.ID)})
	o.Set("term_key", row.TermKey)
	o.Set("term", row.DisplayTerm)
	o.Set("mode", row.Mode)
	o.Set("pin_order", PyNum{Raw: itoa64(row.PinOrder)})
	o.Set("created_at", isoOrNil(row.CreatedAt))
	o.Set("updated_at", isoOrNil(row.UpdatedAt))
	return o
}

const overrideCols = `id, term_key, display_term, mode, pin_order, created_at, updated_at`

func scanOverride(rows interface{ Scan(...any) error }) (*searchOverrideRow, error) {
	var r searchOverrideRow
	err := rows.Scan(&r.ID, &r.TermKey, &r.DisplayTerm, &r.Mode,
		&r.PinOrder, &r.CreatedAt, &r.UpdatedAt)
	return &r, err
}

// listOverrides 对齐 search_stats.list_overrides：pin 按
// (pin_order, id) 在前、block 按 id 在后，其他 mode 不出。
func (s *Server) listOverrides(ctx context.Context) ([]*searchOverrideRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+overrideCols+` FROM emby_search_term_overrides`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pins, blocks []*searchOverrideRow
	for rows.Next() {
		r, err := scanOverride(rows)
		if err != nil {
			return nil, err
		}
		switch r.Mode {
		case "pin":
			pins = append(pins, r)
		case "block":
			blocks = append(blocks, r)
		}
	}
	sortOverrides(pins, true)
	sortOverrides(blocks, false)
	return append(pins, blocks...), nil
}

func sortOverrides(rows []*searchOverrideRow, byPin bool) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0; j-- {
			a, b := rows[j-1], rows[j]
			less := false
			if byPin {
				less = b.PinOrder < a.PinOrder ||
					(b.PinOrder == a.PinOrder && b.ID < a.ID)
			} else {
				less = b.ID < a.ID
			}
			if less {
				rows[j-1], rows[j] = b, a
			} else {
				break
			}
		}
	}
}

type searchAggRow struct {
	TermKey    string
	Term       string
	Count      int64
	LastSeenAt *time.Time
}

// aggregateTerms 对齐 search_stats.aggregate_terms：窗口
// day >= today-(days-1)（本地日期），按总次数降序、同次数最近见降序；
// 展示词取窗口内 last_seen_at 最新一行的 display_term。
func (s *Server) aggregateTerms(ctx context.Context, days int64) ([]searchAggRow, error) {
	if days < 1 {
		days = 1
	}
	now := nowNaive()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	since := today.AddDate(0, 0, -int(days-1))
	rows, err := s.pool.Query(ctx,
		`SELECT term_key, sum(count), max(last_seen_at)
		 FROM emby_search_term_stats WHERE day >= $1
		 GROUP BY term_key
		 ORDER BY sum(count) DESC, max(last_seen_at) DESC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []searchAggRow
	var keys []string
	for rows.Next() {
		var a searchAggRow
		var total *int64
		if err := rows.Scan(&a.TermKey, &total, &a.LastSeenAt); err != nil {
			return nil, err
		}
		if total != nil {
			a.Count = *total
		}
		out = append(out, a)
		keys = append(keys, a.TermKey)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	drows, err := s.pool.Query(ctx,
		`SELECT term_key, display_term FROM emby_search_term_stats
		 WHERE term_key = ANY($1) AND day >= $2
		 ORDER BY last_seen_at DESC`, keys, since)
	if err != nil {
		return nil, err
	}
	defer drows.Close()
	display := map[string]string{}
	for drows.Next() {
		var k, d string
		if err := drows.Scan(&k, &d); err != nil {
			return nil, err
		}
		if _, ok := display[k]; !ok {
			display[k] = d
		}
	}
	for i := range out {
		if d, ok := display[out[i].TermKey]; ok {
			out[i].Term = d
		} else {
			out[i].Term = out[i].TermKey
		}
	}
	return out, nil
}

// checkDaysParam 解析 days/limit 的 FastAPI Query 约束
// （ge/le → 422），再叠加端点的 _check_days（>90 → 400）。
func queryIntRange(w http.ResponseWriter, r *http.Request, name string, def, ge, le int64) (int64, bool) {
	v, present := optQueryInt(w, r, name)
	if !present {
		return 0, false
	}
	val := def
	if v != nil {
		val = *v
	}
	if ge > 0 && val < ge {
		writeFieldErrors(w, []fieldError{{
			typ: "greater_than_equal", loc: []any{"query", name},
			msg:   fmt.Sprintf("Input should be greater than or equal to %d", ge),
			input: PyNum{Raw: itoa64(val)},
			ctx:   map[string]any{"ge": PyNum{Raw: itoa64(ge)}},
		}})
		return 0, false
	}
	if le > 0 && val > le {
		writeFieldErrors(w, []fieldError{{
			typ: "less_than_equal", loc: []any{"query", name},
			msg:   fmt.Sprintf("Input should be less than or equal to %d", le),
			input: PyNum{Raw: itoa64(val)},
			ctx:   map[string]any{"le": PyNum{Raw: itoa64(le)}},
		}})
		return 0, false
	}
	return val, true
}

func (s *Server) hSearchRanking(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	days, ok := queryIntRange(w, r, "days", 7, 1, 0)
	if !ok {
		return
	}
	limit, ok := queryIntRange(w, r, "limit", 50, 1, 100)
	if !ok {
		return
	}
	if days > 90 {
		writeDetail(w, 400, "days 只支持 1~90")
		return
	}
	ctx := r.Context()
	agg, err := s.aggregateTerms(ctx, days)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	overrides, err := s.listOverrides(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	blocked := map[string]bool{}
	var pins []*searchOverrideRow
	for _, o := range overrides {
		if o.Mode == "block" {
			blocked[o.TermKey] = true
		} else if o.Mode == "pin" {
			pins = append(pins, o)
		}
	}
	aggMap := map[string]searchAggRow{}
	for _, a := range agg {
		aggMap[a.TermKey] = a
	}
	items := []any{}
	emit := func(termKey, term string, count int64, pinned bool) {
		o := newPyObj()
		o.Set("term", term)
		o.Set("count", PyNum{Raw: itoa64(count)})
		o.Set("term_key", termKey)
		o.Set("pinned", pinned)
		items = append(items, o)
	}
	pinnedKeys := map[string]bool{}
	for _, row := range pins {
		if blocked[row.TermKey] {
			continue
		}
		pinnedKeys[row.TermKey] = true
		if hit, ok := aggMap[row.TermKey]; ok {
			emit(row.TermKey, hit.Term, hit.Count, true)
		} else {
			emit(row.TermKey, row.DisplayTerm, 0, true)
		}
	}
	for _, a := range agg {
		if blocked[a.TermKey] || pinnedKeys[a.TermKey] {
			continue
		}
		emit(a.TermKey, a.Term, a.Count, false)
	}
	if int64(len(items)) > limit {
		items = items[:limit]
	}
	out := newPyObj()
	out.Set("days", PyNum{Raw: itoa64(days)})
	out.Set("items", items)
	writeJSON(w, 200, out)
}

func (s *Server) hSearchTerms(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	days, ok := queryIntRange(w, r, "days", 7, 1, 0)
	if !ok {
		return
	}
	limit, ok := queryIntRange(w, r, "limit", 100, 1, 200)
	if !ok {
		return
	}
	if days > 90 {
		writeDetail(w, 400, "days 只支持 1~90")
		return
	}
	ctx := r.Context()
	agg, err := s.aggregateTerms(ctx, days)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	overrides, err := s.listOverrides(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	byKey := map[string]*searchOverrideRow{}
	for _, o := range overrides {
		byKey[o.TermKey] = o
	}
	items := []any{}
	n := int64(len(agg))
	if n > limit {
		n = limit
	}
	for _, a := range agg[:n] {
		o := newPyObj()
		o.Set("term_key", a.TermKey)
		o.Set("term", a.Term)
		o.Set("count", PyNum{Raw: itoa64(a.Count)})
		o.Set("last_seen_at", isoOrNil(a.LastSeenAt))
		if row := byKey[a.TermKey]; row != nil {
			o.Set("override", row.Mode)
			o.Set("pin_order", PyNum{Raw: itoa64(row.PinOrder)})
		} else {
			o.Set("override", nil)
			o.Set("pin_order", nil)
		}
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("days", PyNum{Raw: itoa64(days)})
	out.Set("total", PyNum{Raw: itoa(len(agg))})
	out.Set("items", items)
	writeJSON(w, 200, out)
}

func (s *Server) hSearchOverridesList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	overrides, err := s.listOverrides(r.Context())
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	items := []any{}
	for _, o := range overrides {
		items = append(items, overrideOut(o))
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, 200, out)
}

// nextPinOrderTx 对齐 _next_pin_order：现有 pin 最大 pin_order+1
// （空区为 0）；在调用方事务内读，保证与后续写同视野。
func (s *Server) nextPinOrderTx(ctx context.Context, q webauth.Querier) (int64, error) {
	var maxOrder *int64
	err := q.QueryRow(ctx,
		`SELECT max(pin_order) FROM emby_search_term_overrides
		 WHERE mode = 'pin'`).Scan(&maxOrder)
	if err != nil {
		return 0, err
	}
	if maxOrder == nil {
		return 0, nil
	}
	return *maxOrder + 1, nil
}

func (s *Server) hSearchOverrideSet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("term"), reqStrField("mode"),
	})
	if !ok {
		return
	}
	term, _ := fields["term"].(string)
	mode, _ := fields["mode"].(string)
	if mode != "pin" && mode != "block" {
		writeDetail(w, 400, "mode 只支持 pin / block")
		return
	}
	termKey := normalizeSearchTerm(term)
	if termKey == "" {
		writeDetail(w, 400, "搜索词不能为空")
		return
	}
	display := strings.Join(strings.FieldsFunc(term, func(ru rune) bool {
		return unicode.IsSpace(ru)
	}), " ")
	if runes := []rune(display); len(runes) > 100 {
		display = string(runes[:100])
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	var row *searchOverrideRow
	existing, err := scanOverride(tx.QueryRow(ctx,
		`SELECT `+overrideCols+` FROM emby_search_term_overrides
		 WHERE term_key = $1`, termKey))
	if err == nil {
		row = existing
	}
	now := nowNaive()
	if row == nil {
		pinOrder := int64(0)
		if mode == "pin" {
			next, err := s.nextPinOrderTx(ctx, tx)
			if err != nil {
				s.acctSecDetail(w, err)
				return
			}
			pinOrder = next
		}
		row = &searchOverrideRow{TermKey: termKey, DisplayTerm: display,
			Mode: mode, PinOrder: pinOrder}
		if err := tx.QueryRow(ctx,
			`INSERT INTO emby_search_term_overrides
			   (term_key, display_term, mode, pin_order, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $5) RETURNING id`,
			termKey, display, mode, pinOrder, now).Scan(&row.ID); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		row.CreatedAt = &now
		row.UpdatedAt = &now
	} else {
		if mode == "pin" && row.Mode != "pin" {
			next, err := s.nextPinOrderTx(ctx, tx)
			if err != nil {
				s.acctSecDetail(w, err)
				return
			}
			row.PinOrder = next
		}
		if mode == "block" {
			row.PinOrder = 0
		}
		row.Mode = mode
		row.DisplayTerm = display
		row.UpdatedAt = &now
		if _, err := tx.Exec(ctx,
			`UPDATE emby_search_term_overrides
			 SET display_term = $2, mode = $3, pin_order = $4, updated_at = $5
			 WHERE id = $1`,
			row.ID, display, mode, row.PinOrder, now); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	details := newPyObj()
	details.Set("term_key", termKey)
	details.Set("mode", mode)
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "search_hot_override_set",
		ptrStr("search_term"), nil, details, &ip); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("item", overrideOut(row))
	writeJSON(w, 200, out)
}

func (s *Server) hSearchOverrideReorder(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	rawKeys, present := body.Get("term_keys")
	if !present || rawKeys == nil {
		writeFieldErrors(w, []fieldError{{
			typ: "missing", loc: []any{"body", "term_keys"},
			msg: "Field required", input: body,
		}})
		return
	}
	arr, isArr := rawKeys.([]any)
	if !isArr {
		writeFieldErrors(w, []fieldError{{
			typ: "list_type", loc: []any{"body", "term_keys"},
			msg: "Input should be a valid list", input: rawKeys,
		}})
		return
	}
	keys := make([]string, 0, len(arr))
	for i, kv := range arr {
		ks, isStr := kv.(string)
		if !isStr {
			writeFieldErrors(w, []fieldError{{
				typ: "string_type", loc: []any{"body", "term_keys", PyNum{Raw: itoa(i)}},
				msg: "Input should be a valid string", input: kv,
			}})
			return
		}
		keys = append(keys, ks)
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx,
		`SELECT `+overrideCols+` FROM emby_search_term_overrides
		 WHERE mode = 'pin'`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	byKey := map[string]*searchOverrideRow{}
	for rows.Next() {
		row, err := scanOverride(rows)
		if err != nil {
			rows.Close()
			s.acctSecDetail(w, err)
			return
		}
		byKey[row.TermKey] = row
	}
	rows.Close()
	keySet := map[string]bool{}
	for _, k := range keys {
		keySet[k] = true
	}
	setEqual := len(keySet) == len(byKey) && len(keys) == len(byKey)
	if setEqual {
		for k := range byKey {
			if !keySet[k] {
				setEqual = false
				break
			}
		}
	}
	if !setEqual {
		writeDetail(w, 400, "置顶词集合已变化，请刷新后重新排序")
		return
	}
	for idx, key := range keys {
		if _, err := tx.Exec(ctx,
			`UPDATE emby_search_term_overrides SET pin_order = $2
			 WHERE id = $1`, byKey[key].ID, int64(idx)); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	details := newPyObj()
	keyArr := []any{}
	for _, k := range keys {
		keyArr = append(keyArr, k)
	}
	details.Set("term_keys", keyArr)
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "search_hot_override_reorder",
		ptrStr("search_term"), nil, details, &ip); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	overrides, err := s.listOverrides(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	items := []any{}
	for _, o := range overrides {
		items = append(items, overrideOut(o))
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("items", items)
	writeJSON(w, 200, out)
}

func (s *Server) hSearchOverrideRemove(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	term, ok := requireQuery(w, r, "term")
	if !ok {
		return
	}
	termKey := normalizeSearchTerm(term)
	if termKey == "" {
		writeDetail(w, 400, "搜索词不能为空")
		return
	}
	ctx := r.Context()
	row, err := scanOverride(s.pool.QueryRow(ctx,
		`SELECT `+overrideCols+` FROM emby_search_term_overrides
		 WHERE term_key = $1`, termKey))
	if err != nil {
		writeDetail(w, 404, "该词没有干预记录")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`DELETE FROM emby_search_term_overrides WHERE id = $1`, row.ID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	details := newPyObj()
	details.Set("term_key", termKey)
	details.Set("mode", row.Mode)
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "search_hot_override_remove",
		ptrStr("search_term"), &row.ID, details, &ip); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("term_key", termKey)
	out.Set("mode", row.Mode)
	writeJSON(w, 200, out)
}

func (s *Server) hSearchTermDelete(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	term, ok := requireQuery(w, r, "term")
	if !ok {
		return
	}
	termKey := normalizeSearchTerm(term)
	if termKey == "" {
		writeDetail(w, 400, "搜索词不能为空")
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	row, _ := scanOverride(tx.QueryRow(ctx,
		`SELECT `+overrideCols+` FROM emby_search_term_overrides
		 WHERE term_key = $1`, termKey))
	removedPin := row != nil && row.Mode == "pin"
	tag, err := tx.Exec(ctx,
		`DELETE FROM emby_search_term_stats WHERE term_key = $1`, termKey)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	deleted := tag.RowsAffected()
	if row != nil && removedPin {
		if _, err := tx.Exec(ctx,
			`DELETE FROM emby_search_term_overrides WHERE id = $1`, row.ID); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	if deleted == 0 && row == nil {
		writeDetail(w, 404, "该词没有搜索统计")
		return
	}
	details := newPyObj()
	details.Set("term_key", termKey)
	details.Set("deleted_rows", PyNum{Raw: itoa64(deleted)})
	details.Set("removed_pin", removedPin)
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "search_hot_stats_delete",
		ptrStr("search_term"), nil, details, &ip); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("term_key", termKey)
	out.Set("deleted_rows", PyNum{Raw: itoa64(deleted)})
	out.Set("removed_pin", removedPin)
	writeJSON(w, 200, out)
}
