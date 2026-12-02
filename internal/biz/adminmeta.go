package biz

// 多源元数据配置面（api/admin_scrape.py 的 meta-sources 段 +
// emby_server/metasources/config.py 的 read/write_config 口径）。
//
// write_config 的现行怪口径照实复刻（登记 §17）：prefer_chinese 与
// toggles 参数被接受但不落库——保存后视图回读 DB 旧值。

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/metasources"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
	worktmdb "github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

const (
	cfgMsEnabled  = "meta_sources_enabled"
	cfgMsPreferCN = "meta_sources_prefer_chinese"
	cfgMsOrder    = "meta_sources_order"
	cfgMsFallback = "meta_sources_tmdb_miss_fallback"
	cfgMsLegacyTk = "meta_source_keys_tmdb"
)

var msDefaultOrder = []string{"bangumi", "douban", "anilist", "tvmaze", "omdb", "tvdb", "tmdb"}

func (s *Server) msSpecByID(id string) *metasources.SourceSpec {
	for _, sp := range s.msDeps().Specs() {
		if sp.ID == id {
			return sp
		}
	}
	return nil
}

func (s *Server) msKnown(id string) bool { return s.msSpecByID(id) != nil }

// msParseOrder 对齐 _parse_order：存量 JSON 数组中合法源在前，再补
// DEFAULT_ORDER 未见者，再补其余已知源（恒含全部已知源）。
func (s *Server) msParseOrder(raw string) []string {
	var out []string
	seen := map[string]bool{}
	if v, err := ParsePyJSON([]byte(raw)); err == nil {
		if arr, ok := v.([]any); ok {
			for _, x := range arr {
				id, ok := x.(string)
				if ok && s.msKnown(id) && !seen[id] {
					seen[id] = true
					out = append(out, id)
				}
			}
		}
	}
	for _, id := range msDefaultOrder {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, sp := range s.msDeps().Specs() {
		if !seen[sp.ID] {
			seen[sp.ID] = true
			out = append(out, sp.ID)
		}
	}
	return out
}

type msSourceCfg struct {
	ID         string
	Enabled    bool
	Keys       []string
	Rate       float64
	KeyStorage string
	KeysLegacy bool
}

type msSnapshot struct {
	Enabled       bool
	PreferChinese bool
	Fallback      bool
	Order         []string
	Sources       []msSourceCfg
}

func (c *msSnapshot) byID(id string) *msSourceCfg {
	for i := range c.Sources {
		if c.Sources[i].ID == id {
			return &c.Sources[i]
		}
	}
	return nil
}

// msReadConfig 对齐 metasources/config.read_config（鲜读）。
func (s *Server) msReadConfig(ctx context.Context) (*msSnapshot, error) {
	get := func(key, def string) string {
		return s.cfgFresh(ctx, key, def)
	}
	order := s.msParseOrder(get(cfgMsOrder, ""))
	snap := &msSnapshot{
		Enabled:       truthyDefault(get(cfgMsEnabled, ""), true),
		PreferChinese: truthyDefault(get(cfgMsPreferCN, ""), true),
		Fallback:      truthyDefault(get(cfgMsFallback, ""), true),
		Order:         order,
	}
	for _, id := range order {
		sc := msSourceCfg{ID: id}
		if id == "douban" {
			// 豆瓣的开关/间隔读豆瓣自己的键（douban.enabled/min_interval）。
			sc.Enabled = s.doubanEnabledFresh(ctx)
			sc.Rate = s.doubanMinIntervalFresh(ctx)
		} else {
			sc.Enabled = truthyDefault(get("meta_source_enabled_"+id, ""), true)
			sc.Rate = msRate(get("meta_source_rate_"+id, ""))
		}
		if id == "tmdb" {
			sc.Keys = splitKeys(get(cfgKeyTmdbKeys, ""))
			sc.KeyStorage = cfgKeyTmdbKeys
			sc.KeysLegacy = len(splitKeys(get(cfgMsLegacyTk, ""))) > 0
		} else {
			sc.Keys = splitKeys(get("meta_source_keys_"+id, ""))
			sc.KeyStorage = "meta_source_keys_" + id
		}
		snap.Sources = append(snap.Sources, sc)
	}
	return snap, nil
}

// msRate 对齐 _rate：解析失败/负数 → 1.0。
func msRate(raw string) float64 {
	f, ok := parseFloatLoose(raw)
	if !ok || f < 0 {
		return 1.0
	}
	return f
}

func parseFloatLoose(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(raw, 64)
	return f, err == nil
}

// msConfigValues 组装 write_config 的值/描述集。
func msConfigValues(enabled bool, order []string,
	keys map[string][]string, rates map[string]float64, fallback *bool) (map[string]string, map[string]string) {
	values := map[string]string{}
	descs := map[string]string{}
	values[cfgMsEnabled] = b01(enabled)
	descs[cfgMsEnabled] = "多源元数据补全总开关（关闭 = 只用原来的 NFO/TMDB/豆瓣链路）"
	parts := make([]string, 0, len(order))
	for _, id := range order {
		parts = append(parts, dumpPyJSONString(id))
	}
	values[cfgMsOrder] = "[" + strings.Join(parts, ", ") + "]"
	descs[cfgMsOrder] = "元数据源采集顺序（JSON 数组，靠前的源先取，字段按序填充）"
	for id, ks := range keys {
		if id == "tmdb" {
			values[cfgKeyTmdbKeys] = strings.Join(ks, ",")
			descs[cfgKeyTmdbKeys] = "TMDB API Keys（元数据来源，多 key 逗号分隔）"
		} else {
			values["meta_source_keys_"+id] = strings.Join(ks, ",")
			descs["meta_source_keys_"+id] = "元数据源「" + id + "」密钥池（逗号分隔，按顺序轮换）"
		}
	}
	for id, rate := range rates {
		rs := pyFloatRepr(rate)
		if id == "douban" {
			values[cfgDoubanRate] = rs
			descs[cfgDoubanRate] = "豆瓣请求最小间隔秒数（豆瓣卡与多源表共用此一处）"
		} else {
			values["meta_source_rate_"+id] = rs
			descs["meta_source_rate_"+id] = "元数据源「" + id + "」请求最小间隔秒数（0 = 不限速）"
		}
	}
	if fallback != nil {
		values[cfgMsFallback] = b01(*fallback)
		descs[cfgMsFallback] = "TMDB 搜过无命中时走多源兜底（多源总开关的子项：链路规划 Step 2 的统一兜底链启用时由总开关统一控制，保留键值用于回滚/兼容）"
	}
	return values, descs
}

// msWriteConfig 对齐 write_config：只写 enabled/order + keys/rates
// 字典中出现的源 + fallback（非 nil 时）；prefer_chinese/toggles 不落库。
func (s *Server) msWriteConfig(ctx context.Context, enabled bool, order []string,
	keys map[string][]string, rates map[string]float64, fallback *bool) error {
	values, descs := msConfigValues(enabled, order, keys, rates, fallback)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := s.msWriteConfigTx(ctx, tx, values, descs); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if _, hasTmdb := keys["tmdb"]; hasTmdb {
		if cli := s.tmdb(); cli != nil {
			cli.RefreshKeys(ctx)
		}
	}
	return nil
}

// msWriteConfigTx 在既有事务内落 write_config 的值集。
func (s *Server) msWriteConfigTx(ctx context.Context, tx webauth.Querier, values, descs map[string]string) error {
	_, err := s.storeWriteDesc(ctx, tx, values, descs)
	return err
}

func b01(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

// msView 对齐 _meta_sources_view。
func (s *Server) msView(ctx context.Context) (*PyObj, error) {
	snap, err := s.msReadConfig(ctx)
	if err != nil {
		return nil, err
	}
	breakers := worktmdb.SharedStatus()
	rows := []any{}
	active := 0
	for i, sc := range snap.Sources {
		spec := s.msSpecByID(sc.ID)
		needsKey := spec.RequiresKey && len(sc.Keys) == 0
		skipped := ""
		switch {
		case !sc.Enabled:
			skipped = "已在后台关闭"
		case needsKey:
			skipped = "需要密钥但一个都没配"
		}
		if sc.Enabled && skipped == "" {
			active++
		}
		var keyRows []any
		cooling := 0
		if sc.ID == "tmdb" {
			if cli := s.tmdb(); cli != nil {
				keyRows = append(keyRows, tmdbPoolOut(cli.KeyPool(ctx))...)
				for _, pr := range cli.KeyPool(ctx) {
					if pr.Cooling {
						cooling++
					}
				}
			}
		} else {
			pool := metasources.PoolFor(sc.ID, sc.Keys)
			for _, kr := range pool.Status() {
				keyRows = append(keyRows, msKeyRowOut(kr))
			}
			cooling = pool.CoolingCount()
		}
		if keyRows == nil {
			keyRows = []any{}
		}
		var breaker any
		if br, ok := breakers[sc.ID]; ok {
			breaker = newPyObj().
				withKV("state", br.State).
				withKV("failures", int64(br.Failures)).
				withKV("open_remaining_sec", int64(br.OpenRemainingSec)).
				withKV("trips", int64(br.Trips)).
				withKV("last_error", br.LastError)
		}
		keyEntry := "inline"
		if sc.ID == "tmdb" {
			keyEntry = "pool_card"
		}
		rows = append(rows, newPyObj().
			withKV("id", sc.ID).
			withKV("label", spec.Label).
			withKV("note", spec.Note).
			withKV("position", int64(i+1)).
			withKV("enabled", sc.Enabled).
			withKV("requires_key", spec.RequiresKey).
			withKV("lang", spec.Lang).
			withKV("rate", pyNumOfFloat(sc.Rate)).
			withKV("key_count", int64(len(sc.Keys))).
			withKV("keys", keyRows).
			withKV("cooling", int64(cooling)).
			withKV("skipped_reason", skipped).
			withKV("apply_url", spec.ApplyURL).
			withKV("apply_hint", spec.ApplyHint).
			withKV("key_storage", sc.KeyStorage).
			withKV("keys_legacy", sc.KeysLegacy).
			withKV("key_entry", keyEntry).
			withKV("managed_by_card", sc.ID == "douban").
			withKV("breaker", breaker))
	}
	order := []any{}
	for _, id := range snap.Order {
		order = append(order, id)
	}
	defOrder := []any{}
	for _, id := range msDefaultOrder {
		defOrder = append(defOrder, id)
	}
	return newPyObj().
		withKV("enabled", snap.Enabled).
		withKV("prefer_chinese", snap.PreferChinese).
		withKV("tmdb_miss_fallback", snap.Fallback).
		withKV("order", order).
		withKV("sources", rows).
		withKV("default_order", defOrder).
		withKV("max_sources", int64(7)).
		withKV("collect_timeout_sec", pyNumOfFloat(40.0)).
		withKV("active_count", int64(active)), nil
}

func msKeyRowOut(kr metasources.KeyStatusRow) *PyObj {
	return newPyObj().
		withKV("index", int64(kr.Index)).
		withKV("masked", kr.Masked).
		withKV("cooling", kr.Cooling).
		withKV("cooldown_remaining", int64(kr.CooldownRemaining)).
		withKV("reason", kr.Reason).
		withKV("hits", int64(kr.Hits))
}

func (s *Server) hMetaSourcesGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	view, err := s.msView(r.Context())
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// hMetaSourcesSave PUT /scrape/meta-sources（MetaSourcesSaveRequest）。
func (s *Server) hMetaSourcesSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		optBoolField("enabled"),
		boolField("prefer_chinese", true),
		dictField("toggles", true),
		dictField("rates", true),
		optBoolField("tmdb_miss_fallback"),
	})
	if !ok {
		return
	}
	ctx := r.Context()
	var order []string
	if v, present := body.Get("order"); present && v != nil {
		arr, isArr := v.([]any)
		if !isArr {
			writeFieldErrors(w, []fieldError{{typ: "list_type", loc: []any{"body", "order"},
				msg: "Input should be a valid list", input: v}})
			return
		}
		for _, x := range arr {
			if id, isStr := x.(string); isStr && s.msKnown(id) {
				order = append(order, id)
			}
		}
	}
	for _, id := range msDefaultOrder {
		found := false
		for _, o := range order {
			if o == id {
				found = true
			}
		}
		if !found {
			order = append(order, id)
		}
	}
	rates := map[string]float64{}
	if ro, isObj := fields["rates"].(*PyObj); isObj && ro != nil {
		for _, id := range ro.Keys {
			if !s.msKnown(id) {
				continue
			}
			raw, _ := ro.Get(id)
			rates[id] = msRate(pyRawText(raw))
		}
	}
	var fallback *bool
	if v := fields["tmdb_miss_fallback"]; v != nil {
		if b, isBool := v.(bool); isBool {
			fallback = &b
		}
	}
	var enabledVal bool
	if v := fields["enabled"]; v != nil {
		enabledVal = v.(bool)
	} else {
		snap, err := s.msReadConfig(ctx)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		enabledVal = snap.Enabled
	}
	if err := s.msWriteConfig(ctx, enabledVal, order, nil, rates, fallback); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	view, err := s.msView(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// msLockConfigRows 对齐 _lock_metasource_config_rows：按 key 排序 FOR
// UPDATE 全部相关行（行不存在锁不到，同 Python）。
func (s *Server) msLockConfigRows(ctx context.Context, tx webauth.Querier, snap *msSnapshot) {
	keys := []string{cfgMsEnabled, cfgMsOrder, cfgMsPreferCN, cfgMsFallback, cfgDoubanEnabled, cfgDoubanRate}
	for _, sc := range snap.Sources {
		keys = append(keys, "meta_source_enabled_"+sc.ID, "meta_source_rate_"+sc.ID, sc.KeyStorage)
	}
	sort.Strings(keys)
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			continue
		}
		seen[k] = true
		rows, err := tx.Query(ctx, `SELECT key FROM system_configs WHERE key = $1 FOR UPDATE`, k)
		if err == nil {
			rows.Close()
		}
	}
}

// msWriteBackAllTx add/delete 共用：在既有事务内把快照全量带回
// write_config（rates 全量 + 变更源的 keys + fallback）。
func (s *Server) msWriteBackAllTx(ctx context.Context, tx webauth.Querier, snap *msSnapshot, changedID string, newKeys []string) error {
	rates := map[string]float64{}
	for _, sc := range snap.Sources {
		rates[sc.ID] = sc.Rate
	}
	keys := map[string][]string{}
	if changedID != "" {
		keys[changedID] = newKeys
	}
	fb := snap.Fallback
	values, descs := msConfigValues(snap.Enabled, snap.Order, keys, rates, &fb)
	return s.msWriteConfigTx(ctx, tx, values, descs)
}

func (s *Server) hMetaSourceKeyAdd(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	sourceID := params["source_id"]
	spec := s.msSpecByID(sourceID)
	if spec == nil {
		writeDetail(w, http.StatusNotFound, "未知的数据源："+sourceID)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{strField("key", 6, 200)})
	if !ok {
		return
	}
	key := strings.TrimSpace(pyStrOf(fields["key"]))
	if key == "" {
		writeDetail(w, http.StatusBadRequest, "密钥不能为空")
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	snap, err := s.msReadConfig(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	s.msLockConfigRows(ctx, tx, snap)
	sc := snap.byID(sourceID)
	for _, k := range sc.Keys {
		if k == key {
			writeDetail(w, http.StatusConflict, "这把密钥已经在池子里了")
			return
		}
	}
	if err := s.msWriteBackAllTx(ctx, tx, snap, sourceID, append(append([]string{}, sc.Keys...), key)); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if cli := s.tmdb(); cli != nil && sourceID == "tmdb" {
		cli.RefreshKeys(ctx)
	}
	view, err := s.msView(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) hMetaSourceKeyDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	sourceID := params["source_id"]
	spec := s.msSpecByID(sourceID)
	if spec == nil {
		writeDetail(w, http.StatusNotFound, "未知的数据源："+sourceID)
		return
	}
	index, ok := parseIntParam(w, params["index"], []any{"path", "index"})
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	snap, err := s.msReadConfig(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	s.msLockConfigRows(ctx, tx, snap)
	sc := snap.byID(sourceID)
	if index < 1 || int(index) > len(sc.Keys) {
		writeDetail(w, http.StatusBadRequest, "序号超出范围：「"+spec.Label+"」的池子里只有 "+itoa(len(sc.Keys))+" 把")
		return
	}
	rest := append(append([]string{}, sc.Keys[:index-1]...), sc.Keys[index:]...)
	if err := s.msWriteBackAllTx(ctx, tx, snap, sourceID, rest); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if cli := s.tmdb(); cli != nil && sourceID == "tmdb" {
		cli.RefreshKeys(ctx)
	}
	view, err := s.msView(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) hMetaSourceKeyReset(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	sourceID := params["source_id"]
	if s.msSpecByID(sourceID) == nil {
		writeDetail(w, http.StatusNotFound, "未知的数据源："+sourceID)
		return
	}
	ctx := r.Context()
	snap, err := s.msReadConfig(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	cleared := 0
	if sourceID == "tmdb" {
		if cli := s.tmdb(); cli != nil {
			cleared = cli.ClearCooldowns()
		}
	} else {
		sc := snap.byID(sourceID)
		cleared = metasources.PoolFor(sourceID, sc.Keys).Clear()
	}
	view, err := s.msView(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("cleared", int64(cleared)).
		withKV("config", view))
}

// msDeps 组装引擎 Deps（biz 进程内：豆瓣封禁状态恒未封禁，与新启
// Python 进程一致）。
func (s *Server) msDeps() *metasources.Deps {
	return &metasources.Deps{
		TMDB:  s.tmdb(),
		Frodo: metasources.DisabledFrodo{},
		DoubanEnabled: func(ctx context.Context) bool {
			return s.doubanEnabledFresh(ctx)
		},
		DoubanBanned: func() bool { return false },
	}
}

func (s *Server) msEngineSnapshot(ctx context.Context) (*metasources.Snapshot, error) {
	snap, err := s.msReadConfig(ctx)
	if err != nil {
		return nil, err
	}
	out := &metasources.Snapshot{
		Enabled:          snap.Enabled,
		PreferChinese:    snap.PreferChinese,
		TMDBMissFallback: snap.Fallback,
	}
	for _, sc := range snap.Sources {
		spec := s.msSpecByID(sc.ID)
		out.Sources = append(out.Sources, metasources.SourceConfig{
			ID: sc.ID, Label: spec.Label, Enabled: sc.Enabled,
			RequiresKey: spec.RequiresKey, Lang: spec.Lang,
			Keys: sc.Keys, Rate: sc.Rate, KeyStorage: sc.KeyStorage,
		})
	}
	return out, nil
}

func msCollectOut(res *metasources.CollectResult) *PyObj {
	fields := newPyObj()
	for k, v := range res.Fields {
		fields.withKV(k, v)
	}
	ext := newPyObj()
	for k, v := range res.ExternalIDs {
		ext.withKV(k, v)
	}
	outcomes := []any{}
	for _, o := range res.Outcomes {
		outcomes = append(outcomes, newPyObj().
			withKV("source", o.Source).
			withKV("label", o.Label).
			withKV("ok", o.OK).
			withKV("hit", o.Hit).
			withKV("error", o.Error).
			withKV("elapsed_ms", int64(o.ElapsedMs)).
			withKV("skipped", o.Skipped))
	}
	cast := []any{}
	for _, c := range res.Cast {
		cast = append(cast, newPyObj().
			withKV("name", c.Name).
			withKV("role", c.Role).
			withKV("image", c.Image).
			withKV("sort_order", int64(c.SortOrder)).
			withKV("person_id", c.PersonID))
	}
	return newPyObj().
		withKV("fields", fields).
		withKV("external_ids", ext).
		withKV("outcomes", outcomes).
		withKV("primary", res.Primary()).
		withKV("prefer_chinese", res.PreferChinese).
		withKV("cast", cast)
}

// hMetaSourcesProbe POST /scrape/meta-sources/test（试采集）。
func (s *Server) hMetaSourcesProbe(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("title", 1, 200),
		defStrField("kind", "series", 0, -1),
		defStrField("source", "", 0, -1),
	})
	if !ok {
		return
	}
	var yearPtr *int
	if raw, present := body.Get("year"); present && raw != nil {
		n, isNum := raw.(PyNum)
		if !isNum {
			writeFieldErrors(w, []fieldError{{typ: "int_type", loc: []any{"body", "year"},
				msg: "Input should be a valid integer", input: raw}})
			return
		}
		f, ferr := strconv.ParseFloat(n.Raw, 64)
		if ferr != nil || f != float64(int64(f)) {
			writeFieldErrors(w, []fieldError{{typ: "int_type", loc: []any{"body", "year"},
				msg: "Input should be a valid integer", input: raw}})
			return
		}
		if f < 1800 {
			writeFieldErrors(w, []fieldError{{typ: "greater_than_equal", loc: []any{"body", "year"},
				msg: "Input should be greater than or equal to 1800", input: raw,
				ctx: map[string]any{"ge": PyNum{Raw: "1800"}}}})
			return
		}
		if f > 2200 {
			writeFieldErrors(w, []fieldError{{typ: "less_than_equal", loc: []any{"body", "year"},
				msg: "Input should be less than or equal to 2200", input: raw,
				ctx: map[string]any{"le": PyNum{Raw: "2200"}}}})
			return
		}
		yi := int(f)
		yearPtr = &yi
	}
	title := pyStrOf(fields["title"])
	kind := "series"
	if pyStrOf(fields["kind"]) == "movie" {
		kind = "movie"
	}
	source := pyStrOf(fields["source"])
	if source != "" && !s.msKnown(source) {
		writeDetail(w, http.StatusNotFound, "未知的数据源："+source)
		return
	}
	ctx := r.Context()
	engSnap, err := s.msEngineSnapshot(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	res := s.msDeps().Collect(ctx, engSnap, strings.TrimSpace(title), yearPtr, kind,
		metasources.CollectOptions{Only: source, IgnoreSwitch: true})
	view, err := s.msView(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	note := ""
	if !engSnap.Enabled {
		note = "总开关现在是关的，这次是临时试采集（不会真的落库）"
	}
	var sources any
	if v, present := view.Get("sources"); present {
		sources = v
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("switch_on", engSnap.Enabled).
		withKV("probe", msCollectOut(res)).
		withKV("note", note).
		withKV("sources", sources))
}

var _ = time.Now

var msKeyFaultWords = []string{"401", "403", "认证", "密钥无效", "无效密钥",
	"api key", "apikey", "invalid", "token", "unauthorized", "配额", "quota"}

func msIsKeyFault(message string) bool {
	low := strings.ToLower(message)
	for _, w := range msKeyFaultWords {
		if strings.Contains(low, w) {
			return true
		}
	}
	return false
}

// hMetaSourceTest POST /scrape/meta-sources/{source_id}/test（逐源测 key）。
func (s *Server) hMetaSourceTest(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	sourceID := params["source_id"]
	spec := s.msSpecByID(sourceID)
	if spec == nil {
		writeDetail(w, http.StatusNotFound, "未知的数据源："+sourceID)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("title", 1, 200),
		defStrField("kind", "series", 0, -1),
		defStrField("source", "", 0, -1),
	})
	if !ok {
		return
	}
	var yearPtr *int
	if raw, present := body.Get("year"); present && raw != nil {
		if n, isNum := raw.(PyNum); isNum {
			if f, ferr := strconv.ParseFloat(n.Raw, 64); ferr == nil {
				yi := int(f)
				yearPtr = &yi
			}
		}
	}
	ctx := r.Context()
	snap, err := s.msReadConfig(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	sc := snap.byID(sourceID)
	var keys []string
	if sc != nil {
		keys = sc.Keys
	}
	if len(keys) == 0 {
		writeDetail(w, http.StatusBadRequest, "「"+spec.Label+"」还没有配置密钥")
		return
	}
	pool := metasources.PoolFor(sourceID, keys)
	kind := "series"
	if pyStrOf(fields["kind"]) == "movie" {
		kind = "movie"
	}
	title := strings.TrimSpace(pyStrOf(fields["title"]))
	results := []any{}
	for i, key := range keys {
		probePool := metasources.NewKeyPool(sourceID, []string{key})
		gate := metasources.NewRateGate(sourceID, 0)
		began := time.Now()
		hit, serr := spec.Search(ctx, title, yearPtr, kind, probePool, gate)
		if serr != nil {
			var se *metasources.SourceError
			if !errors.As(serr, &se) {
				s.acctSecDetail(w, serr)
				return
			}
			message := se.Message
			if msIsKeyFault(message) {
				pool.NoteInvalid(key)
				message += "（已冷却，不再使用这把）"
			}
			results = append(results, newPyObj().
				withKV("index", int64(i+1)).
				withKV("masked", metasources.Mask(key)).
				withKV("ok", false).
				withKV("message", truncateRunesBiz(message, 140)))
			continue
		}
		msg := "可用，但这片没搜到"
		if hit != nil {
			msg = "可用，搜到「" + hit.Title + "」"
		}
		results = append(results, newPyObj().
			withKV("index", int64(i+1)).
			withKV("masked", metasources.Mask(key)).
			withKV("ok", true).
			withKV("hit", hit != nil).
			withKV("message", msg).
			withKV("elapsed_ms", time.Since(began).Milliseconds()))
	}
	view, err := s.msView(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("results", results).
		withKV("config", view))
}
