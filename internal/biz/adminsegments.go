package biz

// S5a：片头片尾手动标记（api/admin_segments.py，require_staff）与
// 播放器登录黑名单配置（api/admin_player_blacklist.py，
// get_current_admin；写面与 proto 执法点同源同键
// player_login_blacklist，规范化走 bizcfg 的家族校验一套）。

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// ---- 片段（admin_segments.py + emby_server/media_segments.py） ----

var segmentTypes = []string{"intro", "recap", "outro", "preview", "commercial"}
var segmentSources = []string{"manual", "fixed", "chapter", "theintrodb", "introdb", "fingerprint"}
var segmentTypeOut = map[string]string{
	"intro": "Intro", "recap": "Recap", "outro": "Outro",
	"preview": "Preview", "commercial": "Commercial",
}

func segmentTypeRank(t string) int {
	for i, x := range segmentTypes {
		if x == t {
			return i
		}
	}
	return 99
}

func segmentSourceRank(s string) int {
	for i, x := range segmentSources {
		if x == s {
			return i
		}
	}
	return 99
}

type mediaItemLite struct {
	ID            int64
	GUID          string
	Name          string
	ItemType      string
	DurationTicks int64
}

type segmentRow struct {
	ID           int64
	ItemID       int64
	SegmentType  string
	StartTicks   int64
	EndTicks     *int64
	Source       string
	SourceDetail string
	IsSuppressed bool
}

const segmentCols = `id, item_id, segment_type, start_ticks, end_ticks,
	source, coalesce(source_detail, ''), coalesce(is_suppressed, false)`

func scanSegmentRow(rows interface{ Scan(...any) error }) (*segmentRow, error) {
	var r segmentRow
	err := rows.Scan(&r.ID, &r.ItemID, &r.SegmentType, &r.StartTicks,
		&r.EndTicks, &r.Source, &r.SourceDetail, &r.IsSuppressed)
	return &r, err
}

func segmentRowDTO(r *segmentRow, itemGUID string) *PyObj {
	o := newPyObj()
	o.Set("Id", PyNum{Raw: itoa64(r.ID)})
	o.Set("ItemId", itemGUID)
	o.Set("SegmentType", r.SegmentType)
	if out, ok := segmentTypeOut[r.SegmentType]; ok {
		o.Set("Type", out)
	} else {
		o.Set("Type", r.SegmentType)
	}
	o.Set("StartTicks", PyNum{Raw: itoa64(r.StartTicks)})
	if r.EndTicks == nil {
		o.Set("EndTicks", nil)
	} else {
		o.Set("EndTicks", PyNum{Raw: itoa64(*r.EndTicks)})
	}
	o.Set("Source", r.Source)
	o.Set("SourceDetail", r.SourceDetail)
	o.Set("IsSuppressed", r.IsSuppressed)
	return o
}

// findSegmentItem 对齐 admin_segments._find_item：
// guid == x OR id == x（id 侧仅当 x 是整数字符串时可比；
// 非数字 GUID 在 PG 上的实际行为由对拍夹具实测校准）。
func (s *Server) findSegmentItem(ctx context.Context, guidOrID string) (*mediaItemLite, error) {
	var item mediaItemLite
	var name, itype *string
	var dur *int64
	q := `SELECT id, guid, name, item_type, duration_ticks FROM emby_items
	      WHERE guid = $1`
	args := []any{guidOrID}
	if n, err := strconv.ParseInt(strings.TrimSpace(guidOrID), 10, 64); err == nil {
		q += ` OR id = $2`
		args = append(args, n)
	}
	q += ` LIMIT 1`
	err := s.pool.QueryRow(ctx, q, args...).Scan(&item.ID, &item.GUID, &name, &itype, &dur)
	if err != nil {
		return nil, err
	}
	if name != nil {
		item.Name = *name
	}
	if itype != nil {
		item.ItemType = *itype
	}
	if dur != nil {
		item.DurationTicks = *dur
	}
	return &item, nil
}

func (s *Server) itemSegments(ctx context.Context, itemID int64) ([]*segmentRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+segmentCols+` FROM emby_media_segments
		 WHERE item_id = $1 ORDER BY id`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*segmentRow
	for rows.Next() {
		r, err := scanSegmentRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// sortedAllSegments 对齐 all_segments：类型序 + 来源优先级序
// （同键保持库序＝id 序，Python sorted 稳定）。
func sortedAllSegments(rows []*segmentRow) []*segmentRow {
	out := make([]*segmentRow, len(rows))
	copy(out, rows)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0; j-- {
			a, b := out[j-1], out[j]
			ka := [2]int{segmentTypeRank(a.SegmentType), segmentSourceRank(a.Source)}
			kb := [2]int{segmentTypeRank(b.SegmentType), segmentSourceRank(b.Source)}
			if kb[0] < ka[0] || (kb[0] == ka[0] && kb[1] < ka[1]) {
				out[j-1], out[j] = b, a
			} else {
				break
			}
		}
	}
	return out
}

// winningSegments 对齐 winning_segments：每类型取未 suppress 的
// 最高优先级一行，按 SEGMENT_TYPES 顺序输出。
func winningSegments(rows []*segmentRow) []*segmentRow {
	best := map[string]*segmentRow{}
	for _, r := range rows {
		if r.IsSuppressed {
			continue
		}
		cur := best[r.SegmentType]
		if cur == nil || segmentSourceRank(r.Source) < segmentSourceRank(cur.Source) {
			best[r.SegmentType] = r
		}
	}
	var out []*segmentRow
	for _, t := range segmentTypes {
		if r, ok := best[t]; ok {
			out = append(out, r)
		}
	}
	return out
}

func (s *Server) hSegmentsList(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	item, err := s.findSegmentItem(ctx, params["guid_or_id"])
	if err != nil {
		writeDetail(w, 404, "条目不存在")
		return
	}
	rows, err := s.itemSegments(ctx, item.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	itemObj := newPyObj()
	itemObj.Set("id", PyNum{Raw: itoa64(item.ID)})
	itemObj.Set("guid", item.GUID)
	itemObj.Set("name", item.Name)
	itemObj.Set("item_type", item.ItemType)
	itemObj.Set("duration_ticks", PyNum{Raw: itoa64(item.DurationTicks)})
	items := []any{}
	for _, row := range sortedAllSegments(rows) {
		items = append(items, segmentRowDTO(row, item.GUID))
	}
	winning := []any{}
	for _, row := range winningSegments(rows) {
		winning = append(winning, segmentRowDTO(row, item.GUID))
	}
	out := newPyObj()
	out.Set("item", itemObj)
	out.Set("items", items)
	out.Set("winning", winning)
	writeJSON(w, 200, out)
}

func (s *Server) hSegmentsCreate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("segment_type"),
		{name: "start_ticks", kind: kindInt},
		{name: "end_ticks", kind: kindInt, optional: true, hasDef: true, def: nil},
	})
	if !ok {
		return
	}
	segType, _ := fields["segment_type"].(string)
	startTicks, _ := fields["start_ticks"].(int64)
	var endTicks *int64
	if v := fields["end_ticks"]; v != nil {
		if n, isInt := v.(int64); isInt {
			endTicks = &n
		}
	}
	ctx := r.Context()
	item, err := s.findSegmentItem(ctx, params["guid_or_id"])
	if err != nil {
		writeDetail(w, 404, "条目不存在")
		return
	}
	// create_manual_segment._validate_segment
	validType := false
	for _, t := range segmentTypes {
		if segType == t {
			validType = true
		}
	}
	if !validType {
		writeDetail(w, 400, "segment_type 不合法")
		return
	}
	if startTicks < 0 {
		writeDetail(w, 400, "start_ticks 不能为负")
		return
	}
	if endTicks != nil && *endTicks <= startTicks {
		writeDetail(w, 400, "end_ticks 必须大于 start_ticks")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	var rowID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO emby_media_segments
		   (item_id, segment_type, start_ticks, end_ticks, source,
		    source_detail, is_suppressed, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, 'manual', '管理员手动标记', false, $5, $5)
		 ON CONFLICT (item_id, segment_type, source) DO UPDATE
		 SET start_ticks = EXCLUDED.start_ticks,
		     end_ticks = EXCLUDED.end_ticks,
		     source_detail = EXCLUDED.source_detail,
		     is_suppressed = false,
		     updated_at = EXCLUDED.updated_at
		 RETURNING id`,
		item.ID, segType, startTicks, endTicks, nowNaive()).Scan(&rowID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	details := newPyObj()
	details.Set("item_guid", item.GUID)
	details.Set("segment_type", segType)
	details.Set("start_ticks", PyNum{Raw: itoa64(startTicks)})
	if endTicks == nil {
		details.Set("end_ticks", nil)
	} else {
		details.Set("end_ticks", PyNum{Raw: itoa64(*endTicks)})
	}
	tt := "media_segment"
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "media_segment.manual_upsert",
		&tt, &rowID, details, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	row, err := scanSegmentRow(tx.QueryRow(ctx,
		`SELECT `+segmentCols+` FROM emby_media_segments WHERE id = $1`, rowID))
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, 200, segmentRowDTO(row, item.GUID))
}

func (s *Server) hSegmentsDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	segID, ok := parseIntParam(w, params["segment_id"], []any{"path", "segment_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	row, err := scanSegmentRow(s.pool.QueryRow(ctx,
		`SELECT `+segmentCols+` FROM emby_media_segments WHERE id = $1`, segID))
	if err != nil {
		writeDetail(w, 404, "片段不存在")
		return
	}
	if row.Source != "manual" {
		writeDetail(w, 400, "自动片段请用禁用（suppress），不直接删除")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	details := newPyObj()
	details.Set("item_id", PyNum{Raw: itoa64(row.ItemID)})
	details.Set("segment_type", row.SegmentType)
	tt := "media_segment"
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "media_segment.manual_delete",
		&tt, &row.ID, details, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM emby_media_segments WHERE id = $1`, row.ID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	writeJSON(w, 200, out)
}

func (s *Server) hSegmentsSuppress(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.staffGuard(w, r)
	if !ok {
		return
	}
	segID, ok := parseIntParam(w, params["segment_id"], []any{"path", "segment_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "is_suppressed", kind: kindBool, optional: true, hasDef: true, def: true},
	})
	if !ok {
		return
	}
	suppressed, _ := fields["is_suppressed"].(bool)
	ctx := r.Context()
	row, err := scanSegmentRow(s.pool.QueryRow(ctx,
		`SELECT `+segmentCols+` FROM emby_media_segments WHERE id = $1`, segID))
	if err != nil {
		writeDetail(w, 404, "片段不存在")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`UPDATE emby_media_segments SET is_suppressed = $2, updated_at = $3
		 WHERE id = $1`, row.ID, suppressed, nowNaive()); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	details := newPyObj()
	details.Set("suppressed", suppressed)
	tt := "media_segment"
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "media_segment.suppress",
		&tt, &row.ID, details, nil); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	row, err = scanSegmentRow(tx.QueryRow(ctx,
		`SELECT `+segmentCols+` FROM emby_media_segments WHERE id = $1`, row.ID))
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, 200, segmentRowDTO(row, ""))
}

// ---- 播放器黑名单（admin_player_blacklist.py） ----

const blacklistConfigKey = "player_login_blacklist"
const blacklistBlockMessage = "该播放器已被服务器停用，请更换播放器"

// defaultBlacklistRules 对齐 admin_player_blacklist.DEFAULT_RULES。
func defaultBlacklistRules() []bizcfg.BlacklistRule {
	return []bizcfg.BlacklistRule{
		{Label: "爆米花", Match: []string{"popcorn", "爆米花", "filmly"}, Exclude: []string{}},
		{Label: "Infuse 媒体库模式", Match: []string{"infuse"}, Exclude: []string{"infuse-direct"}},
	}
}

// ---- 黑名单读口径复刻（DV-S5a-01） ----
//
// Python _payload 的 rules 走 store.get_value 的 60 秒 TTL 热缓存，
// 且全站 session autoflush=False：PUT 请求里 save_config 落的未提交
// 行对同请求的列查询不可见，_payload 读到的是写前值并把写前值重新
// 灌进 TTL 缓存。故 PUT 响应与紧随其后 60 秒内的 GET 都返回写前
// 规则；using_default 走裸行查询（GET 时已提交 → 新状态；PUT 时
// 未提交不可见 → 写前状态）。Go 侧按同一可观察形态复刻：进程级
// 单键 TTL 缓存 + PUT 用写前快照拼响应与审计。
var blacklistRawMu sync.Mutex
var blacklistRawCache *blacklistRawEntry

type blacklistRawEntry struct {
	raw   string
	found bool
	at    time.Time
}

// blacklistRawFresh 直查 DB 当前已提交值。
func (s *Server) blacklistRawFresh(ctx context.Context, q webauth.Querier) (string, bool, error) {
	var raw *string
	err := q.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`,
		blacklistConfigKey).Scan(&raw)
	if err != nil {
		if err == pgx.ErrNoRows {
			return "", false, nil
		}
		return "", false, err
	}
	if raw == nil {
		return "", true, nil
	}
	return *raw, true, nil
}

// blacklistRawForRead 对齐 store.get_value 热读：命中 TTL 缓存用
// 缓存，未命中直查并灌缓存。
func (s *Server) blacklistRawForRead(ctx context.Context, q webauth.Querier) (string, bool, error) {
	blacklistRawMu.Lock()
	if blacklistRawCache != nil &&
		time.Since(blacklistRawCache.at) < 60*time.Second {
		e := blacklistRawCache
		blacklistRawMu.Unlock()
		return e.raw, e.found, nil
	}
	blacklistRawMu.Unlock()
	raw, found, err := s.blacklistRawFresh(ctx, q)
	if err != nil {
		return "", false, err
	}
	blacklistRawMu.Lock()
	blacklistRawCache = &blacklistRawEntry{raw: raw, found: found, at: time.Now()}
	blacklistRawMu.Unlock()
	return raw, found, nil
}

func blacklistPrimeCache(raw string, found bool) {
	blacklistRawMu.Lock()
	blacklistRawCache = &blacklistRawEntry{raw: raw, found: found, at: time.Now()}
	blacklistRawMu.Unlock()
}

func blacklistClearCache() {
	blacklistRawMu.Lock()
	blacklistRawCache = nil
	blacklistRawMu.Unlock()
}

// blacklistRulesFromRaw 对齐 pb.load_rules：空/空白 → 默认规则；
// 解析失败 → 空规则；否则非 strict 归一。
func blacklistRulesFromRaw(raw string) []bizcfg.BlacklistRule {
	if strings.TrimSpace(raw) == "" {
		return defaultBlacklistRules()
	}
	parsed, perr := bizcfg.ParseRulesJSON(raw)
	if perr != nil {
		return []bizcfg.BlacklistRule{}
	}
	coerced, cerr := bizcfg.CoercePlayerBlacklistRules(parsed, false)
	if cerr != nil {
		return []bizcfg.BlacklistRule{}
	}
	return coerced
}

func blacklistPayloadObj(rules []bizcfg.BlacklistRule, usingDefault bool) *PyObj {
	out := newPyObj()
	ruleObjs := []any{}
	for _, rule := range rules {
		ro := newPyObj()
		ro.Set("label", rule.Label)
		match := []any{}
		for _, m := range rule.Match {
			match = append(match, m)
		}
		ro.Set("match", match)
		excl := []any{}
		for _, e := range rule.Exclude {
			excl = append(excl, e)
		}
		ro.Set("exclude", excl)
		ruleObjs = append(ruleObjs, ro)
	}
	out.Set("rules", ruleObjs)
	out.Set("using_default", usingDefault)
	out.Set("block_message", blacklistBlockMessage)
	return out
}

func (s *Server) hBlacklistGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	raw, _, err := s.blacklistRawForRead(ctx, s.pool)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	_, exists, err := s.blacklistRawFresh(ctx, s.pool)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, 200, blacklistPayloadObj(
		blacklistRulesFromRaw(raw), !exists))
}

func (s *Server) hBlacklistPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	var rulesVal any
	if v, present := body.Get("rules"); present {
		rulesVal = v
	}
	// Python 口径：rules 经 pydantic 解析后是原生 list；bizcfg 的
	// json_rules 归一接受 JSON 文本，先把 PyObj 世界的值转回文本。
	if rulesVal != nil {
		rulesVal = dumpPyJSON(rulesVal)
	}
	ctx := r.Context()
	// 写前快照（DV-S5a-01）：响应与审计都按写前状态拼。
	preRaw, preExists, err := s.blacklistRawFresh(ctx, s.pool)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	preRules := blacklistRulesFromRaw(preRaw)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	saved, err := s.cfg.SaveConfig(ctx, tx, "player_blacklist",
		[]bizcfg.KeyValue{{Key: blacklistConfigKey, Value: rulesVal}},
		map[string]string{blacklistConfigKey: "播放器登录黑名单规则（JSON 数组）"})
	if err != nil {
		blacklistClearCache()
		var ve *bizcfg.ValueError
		if errors.As(err, &ve) {
			writeDetail(w, 400, ve.Msg)
			return
		}
		s.acctSecDetail(w, err)
		return
	}
	payload := blacklistPayloadObj(preRules, !preExists)
	details := newPyObj()
	savedArr := []any{}
	for _, k := range saved {
		savedArr = append(savedArr, k)
	}
	details.Set("keys", savedArr)
	details.Set("rule_count", PyNum{Raw: itoa(len(preRules))})
	details.Set("using_default", !preExists)
	tt := "system"
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "player_blacklist_update_config",
		&tt, nil, details, &ip); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	blacklistPrimeCache(preRaw, preExists)
	writeJSON(w, 200, payload)
}
