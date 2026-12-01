package biz

// S5a 第二批：字幕盘点（api/admin_subtitles.py，只读，
// get_current_admin）与一起看管理（api/admin_watch_together.py，
// get_current_admin；房间状态走本进程 hub，与用户端同一份实现）。

import (
	"fmt"
	"net/http"
	"strings"
)

// ---- 字幕盘点（admin_subtitles.py） ----

type subtitleItemRow struct {
	ID             int64
	GUID           string
	Name           string
	ItemType       string
	SeriesName     string
	SeasonNumber   *int64
	EpisodeNumber  *int64
	ProductionYear *int64
	SubTotal       *int64
	SubExternal    *int64
}

func subtitleItemOut(row *subtitleItemRow) *PyObj {
	o := newPyObj()
	o.Set("id", PyNum{Raw: itoa64(row.ID)})
	o.Set("guid", row.GUID)
	o.Set("name", row.Name)
	o.Set("item_type", row.ItemType)
	o.Set("series_name", row.SeriesName)
	o.Set("season_number", intPtrOrNil(row.SeasonNumber))
	o.Set("episode_number", intPtrOrNil(row.EpisodeNumber))
	o.Set("production_year", intPtrOrNil(row.ProductionYear))
	total := int64(0)
	if row.SubTotal != nil {
		total = *row.SubTotal
	}
	ext := int64(0)
	if row.SubExternal != nil {
		ext = *row.SubExternal
	}
	o.Set("subtitle_count", PyNum{Raw: itoa64(total)})
	o.Set("external_count", PyNum{Raw: itoa64(ext)})
	o.Set("embedded_count", PyNum{Raw: itoa64(total - ext)})
	return o
}

func intPtrOrNil(p *int64) any {
	if p == nil {
		return nil
	}
	return PyNum{Raw: itoa64(*p)}
}

const subtitleCountsSub = `(
	SELECT item_id, count(id) AS sub_total,
	       sum(CASE WHEN is_external IS TRUE THEN 1 ELSE 0 END) AS sub_external
	FROM emby_media_streams WHERE stream_type = 'Subtitle'
	GROUP BY item_id) counts`

func (s *Server) hSubtitlesList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	// FastAPI 先校验 limit/offset 的 int 类型（422），端点内的
	// subtitle_filter 400 在其后。
	limit, ok := optQueryInt(w, r, "limit")
	if !ok {
		return
	}
	offset, ok := optQueryInt(w, r, "offset")
	if !ok {
		return
	}
	subtitleFilter := ""
	if v := optQueryStr(r, "subtitle_filter"); v != nil {
		subtitleFilter = *v
	}
	if subtitleFilter != "" && subtitleFilter != "with" && subtitleFilter != "without" {
		writeDetail(w, 400, "subtitle_filter 只支持 with / without")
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
	q := ""
	if v := optQueryStr(r, "q"); v != nil {
		q = *v
	}
	where := `i.item_type IN ('movie', 'episode')
		AND i.merged_into_id IS NULL AND i.deleted_at IS NULL`
	var args []any
	if text := strings.TrimSpace(q); text != "" {
		args = append(args, text)
		where += fmt.Sprintf(
			` AND (i.name LIKE '%%' || $%d || '%%' OR series.name LIKE '%%' || $%d || '%%')`,
			len(args), len(args))
	}
	switch subtitleFilter {
	case "with":
		where += ` AND counts.sub_total > 0`
	case "without":
		where += ` AND counts.sub_total IS NULL`
	}
	from := ` FROM emby_items i
		LEFT JOIN emby_items series ON i.series_id = series.id
		LEFT JOIN ` + subtitleCountsSub + ` ON counts.item_id = i.id
		WHERE ` + where
	var total int64
	if err := s.pool.QueryRow(ctx, `SELECT count(i.id)`+from, args...).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	args = append(args, lim, off)
	rows, err := s.pool.Query(ctx,
		`SELECT i.id, i.guid, coalesce(i.name, ''), coalesce(i.item_type, ''),
			coalesce(series.name, ''), i.season_number, i.episode_number,
			i.production_year, counts.sub_total, counts.sub_external`+from+
			` ORDER BY i.date_added DESC, i.id DESC LIMIT $`+itoa(len(args)-1)+
			` OFFSET $`+itoa(len(args)), args...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var row subtitleItemRow
		if err := rows.Scan(&row.ID, &row.GUID, &row.Name, &row.ItemType,
			&row.SeriesName, &row.SeasonNumber, &row.EpisodeNumber,
			&row.ProductionYear, &row.SubTotal, &row.SubExternal); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		items = append(items, subtitleItemOut(&row))
	}
	out := newPyObj()
	out.Set("total", PyNum{Raw: itoa64(total)})
	out.Set("items", items)
	writeJSON(w, 200, out)
}

func (s *Server) hSubtitlesGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	itemID, ok := parseIntParam(w, params["item_id"], []any{"path", "item_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	var row subtitleItemRow
	var seriesID *int64
	err := s.pool.QueryRow(ctx,
		`SELECT id, guid, coalesce(name, ''), coalesce(item_type, ''),
			season_number, episode_number, production_year, series_id
		 FROM emby_items
		 WHERE id = $1 AND item_type IN ('movie', 'episode')
		   AND merged_into_id IS NULL AND deleted_at IS NULL`, itemID).
		Scan(&row.ID, &row.GUID, &row.Name, &row.ItemType, &row.SeasonNumber,
			&row.EpisodeNumber, &row.ProductionYear, &seriesID)
	if err != nil {
		writeDetail(w, 404, "条目不存在")
		return
	}
	seriesName := ""
	if seriesID != nil {
		var sn *string
		if err := s.pool.QueryRow(ctx,
			`SELECT name FROM emby_items WHERE id = $1`, *seriesID).Scan(&sn); err == nil && sn != nil {
			seriesName = *sn
		}
	}
	row.SeriesName = seriesName
	rows, err := s.pool.Query(ctx,
		`SELECT id, stream_index, coalesce(codec, ''), coalesce(language, ''),
			coalesce(display_title, ''), coalesce(title, ''),
			coalesce(is_default, false), coalesce(is_forced, false),
			coalesce(is_external, false), coalesce(external_path, '')
		 FROM emby_media_streams
		 WHERE item_id = $1 AND stream_type = 'Subtitle'
		 ORDER BY stream_index, id`, itemID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	tracks := []any{}
	extCount := 0
	for rows.Next() {
		var id int64
		var streamIndex *int64
		var codec, language, dispTitle, title string
		var isDefault, isForced, isExternal bool
		var extPath string
		if err := rows.Scan(&id, &streamIndex, &codec, &language, &dispTitle,
			&title, &isDefault, &isForced, &isExternal, &extPath); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		source := "embedded"
		if isExternal {
			source = "external"
			extCount++
		}
		trackTitle := dispTitle
		if trackTitle == "" {
			trackTitle = title
		}
		t := newPyObj()
		t.Set("id", PyNum{Raw: itoa64(id)})
		t.Set("stream_index", intPtrOrNil(streamIndex))
		t.Set("source", source)
		t.Set("codec", codec)
		t.Set("language", language)
		t.Set("title", trackTitle)
		t.Set("is_default", isDefault)
		t.Set("is_forced", isForced)
		if isExternal {
			t.Set("external_path", extPath)
		} else {
			t.Set("external_path", "")
		}
		tracks = append(tracks, t)
	}
	total := int64(len(tracks))
	ext := int64(extCount)
	row.SubTotal = &total
	row.SubExternal = &ext
	out := subtitleItemOut(&row)
	out.Set("tracks", tracks)
	writeJSON(w, 200, out)
}

// ---- 一起看管理（admin_watch_together.py） ----
// hub 侧管理方法（adminRoomView/listRoomsAdmin/getRoomAdmin/
// forceCloseRoom）已在 watchtogether.go 落地（S2 预埋），此处只做
// 端点装饰（片名/用户名回填）与关房审计。

// wtDecorate 对齐 admin_watch_together._decorate / 列表端点装饰：
// 补 item_name / host_name / 成员 username（已有 username 不覆盖）。
func (s *Server) wtDecorate(w http.ResponseWriter, r *http.Request, views []*PyObj) bool {
	ctx := r.Context()
	guids := map[string]bool{}
	userIDs := map[int64]bool{}
	for _, v := range views {
		if iv, ok := v.Get("item_id"); ok {
			if gs, isStr := iv.(string); isStr && gs != "" {
				guids[gs] = true
			}
		}
		if hv, ok := v.Get("host_id"); ok {
			if n, isNum := hv.(PyNum); isNum {
				if id, ok2 := n.Int64(); ok2 {
					userIDs[id] = true
				}
			}
		}
		if mv, ok := v.Get("members"); ok {
			if arr, isArr := mv.([]any); isArr {
				for _, m := range arr {
					if mo, isObj := m.(*PyObj); isObj {
						if uv, ok := mo.Get("user_id"); ok {
							if n, isNum := uv.(PyNum); isNum {
								if id, ok2 := n.Int64(); ok2 {
									userIDs[id] = true
								}
							}
						}
					}
				}
			}
		}
	}
	itemNames := map[string]string{}
	if len(guids) > 0 {
		gs := make([]string, 0, len(guids))
		for g := range guids {
			gs = append(gs, g)
		}
		rows, err := s.pool.Query(ctx,
			`SELECT guid, coalesce(name, '') FROM emby_items WHERE guid = ANY($1)`, gs)
		if err != nil {
			s.acctSecDetail(w, err)
			return false
		}
		defer rows.Close()
		for rows.Next() {
			var g, n string
			if err := rows.Scan(&g, &n); err == nil {
				itemNames[g] = n
			}
		}
	}
	userNames := map[int64]string{}
	if len(userIDs) > 0 {
		ids := make([]int64, 0, len(userIDs))
		for id := range userIDs {
			ids = append(ids, id)
		}
		rows, err := s.pool.Query(ctx,
			`SELECT id, coalesce(username, '') FROM web_users WHERE id = ANY($1)`, ids)
		if err != nil {
			s.acctSecDetail(w, err)
			return false
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var n string
			if err := rows.Scan(&id, &n); err == nil {
				userNames[id] = n
			}
		}
	}
	for _, v := range views {
		itemName := ""
		if iv, ok := v.Get("item_id"); ok {
			if gs, isStr := iv.(string); isStr {
				itemName = itemNames[gs]
			}
		}
		v.Set("item_name", itemName)
		hostName := ""
		if hv, ok := v.Get("host_id"); ok {
			if n, isNum := hv.(PyNum); isNum {
				if id, ok2 := n.Int64(); ok2 {
					hostName = userNames[id]
				}
			}
		}
		v.Set("host_name", hostName)
		if mv, ok := v.Get("members"); ok {
			if arr, isArr := mv.([]any); isArr {
				for _, m := range arr {
					if mo, isObj := m.(*PyObj); isObj {
						if uv, present := mo.Get("username"); !present || uv == nil || uv == "" {
							name := ""
							if idv, ok := mo.Get("user_id"); ok {
								if n, isNum := idv.(PyNum); isNum {
									if id, ok2 := n.Int64(); ok2 {
										name = userNames[id]
									}
								}
							}
							mo.Set("username", name)
						}
					}
				}
			}
		}
	}
	return true
}

func (s *Server) hWTAdminList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	s.wsManager()
	views := s.wtHub.listRoomsAdmin()
	if !s.wtDecorate(w, r, views) {
		return
	}
	items := []any{}
	for _, v := range views {
		items = append(items, v)
	}
	out := newPyObj()
	out.Set("total", PyNum{Raw: itoa(len(views))})
	out.Set("items", items)
	writeJSON(w, 200, out)
}

func (s *Server) hWTAdminGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	s.wsManager()
	view := s.wtHub.getRoomAdmin(params["code"])
	if view == nil {
		writeDetail(w, 404, "房间不存在或已结束")
		return
	}
	if !s.wtDecorate(w, r, []*PyObj{view}) {
		return
	}
	writeJSON(w, 200, view)
}

func (s *Server) hWTAdminClose(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	s.wsManager()
	view := s.wtHub.forceCloseRoom(params["code"])
	if view == nil {
		writeDetail(w, 404, "房间不存在或已结束")
		return
	}
	codeVal, _ := view.Get("code")
	code, _ := codeVal.(string)
	itemID, _ := view.Get("item_id")
	hostID, _ := view.Get("host_id")
	memberCount, _ := view.Get("member_count")
	details := map[string]any{
		"code":         code,
		"item_id":      itemID,
		"host_id":      hostID,
		"member_count": memberCount,
	}
	s.auditSync(r.Context(), admin.ID, "watch_together_force_close",
		"watch_together_room", nil, details, clientIP(r))
	out := newPyObj()
	out.Set("ok", true)
	out.Set("code", code)
	out.Set("member_count", memberCount)
	writeJSON(w, 200, out)
}
