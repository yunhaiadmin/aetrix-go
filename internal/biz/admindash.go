package biz

// F1 仪表盘聚合（admin_dashboard.py）：GET /api/admin/dashboard/overview
// 一次返回 10 路 part（各 part = 原接口响应原样透传，单 part 失败降级
// null）+ 进程内 20s 整响应缓存。trend/detail 在 Python 走 KV 快照，
// 首读/冷缓存等价现算——biz 一律现算（静态数据下快照与现算同值）。
//
// part 来源：overview/playback（api/admin.py）、economy/trend
// （api/admin_economy.py）、libraries（portal，见 adminlibraries.go）、
// servers/realms（adminlibraries.go）、backend_services（adminsvc.go）、
// detail/ops（本文件）。

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---------- 端点 ----------

type dashCacheEntry struct {
	exp   time.Time
	parts map[string]any
}

var dashCacheMu sync.Mutex
var dashCache = map[string]*dashCacheEntry{}

func (s *Server) hDashboardOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	days := 14
	if raw := r.URL.Query().Get("days"); raw != "" {
		v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			writeFieldErrors(w, []fieldError{{
				typ: "int_parsing", loc: []any{"query", "days"},
				msg: "Input should be a valid integer, unable to parse string as an integer", input: raw,
			}})
			return
		}
		days = int(v)
	}
	if days < 1 {
		days = 1
	}
	if days > 90 {
		days = 90
	}
	ctx := r.Context()
	key := "dash:" + itoa(days)
	dashCacheMu.Lock()
	if ent, ok := dashCache[key]; ok && time.Now().Before(ent.exp) {
		parts := ent.parts
		dashCacheMu.Unlock()
		out := newPyObj()
		out.Set("success", true)
		out.Set("fetched_at", time.Now().Format("2006-01-02T15:04:05"))
		out.Set("parts", parts)
		writeJSON(w, http.StatusOK, out)
		return
	}
	dashCacheMu.Unlock()

	parts := map[string]any{}
	type job struct {
		name string
		fn   func(context.Context) (any, error)
	}
	jobs := []job{
		{"overview", func(c context.Context) (any, error) { return s.dashOverviewPart(c) }},
		{"playback", func(c context.Context) (any, error) { return s.dashPlaybackPart(c) }},
		{"economy", func(c context.Context) (any, error) { return s.dashEconomyPart(c) }},
		{"libraries", func(c context.Context) (any, error) { return s.listLibrariesBuilder(c, nil) }},
		{"servers", func(c context.Context) (any, error) { return s.serversSummaryBuilder(c) }},
		{"realms", func(c context.Context) (any, error) { return s.realmsOverviewBuilder(c) }},
		{"backend_services", func(c context.Context) (any, error) { return s.servicesStatusPart(c), nil }},
		{"trend", func(c context.Context) (any, error) { return s.dashTrendPart(c, days) }},
		{"detail", func(c context.Context) (any, error) { return s.dashDetailPart(c) }},
		{"ops", func(c context.Context) (any, error) { return s.dashOpsPart(c) }},
	}
	results := make([]any, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func(i int, j job) {
			defer wg.Done()
			defer func() { _ = recover() }()
			v, err := j.fn(ctx)
			if err != nil {
				results[i] = nil
				return
			}
			results[i] = v
		}(i, j)
	}
	wg.Wait()
	order := []string{"overview", "playback", "economy", "libraries", "servers",
		"realms", "backend_services", "trend", "detail", "ops"}
	partsObj := newPyObj()
	for i, name := range order {
		parts[name] = results[i]
		partsObj.Set(name, results[i])
	}
	dashCacheMu.Lock()
	dashCache[key] = &dashCacheEntry{exp: time.Now().Add(20 * time.Second), parts: parts}
	dashCacheMu.Unlock()
	out := newPyObj()
	out.Set("success", true)
	out.Set("fetched_at", time.Now().Format("2006-01-02T15:04:05"))
	out.Set("parts", partsObj)
	writeJSON(w, http.StatusOK, out)
}

// ---------- overview part（admin.py get_stats_overview） ----------

func (s *Server) dashOverviewPart(ctx context.Context) (any, error) {
	count := func(q string, args ...any) (int64, error) {
		var n int64
		err := s.pool.QueryRow(ctx, q, args...).Scan(&n)
		return n, err
	}
	totalUsers, err := count(`SELECT count(*) FROM web_users`)
	if err != nil {
		return nil, err
	}
	activeUsers, err := count(`SELECT count(*) FROM web_users WHERE is_active IS TRUE`)
	if err != nil {
		return nil, err
	}
	openTickets, err := count(`SELECT count(*) FROM tickets WHERE status='open'`)
	if err != nil {
		return nil, err
	}
	pendingReq, err := count(`SELECT count(*) FROM movie_requests WHERE status='pending'`)
	if err != nil {
		return nil, err
	}
	totalItems, err := count(`SELECT count(*) FROM emby_items
		WHERE deleted_at IS NULL AND merged_into_id IS NULL`)
	if err != nil {
		return nil, err
	}
	activeSessions, err := count(`SELECT count(*) FROM emby_playback_sessions
		WHERE ended_at IS NULL`)
	if err != nil {
		return nil, err
	}
	dayStart := todayStartUTCNaive()
	todayNew, err := count(`SELECT count(*) FROM emby_items
		WHERE date_added >= $1 AND date_added < $2
		AND deleted_at IS NULL AND merged_into_id IS NULL`,
		dayStart, dayStart.AddDate(0, 0, 1))
	if err != nil {
		return nil, err
	}
	users := newPyObj()
	users.Set("total", PyNum{Raw: itoa64(totalUsers)})
	users.Set("active", PyNum{Raw: itoa64(activeUsers)})
	tickets := newPyObj()
	tickets.Set("open", PyNum{Raw: itoa64(openTickets)})
	seeks := newPyObj()
	seeks.Set("pending", PyNum{Raw: itoa64(pendingReq)})
	emby := newPyObj()
	emby.Set("total_items", PyNum{Raw: itoa64(totalItems)})
	emby.Set("active_sessions", PyNum{Raw: itoa64(activeSessions)})
	emby.Set("today_new_items", PyNum{Raw: itoa64(todayNew)})
	out := newPyObj()
	out.Set("users", users)
	out.Set("tickets", tickets)
	out.Set("media_seeks", seeks)
	out.Set("emby", emby)
	return out, nil
}

// ---------- playback part（admin.py get_playback_stats） ----------

func (s *Server) dashPlaybackPart(ctx context.Context) (any, error) {
	dayStart := todayStartUTCNaive()
	weekStart := dayStart.AddDate(0, 0, -6)
	var todayPlays, todayUsers int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_playback_sessions WHERE start_time >= $1`,
		dayStart).Scan(&todayPlays); err != nil {
		return nil, err
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT count(DISTINCT user_id) FROM emby_playback_sessions WHERE start_time >= $1`,
		dayStart).Scan(&todayUsers); err != nil {
		return nil, err
	}
	userRanking := []any{}
	{
		rows, err := s.pool.Query(ctx,
			`SELECT u.username, count(s.id) FROM web_users u
			 JOIN emby_playback_sessions s ON s.user_id = u.id
			 WHERE s.start_time >= $1
			 GROUP BY u.username ORDER BY count(s.id) DESC LIMIT 10`, weekStart)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			var plays int64
			if err := rows.Scan(&name, &plays); err != nil {
				rows.Close()
				return nil, err
			}
			o := newPyObj()
			o.Set("username", name)
			o.Set("plays", PyNum{Raw: itoa64(plays)})
			userRanking = append(userRanking, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	type itemRank struct {
		id, plays int64
		name, typ string
		seriesID  *int64
	}
	ranks := []itemRank{}
	{
		rows, err := s.pool.Query(ctx,
			`SELECT i.id, i.name, i.item_type, i.series_id, count(s.id)
			 FROM emby_items i
			 JOIN emby_playback_sessions s ON s.item_id = i.id
			 WHERE s.start_time >= $1 AND i.deleted_at IS NULL
			 GROUP BY i.id, i.name, i.item_type, i.series_id
			 ORDER BY count(s.id) DESC LIMIT 10`, weekStart)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rk itemRank
			var name, typ *string
			if err := rows.Scan(&rk.id, &name, &typ, &rk.seriesID, &rk.plays); err != nil {
				rows.Close()
				return nil, err
			}
			rk.name = strPtrVal(name)
			rk.typ = strPtrVal(typ)
			ranks = append(ranks, rk)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	seriesNames := map[int64]string{}
	{
		ids := []int64{}
		for _, rk := range ranks {
			if rk.typ == "episode" && rk.seriesID != nil {
				ids = append(ids, *rk.seriesID)
			}
		}
		if len(ids) > 0 {
			rows, err := s.pool.Query(ctx,
				`SELECT id, name FROM emby_items WHERE id = ANY($1)`, ids)
			if err == nil {
				for rows.Next() {
					var id int64
					var name *string
					if err := rows.Scan(&id, &name); err == nil {
						seriesNames[id] = strPtrVal(name)
					}
				}
				rows.Close()
			}
		}
	}
	itemRanking := []any{}
	for _, rk := range ranks {
		o := newPyObj()
		o.Set("name", rk.name)
		o.Set("type", rk.typ)
		o.Set("plays", PyNum{Raw: itoa64(rk.plays)})
		sn := ""
		if rk.typ == "episode" && rk.seriesID != nil {
			sn = seriesNames[*rk.seriesID]
		}
		o.Set("series_name", sn)
		itemRanking = append(itemRanking, o)
	}
	// 正在看
	type npSession struct {
		userID, itemID *int64
		client, device *string
		isPaused       *bool
		position       *int64
		startTime      *time.Time
	}
	sessions := []npSession{}
	{
		rows, err := s.pool.Query(ctx,
			`SELECT user_id, item_id, client_name, device_name, is_paused,
				position_ticks, start_time
			 FROM emby_playback_sessions WHERE ended_at IS NULL
			 ORDER BY last_update_at DESC, id DESC LIMIT 10`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var ns npSession
			if err := rows.Scan(&ns.userID, &ns.itemID, &ns.client, &ns.device,
				&ns.isPaused, &ns.position, &ns.startTime); err != nil {
				rows.Close()
				return nil, err
			}
			sessions = append(sessions, ns)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	usernames := map[int64]string{}
	itemInfo := map[int64]struct {
		name     string
		typ      string
		duration *int64
		seriesID *int64
	}{}
	{
		uids := []int64{}
		for _, ns := range sessions {
			if ns.userID != nil {
				uids = append(uids, *ns.userID)
			}
		}
		if len(uids) > 0 {
			rows, err := s.pool.Query(ctx,
				`SELECT id, username FROM web_users WHERE id = ANY($1)`, uids)
			if err == nil {
				for rows.Next() {
					var id int64
					var name string
					if err := rows.Scan(&id, &name); err == nil {
						usernames[id] = name
					}
				}
				rows.Close()
			}
		}
		iids := []int64{}
		for _, ns := range sessions {
			if ns.itemID != nil {
				iids = append(iids, *ns.itemID)
			}
		}
		if len(iids) > 0 {
			rows, err := s.pool.Query(ctx,
				`SELECT id, name, item_type, duration_ticks, series_id
				 FROM emby_items WHERE id = ANY($1)`, iids)
			if err == nil {
				for rows.Next() {
					var id int64
					var name, typ *string
					var dur, sid *int64
					if err := rows.Scan(&id, &name, &typ, &dur, &sid); err == nil {
						itemInfo[id] = struct {
							name     string
							typ      string
							duration *int64
							seriesID *int64
						}{strPtrVal(name), strPtrVal(typ), dur, sid}
					}
				}
				rows.Close()
			}
		}
	}
	npSeriesNames := map[int64]string{}
	{
		ids := []int64{}
		for _, info := range itemInfo {
			if info.typ == "episode" && info.seriesID != nil {
				ids = append(ids, *info.seriesID)
			}
		}
		if len(ids) > 0 {
			rows, err := s.pool.Query(ctx,
				`SELECT id, name FROM emby_items WHERE id = ANY($1)`, ids)
			if err == nil {
				for rows.Next() {
					var id int64
					var name *string
					if err := rows.Scan(&id, &name); err == nil {
						npSeriesNames[id] = strPtrVal(name)
					}
				}
				rows.Close()
			}
		}
	}
	nowPlaying := []any{}
	for _, ns := range sessions {
		o := newPyObj()
		uname := ""
		if ns.userID != nil {
			uname = usernames[*ns.userID]
		}
		o.Set("username", uname)
		name, sn := "", ""
		var dur int64
		if ns.itemID != nil {
			if info, ok := itemInfo[*ns.itemID]; ok {
				name = info.name
				if info.duration != nil {
					dur = *info.duration
				}
				if info.typ == "episode" && info.seriesID != nil {
					sn = npSeriesNames[*info.seriesID]
				}
			}
		}
		o.Set("name", name)
		o.Set("series_name", sn)
		o.Set("client_name", strPtrVal(ns.client))
		o.Set("device_name", strPtrVal(ns.device))
		paused := false
		if ns.isPaused != nil {
			paused = *ns.isPaused
		}
		o.Set("is_paused", paused)
		var pos int64
		if ns.position != nil {
			pos = *ns.position
		}
		o.Set("position_ticks", PyNum{Raw: itoa64(pos)})
		o.Set("duration_ticks", PyNum{Raw: itoa64(dur)})
		o.Set("start_time", isoFull(ns.startTime))
		nowPlaying = append(nowPlaying, o)
	}
	today := newPyObj()
	today.Set("plays", PyNum{Raw: itoa64(todayPlays)})
	today.Set("users", PyNum{Raw: itoa64(todayUsers)})
	out := newPyObj()
	out.Set("today", today)
	out.Set("user_ranking", userRanking)
	out.Set("item_ranking", itemRanking)
	out.Set("now_playing", nowPlaying)
	return out, nil
}

// ---------- economy part（admin_economy.economy_stats） ----------

func (s *Server) dashEconomyPart(ctx context.Context) (any, error) {
	var pending int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM subscription_orders WHERE status='pending'`).Scan(&pending); err != nil {
		return nil, err
	}
	var revenue float64
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(sum(amount),0) FROM subscription_orders WHERE status='paid'`).Scan(&revenue); err != nil {
		return nil, err
	}
	dayStart := todayStartUTCNaive()
	var todayPaid int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM subscription_orders
		 WHERE status='paid' AND paid_at >= $1 AND paid_at < $2`,
		dayStart, dayStart.AddDate(0, 0, 1)).Scan(&todayPaid); err != nil {
		return nil, err
	}
	var invitations int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM invitation_records`).Scan(&invitations); err != nil {
		return nil, err
	}
	orders := newPyObj()
	orders.Set("pending", PyNum{Raw: itoa64(pending)})
	orders.Set("revenue", pyNumOfFloat(round2Even(revenue)))
	orders.Set("today_paid_count", PyNum{Raw: itoa64(todayPaid)})
	out := newPyObj()
	out.Set("orders", orders)
	out.Set("invitations", PyNum{Raw: itoa64(invitations)})
	return out, nil
}

// ---------- trend part（admin_economy.get_stats_trend） ----------

func (s *Server) dashTrendPart(ctx context.Context, days int) (any, error) {
	nowSH := shanghaiNowNaive()
	today := time.Date(nowSH.Year(), nowSH.Month(), nowSH.Day(), 0, 0, 0, 0, time.UTC)
	startDay := today.AddDate(0, 0, -(days - 1))
	start := startDay.Add(-8 * time.Hour)

	series := func(q string, args ...any) (map[string]float64, error) {
		rows, err := s.pool.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]float64{}
		for rows.Next() {
			var ts *time.Time
			var v float64
			if err := rows.Scan(&ts, &v); err != nil {
				return nil, err
			}
			if ts == nil {
				continue
			}
			key := ts.Add(8 * time.Hour).Format("2006-01-02")
			out[key] += v
		}
		return out, rows.Err()
	}
	usersMap, err := series(`SELECT created_at, count(id) FROM web_users
		WHERE created_at >= $1 GROUP BY created_at`, start)
	if err != nil {
		return nil, err
	}
	playsMap, err := series(`SELECT start_time, count(id) FROM emby_playback_sessions
		WHERE start_time >= $1 GROUP BY start_time`, start)
	if err != nil {
		return nil, err
	}
	itemsMap, err := series(`SELECT date_added, count(id) FROM emby_items
		WHERE date_added >= $1 AND deleted_at IS NULL AND merged_into_id IS NULL
		GROUP BY date_added`, start)
	if err != nil {
		return nil, err
	}
	subMap, err := series(`SELECT paid_at, COALESCE(sum(amount),0) FROM subscription_orders
		WHERE status='paid' AND paid_at >= $1 GROUP BY paid_at`, start)
	if err != nil {
		return nil, err
	}
	newsubMap, err := series(`SELECT created_at, count(id) FROM user_subscriptions
		WHERE created_at >= $1 GROUP BY created_at`, start)
	if err != nil {
		return nil, err
	}
	daysArr := []any{}
	var totUsers, totPlays, totItems, totNewsubs int64
	var totRevenue float64
	for i := 0; i < days; i++ {
		day := startDay.AddDate(0, 0, i)
		key := day.Format("2006-01-02")
		o := newPyObj()
		nu := int64(usersMap[key])
		pl := int64(playsMap[key])
		ni := int64(itemsMap[key])
		rev := round2Even(subMap[key])
		ns := int64(newsubMap[key])
		o.Set("date", key)
		o.Set("new_users", PyNum{Raw: itoa64(nu)})
		o.Set("plays", PyNum{Raw: itoa64(pl)})
		o.Set("new_items", PyNum{Raw: itoa64(ni)})
		o.Set("revenue", pyNumOfFloat(rev))
		o.Set("new_subscriptions", PyNum{Raw: itoa64(ns)})
		daysArr = append(daysArr, o)
		totUsers += nu
		totPlays += pl
		totItems += ni
		totRevenue += rev
		totNewsubs += ns
	}
	// hourly：最近 24 个上海整点桶。
	hourCursor := time.Date(nowSH.Year(), nowSH.Month(), nowSH.Day(),
		nowSH.Hour(), 0, 0, 0, time.UTC)
	firstHour := hourCursor.Add(-23 * time.Hour)
	winStart := firstHour.Add(-8 * time.Hour)
	winEnd := hourCursor.Add(time.Hour).Add(-8 * time.Hour)
	hourly := func(q string, args ...any) (map[string]int64, error) {
		rows, err := s.pool.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var ts *time.Time
			var v int64
			if err := rows.Scan(&ts, &v); err != nil {
				return nil, err
			}
			if ts == nil {
				continue
			}
			shifted := ts.Add(8 * time.Hour)
			key := shifted.Format("2006-01-02 15:00")
			out[key] += v
		}
		return out, rows.Err()
	}
	playHours, err := hourly(`SELECT start_time, count(id) FROM emby_playback_sessions
		WHERE start_time >= $1 AND start_time < $2 GROUP BY start_time`, winStart, winEnd)
	if err != nil {
		return nil, err
	}
	itemHours, err := hourly(`SELECT date_added, count(id) FROM emby_items
		WHERE date_added >= $1 AND date_added < $2
		AND deleted_at IS NULL AND merged_into_id IS NULL GROUP BY date_added`,
		winStart, winEnd)
	if err != nil {
		return nil, err
	}
	hourArr := []any{}
	for i := 0; i < 24; i++ {
		h := firstHour.Add(time.Duration(i) * time.Hour)
		key := h.Format("2006-01-02 15:00")
		o := newPyObj()
		o.Set("hour", key)
		o.Set("plays", PyNum{Raw: itoa64(playHours[key])})
		o.Set("new_items", PyNum{Raw: itoa64(itemHours[key])})
		hourArr = append(hourArr, o)
	}
	totals := newPyObj()
	totals.Set("new_users", PyNum{Raw: itoa64(totUsers)})
	totals.Set("plays", PyNum{Raw: itoa64(totPlays)})
	totals.Set("new_items", PyNum{Raw: itoa64(totItems)})
	totals.Set("revenue", pyNumOfFloat(round2Even(totRevenue)))
	totals.Set("new_subscriptions", PyNum{Raw: itoa64(totNewsubs)})
	hourlyObj := newPyObj()
	hourlyObj.Set("hours", PyNum{Raw: "24"})
	hourlyObj.Set("series", hourArr)
	out := newPyObj()
	out.Set("days", PyNum{Raw: itoa(days)})
	out.Set("series", daysArr)
	out.Set("totals", totals)
	out.Set("hourly", hourlyObj)
	return out, nil
}

// ---------- detail part（admin_dashboard.get_detail_tables） ----------

func (s *Server) dashDetailPart(ctx context.Context) (any, error) {
	out := newPyObj()
	safe := func(key string, fn func() (any, error)) {
		v, err := fn()
		if err != nil {
			out.Set(key, []any{})
			return
		}
		out.Set(key, v)
	}
	safe("recent_users", func() (any, error) {
		rows, err := s.pool.Query(ctx,
			`SELECT username, created_at, register_channel FROM web_users
			 ORDER BY created_at DESC, id DESC LIMIT 10`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		arr := []any{}
		for rows.Next() {
			var name string
			var created *time.Time
			var channel *string
			if err := rows.Scan(&name, &created, &channel); err != nil {
				return nil, err
			}
			o := newPyObj()
			o.Set("username", name)
			o.Set("created_at", isoFull(created))
			o.Set("channel", strPtrVal(channel))
			arr = append(arr, o)
		}
		return arr, rows.Err()
	})
	safe("recent_orders", func() (any, error) {
		rows, err := s.pool.Query(ctx,
			`SELECT u.username, o.item_name, o.amount, o.status, o.created_at
			 FROM subscription_orders o JOIN web_users u ON u.id = o.user_id
			 ORDER BY o.created_at DESC LIMIT 10`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		type orow struct {
			created string
			obj     *PyObj
		}
		merged := []orow{}
		for rows.Next() {
			var uname string
			var item *string
			var amount *float64
			var status *string
			var created *time.Time
			if err := rows.Scan(&uname, &item, &amount, &status, &created); err != nil {
				return nil, err
			}
			o := newPyObj()
			o.Set("username", uname)
			itemName := "订阅"
			if item != nil && *item != "" {
				itemName = *item
			}
			o.Set("item", itemName)
			o.Set("kind", "订阅")
			var amt float64
			if amount != nil {
				amt = *amount
			}
			o.Set("amount", pyNumOfFloat(amt))
			o.Set("status", strPtrVal(status))
			o.Set("created_at", isoFull(created))
			merged = append(merged, orow{isoFull(created), o})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		sort.SliceStable(merged, func(i, j int) bool {
			return merged[i].created > merged[j].created
		})
		arr := []any{}
		for i, m := range merged {
			if i >= 10 {
				break
			}
			arr = append(arr, m.obj)
		}
		return arr, nil
	})
	// library_rows 一趟算两张表。
	type libAgg struct {
		name                           string
		movies, shows, episodes, total int64
		enriched, pending              int64
	}
	libRows := []*libAgg{}
	libErr := error(nil)
	{
		rows, err := s.pool.Query(ctx,
			`SELECT library_id, item_type, count(id),
				sum(CASE WHEN tmdb_id IS NOT NULL AND tmdb_id <> '' THEN 1 ELSE 0 END)
			 FROM emby_items
			 WHERE merged_into_id IS NULL AND deleted_at IS NULL
			 GROUP BY library_id, item_type`)
		if err != nil {
			libErr = err
		} else {
			names := map[int64]string{}
			{
				nrows, nerr := s.pool.Query(ctx, `SELECT id, name FROM emby_libraries`)
				if nerr == nil {
					for nrows.Next() {
						var id int64
						var name string
						if err := nrows.Scan(&id, &name); err == nil {
							names[id] = name
						}
					}
					nrows.Close()
				}
			}
			byLib := map[string]*libAgg{}
			ordered := []*libAgg{}
			getAgg := func(libID *int64) *libAgg {
				key := "nil"
				if libID != nil {
					key = itoa64(*libID)
				}
				if a, ok := byLib[key]; ok {
					return a
				}
				name := ""
				if libID != nil {
					if n, ok := names[*libID]; ok {
						name = n
					} else {
						name = "库 " + itoa64(*libID)
					}
				} else {
					name = "库 None"
				}
				a := &libAgg{name: name}
				byLib[key] = a
				ordered = append(ordered, a)
				return a
			}
			for rows.Next() {
				var libID *int64
				var typ *string
				var cnt int64
				var withTmdb *int64
				if err := rows.Scan(&libID, &typ, &cnt, &withTmdb); err != nil {
					libErr = err
					break
				}
				a := getAgg(libID)
				a.total += cnt
				switch strPtrVal(typ) {
				case "movie":
					a.movies += cnt
					if withTmdb != nil {
						a.enriched += *withTmdb
					}
				case "series":
					a.shows += cnt
					if withTmdb != nil {
						a.enriched += *withTmdb
					}
				case "episode":
					a.episodes += cnt
				}
			}
			rows.Close()
			if libErr == nil {
				libErr = rows.Err()
			}
			for _, a := range ordered {
				a.pending = a.movies + a.shows - a.enriched
			}
			sort.SliceStable(ordered, func(i, j int) bool {
				return ordered[i].total > ordered[j].total
			})
			libRows = ordered
		}
	}
	if libErr != nil {
		out.Set("library_stats", []any{})
		out.Set("enrich_progress", []any{})
	} else {
		stats := []any{}
		prog := []any{}
		for _, a := range libRows {
			o := newPyObj()
			o.Set("library", a.name)
			o.Set("movies", PyNum{Raw: itoa64(a.movies)})
			o.Set("shows", PyNum{Raw: itoa64(a.shows)})
			o.Set("episodes", PyNum{Raw: itoa64(a.episodes)})
			o.Set("total", PyNum{Raw: itoa64(a.total)})
			stats = append(stats, o)
			p := newPyObj()
			p.Set("library", a.name)
			p.Set("enriched", PyNum{Raw: itoa64(a.enriched)})
			p.Set("pending", PyNum{Raw: itoa64(a.pending)})
			prog = append(prog, p)
		}
		out.Set("library_stats", stats)
		out.Set("enrich_progress", prog)
	}
	safe("seek_hot", func() (any, error) {
		rows, err := s.pool.Query(ctx,
			`SELECT movie_name, type, count(id),
				sum(CASE WHEN status='pending' THEN 1 ELSE 0 END)
			 FROM movie_requests
			 GROUP BY movie_name, type
			 ORDER BY count(id) DESC LIMIT 10`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		arr := []any{}
		for rows.Next() {
			var name, typ *string
			var cnt int64
			var pending *int64
			if err := rows.Scan(&name, &typ, &cnt, &pending); err != nil {
				return nil, err
			}
			o := newPyObj()
			if name == nil {
				o.Set("title", nil)
			} else {
				o.Set("title", *name)
			}
			o.Set("media_type", strPtrVal(typ))
			o.Set("count", PyNum{Raw: itoa64(cnt)})
			var p int64
			if pending != nil {
				p = *pending
			}
			o.Set("pending", PyNum{Raw: itoa64(p)})
			arr = append(arr, o)
		}
		return arr, rows.Err()
	})
	safe("activity_days", func() (any, error) {
		now := time.Now()
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		start := today.AddDate(0, 0, -6)
		plays := map[string][2]int64{}
		{
			rows, err := s.pool.Query(ctx,
				`SELECT (start_time)::date, count(id), count(DISTINCT user_id)
				 FROM emby_playback_sessions WHERE start_time >= $1
				 GROUP BY (start_time)::date`, start)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var d time.Time
				var c, u int64
				if err := rows.Scan(&d, &c, &u); err != nil {
					rows.Close()
					return nil, err
				}
				plays[d.Format("2006-01-02")] = [2]int64{c, u}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
		news := map[string]int64{}
		{
			rows, err := s.pool.Query(ctx,
				`SELECT (created_at)::date, count(id) FROM web_users
				 WHERE created_at >= $1 GROUP BY (created_at)::date`, start)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var d time.Time
				var c int64
				if err := rows.Scan(&d, &c); err != nil {
					rows.Close()
					return nil, err
				}
				news[d.Format("2006-01-02")] = c
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
		arr := []any{}
		for i := 0; i < 7; i++ {
			day := start.AddDate(0, 0, i)
			key := day.Format("2006-01-02")
			o := newPyObj()
			o.Set("date", key)
			o.Set("active_users", PyNum{Raw: itoa64(plays[key][1])})
			o.Set("plays", PyNum{Raw: itoa64(plays[key][0])})
			o.Set("new_users", PyNum{Raw: itoa64(news[key])})
			arr = append(arr, o)
		}
		return arr, nil
	})
	return out, nil
}

// ---------- ops part ----------

func (s *Server) dashOpsPart(ctx context.Context) (any, error) {
	out := newPyObj()
	out.Set("subscriptions", nil)
	out.Set("health", nil)
	out.Set("disk", nil)
	out.Set("probe", nil)
	out.Set("enrich", nil)
	out.Set("top_requests", nil)
	// subscriptions
	{
		now := nowNaive()
		var active, expiring int64
		err := s.pool.QueryRow(ctx,
			`SELECT count(*),
				count(*) FILTER (WHERE end_date <= $2)
			 FROM user_subscriptions
			 WHERE status='active' AND end_date > $1`,
			now, now.AddDate(0, 0, 7)).Scan(&active, &expiring)
		if err == nil {
			o := newPyObj()
			o.Set("active", PyNum{Raw: itoa64(active)})
			o.Set("expiring_7d", PyNum{Raw: itoa64(expiring)})
			out.Set("subscriptions", o)
		}
	}
	// health/disk
	if health, disk := s.opsHealthDisk(ctx); health != nil || disk != nil {
		out.Set("health", health)
		out.Set("disk", disk)
	}
	// probe
	{
		snap := s.probeStatusSnapshot(ctx, true)
		rt, _ := snap.Vals["runtime"].(*PyObj)
		o := newPyObj()
		o.Set("pending_ready", snap.Vals["pending_ready"])
		var rate any
		if rt != nil {
			rate = rt.Vals["rate_per_min"]
		}
		o.Set("rate_per_min", rate)
		o.Set("eta_hours", snap.Vals["eta_hours"])
		o.Set("paused", snap.Vals["paused"])
		out.Set("probe", o)
	}
	// enrich
	{
		counts, err := s.enrichStatusCounts(ctx)
		if err == nil {
			pending := counts["pending"] + counts["enriching"]
			var rate float64
			var haveRate bool
			if snap := s.enrichWorkerSnapshot(ctx); snap != nil {
				if tp, ok := snap.Vals["throughput"].(*PyObj); ok {
					if rv, ok2 := tp.Vals["done_per_min"]; ok2 {
						rate = pyFloatOf(rv)
						haveRate = true
					}
				}
			}
			o := newPyObj()
			o.Set("pending_ready", PyNum{Raw: itoa64(pending)})
			if haveRate && rate != 0 {
				o.Set("rate_per_min", pyNumOfFloat(rate))
			} else {
				o.Set("rate_per_min", nil)
			}
			if haveRate && rate != 0 {
				eta := math.RoundToEven(float64(pending)/rate/60.0*100) / 100
				o.Set("eta_hours", pyNumOfFloat(eta))
			} else {
				o.Set("eta_hours", nil)
			}
			o.Set("paused", !enrichEnabledEnv())
			out.Set("enrich", o)
		}
	}
	// top_requests
	{
		rows, err := s.pool.Query(ctx,
			`SELECT tmdb_id, movie_name, count(id) FROM movie_requests
			 WHERE status='pending' GROUP BY tmdb_id, movie_name`)
		if err == nil {
			type entry struct {
				title string
				count int64
			}
			merged := map[string]*entry{}
			orderKeys := []string{}
			for rows.Next() {
				var tmdbID, name *string
				var cnt int64
				if err := rows.Scan(&tmdbID, &name, &cnt); err != nil {
					continue
				}
				key := ""
				if tmdbID != nil && *tmdbID != "" {
					key = "tmdb:" + *tmdbID
				} else {
					key = "name:" + strPtrVal(name)
				}
				e, ok := merged[key]
				if !ok {
					e = &entry{}
					merged[key] = e
					orderKeys = append(orderKeys, key)
				}
				e.count += cnt
				if e.title == "" && name != nil && *name != "" {
					e.title = *name
				}
			}
			rows.Close()
			entries := []*entry{}
			for _, k := range orderKeys {
				entries = append(entries, merged[k])
			}
			sort.SliceStable(entries, func(i, j int) bool {
				return entries[i].count > entries[j].count
			})
			arr := []any{}
			for i, e := range entries {
				if i >= 5 {
					break
				}
				o := newPyObj()
				title := e.title
				if title == "" {
					title = "未命名求片"
				}
				o.Set("title", title)
				o.Set("count", PyNum{Raw: itoa64(e.count)})
				arr = append(arr, o)
			}
			out.Set("top_requests", arr)
		}
	}
	return out, nil
}

// enrichStatusCounts enrich_status 分布（可见口径）→ map。
func (s *Server) enrichStatusCounts(ctx context.Context) (map[string]int64, error) {
	obj, err := s.statusCounts(ctx, "enrich_status")
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, k := range obj.Keys {
		out[k] = pyIntOf(obj.Vals[k])
	}
	return out, nil
}

func pyFloatOf(v any) float64 {
	switch t := v.(type) {
	case PyNum:
		f, _ := strconv.ParseFloat(t.Raw, 64)
		return f
	case float64:
		return t
	case int64:
		return float64(t)
	}
	return 0
}

func enrichEnabledEnv() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("ENRICH_WORKER")))
	if v == "" {
		v = "1"
	}
	switch v {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// probeStatusSnapshot 对齐 probe_worker.status_snapshot：counts 走
// probe_status 分组（可见口径）；light 跳过 retrying/stale 现算（回 0）；
// runtime 无本地线程时读缓存键 rb:aetrix:probe:status（CacheManager 的 rb: 前缀）（source="worker"）。
func (s *Server) probeStatusSnapshot(ctx context.Context, light bool) *PyObj {
	counts := map[string]int64{}
	{
		rows, err := s.pool.Query(ctx,
			`SELECT COALESCE(probe_status,'unknown'), count(*) FROM emby_items
			 WHERE deleted_at IS NULL AND merged_into_id IS NULL
			 AND item_type = ANY($1)
			 GROUP BY probe_status`, probeItemTypes())
		if err == nil {
			for rows.Next() {
				var st string
				var n int64
				if err := rows.Scan(&st, &n); err == nil {
					counts[st] += n
				}
			}
			rows.Close()
		}
	}
	var retrying, stale int64
	if !light {
		now := nowNaive()
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM emby_items
			 WHERE probe_status='pending' AND probe_next_retry_at IS NOT NULL
			 AND probe_next_retry_at > $1 AND merged_into_id IS NULL
			 AND deleted_at IS NULL`, now).Scan(&retrying); err != nil {
			s.log.Warn("probe retrying count read failed", "error", err)
		}
		ttl := envFloatOr("PROBE_CLAIM_TTL_SEC", 900, 30)
		cut := now.Add(-time.Duration(ttl) * time.Second)
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM emby_items
			 WHERE probe_status='probing' AND merged_into_id IS NULL
			 AND deleted_at IS NULL
			 AND (probe_claimed_at IS NULL OR probe_claimed_at < $1)`,
			cut).Scan(&stale); err != nil {
			s.log.Warn("probe stale count read failed", "error", err)
		}
	}
	paused := truthyDefault(s.cfgFresh(ctx, "probe_worker_paused", "0"), false)
	var rt any
	if rc := svcRedis(); rc != nil {
		if raw, err := rc.do("GET", "rb:aetrix:probe:status"); err == nil {
			if str, ok := raw.(string); ok && str != "" {
				if v, jerr := ParsePyJSON([]byte(str)); jerr == nil {
					if obj, ok2 := v.(*PyObj); ok2 {
						obj.Set("source", "worker")
						rt = obj
					}
				}
			}
		}
	}
	pending := counts["pending"]
	rate := 0.0
	if rtObj, ok := rt.(*PyObj); ok {
		rate = pyFloatOf(rtObj.Vals["rate_per_min"])
	}
	out := newPyObj()
	out.Set("enabled", envFlagDefault("PROBE_ONDEMAND_ENABLED", "1"))
	out.Set("paused", paused)
	countsObj := newPyObj()
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		countsObj.Set(k, PyNum{Raw: itoa64(counts[k])})
	}
	out.Set("counts", countsObj)
	pendingReady := pending - retrying
	if pendingReady < 0 {
		pendingReady = 0
	}
	out.Set("pending_ready", PyNum{Raw: itoa64(pendingReady)})
	out.Set("retrying", PyNum{Raw: itoa64(retrying)})
	out.Set("stale_probing", PyNum{Raw: itoa64(stale)})
	out.Set("top_errors", []any{})
	out.Set("runtime", rt)
	if rate != 0 {
		eta := math.RoundToEven(float64(pending)/rate/60.0*100) / 100
		out.Set("eta_hours", pyNumOfFloat(eta))
	} else {
		out.Set("eta_hours", nil)
	}
	return out
}

func envFlagDefault(name, def string) bool {
	v := os.Getenv(name)
	if v == "" {
		v = def
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

func envFloatOr(name string, def, min float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	if f < min {
		return min
	}
	return f
}

func envIntOrObs(name string, def int64) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	return v
}

func envFloatObs(name string, def float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	return f
}

// enrichWorkerSnapshot 对齐 health_report._enrich_worker_snapshot：
// Redis 键 aetrix:enrich:stage_stats，ts 距今 <=180s 才采信。
func (s *Server) enrichWorkerSnapshot(ctx context.Context) *PyObj {
	rc := svcRedis()
	if rc == nil {
		return nil
	}
	raw, err := rc.do("GET", "aetrix:enrich:stage_stats")
	if err != nil {
		return nil
	}
	str, ok := raw.(string)
	if !ok || str == "" {
		return nil
	}
	v, jerr := ParsePyJSON([]byte(str))
	if jerr != nil {
		return nil
	}
	obj, ok := v.(*PyObj)
	if !ok {
		return nil
	}
	ts := pyFloatOf(obj.Vals["ts"])
	if float64(time.Now().Unix())-ts > 180 {
		return nil
	}
	return obj
}

// ---------- observability（ops health/disk） ----------

func observabilityEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("OBSERVABILITY_ENABLED")))
	if v == "" {
		v = "0"
	}
	switch v {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

type obsProbe struct {
	key, status, message string
	metrics              *PyObj
}

// opsHealthDisk 对齐 _ops_health_disk：observability 关 → (nil, nil)。
func (s *Server) opsHealthDisk(ctx context.Context) (any, any) {
	if !observabilityEnabled() {
		return nil, nil
	}
	probes := s.obsProbes(ctx)
	level := "ok"
	order := map[string]int{"ok": 0, "warn": 1, "down": 2}
	reasons := []any{}
	var diskProbe *obsProbe
	for i := range probes {
		p := &probes[i]
		if order[p.status] > order[level] {
			level = p.status
		}
		if (p.status == "warn" || p.status == "down") && p.message != "" {
			reasons = append(reasons, p.message)
		}
		if p.key == "disk" {
			diskProbe = p
		}
	}
	health := newPyObj()
	status := "degraded"
	if level == "ok" {
		status = "healthy"
	}
	health.Set("status", status)
	health.Set("reasons", reasons)
	var disk any
	if diskProbe != nil {
		d := newPyObj()
		freeBytes, _ := diskFreeBytes()
		if freeBytes >= 0 {
			d.Set("free_bytes", PyNum{Raw: itoa64(freeBytes)})
		} else {
			d.Set("free_bytes", nil)
		}
		var pct any
		if diskProbe.metrics != nil {
			pct = diskProbe.metrics.Vals["disk_free_percent"]
		}
		d.Set("free_percent", pct)
		d.Set("warn", diskProbe.status != "ok")
		disk = d
	}
	return health, disk
}

// diskFreeBytes 对齐 maintenance.resource_report 的 shutil.disk_usage("/")。
func diskFreeBytes() (int64, float64) {
	var st syscall.Statfs_t
	if err := syscall.Statfs("/", &st); err != nil {
		return -1, 0
	}
	free := int64(st.Bavail) * int64(st.Bsize)
	total := int64(st.Blocks) * int64(st.Bsize)
	pct := 0.0
	if total > 0 {
		pct = math.RoundToEven(float64(free)/float64(total)*100*10) / 10
	}
	return free, pct
}

func (s *Server) obsProbes(ctx context.Context) []obsProbe {
	probes := []obsProbe{}
	// database（走 dbPing1：nil 池也返回错误、不 panic；
	// 与 health_report 的数据库段同口径）
	{
		p := obsProbe{key: "database", status: "ok", message: "数据库连通"}
		if err := s.dbPing1(ctx); err != nil {
			p.status = "down"
			p.message = "数据库不可用：" + truncateRunesBiz(err.Error(), 120)
		}
		probes = append(probes, p)
	}
	// redis
	{
		p := obsProbe{key: "redis"}
		rc := svcRedis()
		if rc == nil {
			p.status = "warn"
			p.message = "Redis 未配置（有本地回退）"
		} else if _, err := rc.do("PING"); err != nil {
			p.status = "warn"
			p.message = "Redis 不可用：" + truncateRunesBiz(err.Error(), 120)
		} else {
			p.status = "ok"
			p.message = "Redis 连通"
		}
		probes = append(probes, p)
	}
	// disk
	{
		p := obsProbe{key: "disk"}
		_, pct := diskFreeBytes()
		m := newPyObj()
		m.Set("disk_free_percent", pyNumOfFloat(pct))
		p.metrics = m
		warnAt := envFloatObs("OBS_DISK_FREE_WARN", 15.0)
		if pct < warnAt {
			p.status = "warn"
			p.message = fmt.Sprintf("磁盘余量偏低（%.0f%% 剩余）", pct)
		} else {
			p.status = "ok"
			p.message = "磁盘余量正常"
		}
		probes = append(probes, p)
	}
	// workers（进程内注册表：biz 无 → 空集合同 Python API 进程新启形态）
	{
		m := newPyObj()
		m.Set("total", pyNumInt(0))
		m.Set("dead", []any{})
		probes = append(probes, obsProbe{key: "workers", status: "ok",
			message: "0 个 worker 存活", metrics: m})
	}
	// probe（nil 池 → warn，与 Python _probe_queue 的异常口径一致；
	// 注：Python 源码该分支文案有乱码，本实现用正确文案。绝不 panic）
	{
		p := obsProbe{key: "probe"}
		if s.pool == nil {
			p.status = "warn"
			p.message = "探测状态读取失败"
			p.metrics = newPyObj()
			probes = append(probes, p)
		} else {
			snap := s.probeStatusSnapshot(ctx, false)
			rt, _ := snap.Vals["runtime"].(*PyObj)
			pendingReady := pyIntOf(snap.Vals["pending_ready"])
			enabled, _ := snap.Vals["enabled"].(bool)
			paused, _ := snap.Vals["paused"].(bool)
			running := false
			openBreakers := []string{}
			if rt != nil {
				running, _ = rt.Vals["running"].(bool)
				if br, ok := rt.Vals["breakers"].(*PyObj); ok {
					for _, k := range br.Keys {
						if bo, ok2 := br.Vals[k].(*PyObj); ok2 {
							if ofs := bo.Vals["open_for_sec"]; ofs != nil && pyFloatOf(ofs) != 0 {
								openBreakers = append(openBreakers, k)
							}
						}
					}
				}
			}
			switch {
			case enabled && !paused && pendingReady > 0 && !running:
				p.status = "warn"
				p.message = fmt.Sprintf("%d 条待探测但 worker 没在跑", pendingReady)
			case len(openBreakers) > 0:
				p.status = "warn"
				p.message = "熔断中的挂载：" + strings.Join(openBreakers, "、")
			case pendingReady >= envIntOrObs("OBS_PROBE_QUEUE_WARN", 1000):
				p.status = "warn"
				p.message = fmt.Sprintf("探测队列堆积 %d 条", pendingReady)
			default:
				p.status = "ok"
				p.message = "探测队列正常"
			}
			m := newPyObj()
			m.Set("pending_ready", pyNumInt(pendingReady))
			m.Set("retrying", pyNumInt(pyIntOf(snap.Vals["retrying"])))
			m.Set("stale_probing", pyNumInt(pyIntOf(snap.Vals["stale_probing"])))
			m.Set("paused", paused)
			m.Set("running", running)
			var rate any
			if rt != nil {
				rate = rt.Vals["rate_per_min"]
			}
			m.Set("rate_per_min", rate)
			m.Set("eta_hours", snap.Vals["eta_hours"])
			m.Set("open_breakers", strSliceToAny(openBreakers))
			p.metrics = m
			probes = append(probes, p)
		}
	}
	// enrich（nil 池 → 全 0 计数，与 Python _probe_enrich 的
	// "分布读取失败按全 0" 口径一致）
	{
		p := obsProbe{key: "enrich"}
		counts := map[string]int64{}
		if s.pool != nil {
			if c, err := s.enrichStatusCounts(ctx); err == nil {
				counts = c
			}
		}
		backlog := counts["pending"] + counts["enriching"]
		if backlog >= envIntOrObs("OBS_ENRICH_BACKLOG_WARN", 500) {
			p.status = "warn"
			p.message = fmt.Sprintf("补全队列积压 %d 条", backlog)
		} else {
			p.status = "ok"
			p.message = "补全队列正常"
		}
		m := newPyObj()
		m.Set("backlog", pyNumInt(backlog))
		m.Set("pending", pyNumInt(counts["pending"]))
		m.Set("enriching", pyNumInt(counts["enriching"]))
		m.Set("done", pyNumInt(counts["done"]))
		m.Set("failed", pyNumInt(counts["failed"]))
		// 速率取 worker 的 Redis 快照（与 collectHealth 同一通道）；
		// idle_sec 在 biz 恒 null（同 collectHealth 的 enrich_idle_sec）。
		var donePerMin float64
		if snap := s.enrichWorkerSnapshot(ctx); snap != nil {
			if tp, ok := snap.Vals["throughput"].(*PyObj); ok && tp != nil {
				donePerMin = pyFloatOf(tp.Vals["done_per_min"])
			}
		}
		m.Set("done_per_min", pyNumOfFloat(donePerMin))
		m.Set("idle_sec", nil)
		p.metrics = m
		probes = append(probes, p)
	}
	// scan（nil 池 → warn，与 Python _probe_scan 的异常口径一致；
	// metrics 复用 health_report 的汇总，与 Python 原样）
	{
		p := obsProbe{key: "scan"}
		if s.pool == nil {
			p.status = "warn"
			p.message = "扫描状态读取失败"
			p.metrics = newPyObj()
			probes = append(probes, p)
		} else {
			var failed, scanning int64
			var failedNames []string
			rows, err := s.pool.Query(ctx,
				`SELECT name, scan_status, COALESCE(is_scanning,false) FROM emby_libraries ORDER BY id`)
			if err == nil {
				for rows.Next() {
					var name string
					var status *string
					var isScanning bool
					if err := rows.Scan(&name, &status, &isScanning); err != nil {
						continue
					}
					st := ""
					if status != nil {
						st = strings.TrimSpace(*status)
					}
					if isScanning || st == "running" {
						scanning++
					} else if st == "failed" {
						failed++
						if len(failedNames) < 3 {
							failedNames = append(failedNames, name)
						}
					}
				}
				rows.Close()
			}
			switch {
			case failed > 0:
				p.status = "warn"
				p.message = fmt.Sprintf("%d 个库扫描失败：%s", failed,
					strings.Join(failedNames, "、"))
			case scanning > 0:
				p.status = "ok"
				p.message = fmt.Sprintf("%d 个库正在扫描", scanning)
			default:
				p.status = "ok"
				p.message = "扫描状态正常"
			}
			p.metrics = s.libraryScanSummary(ctx)
			probes = append(probes, p)
		}
	}
	// sa_quota
	{
		p := obsProbe{key: "sa_quota"}
		n := saFileCount()
		m := newPyObj()
		m.Set("sa_count", pyNumInt(int64(n)))
		p.metrics = m
		if n == 0 {
			p.status = "warn"
			p.message = "未配置 SA 账号"
		} else {
			p.status = "ok"
			p.message = fmt.Sprintf("%d 个 SA 就绪", n)
		}
		probes = append(probes, p)
	}
	// api（进程内指标：新启形态全 0 → ok）
	probes = append(probes, obsProbe{key: "api", status: "ok", message: "API 指标正常"})
	// items_cache（Redis 计数器；metrics 对齐 items_list_cache.get_stats
	// 的五项 + hit_ratio，口径 = (hit+coalesced)/(hit+coalesced+miss)）
	{
		p := obsProbe{key: "items_cache"}
		var rawHit, rawMiss, recompute, put, coalesced int64
		if rc := svcRedis(); rc != nil {
			for _, name := range []string{"hit", "miss", "recompute", "put", "coalesced"} {
				if v, err := rc.do("GET", "items:list:stats:"+name); err == nil {
					if str, ok := v.(string); ok {
						n, _ := strconv.ParseInt(str, 10, 64)
						switch name {
						case "hit":
							rawHit = n
						case "miss":
							rawMiss = n
						case "recompute":
							recompute = n
						case "put":
							put = n
						case "coalesced":
							coalesced = n
						}
					}
				}
			}
		}
		hit := rawHit + coalesced
		miss := rawMiss
		m := newPyObj()
		m.Set("hit", pyNumInt(rawHit))
		m.Set("coalesced", pyNumInt(coalesced))
		m.Set("miss", pyNumInt(miss))
		m.Set("recompute", pyNumInt(recompute))
		m.Set("put", pyNumInt(put))
		if hit+miss == 0 {
			m.Set("hit_ratio", nil)
		} else {
			m.Set("hit_ratio", pyNumOfFloat(float64(hit)/float64(hit+miss)))
		}
		p.metrics = m
		if hit+miss == 0 {
			p.status = "ok"
			p.message = "暂无请求（计数器未累计）"
		} else {
			p.status = "ok"
			p.message = fmt.Sprintf("清单缓存命中率 %.0f%%",
				float64(hit)/float64(hit+miss)*100)
		}
		probes = append(probes, p)
	}
	return probes
}

// saFileCount 对齐 drive_auth.sa_count 的目录发现（① RCLONE_SA_DIR
// 默认 /sa-accounts；③ /opt/rclone-sa；② rclone.conf 兜底未移植）。
func saFileCount() int {
	countIn := func(dir string) int {
		ents, err := os.ReadDir(dir)
		if err != nil {
			return 0
		}
		n := 0
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".json") {
				n++
			}
		}
		return n
	}
	dir := os.Getenv("RCLONE_SA_DIR")
	if dir == "" {
		dir = "/sa-accounts"
	}
	if n := countIn(dir); n > 0 {
		return n
	}
	return countIn("/opt/rclone-sa")
}

var _ = fmt.Sprintf
