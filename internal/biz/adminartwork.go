package biz

// S5a F4：条目图人工覆盖 + 库封面策略 + 图床镜像（api/admin_artwork.py）。
// 路由前缀 /api/admin/media-library，require_staff（staffGuard）。
// 审计走端点 _audit 口径（admin_core._audit → auditSync，ip=nil）。

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var coverKnownSteps = []string{"borrow", "render", "uploaded", "svg"}
var coverDefaultSteps = []string{"borrow", "render", "svg"}

const cfgCoverStrategy = "library_cover_strategy_order"

func coverStepKnown(s string) bool {
	for _, k := range coverKnownSteps {
		if k == s {
			return true
		}
	}
	return false
}

// queryIntBounded 对齐 FastAPI Query(ge/le)：非整数 422 int_parsing，
// 越界 422 greater_than_equal/less_than_equal（ctx 带界值）。
func queryIntBounded(w http.ResponseWriter, r *http.Request, name string,
	def, ge, le int64) (int64, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def, true
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		f, ferr := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if ferr != nil || f != float64(int64(f)) {
			writeFieldErrors(w, []fieldError{{
				typ: "int_parsing", loc: []any{"query", name},
				msg: "Input should be a valid integer, unable to parse string as an integer", input: raw,
			}})
			return 0, false
		}
		n = int64(f)
	}
	if n < ge {
		writeFieldErrors(w, []fieldError{{
			typ: "greater_than_equal", loc: []any{"query", name},
			msg:   "Input should be greater than or equal to " + itoa64(ge),
			input: PyNum{Raw: itoa64(n)},
			ctx:   map[string]any{"ge": PyNum{Raw: itoa64(ge)}},
		}})
		return 0, false
	}
	if n > le {
		writeFieldErrors(w, []fieldError{{
			typ: "less_than_equal", loc: []any{"query", name},
			msg:   "Input should be less than or equal to " + itoa64(le),
			input: PyNum{Raw: itoa64(n)},
			ctx:   map[string]any{"le": PyNum{Raw: itoa64(le)}},
		}})
		return 0, false
	}
	return n, true
}

// ---------- 条目图覆盖 ----------

func (s *Server) hArtworkOverridesList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 100, 1, 500)
	if !ok {
		return
	}
	offset, ok := queryIntBounded(w, r, "offset", 0, 0, 1<<62)
	if !ok {
		return
	}
	ctx := r.Context()
	var total int64
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM emby_item_artwork_overrides o
		JOIN emby_items i ON i.id = o.item_id
		WHERE i.deleted_at IS NULL AND i.merged_into_id IS NULL`).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	rows, err := s.pool.Query(ctx, `
		SELECT o.id, o.item_id, i.name, i.item_type, o.kind, o.image_url, o.created_at
		FROM emby_item_artwork_overrides o
		JOIN emby_items i ON i.id = o.item_id
		WHERE i.deleted_at IS NULL AND i.merged_into_id IS NULL
		ORDER BY o.updated_at DESC, o.id DESC LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id, itemID int64
		var name, itemType, kind, url *string
		var createdAt *time.Time
		if err := rows.Scan(&id, &itemID, &name, &itemType, &kind, &url, &createdAt); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(id)})
		o.Set("item_id", PyNum{Raw: itoa64(itemID)})
		o.Set("item_name", strOrNil(name))
		o.Set("item_type", strOrNil(itemType))
		o.Set("kind", strOrNil(kind))
		o.Set("image_url", strOrNil(url))
		o.Set("created_at", isoFullOrNil(createdAt))
		items = append(items, o)
	}
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("total", PyNum{Raw: itoa64(total)})
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hArtworkOverrideSet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	// item_id: pydantic int（必填）。
	rawID, present := body.Get("item_id")
	if !present || rawID == nil {
		writeFieldErrors(w, []fieldError{{
			typ: "missing", loc: []any{"body", "item_id"},
			msg: "Field required", input: body,
		}})
		return
	}
	itemID, isInt := pyIntExact(rawID)
	if !isInt {
		writeFieldErrors(w, []fieldError{{
			typ: "int_type", loc: []any{"body", "item_id"},
			msg: "Input should be a valid integer, unable to parse string as an integer", input: rawID,
		}})
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("kind"), reqStrField("image_url"),
	})
	if !ok {
		return
	}
	kind := fields["kind"].(string)
	imageURL := fields["image_url"].(string)
	ctx := r.Context()
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM emby_items WHERE id=$1 AND deleted_at IS NULL)`,
		itemID).Scan(&exists); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !exists {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return
	}
	if kind != "Primary" && kind != "Backdrop" {
		writeDetail(w, http.StatusBadRequest,
			"未知图类："+pyReprStr(kind)+"（只接受 Primary / Backdrop）")
		return
	}
	trimmed := strings.TrimSpace(imageURL)
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		writeDetail(w, http.StatusBadRequest, "覆盖图只接受 http(s) URL")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	var rowID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO emby_item_artwork_overrides (item_id, kind, image_url, created_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, now(), now())
		ON CONFLICT (item_id, kind) DO UPDATE
		SET image_url = EXCLUDED.image_url, created_by = EXCLUDED.created_by, updated_at = now()
		RETURNING id`, itemID, kind, trimmed, admin.ID).Scan(&rowID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	targetID := itemID
	details := map[string]any{"kind": kind}
	targetType := "media_item"
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "artwork_override_set",
		&targetType, &targetID, details, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("id", PyNum{Raw: itoa64(rowID)})
	out.Set("item_id", PyNum{Raw: itoa64(itemID)})
	out.Set("kind", kind)
	out.Set("image_url", trimmed)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hArtworkOverrideDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	itemID, ok := parseIntParam(w, params["item_id"], []any{"path", "item_id"})
	if !ok {
		return
	}
	kind := params["kind"]
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx,
		`DELETE FROM emby_item_artwork_overrides WHERE item_id=$1 AND kind=$2`,
		itemID, kind)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		writeDetail(w, http.StatusNotFound, "没有这条覆盖")
		return
	}
	targetID := itemID
	details := map[string]any{"kind": kind}
	targetType := "media_item"
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "artwork_override_delete",
		&targetType, &targetID, details, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("item_id", PyNum{Raw: itoa64(itemID)})
	out.Set("kind", kind)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 封面策略 ----------

func parseStrategyList(raw string) []string {
	// _parse_strategy：逗号切分（env 形态）。
	steps := []string{}
	for _, tok := range strings.Split(raw, ",") {
		step := strings.TrimSpace(tok)
		if coverStepKnown(step) && !containsStr(steps, step) {
			steps = append(steps, step)
		}
	}
	if len(steps) == 0 {
		return append([]string{}, coverDefaultSteps...)
	}
	return steps
}

func containsStr(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func (s *Server) coverStoredOrder(ctx context.Context) []string {
	raw := s.cfgFresh(ctx, cfgCoverStrategy, "")
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	v, err := ParsePyJSON([]byte(raw))
	if err != nil {
		return nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	steps := []string{}
	for _, e := range arr {
		step := strings.TrimSpace(pyRawText(e))
		if coverStepKnown(step) && !containsStr(steps, step) {
			steps = append(steps, step)
		}
	}
	if len(steps) == 0 {
		return nil
	}
	return steps
}

func coverEnvOrder() []string {
	raw := strings.TrimSpace(os.Getenv("LIBRARY_COVER_STRATEGY_ORDER"))
	if raw == "" {
		return nil
	}
	return parseStrategyList(raw)
}

func (s *Server) coverEffectiveOrder(ctx context.Context) []string {
	if env := coverEnvOrder(); env != nil {
		return env
	}
	if stored := s.coverStoredOrder(ctx); stored != nil {
		return stored
	}
	return append([]string{}, coverDefaultSteps...)
}

func strListAny(xs []string) []any {
	if xs == nil {
		return nil
	}
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

func (s *Server) hCoverStrategyGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	borrow := false
	{
		v := strings.TrimSpace(os.Getenv("LIBRARY_COVER_BORROW_ENABLED"))
		if n, err := strconv.Atoi(v); err == nil {
			if n < 0 {
				n = 0
			}
			if n > 1 {
				n = 1
			}
			borrow = n > 0
		}
	}
	out := newPyObj()
	out.Set("stored_order", strListAny(s.coverStoredOrder(ctx)))
	out.Set("env_order", strListAny(coverEnvOrder()))
	out.Set("effective_order", strListAny(s.coverEffectiveOrder(ctx)))
	out.Set("borrow_enabled", borrow)
	out.Set("known_steps", strListAny(coverKnownSteps))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hCoverStrategyPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	rawOrder, present := body.Get("order")
	if !present || rawOrder == nil {
		writeFieldErrors(w, []fieldError{{
			typ: "missing", loc: []any{"body", "order"},
			msg: "Field required", input: body,
		}})
		return
	}
	arr, isList := rawOrder.([]any)
	if !isList {
		writeFieldErrors(w, []fieldError{{
			typ: "list_type", loc: []any{"body", "order"},
			msg: "Input should be a valid list", input: rawOrder,
		}})
		return
	}
	steps := []string{}
	for i, e := range arr {
		str, isStr := e.(string)
		if !isStr {
			writeFieldErrors(w, []fieldError{{
				typ: "string_type", loc: []any{"body", "order", PyNum{Raw: itoa(i)}},
				msg: "Input should be a valid string", input: e,
			}})
			return
		}
		step := strings.TrimSpace(str)
		if !coverStepKnown(step) {
			writeDetail(w, http.StatusBadRequest, "未知封面步骤："+step)
			return
		}
		if !containsStr(steps, step) {
			steps = append(steps, step)
		}
	}
	if len(steps) == 0 {
		writeDetail(w, http.StatusBadRequest, "至少保留一步封面策略")
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	vals := []string{}
	for _, st := range steps {
		vals = append(vals, dumpPyJSONString(st))
	}
	encoded := "[" + strings.Join(vals, ", ") + "]"
	if _, err := s.storeWriteDesc(ctx, tx,
		map[string]string{cfgCoverStrategy: encoded},
		map[string]string{cfgCoverStrategy: "库封面策略顺序（管理端图片与顺序页保存）"}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	orderAny := make([]any, len(steps))
	for i, st := range steps {
		orderAny[i] = st
	}
	details := map[string]any{
		"steps": PyNum{Raw: itoa(len(steps))}, "order": orderAny,
	}
	targetType := "system"
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "cover_strategy_save",
		&targetType, nil, details, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("order", orderAny)
	out.Set("effective_order", strListAny(s.coverEffectiveOrder(ctx)))
	writeJSON(w, http.StatusOK, out)
}

// ---------- 图床镜像 ----------

func mirrorDirPath() string {
	return filepath.Join(imageDirBiz(), "cover-mirrors")
}

func imageDirBiz() string {
	if v := strings.TrimSpace(os.Getenv("EMBY_IMAGE_DIR")); v != "" {
		return v
	}
	base := os.Getenv("EMBY_CACHE_DIR")
	if base == "" {
		base = "/tmp/aetrix_cache"
	}
	return filepath.Join(base, "images")
}

func mirrorDirSize() int64 {
	entries, err := os.ReadDir(mirrorDirPath())
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

func (s *Server) hCoverMirrorsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx,
		`SELECT status, count(*) FROM emby_cover_mirrors GROUP BY status ORDER BY status`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	byStatus := newPyObj()
	var total int64
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		byStatus.Set(status, PyNum{Raw: itoa64(n)})
		total += n
	}
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("total", PyNum{Raw: itoa64(total)})
	out.Set("by_status", byStatus)
	out.Set("total_bytes", PyNum{Raw: itoa64(mirrorDirSize())})
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hCoverMirrorRetry(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{reqStrField("source_hash")})
	if !ok {
		return
	}
	hash := strings.TrimSpace(fields["source_hash"].(string))
	ctx := r.Context()
	var status *string
	err := s.pool.QueryRow(ctx,
		`SELECT status FROM emby_cover_mirrors WHERE source_hash=$1`, hash).Scan(&status)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "没有这条镜像")
		return
	}
	if status == nil || (*status != "failed" && *status != "dead") {
		writeDetail(w, http.StatusConflict, "该镜像不需重推（进行中或已成功）")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		UPDATE emby_cover_mirrors
		SET status='pending', attempts=0, next_attempt_at=NULL,
		    last_error_kind=NULL, updated_at=now()
		WHERE source_hash=$1`, hash); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	details := map[string]any{"source_hash": hash}
	targetType := "cover_mirror"
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "cover_mirror_retry",
		&targetType, nil, details, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("source_hash", hash)
	writeJSON(w, http.StatusOK, out)
}
