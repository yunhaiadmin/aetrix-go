package biz

// S5a：可见性治理复核队列 + 库级扫描预设（api/admin_media_governance.py，
// require_staff，挂 /api/admin/emby）。处置只追加决策行与事件、
// 不改露出；写审计由 emby 写审计中间件统一落（端点不自写）。
// 案 A 绑定判定在本文件内按 identity_gate 口径实现（行判定版）。

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ---- 案 A 绑定判定（identity_gate.is_bound_row / item_bound） ----

var externalIDKeys = []string{"tmdb", "imdb", "douban", "bangumi",
	"anilist", "tvmaze", "tvdb"}

// externalValueBound 对齐 has_external_identity 的单值判定。
func externalValueBound(v any) bool {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t) != ""
	case bool:
		return t // Python 里 bool 是 int 子类，走数值真值分支
	case PyNum:
		f, err := strconv.ParseFloat(t.Raw, 64)
		return err == nil && f != 0
	case nil:
		return false
	default:
		// 其余类型走 str(value).strip()：任何 JSON 容器/对象的
		// str 形都非空。
		return true
	}
}

func ownBound(tmdbID, imdbID, externalIDs *string) bool {
	if tmdbID != nil && strings.TrimSpace(*tmdbID) != "" {
		return true
	}
	if imdbID != nil && strings.TrimSpace(*imdbID) != "" {
		return true
	}
	if externalIDs != nil && strings.TrimSpace(*externalIDs) != "" {
		if parsed, err := ParsePyJSON([]byte(*externalIDs)); err == nil {
			if obj, ok := parsed.(*PyObj); ok {
				for _, key := range externalIDKeys {
					if v, hit := obj.Get(key); hit && externalValueBound(v) {
						return true
					}
				}
			}
		}
	}
	return false
}

type itemBoundRow struct {
	itemType    string
	tmdbID      *string
	imdbID      *string
	externalIDs *string
	seriesID    *int64
	deletedAt   *time.Time
}

// itemBound 对齐 vg.item_bound（需查 series 行时走连接池）。
func (s *Server) itemBound(ctx context.Context, itemID int64) (bool, bool, error) {
	var row itemBoundRow
	var itemType *string
	err := s.pool.QueryRow(ctx,
		`SELECT item_type, tmdb_id, imdb_id, external_ids, series_id, deleted_at
		 FROM emby_items WHERE id = $1`, itemID).
		Scan(&itemType, &row.tmdbID, &row.imdbID, &row.externalIDs,
			&row.seriesID, &row.deletedAt)
	if err != nil {
		return false, false, nil // 条目不存在
	}
	if itemType != nil {
		row.itemType = *itemType
	}
	switch row.itemType {
	case "movie", "series":
		return ownBound(row.tmdbID, row.imdbID, row.externalIDs), true, nil
	case "season", "episode":
		if ownBound(row.tmdbID, row.imdbID, row.externalIDs) {
			return true, true, nil
		}
		if row.seriesID == nil {
			return false, true, nil
		}
		var sType *string
		var sTmdb, sImdb, sExt *string
		var sDeleted *time.Time
		err := s.pool.QueryRow(ctx,
			`SELECT item_type, tmdb_id, imdb_id, external_ids, deleted_at
			 FROM emby_items WHERE id = $1`, *row.seriesID).
			Scan(&sType, &sTmdb, &sImdb, &sExt, &sDeleted)
		if err != nil || sDeleted != nil {
			return false, true, nil
		}
		return ownBound(sTmdb, sImdb, sExt), true, nil
	default:
		return true, true, nil
	}
}

// ---- 治理任务 ----

type vgTaskRow struct {
	ID           int64
	ItemID       int64
	ItemName     *string
	Surface      string
	Status       string
	Reason       *string
	DecidedBy    *int64
	DecidedAt    *time.Time
	DecisionNote *string
	CreatedAt    *time.Time
}

const vgTaskCols = `id, item_id, item_name, surface, status, reason,
	decided_by, decided_at, decision_note, created_at`

func scanVGTask(rows interface{ Scan(...any) error }) (*vgTaskRow, error) {
	var t vgTaskRow
	err := rows.Scan(&t.ID, &t.ItemID, &t.ItemName, &t.Surface, &t.Status,
		&t.Reason, &t.DecidedBy, &t.DecidedAt, &t.DecisionNote, &t.CreatedAt)
	return &t, err
}

func vgTaskOut(t *vgTaskRow) *PyObj {
	o := newPyObj()
	o.Set("id", PyNum{Raw: itoa64(t.ID)})
	o.Set("item_id", PyNum{Raw: itoa64(t.ItemID)})
	o.Set("item_name", strOrNil(t.ItemName))
	o.Set("surface", t.Surface)
	o.Set("status", t.Status)
	o.Set("reason", strOrNil(t.Reason))
	if t.DecidedBy != nil {
		o.Set("decided_by", PyNum{Raw: itoa64(*t.DecidedBy)})
	} else {
		o.Set("decided_by", nil)
	}
	o.Set("decided_at", isoOrNil(t.DecidedAt))
	o.Set("decision_note", strOrNil(t.DecisionNote))
	o.Set("created_at", isoOrNil(t.CreatedAt))
	return o
}

var vgTaskStatuses = map[string]bool{
	"pending": true, "approved": true, "rejected": true,
}

func pageParams(w http.ResponseWriter, r *http.Request, defSize, maxSize int64) (int64, int64, bool) {
	page, ok := queryIntRange(w, r, "page", 1, 1, 0)
	if !ok {
		return 0, 0, false
	}
	size, ok := queryIntRange(w, r, "page_size", defSize, 1, maxSize)
	if !ok {
		return 0, 0, false
	}
	return page, size, true
}

func (s *Server) hVGTasksList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	status := optQueryStr(r, "status")
	page, pageSize, ok := pageParams(w, r, 20, 100)
	if !ok {
		return
	}
	if status != nil && !vgTaskStatuses[*status] {
		writeDetail(w, 400, fmt.Sprintf("未知任务状态：%s", pyReprStr(*status)))
		return
	}
	ctx := r.Context()
	where := ""
	var args []any
	if status != nil {
		where = ` WHERE status = $1`
		args = append(args, *status)
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_visibility_tasks`+where, args...).
		Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	args = append(args, pageSize, (page-1)*pageSize)
	rows, err := s.pool.Query(ctx,
		`SELECT `+vgTaskCols+` FROM emby_visibility_tasks`+where+
			fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d`,
				len(args)-1, len(args)), args...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		t, err := scanVGTask(rows)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		items = append(items, vgTaskOut(t))
	}
	out := newPyObj()
	out.Set("items", items)
	out.Set("total", PyNum{Raw: itoa64(total)})
	out.Set("page", PyNum{Raw: itoa64(page)})
	out.Set("page_size", PyNum{Raw: itoa64(pageSize)})
	writeJSON(w, 200, out)
}

// pyReprStr 对齐 Python repr(str)：单引号包裹、内部转义近似
// （状态值均为简单 ASCII，足够覆盖 ValueError 文案）。
func pyReprStr(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\'':
			b.WriteString("\\'")
		case '\\':
			b.WriteString("\\\\")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func (s *Server) hVGTaskReview(approve bool) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, params map[string]string) {
		staff, ok := s.staffGuard(w, r)
		if !ok {
			return
		}
		taskID, ok := parseIntParam(w, params["task_id"], []any{"path", "task_id"})
		if !ok {
			return
		}
		body, ok := parseModelBody(w, r)
		if !ok {
			return
		}
		fields, ok := validateFields(w, body, []fieldSpec{
			defStrField("note", "", -1, -1),
		})
		if !ok {
			return
		}
		note, _ := fields["note"].(string)
		ctx := r.Context()
		task, err := scanVGTask(s.pool.QueryRow(ctx,
			`SELECT `+vgTaskCols+` FROM emby_visibility_tasks WHERE id = $1`, taskID))
		if err != nil {
			writeDetail(w, 404, "治理任务不存在")
			return
		}
		if task.Status != "pending" {
			writeDetail(w, 409, fmt.Sprintf("该治理任务已处置（%s），不能重复操作", task.Status))
			return
		}
		// visible：条目不存在 → False（不校验 surface）；存在 →
		// case_a_visible（surface 非法 → ValueError → 409）。
		visible := false
		bound, exists, err := s.itemBound(ctx, task.ItemID)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if exists {
			switch task.Surface {
			case "shelf":
				visible = bound
			case "search", "direct":
				visible = true
			default:
				writeDetail(w, 409, fmt.Sprintf("未知可见性面：%s（只许 shelf/search/direct）",
					pyReprStr(task.Surface)))
				return
			}
		}
		ruleKey := "case_a_open"
		if task.Surface == "shelf" {
			if visible {
				ruleKey = "case_a_bound"
			} else {
				ruleKey = "case_a_unbound"
			}
		}
		newStatus := "rejected"
		eventType := "task_rejected"
		if approve {
			newStatus = "approved"
			eventType = "task_approved"
		}
		now := nowNaive()
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx,
			`UPDATE emby_visibility_tasks
			 SET status = $2, decided_by = $3, decided_at = $4,
			     decision_note = $5, updated_at = $4
			 WHERE id = $1`,
			taskID, newStatus, staff.ID, now, note); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO emby_item_visibility_decisions
			   (item_id, surface, visible, rule_key, task_id, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6)`,
			task.ItemID, task.Surface, visible, ruleKey, taskID, now); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		dumpDetail := func(pairs ...any) string {
			o := newPyObj()
			for i := 0; i+1 < len(pairs); i += 2 {
				o.Set(pairs[i].(string), pairs[i+1])
			}
			return dumpPyJSON(o)
		}
		ev1 := dumpDetail("surface", task.Surface, "note", note,
			"rule_key", ruleKey, "visible_audit", visible)
		ev2 := dumpDetail("surface", task.Surface,
			"rule_key", ruleKey, "visible_audit", visible)
		for _, ev := range []struct {
			typ    string
			detail string
		}{{eventType, ev1}, {"decision_recorded", ev2}} {
			if _, err := tx.Exec(ctx,
				`INSERT INTO emby_visibility_events
				   (task_id, item_id, event_type, actor, detail_json, created_at)
				 VALUES ($1, $2, $3, $4, $5, $6)`,
				taskID, task.ItemID, ev.typ, staff.ID, ev.detail, now); err != nil {
				s.acctSecDetail(w, err)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		task.Status = newStatus
		decidedBy := staff.ID
		task.DecidedBy = &decidedBy
		task.DecidedAt = &now
		task.DecisionNote = &note
		writeJSON(w, 200, vgTaskOut(task))
	}
}

func (s *Server) hVGEventsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	itemID, ok := optQueryInt(w, r, "item_id")
	if !ok {
		return
	}
	page, pageSize, ok := pageParams(w, r, 50, 100)
	if !ok {
		return
	}
	ctx := r.Context()
	where := ""
	var args []any
	if itemID != nil {
		where = ` WHERE item_id = $1`
		args = append(args, *itemID)
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_visibility_events`+where, args...).
		Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	args = append(args, pageSize, (page-1)*pageSize)
	rows, err := s.pool.Query(ctx,
		`SELECT id, task_id, item_id, event_type, actor, detail_json, created_at
		 FROM emby_visibility_events`+where+
			fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d`,
				len(args)-1, len(args)), args...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id, evItemID int64
		var taskID, actor *int64
		var eventType string
		var detailJSON *string
		var created *time.Time
		if err := rows.Scan(&id, &taskID, &evItemID, &eventType, &actor,
			&detailJSON, &created); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		var detail any = newPyObj()
		if detailJSON != nil && *detailJSON != "" {
			if parsed, perr := ParsePyJSON([]byte(*detailJSON)); perr == nil {
				detail = parsed
			}
		}
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(id)})
		if taskID != nil {
			o.Set("task_id", PyNum{Raw: itoa64(*taskID)})
		} else {
			o.Set("task_id", nil)
		}
		o.Set("item_id", PyNum{Raw: itoa64(evItemID)})
		o.Set("event_type", eventType)
		if actor != nil {
			o.Set("actor", PyNum{Raw: itoa64(*actor)})
		} else {
			o.Set("actor", nil)
		}
		o.Set("detail", detail)
		o.Set("created_at", isoOrNil(created))
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("items", items)
	out.Set("total", PyNum{Raw: itoa64(total)})
	out.Set("page", PyNum{Raw: itoa64(page)})
	out.Set("page_size", PyNum{Raw: itoa64(pageSize)})
	writeJSON(w, 200, out)
}

// ---- 库级扫描预设（library_scan_presets.upsert_policy） ----

var scanPresets = map[string]bool{"movies": true, "tvshows": true, "mixed": true}

// parseScanExtensions 对齐 parse_extensions。
func parseScanExtensions(raw string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		ext := strings.ToLower(strings.TrimSpace(part))
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		if !seen[ext] {
			seen[ext] = true
			out = append(out, ext)
		}
	}
	return out
}

// parseScanPathFilters 对齐 parse_path_filters：JSON 数组优先，
// 失败按逗号切；元素走 Python str(x) 口径。
func parseScanPathFilters(raw string) []string {
	out := []string{}
	if raw == "" {
		return out
	}
	if parsed, err := ParsePyJSON([]byte(raw)); err == nil {
		if arr, ok := parsed.([]any); ok {
			for _, x := range arr {
				s := strings.TrimSpace(pyStrOf(x))
				if s != "" {
					out = append(out, s)
				}
			}
			return out
		}
	}
	for _, p := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// pyStrOf 对齐 Python str() 对 JSON 标量的形态。
func pyStrOf(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case nil:
		return "None"
	case PyNum:
		return t.Raw
	default:
		return dumpPyJSON(v)
	}
}

func scanPresetOut(libraryID int64, preset, extensions, pathFilters *string) *PyObj {
	o := newPyObj()
	o.Set("library_id", PyNum{Raw: itoa64(libraryID)})
	if preset == nil {
		o.Set("preset", nil)
	} else {
		o.Set("preset", *preset)
	}
	ext := ""
	if extensions != nil {
		ext = *extensions
	}
	o.Set("extensions", ext)
	pf := "[]"
	if pathFilters != nil && *pathFilters != "" {
		pf = *pathFilters
	}
	o.Set("path_filters", pf)
	return o
}

func (s *Server) hScanPresetGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libraryID, ok := parseIntParam(w, params["library_id"], []any{"path", "library_id"})
	if !ok {
		return
	}
	var preset, extensions, pathFilters *string
	err := s.pool.QueryRow(r.Context(),
		`SELECT preset, extensions, path_filters
		 FROM emby_library_scan_presets WHERE library_id = $1`, libraryID).
		Scan(&preset, &extensions, &pathFilters)
	if err != nil {
		writeJSON(w, 200, scanPresetOut(libraryID, nil, nil, nil))
		return
	}
	writeJSON(w, 200, scanPresetOut(libraryID, preset, extensions, pathFilters))
}

func (s *Server) hScanPresetPut(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libraryID, ok := parseIntParam(w, params["library_id"], []any{"path", "library_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("preset"),
		defStrField("extensions", "", -1, -1),
		defStrField("path_filters", "", -1, -1),
	})
	if !ok {
		return
	}
	preset, _ := fields["preset"].(string)
	extensions, _ := fields["extensions"].(string)
	pathFilters, _ := fields["path_filters"].(string)
	if !scanPresets[preset] {
		writeDetail(w, 400, fmt.Sprintf("未知扫描预设：%s（只许 ['movies', 'tvshows', 'mixed']）",
			pyReprStr(preset)))
		return
	}
	extText := strings.Join(parseScanExtensions(extensions), ",")
	filterArr := parseScanPathFilters(pathFilters)
	arrAny := make([]any, 0, len(filterArr))
	for _, f := range filterArr {
		arrAny = append(arrAny, f)
	}
	filterText := dumpPyJSON(arrAny)
	ctx := r.Context()
	now := nowNaive()
	_, err := s.pool.Exec(ctx,
		`INSERT INTO emby_library_scan_presets
		   (library_id, preset, extensions, path_filters, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $5)
		 ON CONFLICT (library_id) DO UPDATE
		   SET preset = EXCLUDED.preset, extensions = EXCLUDED.extensions,
		       path_filters = EXCLUDED.path_filters, updated_at = EXCLUDED.updated_at`,
		libraryID, preset, extText, filterText, now)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, 200, scanPresetOut(libraryID, &preset, &extText, &filterText))
}
