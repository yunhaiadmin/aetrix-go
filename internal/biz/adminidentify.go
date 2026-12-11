package biz

// 人工认亲审查（api/admin_identify_review.py + identify_review.py）。
// bind 走与 scrape 同一 bindTmdbCore；处置落账在绑定之后、失败只记
// 日志不回滚绑定（Python 同口径——Go 侧落账在独立语句、失败吞掉）。

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/enrich"
)

const identifyReviewStatuses = "('pending', 'bound', 'ignored', 'requeued')"

type irevTask struct {
	ID             int64
	ItemID         int64
	Status         string
	EvidenceJSON   *string
	ResolvedBy     *int64
	ResolvedAt     *time.Time
	ResolvedTmdbID *string
	Reason         *string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	ItemName       *string
	ItemType       *string
	ItemYear       *int64
	ItemExists     bool
	ItemTmdbID     *string
	ItemEnrich     *string
	ItemMetaSource *string
}

func (s *Server) loadIrevTask(ctx context.Context, taskID int64) (*irevTask, error) {
	var t irevTask
	err := s.pool.QueryRow(ctx, `
		SELECT t.id, t.item_id, t.status, t.evidence_json,
		       t.resolved_by, t.resolved_at, t.resolved_tmdb_id,
		       t.reason, t.created_at, t.updated_at,
		       t.item_name, t.item_type, t.item_year,
		       i.id IS NOT NULL, i.tmdb_id, i.enrich_status, i.metadata_source
		FROM emby_identify_review_tasks t
		LEFT JOIN emby_items i ON i.id = t.item_id
		WHERE t.id = $1`, taskID).Scan(
		&t.ID, &t.ItemID, &t.Status, &t.EvidenceJSON,
		&t.ResolvedBy, &t.ResolvedAt, &t.ResolvedTmdbID,
		&t.Reason, &t.CreatedAt, &t.UpdatedAt,
		&t.ItemName, &t.ItemType, &t.ItemYear,
		&t.ItemExists, &t.ItemTmdbID, &t.ItemEnrich, &t.ItemMetaSource)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (t *irevTask) payload(withEvidence bool) *PyObj {
	out := newPyObj().
		withKV("id", t.ID).
		withKV("item_id", t.ItemID).
		withKV("item_name", strOrNil(t.ItemName)).
		withKV("item_type", strOrNil(t.ItemType)).
		withKV("item_year", intOrNil(t.ItemYear)).
		withKV("reason", strOrNil(t.Reason)).
		withKV("status", t.Status).
		withKV("created_at", isoOrNil(&t.CreatedAt)).
		withKV("updated_at", isoOrNil(&t.UpdatedAt)).
		withKV("resolved_by", intOrNil(t.ResolvedBy)).
		withKV("resolved_at", isoOrNil(t.ResolvedAt)).
		withKV("resolved_tmdb_id", strOrNil(t.ResolvedTmdbID)).
		withKV("item_exists", t.ItemExists).
		withKV("item_tmdb_id", strOrNil(t.ItemTmdbID)).
		withKV("item_enrich_status", strOrNil(t.ItemEnrich)).
		withKV("item_metadata_source", strOrNil(t.ItemMetaSource))
	if withEvidence {
		var ev any = newPyObj()
		if t.EvidenceJSON != nil && *t.EvidenceJSON != "" {
			if v, err := ParsePyJSON([]byte(*t.EvidenceJSON)); err == nil && v != nil {
				ev = v
			}
		}
		out.withKV("evidence", ev)
	}
	return out
}

func (s *Server) hIrevList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	status := r.URL.Query().Get("status")
	if status != "" {
		switch status {
		case "pending", "bound", "ignored", "requeued":
		default:
			writeDetail(w, http.StatusBadRequest,
				"status="+pyReprStr(status)+" 不在允许集 "+identifyReviewStatuses)
			return
		}
	}
	page, pageSize, ok := pageParams(w, r, 20, 100)
	if !ok {
		return
	}
	ctx := r.Context()
	where := ""
	args := []any{}
	if status != "" {
		where = " WHERE status = $1"
		args = append(args, status)
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_identify_review_tasks`+where,
		args...).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	args = append(args, pageSize, (page-1)*pageSize)
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM emby_identify_review_tasks`+where+`
		ORDER BY created_at DESC, id DESC
		LIMIT $`+strconv.Itoa(len(args)-1)+` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	items := []any{}
	for _, id := range ids {
		t, err := s.loadIrevTask(ctx, id)
		if err != nil {
			continue
		}
		items = append(items, t.payload(false))
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("items", items).
		withKV("total", total).
		withKV("page", page).
		withKV("page_size", pageSize))
}

func (s *Server) hIrevGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	taskID, ok := parseIntParam(w, params["task_id"], []any{"path", "task_id"})
	if !ok {
		return
	}
	t, err := s.loadIrevTask(r.Context(), taskID)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "审查任务不存在")
		return
	}
	writeJSON(w, http.StatusOK, t.payload(true))
}

// irevMarkResolved 对齐 mark_resolved（调用方已校验 pending 与目标状态）。
func (s *Server) irevMarkResolved(ctx context.Context, taskID, staffID int64,
	status string, tmdbID *string) error {
	if tmdbID != nil {
		_, err := s.pool.Exec(ctx, `
			UPDATE emby_identify_review_tasks
			SET status = $2, resolved_by = $3, resolved_at = now(),
			    resolved_tmdb_id = $4, updated_at = now()
			WHERE id = $1`, taskID, status, staffID, *tmdbID)
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE emby_identify_review_tasks
		SET status = $2, resolved_by = $3, resolved_at = now(),
		    updated_at = now()
		WHERE id = $1`, taskID, status, staffID)
	return err
}

func (s *Server) irevLoadPending(w http.ResponseWriter, r *http.Request,
	params map[string]string) (*irevTask, bool) {
	taskID, ok := parseIntParam(w, params["task_id"], []any{"path", "task_id"})
	if !ok {
		return nil, false
	}
	t, err := s.loadIrevTask(r.Context(), taskID)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "审查任务不存在")
		return nil, false
	}
	if t.Status != "pending" {
		writeDetail(w, http.StatusConflict,
			"该审查任务已处置（"+t.Status+"），不能重复操作")
		return nil, false
	}
	return t, true
}

func (s *Server) hIrevBind(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	t, ok := s.irevLoadPending(w, r, params)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{reqStrField("tmdb_id")})
	if !ok {
		return
	}
	tid := strings.TrimSpace(fields["tmdb_id"].(string))
	if tid == "" {
		writeDetail(w, http.StatusBadRequest, "tmdb_id 不能为空")
		return
	}
	ctx := r.Context()
	res, herr := s.bindTmdbCore(ctx, t.ItemID, tid, true, "missing")
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	// 第二步落账：失败只记日志（绑定已生效）。
	if fresh, err := s.loadIrevTask(ctx, t.ID); err == nil {
		var resolvedTmdb *string
		if fresh.ItemTmdbID != nil {
			resolvedTmdb = fresh.ItemTmdbID
		} else {
			resolvedTmdb = &tid
		}
		_ = s.irevMarkResolved(ctx, t.ID, admin.ID, "bound", resolvedTmdb)
	}
	fresh, err := s.loadIrevTask(ctx, t.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("task", fresh.payload(true)).
		withKV("bind", res))
}

func (s *Server) hIrevIgnore(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	t, ok := s.irevLoadPending(w, r, params)
	if !ok {
		return
	}
	ctx := r.Context()
	if err := s.irevMarkResolved(ctx, t.ID, admin.ID, "ignored", nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	fresh, err := s.loadIrevTask(ctx, t.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("task", fresh.payload(false)))
}

func (s *Server) hIrevRerun(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	t, ok := s.irevLoadPending(w, r, params)
	if !ok {
		return
	}
	ctx := r.Context()
	if !t.ItemExists {
		writeDetail(w, http.StatusNotFound, "条目已不存在，无法重跑")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	it, err := enrich.LoadItem(ctx, tx, t.ItemID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	it.Set("enrich_status", "pending")
	it.Set("enrich_attempts", int64(0))
	it.Set("enrich_next_retry_at", nil)
	it.Set("enrich_priority", int64(50))
	if err := enrich.SaveItem(ctx, tx, it); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if _, err := tx.Exec(ctx, `
		UPDATE emby_identify_review_tasks
		SET status = 'requeued', resolved_by = $2, resolved_at = now(),
		    updated_at = now()
		WHERE id = $1`, t.ID, admin.ID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	// TMDB 阴性搜索缓存失效（尽力，提交后执行对齐 Python 的
	// requeue_item 内 invalidate 口径近似）。
	if cli := s.tmdb(); cli != nil {
		var yearPtr *int
		if t.ItemYear != nil {
			y := int(*t.ItemYear)
			yearPtr = &y
		}
		name := ""
		if t.ItemName != nil {
			name = *t.ItemName
		}
		kind := "movie"
		if t.ItemType != nil && *t.ItemType == "series" {
			kind = "series"
		}
		cli.InvalidateSearch(ctx, name, yearPtr, kind)
	}
	fresh, err := s.loadIrevTask(ctx, t.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("task", fresh.payload(false)))
}
