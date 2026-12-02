package biz

// S5a 第一批：服务状态（api/admin_services.py）、库设序
// （api/library_order.py）、4K 探针结果（api/admin_probe_4k.py）。
// 鉴权口径逐文件对齐 Python：services/probe-4k 走 get_current_admin；
// library_order 走路由级 require_staff（currentAdmin + emby 闸门）。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---- emby 闸门（require_staff 路由组共用） ----

// staffGuard 对齐 require_staff = get_current_admin +
// ensure_emby_backend_available（闸门实现在 seeksvc，全仓一处）。
func (s *Server) staffGuard(w http.ResponseWriter, r *http.Request) (*webUser, bool) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return nil, false
	}
	if status, detail, blocked := s.seekHandlers().S.EmbyBackendGate(r.Context(), s.pool); blocked {
		writeDetail(w, status, detail)
		return nil, false
	}
	return admin, true
}

// adminGuard 对齐 get_current_admin（无 emby 闸门）。
func (s *Server) adminGuard(w http.ResponseWriter, r *http.Request) (*webUser, bool) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return nil, false
	}
	return admin, true
}

// ---- 服务状态（admin_services.py） ----

// svcRedis 对齐 admin_services._get_redis：依次试 REDIS_URL 与
// 三个兜底地址，第一个 ping 通的胜出；全失败回 nil。连接器复用
// tg.go 的 redisClient（每命令一连接），不另写第二套 RESP。
func svcRedis() *redisClient {
	first := os.Getenv("REDIS_URL")
	if first == "" {
		first = "redis://redis:6379/0"
	}
	urls := []string{first, "redis://redis:6379/0",
		"redis://aetrix-redis:6379/0", "redis://localhost:6379/0"}
	for _, u := range urls {
		c := redisClientFromURL(u)
		if c == nil {
			continue
		}
		if v, err := c.do("PING"); err == nil && v == "PONG" {
			return c
		}
	}
	return nil
}

func redisClientFromURL(raw string) *redisClient {
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	host := u.Hostname()
	if host == "" {
		host = "localhost"
	}
	port := u.Port()
	if port == "" {
		port = "6379"
	}
	c := &redisClient{addr: net.JoinHostPort(host, port)}
	if u.User != nil {
		if pw, ok := u.User.Password(); ok {
			c.pass = pw
		}
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			c.db = n
		}
	}
	return c
}

// pyRound1 对齐 Python round(x, 1)（银行家舍入）。
func pyRound1(f float64) float64 {
	return pyRoundEven(f*10) / 10
}

func pyRoundEven(f float64) float64 {
	i := int64(f)
	frac := f - float64(i)
	switch {
	case frac > 0.5:
		return float64(i + 1)
	case frac < -0.5:
		return float64(i - 1)
	case frac == 0.5:
		if i%2 == 0 {
			return float64(i)
		}
		return float64(i + 1)
	case frac == -0.5:
		if i%2 == 0 {
			return float64(i)
		}
		return float64(i - 1)
	}
	return float64(i)
}

func (s *Server) hServicesStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	writeJSON(w, 200, s.servicesStatusPart(r.Context()))
}

// servicesStatusPart 对齐 admin_services.get_services_status 响应体
// （仪表盘 backend_services part 与独立端点共用）。
func (s *Server) servicesStatusPart(ctx context.Context) *PyObj {
	now := float64(time.Now().UnixNano()) / 1e9
	apiStatus := newPyObj()
	apiStatus.Set("name", "aetrix-api")
	apiStatus.Set("role", "api")
	apiStatus.Set("status", "healthy")
	apiStatus.Set("timestamp", pyNumOfFloat(now))

	worker := newPyObj()
	worker.Set("name", "aetrix-worker")
	worker.Set("role", "worker")
	worker.Set("status", "unknown")
	worker.Set("last_heartbeat", nil)
	worker.Set("lag_seconds", nil)

	rc := svcRedis()
	if rc != nil {
		raw, err := rc.do("GET", "aetrix:worker:heartbeat")
		rawStr, isStr := raw.(string)
		switch {
		case err != nil && !errors.Is(err, errRedisNil):
			worker.Set("status", "error")
		case !isStr || rawStr == "":
			worker.Set("status", "no_heartbeat")
		default:
			hb, perr := ParsePyJSON([]byte(rawStr))
			hbObj, isObj := hb.(*PyObj)
			updated := 0.0
			var updatedRaw any = PyNum{Raw: "0"}
			numOK := perr == nil && isObj
			if numOK {
				if uv, present := hbObj.Get("updated_at"); present {
					updatedRaw = uv
					if n, isNum := uv.(PyNum); isNum {
						updated, _ = strconv.ParseFloat(n.Raw, 64)
					} else {
						numOK = false
					}
				}
			}
			if !numOK {
				worker.Set("status", "error")
			} else {
				lag := now - updated
				worker.Set("last_heartbeat", updatedRaw)
				worker.Set("lag_seconds", pyNumOfFloat(pyRound1(lag)))
				if lag < 60 {
					worker.Set("status", "healthy")
				} else {
					worker.Set("status", "stale")
				}
				pid, _ := hbObj.Get("pid")
				worker.Set("pid", pid)
				started, _ := hbObj.Get("started_at")
				worker.Set("started_at", started)
			}
		}
	} else {
		worker.Set("status", "redis_unavailable")
	}

	out := newPyObj()
	out.Set("success", true)
	out.Set("services", []any{apiStatus, worker})
	out.Set("timestamp", pyNumOfFloat(now))
	return out
}

// ---- 库设序（library_order.py） ----

type libraryRow struct {
	ID        int64
	Name      string
	SortOrder int64
}

func (s *Server) listLibraries(ctx context.Context) ([]libraryRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, coalesce(name, ''), coalesce(sort_order, 0)
		 FROM emby_libraries ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []libraryRow
	for rows.Next() {
		var lr libraryRow
		if err := rows.Scan(&lr.ID, &lr.Name, &lr.SortOrder); err != nil {
			return nil, err
		}
		out = append(out, lr)
	}
	return out, rows.Err()
}

func (s *Server) hLibraryOrderGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libs, err := s.listLibraries(r.Context())
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	// 已设序在前（sort_order 升序），未设序（0）按 id 在后。
	sortedLibs := make([]libraryRow, len(libs))
	copy(sortedLibs, libs)
	sort.SliceStable(sortedLibs, func(i, j int) bool {
		ka, kb := libOrderKey(sortedLibs[i]), libOrderKey(sortedLibs[j])
		for x := 0; x < 3; x++ {
			if ka[x] != kb[x] {
				return ka[x] < kb[x]
			}
		}
		return false
	})
	items := []any{}
	for _, lib := range sortedLibs {
		o := newPyObj()
		o.Set("library_id", PyNum{Raw: itoa64(lib.ID)})
		o.Set("name", lib.Name)
		o.Set("sort_order", PyNum{Raw: itoa64(lib.SortOrder)})
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, 200, out)
}

func libOrderKey(l libraryRow) [3]int64 {
	if l.SortOrder != 0 {
		return [3]int64{0, l.SortOrder, l.ID}
	}
	return [3]int64{1, 0, l.ID}
}

func (s *Server) hLibraryOrderPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	rawOrders, present := body.Get("orders")
	if !present || rawOrders == nil {
		writeFieldErrors(w, []fieldError{{
			typ: "missing", loc: []any{"body", "orders"},
			msg: "Field required", input: body,
		}})
		return
	}
	arr, isArr := rawOrders.([]any)
	if !isArr {
		writeFieldErrors(w, []fieldError{{
			typ: "list_type", loc: []any{"body", "orders"},
			msg: "Input should be a valid list", input: rawOrders,
		}})
		return
	}
	type orderItem struct{ libID, sortOrder int64 }
	orders := make([]orderItem, 0, len(arr))
	for i, entry := range arr {
		obj, isObj := entry.(*PyObj)
		if !isObj {
			writeFieldErrors(w, []fieldError{{
				typ: "model_type", loc: []any{"body", "orders", PyNum{Raw: itoa(i)}},
				msg: "Input should be an object", input: entry,
			}})
			return
		}
		var item orderItem
		for _, f := range []struct {
			name string
			dst  *int64
		}{{"library_id", &item.libID}, {"sort_order", &item.sortOrder}} {
			v, present := obj.Get(f.name)
			if !present || v == nil {
				writeFieldErrors(w, []fieldError{{
					typ: "missing", loc: []any{"body", "orders", PyNum{Raw: itoa(i)}, f.name},
					msg: "Field required", input: obj,
				}})
				return
			}
			n, okNum := laxInt(v)
			if !okNum {
				writeFieldErrors(w, []fieldError{{
					typ: "int_parsing", loc: []any{"body", "orders", PyNum{Raw: itoa(i)}, f.name},
					msg: "Input should be a valid integer, unable to parse input as an integer", input: v,
				}})
				return
			}
			*f.dst = n
		}
		orders = append(orders, item)
	}
	ctx := r.Context()
	known := map[int64]bool{}
	if len(orders) > 0 {
		ids := make([]int64, len(orders))
		for i, o := range orders {
			ids[i] = o.libID
		}
		rows, err := s.pool.Query(ctx,
			`SELECT id FROM emby_libraries WHERE id = ANY($1)`, ids)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				known[id] = true
			}
		}
	}
	var unknown []int64
	for _, o := range orders {
		if !known[o.libID] {
			unknown = append(unknown, o.libID)
		}
	}
	if len(unknown) > 0 {
		parts := make([]string, len(unknown))
		for i, u := range unknown {
			parts[i] = itoa64(u)
		}
		writeDetail(w, 400, "未知媒体库：["+strings.Join(parts, ", ")+"]")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	for _, o := range orders {
		if _, err := tx.Exec(ctx,
			`UPDATE emby_libraries SET sort_order = $2 WHERE id = $1`,
			o.libID, o.sortOrder); err != nil {
			tx.Rollback(ctx)
			s.acctSecDetail(w, err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("updated", PyNum{Raw: itoa(len(orders))})
	writeJSON(w, 200, out)
}

// ---- 4K 探针结果（admin_probe_4k.py） ----

type probe4kRow struct {
	ID        int64
	UserID    int64
	ItemGUID  string
	Attempt   string
	Outcome   string
	UserAgent string
	Payload   string
	CreatedAt *time.Time
}

func probe4kOut(row *probe4kRow, username string) *PyObj {
	o := newPyObj()
	o.Set("id", PyNum{Raw: itoa64(row.ID)})
	o.Set("user_id", PyNum{Raw: itoa64(row.UserID)})
	o.Set("username", username)
	o.Set("item_guid", row.ItemGUID)
	o.Set("attempt", row.Attempt)
	o.Set("outcome", row.Outcome)
	o.Set("user_agent", row.UserAgent)
	o.Set("payload_chars", PyNum{Raw: itoa(len([]rune(row.Payload)))})
	o.Set("created_at", isoOrNil(row.CreatedAt))
	return o
}

const probe4kCols = `id, user_id, coalesce(item_guid, ''), coalesce(attempt, ''),
	coalesce(outcome, ''), coalesce(user_agent, ''), coalesce(payload, ''), created_at`

func scanProbe4k(rows interface{ Scan(...any) error }) (*probe4kRow, error) {
	var row probe4kRow
	err := rows.Scan(&row.ID, &row.UserID, &row.ItemGUID, &row.Attempt,
		&row.Outcome, &row.UserAgent, &row.Payload, &row.CreatedAt)
	return &row, err
}

func (s *Server) hProbe4kList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	limit, ok := optQueryInt(w, r, "limit")
	if !ok {
		return
	}
	offset, ok := optQueryInt(w, r, "offset")
	if !ok {
		return
	}
	lim := int64(50)
	if limit != nil {
		lim = *limit
	}
	if lim < 1 {
		lim = 1
	}
	if lim > 200 {
		lim = 200
	}
	off := int64(0)
	if offset != nil {
		off = *offset
	}
	if off < 0 {
		off = 0
	}
	itemGUID := ""
	if v := optQueryStr(r, "item_guid"); v != nil {
		itemGUID = *v
	}
	outcome := ""
	if v := optQueryStr(r, "outcome"); v != nil {
		outcome = *v
	}
	where := ""
	var args []any
	if strings.TrimSpace(itemGUID) != "" {
		args = append(args, strings.TrimSpace(itemGUID))
		where += fmt.Sprintf(" AND item_guid LIKE '%%' || $%d || '%%'", len(args))
	}
	if strings.TrimSpace(outcome) != "" {
		args = append(args, strings.TrimSpace(outcome))
		where += fmt.Sprintf(" AND outcome = $%d", len(args))
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM probe_4k_results WHERE true`+where, args...).
		Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	args = append(args, lim, off)
	rows, err := s.pool.Query(ctx,
		`SELECT `+probe4kCols+` FROM probe_4k_results WHERE true`+where+
			` ORDER BY created_at DESC, id DESC LIMIT $`+itoa(len(args)-1)+
			` OFFSET $`+itoa(len(args)), args...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	var items []*probe4kRow
	userIDs := map[int64]bool{}
	for rows.Next() {
		row, err := scanProbe4k(rows)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		items = append(items, row)
		userIDs[row.UserID] = true
	}
	usernames := map[int64]string{}
	if len(userIDs) > 0 {
		ids := make([]int64, 0, len(userIDs))
		for id := range userIDs {
			ids = append(ids, id)
		}
		urows, err := s.pool.Query(ctx,
			`SELECT id, coalesce(username, '') FROM web_users WHERE id = ANY($1)`, ids)
		if err == nil {
			defer urows.Close()
			for urows.Next() {
				var id int64
				var name string
				if err := urows.Scan(&id, &name); err == nil {
					usernames[id] = name
				}
			}
		}
	}
	outcomeRows, err := s.pool.Query(ctx,
		`SELECT DISTINCT outcome FROM probe_4k_results ORDER BY outcome`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer outcomeRows.Close()
	outcomes := []any{}
	for outcomeRows.Next() {
		var v *string
		if err := outcomeRows.Scan(&v); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if v != nil && *v != "" {
			outcomes = append(outcomes, *v)
		}
	}
	outItems := []any{}
	for _, row := range items {
		outItems = append(outItems, probe4kOut(row, usernames[row.UserID]))
	}
	out := newPyObj()
	out.Set("total", PyNum{Raw: itoa64(total)})
	out.Set("items", outItems)
	out.Set("outcome_options", outcomes)
	writeJSON(w, 200, out)
}

func (s *Server) hProbe4kGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	id, ok := parseIntParam(w, params["result_id"], []any{"path", "result_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	row, err := scanProbe4k(s.pool.QueryRow(ctx,
		`SELECT `+probe4kCols+` FROM probe_4k_results WHERE id = $1`, id))
	if err != nil {
		writeDetail(w, 404, "探针结果不存在")
		return
	}
	username := ""
	var uname *string
	if err := s.pool.QueryRow(ctx,
		`SELECT username FROM web_users WHERE id = $1`, row.UserID).Scan(&uname); err == nil && uname != nil {
		username = *uname
	}
	out := probe4kOut(row, username)
	out.Set("payload", row.Payload)
	writeJSON(w, 200, out)
}
