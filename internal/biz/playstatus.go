package biz

import (
	"context"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 本文件是 api/play_status.py 与 api/player_prefs.py 的移植
// （G10）：条目起播状态只读端点 + 播放器偏好整对象存取。

// ---- 条目解析 ----

type playItemRow struct {
	ID         int64
	GUID       string
	ItemType   string
	SeriesID   *int64
	FilePath   *string
	DeletedAt  *time.Time
	MergedInto *int64
}

const playItemCols = `id, guid, item_type, series_id, file_path, deleted_at, merged_into_id`

type playRowScanner interface{ Scan(dest ...any) error }

func scanPlayItem(row playRowScanner) (*playItemRow, error) {
	it := &playItemRow{}
	err := row.Scan(&it.ID, &it.GUID, &it.ItemType, &it.SeriesID,
		&it.FilePath, &it.DeletedAt, &it.MergedInto)
	if err != nil {
		return nil, err
	}
	return it, nil
}

func (s *Server) playItemByID(ctx context.Context, id int64) *playItemRow {
	it, err := scanPlayItem(s.pool.QueryRow(ctx,
		`SELECT `+playItemCols+` FROM emby_items WHERE id = $1`, id))
	if err != nil {
		return nil
	}
	return it
}

func (s *Server) followLive(ctx context.Context, item *playItemRow) *playItemRow {
	hops := 0
	for item != nil && item.MergedInto != nil && hops < 5 {
		nxt := s.playItemByID(ctx, *item.MergedInto)
		if nxt == nil {
			break
		}
		item = nxt
		hops++
	}
	if item == nil || item.DeletedAt != nil {
		return nil
	}
	return item
}

// pyDigitInt 对齐 int(s)（s 已 isdigit）：十进制数字字符逐字
// 折算；非十进制数字（如上标 ²，isdigit 真但 int() 抛
// ValueError）回 ok=false。
func pyDigitInt(s string) (int64, bool) {
	var n int64
	for _, r := range s {
		var d int64
		switch {
		case r >= '0' && r <= '9':
			d = int64(r - '0')
		case r >= 0x660 && r <= 0x669: // 阿拉伯-印度数字
			d = int64(r - 0x660)
		case r >= 0x6F0 && r <= 0x6F9: // 扩展阿拉伯-印度
			d = int64(r - 0x6F0)
		case r >= 0x966 && r <= 0x96F: // 天城文
			d = int64(r - 0x966)
		case r >= 0xFF10 && r <= 0xFF19: // 全角
			d = int64(r - 0xFF10)
		default:
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func (s *Server) resolvePlayItemRef(ctx context.Context, ref string) *playItemRow {
	it, err := scanPlayItem(s.pool.QueryRow(ctx,
		`SELECT `+playItemCols+` FROM emby_items WHERE guid = $1`, ref))
	if err == nil && it != nil {
		return s.followLive(ctx, it)
	}
	if pyIsDigit(ref) {
		id, ok := pyDigitInt(ref)
		if !ok {
			return nil
		}
		return s.followLive(ctx, s.playItemByID(ctx, id))
	}
	return nil
}

func (s *Server) episodeIDs(ctx context.Context, seriesID int64) []int64 {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM emby_items WHERE series_id = $1
		 AND item_type = 'episode' AND deleted_at IS NULL
		 AND merged_into_id IS NULL AND is_announced IS NOT TRUE`, seriesID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			out = append(out, id)
		}
	}
	return out
}

// ---- 转存单探针 ----

type transferJobRow struct {
	ID        int64
	Status    string
	ErrorKind *string
	CreatedAt *time.Time
}

func (s *Server) newestUserJob(ctx context.Context, userID int64, itemIDs []int64, statuses []string) *transferJobRow {
	if len(itemIDs) == 0 {
		return nil
	}
	j := &transferJobRow{}
	err := s.pool.QueryRow(ctx,
		`SELECT id, status, error_kind, created_at
		 FROM emby_transfer_jobs
		 WHERE item_id = ANY($1) AND owner_scope = 'user'
		   AND owner_ref = $2 AND status = ANY($3)
		 ORDER BY id DESC LIMIT 1`,
		itemIDs, strconv.FormatInt(userID, 10), statuses).Scan(
		&j.ID, &j.Status, &j.ErrorKind, &j.CreatedAt)
	if err != nil {
		return nil
	}
	return j
}

func (s *Server) jobProgressPct(ctx context.Context, jobID int64) any {
	rows, err := s.pool.Query(ctx,
		`SELECT size, committed_offset FROM transfer_deliveries
		 WHERE job_id = $1 LIMIT 2`, jobID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var size, committed *int64
	count := 0
	for rows.Next() {
		count++
		if count == 1 {
			if err := rows.Scan(&size, &committed); err != nil {
				return nil
			}
		}
	}
	if count != 1 || size == nil || *size <= 0 {
		return nil
	}
	c := int64(0)
	if committed != nil {
		c = *committed
	}
	pct := c * 100 / *size
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return PyNum{Raw: strconv.FormatInt(pct, 10)}
}

// probeUserCopyReady 单条目/剧集共用口径：本人 ready 副本行
// （id desc 取 20）任一非已下线 provider 即命中。
func (s *Server) probeUserCopyReady(ctx context.Context, userID int64, itemIDs []int64) bool {
	rows, err := s.pool.Query(ctx,
		`SELECT variant_drive_id FROM emby_transfer_variants
		 WHERE item_id = ANY($1) AND owner_scope = 'user'
		   AND owner_ref = $2 AND status = 'ready'
		 ORDER BY id DESC LIMIT 20`,
		itemIDs, strconv.FormatInt(userID, 10))
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var driveID *string
		if err := rows.Scan(&driveID); err != nil {
			continue
		}
		v := ""
		if driveID != nil {
			v = *driveID
		}
		if !strings.HasPrefix(v, "quark:") && !strings.HasPrefix(v, "pan115:") {
			return true
		}
	}
	return false
}

// mountDirectAvailableBiz 镜像 mount_serving.resolve_local_file
// 的命中判定（与 proto s5 的同名实现同口径，两处并存的风险
// 见规格 §14）。
func (s *Server) mountDirectAvailableBiz(ctx context.Context, item *playItemRow) bool {
	if item.FilePath == nil {
		return false
	}
	mountID, rel, ok := parseMountPathBiz(*item.FilePath)
	if !ok {
		return false
	}
	raw := strings.ToLower(strings.TrimSpace(s.cfg.GetString(ctx, "mount_serving_enabled", "")))
	if raw != "" && (raw == "0" || raw == "false" || raw == "no" || raw == "off") {
		return false
	}
	whitelisted := false
	for _, part := range strings.Split(s.cfg.GetString(ctx, "mount_serving_mount_ids", ""), ",") {
		if v, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && v == mountID {
			whitelisted = true
		}
	}
	if !whitelisted {
		return false
	}
	root := parseLocalRootsBiz(s.cfg.GetString(ctx, "mount_serving_local_roots", ""))[mountID]
	if root == "" {
		return false
	}
	// is_enabled 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
	var enabled *bool
	err := s.pool.QueryRow(ctx,
		`SELECT is_enabled FROM storage_mounts WHERE id = $1`,
		mountID).Scan(&enabled)
	if err != nil || enabled == nil || !*enabled {
		return false
	}
	local := filepath.Join(root, strings.TrimPrefix(rel, "/"))
	st, err := os.Stat(local)
	return err == nil && !st.IsDir()
}

func parseMountPathBiz(p string) (int64, string, bool) {
	if !strings.HasPrefix(p, "mount://") {
		return 0, "", false
	}
	rest := p[len("mount://"):]
	idPart, rel, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return id, rel, true
}

func parseLocalRootsBiz(raw string) map[int64]string {
	out := map[int64]string{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' }) {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		id, err := strconv.ParseInt(strings.TrimSpace(k), 10, 64)
		if err != nil {
			continue
		}
		out[id] = strings.TrimSpace(v)
	}
	return out
}

// ---- ETA 分位数 ----

var etaConfigDefaults = map[string]int64{
	"user_eta_p50_sec":          6,
	"user_eta_p90_sec":          26,
	"play_status_eta_cache_sec": 600,
}

func (s *Server) etaConfig(ctx context.Context) map[string]int64 {
	out := map[string]int64{}
	for key, def := range etaConfigDefaults {
		raw := s.cfg.GetString(ctx, key, "")
		v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			out[key] = def
		} else {
			out[key] = v
		}
	}
	return out
}

var etaCache = struct {
	sync.Mutex
	at   time.Time
	set  bool
	data map[string][2]int64
}{}

func percentileInt(sortedVals []float64, pct float64) int64 {
	n := len(sortedVals)
	if n == 0 {
		return 0
	}
	rank := int(math.Ceil(pct / 100.0 * float64(n)))
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	return int64(sortedVals[rank-1])
}

func (s *Server) computeEtaQuantiles(ctx context.Context) map[string][2]int64 {
	since := nowNaive().AddDate(0, 0, -7)
	rows, err := s.pool.Query(ctx,
		`SELECT owner_scope, created_at, updated_at
		 FROM emby_transfer_jobs
		 WHERE status = 'done' AND created_at >= $1
		   AND updated_at IS NOT NULL`, since)
	if err != nil {
		return map[string][2]int64{}
	}
	defer rows.Close()
	grouped := map[string][]float64{}
	for rows.Next() {
		var scope string
		var created, updated *time.Time
		if err := rows.Scan(&scope, &created, &updated); err != nil {
			continue
		}
		if created == nil || updated == nil {
			continue
		}
		secs := updated.Sub(*created).Seconds()
		if secs < 0 {
			continue
		}
		grouped[scope] = append(grouped[scope], secs)
	}
	out := map[string][2]int64{}
	for scope, values := range grouped {
		if len(values) == 0 {
			continue
		}
		sort.Float64s(values)
		out[scope] = [2]int64{percentileInt(values, 50), percentileInt(values, 90)}
	}
	return out
}

func (s *Server) etaQuantiles(ctx context.Context) map[string][2]int64 {
	ttl := time.Duration(s.etaConfig(ctx)["play_status_eta_cache_sec"]) * time.Second
	etaCache.Lock()
	defer etaCache.Unlock()
	if etaCache.set && time.Since(etaCache.at) < ttl {
		return etaCache.data
	}
	data := s.computeEtaQuantiles(ctx)
	etaCache.at = time.Now()
	etaCache.set = true
	etaCache.data = data
	return data
}

// etaFor 对齐 _eta_for：分位数恒取 "user" 路（route 参数在
// Python 原文里不参与查表）。
func (s *Server) etaFor(ctx context.Context, elapsed int64) (any, bool) {
	cfg := s.etaConfig(ctx)
	quantiles := s.etaQuantiles(ctx)
	p50, p90 := cfg["user_eta_p50_sec"], cfg["user_eta_p90_sec"]
	if q, ok := quantiles["user"]; ok {
		p50, p90 = q[0], q[1]
	}
	if elapsed > p90 {
		return nil, true
	}
	eta := p50 - elapsed
	if eta > 120 {
		eta = 120
	}
	if eta < 5 {
		eta = 5
	}
	return PyNum{Raw: strconv.FormatInt(eta, 10)}, false
}

// jobWaitFields 对齐 _job_wait_fields 的字段集（route /
// job_id / elapsed_seconds / eta_seconds / slow）。
func (s *Server) jobWaitFields(ctx context.Context, job *transferJobRow, route string) *PyObj {
	fields := newPyObj()
	fields.Set("route", route)
	fields.Set("job_id", PyNum{Raw: strconv.FormatInt(job.ID, 10)})
	fields.Set("elapsed_seconds", nil)
	fields.Set("eta_seconds", nil)
	fields.Set("slow", false)
	if job.CreatedAt == nil {
		return fields
	}
	elapsed := int64(nowNaive().Sub(*job.CreatedAt).Seconds())
	if elapsed < 0 {
		elapsed = 0
	}
	fields.Set("elapsed_seconds", PyNum{Raw: strconv.FormatInt(elapsed, 10)})
	eta, slow := s.etaFor(ctx, elapsed)
	fields.Set("eta_seconds", eta)
	fields.Set("slow", slow)
	return fields
}

var reasonByKind = map[string]string{
	"insufficient_space": "space",
	"auth_error":         "auth",
	"auth":               "auth",
	"dead":               "source_dead",
	"drive_copy_dead":    "source_dead",
	"item_gone":          "source_dead",
	"orphan":             "source_dead",
	"no_source_fid":      "source_dead",
	"no_drive_file":      "source_dead",
	"no_binding":         "no_binding",
	"no_drive":           "no_binding",
}

var inflightStatuses = []string{"pending", "running"}

func mergeObj(dst, src *PyObj) {
	for _, k := range src.Keys {
		v, _ := src.Get(k)
		dst.Set(k, v)
	}
}

func (s *Server) computePlayStatus(ctx context.Context, userID int64, item *playItemRow) *PyObj {
	isSeries := item.ItemType == "series"
	itemIDs := []int64{item.ID}
	if isSeries {
		itemIDs = append(itemIDs, s.episodeIDs(ctx, item.ID)...)
	}
	out := newPyObj()
	out.Set("item_id", PyNum{Raw: strconv.FormatInt(item.ID, 10)})
	out.Set("state", "idle")
	out.Set("source", nil)
	out.Set("stage", nil)
	out.Set("progress_pct", nil)
	out.Set("reason", nil)
	out.Set("route", nil)
	out.Set("job_id", nil)
	out.Set("elapsed_seconds", nil)
	out.Set("eta_seconds", nil)
	out.Set("slow", false)

	if s.probeUserCopyReady(ctx, userID, itemIDs) {
		out.Set("state", "ready")
		out.Set("source", "own")
		return out
	}
	if !isSeries && s.mountDirectAvailableBiz(ctx, item) {
		out.Set("state", "ready")
		out.Set("source", "direct")
		return out
	}
	if isSeries {
		if job := s.newestUserJob(ctx, userID, itemIDs, inflightStatuses); job != nil {
			out.Set("state", "preparing")
			if job.Status == "pending" {
				out.Set("stage", "queued")
			} else {
				out.Set("stage", "working")
			}
			out.Set("progress_pct", s.jobProgressPct(ctx, job.ID))
			mergeObj(out, s.jobWaitFields(ctx, job, "own"))
			return out
		}
	} else {
		if job := s.newestUserJob(ctx, userID, []int64{item.ID}, inflightStatuses); job != nil {
			out.Set("state", "preparing")
			if job.Status == "pending" {
				out.Set("stage", "queued")
			} else {
				out.Set("stage", "working")
			}
			out.Set("progress_pct", s.jobProgressPct(ctx, job.ID))
			mergeObj(out, s.jobWaitFields(ctx, job, "own"))
			return out
		}
	}
	if failed := s.newestUserJob(ctx, userID, itemIDs, []string{"failed"}); failed != nil {
		kind := ""
		if failed.ErrorKind != nil {
			kind = strings.TrimSpace(*failed.ErrorKind)
		}
		reason, ok := reasonByKind[kind]
		if !ok {
			reason = "generic"
		}
		out.Set("state", "failed")
		out.Set("reason", reason)
		out.Set("route", "own")
		out.Set("job_id", PyNum{Raw: strconv.FormatInt(failed.ID, 10)})
		return out
	}
	return out
}

func (s *Server) hPlayStatus(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	item := s.resolvePlayItemRef(ctx, params["item_id"])
	if item == nil {
		writeDetail(w, 404, "条目不存在")
		return
	}
	out := newPyObj()
	out.Set("code", PyNum{Raw: "0"})
	out.Set("msg", "ok")
	out.Set("data", s.computePlayStatus(ctx, user.ID, item))
	writeJSON(w, 200, out)
}

// ---- 播放器偏好 ----

const maxPrefsBytes = 16 * 1024

func (s *Server) playerPreferences(ctx context.Context, userID int64) any {
	var raw []byte
	err := s.pool.QueryRow(ctx,
		`SELECT player_preferences FROM web_users WHERE id = $1`,
		userID).Scan(&raw)
	if err != nil || raw == nil {
		return nil
	}
	v, jerr := ParsePyJSON(raw)
	if jerr != nil {
		return nil
	}
	if obj, ok := v.(*PyObj); ok {
		return obj
	}
	return nil
}

func (s *Server) hPlayerPrefsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	out := newPyObj()
	out.Set("preferences", s.playerPreferences(ctx, user.ID))
	writeJSON(w, 200, out)
}

func (s *Server) hPlayerPrefsPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeDetail(w, 400, "播放器设置不是合法 JSON")
		return
	}
	if len(raw) > maxPrefsBytes {
		writeDetail(w, 400, "播放器设置过大")
		return
	}
	var payload any
	if len(raw) > 0 {
		v, jerr := ParsePyJSON(raw)
		if jerr != nil {
			writeDetail(w, 400, "播放器设置不是合法 JSON")
			return
		}
		payload = v
	}
	obj, ok := payload.(*PyObj)
	if !ok {
		writeDetail(w, 400, "播放器设置必须是 JSON 对象")
		return
	}
	dumps := pyDumps(obj)
	if len(dumps) > maxPrefsBytes {
		writeDetail(w, 400, "播放器设置过大")
		return
	}
	var exists bool
	err = s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`,
		user.ID).Scan(&exists)
	if err != nil || !exists {
		writeDetail(w, 400, "用户不存在")
		return
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE web_users SET player_preferences = $1 WHERE id = $2`,
		string(dumps), user.ID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	saved := s.playerPreferences(ctx, user.ID)
	if saved == nil {
		saved = newPyObj()
	}
	out := newPyObj()
	out.Set("preferences", saved)
	writeJSON(w, 200, out)
}

// pyDumps 以 CPython json.dumps 的默认分隔符（", " / ": "）
// 与 ensure_ascii=False 口径序列化（尺寸校验与落库文本用）。
func pyDumps(v any) []byte {
	var b strings.Builder
	writePyDump(&b, v)
	return []byte(b.String())
}

func writePyDump(b *strings.Builder, v any) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writePyDumpString(b, t)
	case PyNum:
		b.WriteString(t.Raw)
	case *PyObj:
		b.WriteByte('{')
		for i, k := range t.Keys {
			if i > 0 {
				b.WriteString(", ")
			}
			writePyDumpString(b, k)
			b.WriteString(": ")
			v, _ := t.Get(k)
			writePyDump(b, v)
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteString(", ")
			}
			writePyDump(b, e)
		}
		b.WriteByte(']')
	default:
		b.WriteString("null")
	}
}

func writePyDumpString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString("\\\"")
		case '\\':
			b.WriteString("\\\\")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		case '\b':
			b.WriteString("\\b")
		case '\f':
			b.WriteString("\\f")
		default:
			if r < 0x20 {
				b.WriteString("\\u")
				const hexd = "0123456789abcdef"
				b.WriteByte(hexd[(r>>12)&0xf])
				b.WriteByte(hexd[(r>>8)&0xf])
				b.WriteByte(hexd[(r>>4)&0xf])
				b.WriteByte(hexd[r&0xf])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
