package seeksvc

// servers.py（服务层）的移植：类型注册表、配置解析/掩码、体检、
// 激活与旧配置同步、汇总、序列化、求片推送链。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/extsvc"
)

// ---------------- 类型注册表 ----------------

type kindField struct {
	Key         string
	Label       string
	Type        string
	Secret      bool
	Placeholder string
}

type kindMeta struct {
	Value       string
	Label       string
	Short       string
	Desc        string
	Group       string
	Activatable bool
	WritesMode  string // 空 = 无 writes_active_mode 键
	Fields      []kindField
}

var serverKinds = []kindMeta{
	{Value: "ea", Label: "后端服（EA）", Short: "后端服",
		Desc:  "本项目自带的 Emby API（分离部署）。必须与面板共用数据库与 SECRET_KEY。",
		Group: "播放", Activatable: true, WritesMode: "managed_ea"},
	{Value: "emby", Label: "已有 Emby 服", Short: "Emby 服",
		Desc:  "你自己已经部署好的 Emby / Jellyfin。接入后本项目的自建媒体库功能会停用。",
		Group: "播放", Activatable: true, WritesMode: "external",
		Fields: []kindField{
			{Key: "api_key", Label: "API Key", Type: "password", Secret: true, Placeholder: "从 Emby 控制台生成，可不填"},
		}},
	{Value: "moviepilot", Label: "MoviePilot", Short: "MoviePilot",
		Desc:  "自动搜索下载与整理入库。求片批准后可一键提交成它的订阅。",
		Group: "内容自动化", Activatable: false,
		Fields: []kindField{
			{Key: "api_token", Label: "API 密钥（API_TOKEN）", Type: "password", Secret: true, Placeholder: "MoviePilot「设定 → 系统」里的 API_TOKEN，查订阅与提交订阅都用它"},
			{Key: "save_path", Label: "订阅保存路径", Type: "text", Placeholder: "可选，如 /media/movies"},
		}},
	{Value: "qbittorrent", Label: "qBittorrent", Short: "qB 下载器",
		Desc:  "下载器。拿到磁力 / 种子链接后可以直接交给它下载。",
		Group: "内容自动化", Activatable: false,
		Fields: []kindField{
			{Key: "username", Label: "用户名", Type: "text", Placeholder: "qB Web UI 用户名"},
			{Key: "password", Label: "密码", Type: "password", Secret: true, Placeholder: "qB Web UI 密码"},
			{Key: "savepath", Label: "默认保存目录", Type: "text", Placeholder: "可选，如 /downloads"},
			{Key: "category", Label: "默认分类", Type: "text", Placeholder: "可选"},
		}},
}

var kindMap = func() map[string]*kindMeta {
	m := map[string]*kindMeta{}
	for i := range serverKinds {
		m[serverKinds[i].Value] = &serverKinds[i]
	}
	return m
}()

// kindNames 对齐 registry.KINDS（序）。
var kindNames = []string{"ea", "emby", "moviepilot", "qbittorrent"}

// pushTargets 对齐 registry.PUSH_TARGETS。
var pushTargets = map[string]bool{"moviepilot": true, "qbittorrent": true}

// legacyPrefix 对齐 registry.LEGACY_PREFIX。
var legacyPrefix = map[string]string{"ea": "emby_managed", "emby": "emby_external"}

func metaOf(kind string) *kindMeta {
	return kindMap[strings.ToLower(strings.TrimSpace(kind))]
}

func kindLabel(kind string) string {
	if m := metaOf(kind); m != nil {
		return m.Label
	}
	return kind
}

func secretKeysOf(kind string) map[string]bool {
	out := map[string]bool{}
	if m := metaOf(kind); m != nil {
		for _, f := range m.Fields {
			if f.Secret {
				out[f.Key] = true
			}
		}
	}
	return out
}

func knownKeysOf(kind string) map[string]bool {
	out := map[string]bool{}
	if m := metaOf(kind); m != nil {
		for _, f := range m.Fields {
			out[f.Key] = true
		}
	}
	return out
}

// ServerKindsJSON 对齐 registry.SERVER_KINDS 的响应形态。
func ServerKindsJSON() []any {
	out := make([]any, 0, len(serverKinds))
	for _, m := range serverKinds {
		if m.Value == "ea" || m.Value == "emby" {
			continue // EA 节点 / 已有 Emby 入口已删，不再作为可添加类型下发
		}
		o := NewObj().
			Set("value", m.Value).
			Set("label", m.Label).
			Set("short", m.Short).
			Set("desc", m.Desc).
			Set("group", m.Group).
			Set("activatable", m.Activatable)
		if m.WritesMode != "" {
			o.Set("writes_active_mode", m.WritesMode)
		}
		fields := make([]any, 0, len(m.Fields))
		for _, f := range m.Fields {
			fo := NewObj().Set("key", f.Key).Set("label", f.Label).Set("type", f.Type)
			if f.Secret {
				fo.Set("secret", true)
			}
			fo.Set("placeholder", f.Placeholder)
			fields = append(fields, fo)
		}
		o.Set("fields", fields)
		out = append(out, o)
	}
	return out
}

// ---------------- 行模型与配置 ----------------

// ServerRow 是 remote_servers 的行面。
type ServerRow struct {
	ID               int64
	Name             string
	Kind             string
	URL              string
	ConfigRaw        *string
	IsEnabled        bool
	IsActive         bool
	Remark           string
	RealmID          *int64
	NodeKey          string
	LastCheckedAt    *time.Time
	LastCheckOK      *bool
	LastCheckMessage string
}

const serverCols = `id, name, kind, url, config, is_enabled, is_active,
	remark, realm_id, node_key, last_checked_at, last_check_ok, last_check_message`

func scanServer(row interface{ Scan(dest ...any) error }) (*ServerRow, error) {
	r := &ServerRow{}
	var name, kind, urlv, remark, nodeKey, msg *string
	var enabled, active *bool
	err := row.Scan(&r.ID, &name, &kind, &urlv, &r.ConfigRaw, &enabled,
		&active, &remark, &r.RealmID, &nodeKey, &r.LastCheckedAt,
		&r.LastCheckOK, &msg)
	if err != nil {
		return nil, err
	}
	r.Name = strOr(name, "")
	r.Kind = strOr(kind, "")
	r.URL = strOr(urlv, "")
	r.Remark = strOr(remark, "")
	r.NodeKey = strOr(nodeKey, "")
	r.LastCheckMessage = strOr(msg, "")
	r.IsEnabled = enabled != nil && *enabled
	r.IsActive = active != nil && *active
	return r, nil
}

// parseConfig 对齐 registry.parse_config（dict 原样/JSON 文本解析，
// 坏值回空表）。返回保序 Obj。
func parseConfig(raw *string) *Obj {
	out := NewObj()
	if raw == nil {
		return out
	}
	text := strings.TrimSpace(*raw)
	if text == "" {
		return out
	}
	// config 列在 PG 里是 JSON 类型时 pgx 以原文返回；Python 侧若列
	// 本身已是 dict（json 列）则原样拷贝——两种形态都归一到 Obj。
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return out
	}
	if m, ok := v.(map[string]any); ok {
		// json 解码丢键序：以原文键序重扫（配置键序在掩码输出可观察）。
		for _, k := range jsonObjectKeys(text) {
			out.Set(k, m[k])
		}
		for k, val := range m {
			if _, has := out.Vals[k]; !has {
				out.Set(k, val)
			}
		}
	}
	return out
}

// jsonObjectKeys 提取 JSON 对象文本的顶层键序（浅扫，仅本包配置
// 形态用；非法时回空）。
func jsonObjectKeys(text string) []string {
	var keys []string
	dec := json.NewDecoder(strings.NewReader(text))
	tok, err := dec.Token()
	if err != nil {
		return nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return keys
		}
		if ks, ok := tok.(string); ok {
			keys = append(keys, ks)
		}
		var skip any
		if err := dec.Decode(&skip); err != nil {
			return keys
		}
	}
	return keys
}

// onlyKnown 对齐 registry.only_known_config：只留已知键（allowed
// 空集时保留全部）；值 None 保 None、其余 str 化去空白。
func onlyKnown(kind string, cfg *Obj) *Obj {
	allowed := knownKeysOf(kind)
	out := NewObj()
	for _, k := range cfg.Keys {
		if len(allowed) > 0 && !allowed[k] {
			continue
		}
		v := cfg.Vals[k]
		if v == nil {
			out.Set(k, nil)
		} else {
			out.Set(k, strings.TrimSpace(strOf(v)))
		}
	}
	return out
}

// mergeConfig 对齐 registry.merge_config：以已保存配置为底合并新值，
// 密钥键留空 = 沿用旧值。
func mergeConfig(kind string, oldCfg, newCfg *Obj) *Obj {
	allowed := knownKeysOf(kind)
	secrets := secretKeysOf(kind)
	out := NewObj()
	for _, k := range oldCfg.Keys {
		out.Set(k, oldCfg.Vals[k])
	}
	for _, k := range newCfg.Keys {
		if len(allowed) > 0 && !allowed[k] {
			continue
		}
		raw := newCfg.Vals[k]
		if secrets[k] && (raw == nil || strings.TrimSpace(strOf(raw)) == "") {
			continue
		}
		if raw == nil {
			out.Set(k, nil)
		} else {
			out.Set(k, strings.TrimSpace(strOf(raw)))
		}
	}
	return out
}

// maskConfig 对齐 registry.mask_config：回 (public, present 密钥名)。
func maskConfig(kind string, cfg *Obj) (*Obj, []string) {
	secrets := secretKeysOf(kind)
	public := NewObj()
	var present []string
	for _, k := range cfg.Keys {
		v := cfg.Vals[k]
		if secrets[k] {
			if pyTruthy(v) {
				present = append(present, k)
				continue
			}
			public.Set(k, v)
			continue
		}
		public.Set(k, v)
	}
	return public, present
}

// redactText 对齐 registry.redact：把配置值从文案里抹掉，截 300 字。
func redactText(cfg *Obj, text string) string {
	for _, k := range cfg.Keys {
		v := cfg.Vals[k]
		s, ok := v.(string)
		if !ok || len([]rune(s)) < 4 {
			continue
		}
		text = strings.ReplaceAll(text, s, "***")
	}
	runes := []rune(text)
	if len(runes) > 300 {
		runes = runes[:300]
	}
	return string(runes)
}

// objToMap 把保序 Obj 转回普通 map（落库/外部调用入参用）。
func objToMap(o *Obj) map[string]any {
	if o == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(o.Keys))
	for _, k := range o.Keys {
		out[k] = o.Vals[k]
	}
	return out
}

// objString 取 Obj 中键的字符串形态（缺失/None 回 ""）。
func objString(o *Obj, key string) string {
	if o == nil {
		return ""
	}
	v, ok := o.Vals[key]
	if !ok || v == nil {
		return ""
	}
	return strOf(v)
}

// validateURL 对齐 registry._validate_url。
func validateURL(raw string) (string, error) {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return "", fmt.Errorf("地址必须是完整的 http:// 或 https:// 地址")
	}
	return u, nil
}

// ---------------- 体检 ----------------

// probeHTTPClient 对齐 httpx 的体检客户端（跟随重定向、超时由
// context 控制）。
var probeHTTPClient = &http.Client{}

// probeResult 是体检返回面（Obj 保序，键序随分支而异，与 Python
// dict 构造序一致）。
func probeFail(message string) *Obj {
	return NewObj().Set("ok", false).Set("message", message)
}

func probeFailCode(code int, message string) *Obj {
	return NewObj().Set("ok", false).Set("status_code", int64(code)).Set("message", message)
}

// friendlyServiceError 对齐 probe_server 的 HTTPError 分档
// （friendly_connection_error(exc, "服务")）。
func friendlyServiceError(err error) string {
	if isTimeoutErr(err) {
		return "连接服务超时：对方迟迟没有响应，请稍后重试，或检查它是否过载、网络是否通畅"
	}
	return "无法连接服务：对方没有响应，请确认服务正在运行、地址与端口填写正确"
}

// probeEA 对齐 registry.probe_ea。
// EA 体检的连续失败阈值（2026-12 单服收口连带）：改前单次探活
// 失败即把结论落库标红——2026-12-05 12:17 一次手动体检正撞服务
// 重启窗口，节点被记「未通过」而同期播放一直正常，且红牌会一直
// 挂到下次手动体检。改为一次体检内连续 eaProbeAttempts 次探活
// 都失败才判不通（间隔 eaProbeRetryWait），任一次通过即通过。
const (
	eaProbeAttempts  = 3
	eaProbeRetryWait = time.Second
)

func (s *Service) probeEA(ctx context.Context, rawURL string) *Obj {
	var res *Obj
	for attempt := 1; attempt <= eaProbeAttempts; attempt++ {
		res = s.probeEAOnce(ctx, rawURL)
		if okVal, _ := res.Get("ok"); pyTruthy(okVal) {
			return res
		}
		if attempt < eaProbeAttempts {
			select {
			case <-ctx.Done():
				return res
			case <-time.After(eaProbeRetryWait):
			}
		}
	}
	return res
}

// probeEAOnce 单次 EA 探活（probeEA 的重试单元）。
func (s *Service) probeEAOnce(ctx context.Context, rawURL string) *Obj {
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return probeFailCodeNil("无法连接或返回格式不正确")
	}
	resp, err := probeHTTPClient.Do(req)
	if err != nil {
		return probeFailCodeNil("无法连接或返回格式不正确")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return probeFailCode(resp.StatusCode, fmt.Sprintf("服务返回 HTTP %d", resp.StatusCode))
	}
	data := map[string]any{}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		data = map[string]any{}
	}
	paired, _ := data["paired_with_em"].(bool)
	if strOf(data["service"]) != "ea" || strOf(data["status"]) != "healthy" || !paired {
		return probeFailCode(resp.StatusCode, "EA 已响应，但还没有和面板配对；请确认共享数据库与 SECRET_KEY 一致")
	}
	name := firstStr(data, "emby_server_name", "ServerName", "Product")
	if name == "" {
		name = "Emby 服务"
	}
	version := firstStr(data, "version", "Version")
	return NewObj().
		Set("ok", true).
		Set("status_code", int64(resp.StatusCode)).
		Set("server_name", name).
		Set("version", version)
}

func probeFailCodeNil(message string) *Obj {
	return NewObj().Set("ok", false).Set("status_code", nil).Set("message", message)
}

func firstStr(data map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := strOf(data[k]); v != "" {
			return v
		}
	}
	return ""
}

// probeEmby 对齐 registry.probe_emby。
func (s *Service) probeEmby(ctx context.Context, rawURL string, config *Obj) *Obj {
	full := strings.TrimRight(rawURL, "/") + "/System/Info/Public"
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, full, nil)
	if err != nil {
		return probeFailCodeNil("无法连接或返回格式不正确")
	}
	if apiKey := objString(config, "api_key"); apiKey != "" {
		req.Header.Set("X-Emby-Token", apiKey)
	}
	resp, err := probeHTTPClient.Do(req)
	if err != nil {
		return probeFailCodeNil("无法连接或返回格式不正确")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return probeFailCode(resp.StatusCode, fmt.Sprintf("服务返回 HTTP %d", resp.StatusCode))
	}
	data := map[string]any{}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		data = map[string]any{}
	}
	name := firstStr(data, "ServerName", "Product")
	if name == "" {
		name = "Emby 服务"
	}
	return NewObj().
		Set("ok", true).
		Set("status_code", int64(resp.StatusCode)).
		Set("server_name", name).
		Set("version", strOf(data["Version"]))
}

// mpAPIToken 对齐 servers._mp_api_token：api_token 优先、api_key 兜底。
func mpAPIToken(config *Obj) string {
	token := strings.TrimSpace(objString(config, "api_token"))
	if token != "" {
		return token
	}
	return strings.TrimSpace(objString(config, "api_key"))
}

// ProbeServer 对齐 registry.probe_server（返回 Obj；网络层错误按
// friendly 口径归一）。
func (s *Service) ProbeServer(ctx context.Context, kind, rawURL string, config *Obj) *Obj {
	kind = strings.ToLower(strings.TrimSpace(kind))
	meta := kindMap[kind]
	if meta == nil {
		name := kind
		if name == "" {
			name = "（空）"
		}
		return probeFail(fmt.Sprintf("未知的服务器类型：%s", name))
	}
	u, err := validateURL(rawURL)
	if err != nil {
		return probeFail(err.Error())
	}
	switch kind {
	case "ea":
		return s.probeEA(ctx, u)
	case "emby":
		return s.probeEmby(ctx, u, config)
	case "moviepilot":
		res := extsvc.MPProbe(ctx, u, mpAPIToken(config), 0)
		out := NewObj().Set("ok", res.OK).Set("message", res.Message).
			Set("can_query", res.CanQuery).Set("can_subscribe", res.CanSubscribe)
		if res.SubscribeCount != nil {
			out.Set("subscribe_count", *res.SubscribeCount)
		} else {
			out.Set("subscribe_count", nil)
		}
		return out.Set("version", res.Version)
	case "qbittorrent":
		res := extsvc.QBProbe(ctx, u,
			objString(config, "username"), objString(config, "password"), 0)
		if !res.OK {
			// Python probe：version() 失败即原样回 {ok, message}，
			// 不带 version/torrent_count 键。
			return NewObj().Set("ok", false).Set("message", res.Message)
		}
		out := NewObj().Set("ok", true).Set("message", res.Message).
			Set("version", res.Version)
		if res.TorrentCount != nil {
			out.Set("torrent_count", *res.TorrentCount)
		} else {
			out.Set("torrent_count", nil)
		}
		return out
	}
	return probeFail("该类型暂不支持体检")
}

// getServer 对齐 registry.get_server。
func (s *Service) getServer(ctx context.Context, q Querier, serverID int64) (*ServerRow, error) {
	r, err := scanServer(q.QueryRow(ctx,
		`SELECT `+serverCols+` FROM remote_servers WHERE id = $1`, serverID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return r, err
}

// realmScopeServers 对齐 registry.realm_scope + order by kind, id。
func (s *Service) realmScopeServers(ctx context.Context, q Querier, realmID *int64) ([]*ServerRow, error) {
	sql := `SELECT ` + serverCols + ` FROM remote_servers`
	args := []any{}
	if realmID != nil {
		sql += ` WHERE (realm_id = $1 OR (realm_id IS NULL AND kind IN ('moviepilot', 'qbittorrent')))`
		args = append(args, *realmID)
	}
	sql += ` ORDER BY kind, id`
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ServerRow
	for rows.Next() {
		r, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ProbeAndStore 对齐 registry.probe_and_store：在调用方事务内体检
// 并回写结论（Python 内部 commit；Go 侧由调用方在合适的点提交——
// 各端点流程已按 Python 的提交点切分事务）。
func (s *Service) ProbeAndStore(ctx context.Context, q Querier, server *ServerRow) (*Obj, error) {
	config := parseConfig(server.ConfigRaw)
	result := s.ProbeServer(ctx, server.Kind, server.URL, config)
	okVal, _ := result.Get("ok")
	ok := pyTruthy(okVal)
	if server.Kind == "ea" && ok {
		identity := s.FetchNodeIdentity(ctx, server.URL)
		result.Set("node", identity)
	}
	msg := ""
	if v, has := result.Get("message"); has {
		msg = strOf(v)
	}
	now := wallNow()
	if _, err := q.Exec(ctx,
		`UPDATE remote_servers SET last_checked_at = $1, last_check_ok = $2,
		 last_check_message = $3, updated_at = $1 WHERE id = $4`,
		now, ok, redactText(config, msg), server.ID); err != nil {
		return nil, err
	}
	server.LastCheckedAt = &now
	server.LastCheckOK = &ok
	server.LastCheckMessage = redactText(config, msg)
	// 节点身份回填（EA 体检通过时）：identity = {ok, data, checked_at}，
	// node_key / realm_slug 在 data 顶层（nodes._get_node 的 data 即
	// EA 响应原文）。
	if nodeRaw, has := result.Get("node"); has {
		if identity, isMap := nodeRaw.(map[string]any); isMap && pyTruthy(identity["ok"]) {
			data := mapOf(identity["data"])
			nodeKey := strings.TrimSpace(strOf(data["node_key"]))
			if nodeKey == "" {
				nodeKey = strings.TrimSpace(strOf(mapOf(data["node"])["node_key"]))
			}
			if nodeKey != "" && strings.TrimSpace(server.NodeKey) == "" {
				if _, err := q.Exec(ctx,
					`UPDATE remote_servers SET node_key = $1, updated_at = $2 WHERE id = $3`,
					nodeKey, wallNow(), server.ID); err != nil {
					return nil, err
				}
				server.NodeKey = nodeKey
			}
			if server.RealmID == nil {
				if slug := strings.TrimSpace(strOf(data["realm_slug"])); slug != "" {
					realm, err := s.realmBySlug(ctx, q, slug)
					if err != nil {
						return nil, err
					}
					if realm != nil {
						if _, err := q.Exec(ctx,
							`UPDATE remote_servers SET realm_id = $1, updated_at = $2 WHERE id = $3`,
							realm.ID, wallNow(), server.ID); err != nil {
							return nil, err
						}
						server.RealmID = &realm.ID
					}
				}
			}
		}
	}
	return result, nil
}

func mapOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// ---------------- 旧配置同步 ----------------

// configValue 对齐 servers.config_value。
func (s *Service) configValue(ctx context.Context, q Querier, key string, realmID *int64) (string, error) {
	if realmConfigBases[key] {
		return s.realmConfig(ctx, q, key, realmID, "")
	}
	return strings.TrimSpace(s.cfgGet(ctx, q, key, "")), nil
}

// setConfig 对齐 servers.set_config。
func (s *Service) setConfig(ctx context.Context, q Querier, key, value string, realmID *int64, description string) error {
	if realmConfigBases[key] {
		return s.setRealmConfig(ctx, q, key, value, realmID, description)
	}
	return s.cfgSetRow(ctx, q, key, value, description)
}

// syncLegacy 对齐 registry.sync_legacy。
func (s *Service) syncLegacy(ctx context.Context, q Querier, server *ServerRow, reachable *bool, activateMode bool) error {
	prefix, ok := legacyPrefix[server.Kind]
	if !ok {
		return nil
	}
	realmID := server.RealmID
	if realmID == nil {
		active, err := s.activeRealmID(ctx, q)
		if err != nil {
			return err
		}
		realmID = &active
	}
	reach := server.LastCheckOK != nil && *server.LastCheckOK
	if reachable != nil {
		reach = *reachable
	}
	enabled := "false"
	if server.IsEnabled {
		enabled = "true"
	}
	reachStr := "false"
	if reach {
		reachStr = "true"
	}
	if err := s.setConfig(ctx, q, prefix+"_url", server.URL, realmID, "Emby 服务地址"); err != nil {
		return err
	}
	if err := s.setConfig(ctx, q, prefix+"_enabled", enabled, realmID, "Emby 服务是否启用"); err != nil {
		return err
	}
	if err := s.setConfig(ctx, q, prefix+"_reachable", reachStr, realmID, "Emby 服务最近一次连接结果"); err != nil {
		return err
	}
	if server.Kind == "emby" {
		config := parseConfig(server.ConfigRaw)
		if apiKey := objString(config, "api_key"); apiKey != "" {
			if err := s.setConfig(ctx, q, "emby_external_api_key", apiKey, realmID, "外部 Emby API 密钥"); err != nil {
				return err
			}
		}
	}
	if activateMode && server.IsEnabled && reach {
		if meta := metaOf(server.Kind); meta != nil && meta.WritesMode != "" {
			if err := s.setConfig(ctx, q, "emby_active_mode", meta.WritesMode, realmID, "当前 Emby 服务模式"); err != nil {
				return err
			}
		}
	}
	return nil
}

// deactivateLegacy 对齐 registry.deactivate_legacy。
func (s *Service) deactivateLegacy(ctx context.Context, q Querier, kind string, realmID *int64) error {
	prefix, ok := legacyPrefix[kind]
	if !ok {
		return nil
	}
	rid := realmID
	if rid == nil {
		active, err := s.activeRealmID(ctx, q)
		if err != nil {
			return err
		}
		rid = &active
	}
	if err := s.setConfig(ctx, q, prefix+"_enabled", "false", rid, "Emby 服务是否启用"); err != nil {
		return err
	}
	if err := s.setConfig(ctx, q, prefix+"_reachable", "false", rid, "Emby 服务最近一次连接结果"); err != nil {
		return err
	}
	other := "emby"
	if kind == "emby" {
		other = "ea"
	}
	rows, err := s.realmScopeServers(ctx, q, rid)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Kind == other && r.IsActive && r.IsEnabled {
			if meta := metaOf(other); meta != nil && meta.WritesMode != "" {
				return s.setConfig(ctx, q, "emby_active_mode", meta.WritesMode, rid, "当前 Emby 服务模式")
			}
			return nil
		}
	}
	return s.setConfig(ctx, q, "emby_active_mode", "panel", rid, "当前 Emby 服务模式")
}

// activeServer 对齐 registry.active_server（kind + is_active +
// is_enabled + realm_scope，id 序首行）。
func (s *Service) activeServer(ctx context.Context, q Querier, kind string, realmID *int64) (*ServerRow, error) {
	rows, err := s.realmScopeServers(ctx, q, realmID)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.Kind == kind && r.IsActive && r.IsEnabled {
			return r, nil
		}
	}
	return nil, nil
}

// Activate 对齐 registry.activate（调用方负责事务提交）。
func (s *Service) Activate(ctx context.Context, q Querier, server *ServerRow, reachable *bool) (*Obj, error) {
	meta := metaOf(server.Kind)
	if meta == nil {
		return NewObj().Set("ok", false).
			Set("message", fmt.Sprintf("未知的服务器类型：%s", server.Kind)), nil
	}
	reach := server.LastCheckOK != nil && *server.LastCheckOK
	if reachable != nil {
		reach = *reachable
	}
	if !reach {
		return NewObj().Set("ok", false).
			Set("message", "连接测试未通过，不能设为当前使用；请先修好这台服务器再试"), nil
	}
	if !meta.Activatable {
		return NewObj().Set("ok", true).
			Set("message", fmt.Sprintf("%s 无需设为当前使用（多台可以同时用于求片）", meta.Label)).
			Set("activatable", false), nil
	}
	if server.RealmID == nil {
		active, err := s.activeRealmID(ctx, q)
		if err != nil {
			return nil, err
		}
		server.RealmID = &active
	}
	rows, err := s.realmScopeServers(ctx, q, server.RealmID)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.Kind == server.Kind && r.ID != server.ID && r.IsActive {
			if _, err := q.Exec(ctx,
				`UPDATE remote_servers SET is_active = false, updated_at = $2 WHERE id = $1`,
				r.ID, wallNow()); err != nil {
				return nil, err
			}
		}
	}
	if _, err := q.Exec(ctx,
		`UPDATE remote_servers SET is_active = true, is_enabled = true, updated_at = $2 WHERE id = $1`,
		server.ID, wallNow()); err != nil {
		return nil, err
	}
	server.IsActive = true
	server.IsEnabled = true
	tru := true
	if err := s.syncLegacy(ctx, q, server, &tru, true); err != nil {
		return nil, err
	}
	return NewObj().Set("ok", true).
		Set("message", fmt.Sprintf("已切换到 %s", server.Name)).
		Set("activatable", true).
		Set("mode", meta.WritesMode), nil
}

// uniqueName 对齐 registry.unique_name。
func (s *Service) uniqueName(ctx context.Context, q Querier, base string, excludeID *int64) (string, error) {
	base = strings.TrimSpace(base)
	if runes := []rune(base); len(runes) > 60 {
		base = string(runes[:60])
	}
	if base == "" {
		base = "服务器"
	}
	rows, err := q.Query(ctx, `SELECT name FROM remote_servers`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	taken := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		taken[name] = true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if excludeID != nil {
		// Python 的 taken 来自 exclude 后的查询；此处按 id 排除该行名。
		var selfName *string
		_ = q.QueryRow(ctx, `SELECT name FROM remote_servers WHERE id = $1`, *excludeID).Scan(&selfName)
		if selfName != nil {
			delete(taken, *selfName)
		}
	}
	if !taken[base] {
		return base, nil
	}
	for i := 2; i < 100; i++ {
		candidate := fmt.Sprintf("%s %d", base, i)
		if !taken[candidate] {
			return candidate, nil
		}
	}
	return fmt.Sprintf("%s %s", base, wallNow().Format("150405")), nil
}

// Summary 对齐 registry.summary。
func (s *Service) Summary(ctx context.Context, q Querier, realmID *int64) (*Obj, error) {
	rows, err := s.realmScopeServers(ctx, q, realmID)
	if err != nil {
		return nil, err
	}
	kindsOut := NewObj()
	total := int64(len(rows))
	var reachable, unchecked int64
	pushReady := []any{}
	for _, meta := range serverKinds {
		var kTotal, kEnabled, kReachable int64
		var activeID any
		activeName, activeURL := "", ""
		for _, r := range rows {
			if r.Kind != meta.Value {
				continue
			}
			kTotal++
			if r.IsEnabled {
				kEnabled++
			}
			if r.LastCheckOK != nil && *r.LastCheckOK {
				kReachable++
			}
			if activeID == nil && r.IsActive && r.IsEnabled {
				activeID = r.ID
				activeName = r.Name
				activeURL = r.URL
			}
		}
		kindsOut.Set(meta.Value, NewObj().
			Set("kind", meta.Value).
			Set("label", meta.Label).
			Set("short", meta.Short).
			Set("group", meta.Group).
			Set("activatable", meta.Activatable).
			Set("total", kTotal).
			Set("enabled", kEnabled).
			Set("reachable", kReachable).
			Set("active_id", activeID).
			Set("active_name", activeName).
			Set("active_url", activeURL))
	}
	for _, r := range rows {
		if r.LastCheckOK != nil && *r.LastCheckOK {
			reachable++
		}
		if r.LastCheckOK == nil {
			unchecked++
		}
	}
	for _, target := range []string{"moviepilot", "qbittorrent"} {
		for _, r := range rows {
			if r.Kind == target && r.IsEnabled && r.LastCheckOK != nil && *r.LastCheckOK {
				pushReady = append(pushReady, target)
				break
			}
		}
	}
	var realmVal any
	if realmID != nil {
		realmVal = *realmID
	}
	return NewObj().
		Set("kinds", kindsOut).
		Set("total", total).
		Set("reachable", reachable).
		Set("unchecked", unchecked).
		Set("realm_id", realmVal).
		Set("push_ready", pushReady), nil
}

// Serialize 对齐 registry.serialize。
func (s *Service) Serialize(ctx context.Context, q Querier, server *ServerRow) (*Obj, error) {
	meta := metaOf(server.Kind)
	config := parseConfig(server.ConfigRaw)
	public, present := maskConfig(server.Kind, config)
	realmName := ""
	if server.RealmID != nil {
		realm, err := s.getRealm(ctx, q, server.RealmID)
		if err != nil {
			return nil, err
		}
		if realm != nil {
			realmName = realm.Name
		}
	}
	shared := server.RealmID == nil && pushTargets[server.Kind]
	nodeKeySet := server.NodeKey != ""
	nodeKey := ""
	if nodeKeySet {
		nodeKey = "已配置"
	}
	group := ""
	activatable := false
	if meta != nil {
		group = meta.Group
		activatable = meta.Activatable
	}
	presentAny := make([]any, len(present))
	for i, p := range present {
		presentAny[i] = p
	}
	var realmVal any
	if server.RealmID != nil {
		realmVal = *server.RealmID
	}
	return NewObj().
		Set("id", server.ID).
		Set("name", server.Name).
		Set("kind", server.Kind).
		Set("kind_label", kindLabel(server.Kind)).
		Set("realm_id", realmVal).
		Set("realm_name", realmName).
		Set("shared", shared).
		Set("node_key", nodeKey).
		Set("node_key_set", nodeKeySet).
		Set("kind_group", group).
		Set("url", server.URL).
		Set("config", public).
		Set("secret_keys", presentAny).
		Set("is_enabled", server.IsEnabled).
		Set("is_active", server.IsActive).
		Set("remark", server.Remark).
		Set("last_checked_at", pyISO(server.LastCheckedAt)).
		Set("last_check_ok", boolOrNil(server.LastCheckOK)).
		Set("last_check_message", server.LastCheckMessage).
		Set("activatable", activatable).
		Set("can_push_media_seek", pushTargets[server.Kind]), nil
}

func boolOrNil(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}

// ActiveConfig 对齐 registry.active_config（明文配置）。
func (s *Service) ActiveConfig(ctx context.Context, q Querier, kind string, realmID *int64) (*Obj, error) {
	rows, err := s.realmScopeServers(ctx, q, realmID)
	if err != nil {
		return nil, err
	}
	var picked *ServerRow
	if kind == "ea" || kind == "emby" {
		for _, r := range rows {
			if r.Kind == kind && r.IsActive {
				picked = r
				break
			}
		}
		if picked == nil {
			for _, r := range rows {
				if r.Kind == kind {
					picked = r
					break
				}
			}
		}
	} else {
		for _, r := range rows {
			if r.Kind == kind && r.IsEnabled && r.LastCheckOK != nil && *r.LastCheckOK {
				picked = r
				break
			}
		}
	}
	if picked == nil {
		return nil, nil
	}
	var realmVal any
	if picked.RealmID != nil {
		realmVal = *picked.RealmID
	}
	return NewObj().
		Set("id", picked.ID).
		Set("name", picked.Name).
		Set("url", picked.URL).
		Set("realm_id", realmVal).
		Set("config", parseConfig(picked.ConfigRaw)), nil
}

// ---------------- 求片推送 ----------------

var seekSeasonSplitRe = regexp.MustCompile(`[,，、/\s]+`)

// seekSeasons 对齐 servers._seek_seasons。
func seekSeasons(raw *string) []int64 {
	text := ""
	if raw != nil {
		text = *raw
	}
	text = strings.TrimSpace(text)
	if text == "" || text == "all" {
		return nil
	}
	seen := map[int64]bool{}
	var out []int64
	for _, part := range seekSeasonSplitRe.Split(text, -1) {
		part = strings.TrimSpace(part)
		if part == "" || !isASCIIDigits(part) {
			continue
		}
		n, _ := strconv.ParseInt(part, 10, 64)
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// seasonText 对齐 servers._season_text。
func seasonText(n int64) string {
	if n == 0 {
		return "特别篇"
	}
	return fmt.Sprintf("第 %d 季", n)
}

// PushMediaSeek 对齐 servers.push_media_seek（返回 Obj：
// {ok, target, server?, message, id?}）。
func (s *Service) PushMediaSeek(ctx context.Context, q Querier, req *RequestRow, target string, link string, realmID *int64) (*Obj, error) {
	target = strings.ToLower(strings.TrimSpace(target))
	if target == "" || target == "auto" {
		mpCfg, err := s.ActiveConfig(ctx, q, "moviepilot", realmID)
		if err != nil {
			return nil, err
		}
		if mpCfg != nil {
			target = "moviepilot"
		} else {
			target = "qbittorrent"
		}
	}
	if !pushTargets[target] {
		return NewObj().Set("ok", false).Set("target", target).
			Set("message", "只能推送到 MoviePilot 或 qBittorrent；请先在「服务器」里添加并测试连接"), nil
	}
	server, err := s.ActiveConfig(ctx, q, target, realmID)
	if err != nil {
		return nil, err
	}
	if server == nil {
		return NewObj().Set("ok", false).Set("target", target).
			Set("message", fmt.Sprintf("还没有可用的 %s：请先在「服务器」页添加并测试连接", kindLabel(target))), nil
	}
	serverName := objString(server, "name")
	serverURL := objString(server, "url")
	configRaw, _ := server.Get("config")
	config, _ := configRaw.(*Obj)
	if config == nil {
		config = NewObj()
	}
	var ok bool
	var message string
	var resultID any
	if target == "moviepilot" {
		ok, message, resultID = s.pushToMoviePilot(ctx, serverURL, config, req)
	} else {
		savePath := objString(config, "save_path")
		if savePath == "" {
			savePath = objString(config, "savepath")
		}
		res := extsvc.QBAddTorrent(ctx, serverURL,
			objString(config, "username"), objString(config, "password"),
			link, savePath, objString(config, "category"), false, 0)
		ok = res.OK
		message = res.Message
	}
	if runes := []rune(message); len(runes) > 300 {
		message = string(runes[:300])
	}
	return NewObj().
		Set("ok", ok).
		Set("target", target).
		Set("server", serverName).
		Set("message", message).
		Set("id", resultID), nil
}

// pushToMoviePilot 对齐 push_media_seek 的 MoviePilot 分支（含分季）。
func (s *Service) pushToMoviePilot(ctx context.Context, serverURL string, config *Obj, req *RequestRow) (bool, string, any) {
	token := mpAPIToken(config)
	savePath := objString(config, "save_path")
	mtype := extsvc.MPMediaType(strOr(req.Type, ""))
	seasons := seekSeasons(req.Season)
	if len(seasons) == 0 {
		res := extsvc.MPSubscribe(ctx, serverURL, token, req.MovieName,
			req.Year, mtype, nil, savePath, 0)
		return res.OK, res.Message, res.ID
	}
	var createdLabels []string
	var failures []string
	var lastID any
	for _, n := range seasons {
		label := seasonText(n)
		seasonInt := int(n)
		res := extsvc.MPSubscribe(ctx, serverURL, token, req.MovieName,
			req.Year, mtype, &seasonInt, savePath, 0)
		if res.OK {
			createdLabels = append(createdLabels, label)
			lastID = res.ID
		} else {
			reason := res.Message
			if reason != "" {
				if runes := []rune(reason); len(runes) > 120 {
					reason = string(runes[:120])
				}
				failures = append(failures, fmt.Sprintf("%s失败：%s", label, reason))
			} else {
				failures = append(failures, fmt.Sprintf("%s失败", label))
			}
		}
	}
	if len(failures) == 0 {
		var message string
		if len(createdLabels) > 1 {
			message = fmt.Sprintf("已按求片季号创建订阅：%s", strings.Join(createdLabels, "、"))
		} else {
			message = fmt.Sprintf("已创建%s订阅", createdLabels[0])
		}
		return true, message, lastID
	}
	var parts []string
	if len(createdLabels) > 0 {
		parts = append(parts, fmt.Sprintf("已创建%s订阅", strings.Join(createdLabels, "、")))
	}
	parts = append(parts, failures...)
	return false, strings.Join(parts, "；"), lastID
}
