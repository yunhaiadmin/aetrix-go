package biz

// S5b · F7 配置与站点本体（能力中心 + 站点配置端点）：
//   - api/capabilities_admin.py + backend/integrations 框架与
//     六模块（proxy/mail/telegram/geoip/branding/community）；
//   - api/admin_landing.py / admin_site_drawer.py /
//     admin_privacy.py / homepage_sections.py / admin_softdecode.py。
// 配置写侧只许经 bizcfg（SaveConfig 的 schema 校验 + Reader
// 单一读口径）；能力中心保存是例外口径（Python 侧就不走
// config_service）：字段级 _coerce + store.write_values
// （bizcfg.Reader.WriteValues）。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/geoip"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
)

// ---- 能力 SPEC 解析 ----

type capField struct {
	Key      string
	Label    string
	Type     string
	Default  string // _defaults_for 口径（None→""，其余 str()）
	Required bool
	Options  []string
}

type capSpec struct {
	Title     string
	Desc      string
	Group     string
	DocsHint  string
	TestLabel string
	Fields    []capField
	Raw       *PyObj // SPEC 原样（GET /{slug} 回它）
}

var (
	capSpecsOnce sync.Once
	capSpecs     map[string]*capSpec
)

func capSpecOf(slug string) *capSpec {
	capSpecsOnce.Do(func() {
		capSpecs = map[string]*capSpec{}
		for _, slug := range capabilityOrder {
			raw := capabilitySpecsJSON[slug]
			v, err := ParsePyJSON([]byte(raw))
			if err != nil {
				continue
			}
			obj, ok := v.(*PyObj)
			if !ok {
				continue
			}
			spec := &capSpec{Raw: obj, Group: "外部服务", TestLabel: "测试连接"}
			if s, ok := objStrOf(obj, "title"); ok {
				spec.Title = s
			}
			if s, ok := objStrOf(obj, "desc"); ok {
				spec.Desc = s
			}
			if s, ok := objStrOf(obj, "group"); ok {
				spec.Group = s
			}
			if s, ok := objStrOf(obj, "docs_hint"); ok {
				spec.DocsHint = s
			}
			if s, ok := objStrOf(obj, "test_label"); ok {
				spec.TestLabel = s
			}
			if fv, has := obj.Get("fields"); has {
				if arr, isArr := fv.([]any); isArr {
					for _, item := range arr {
						fo, isObj := item.(*PyObj)
						if !isObj {
							continue
						}
						f := capField{Type: "str"}
						f.Key, _ = objStrOf(fo, "key")
						f.Label, _ = objStrOf(fo, "label")
						if s, ok := objStrOf(fo, "type"); ok {
							f.Type = s
						}
						if dv, has := fo.Get("default"); has {
							f.Default = capDefaultStr(dv)
						}
						if rv, has := fo.Get("required"); has {
							f.Required, _ = rv.(bool)
						}
						if ov, has := fo.Get("options"); has {
							if oarr, isArr := ov.([]any); isArr {
								for _, o := range oarr {
									if s, isStr := o.(string); isStr {
										f.Options = append(f.Options, s)
									}
								}
							}
						}
						spec.Fields = append(spec.Fields, f)
					}
				}
			}
			capSpecs[slug] = spec
		}
	})
	return capSpecs[slug]
}

func objStrOf(o *PyObj, key string) (string, bool) {
	v, has := o.Get(key)
	if !has {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// capDefaultStr 对齐 _defaults_for 的 str(default)：
// None→""（调用方已处理缺省），bool→"True"/"False"，
// 数字→十进制，字符串原样。
func capDefaultStr(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case PyNum:
		return t.Raw
	}
	return fmt.Sprintf("%v", v)
}

func capFieldKeys(spec *capSpec) []string {
	keys := make([]string, len(spec.Fields))
	for i, f := range spec.Fields {
		keys[i] = f.Key
	}
	return keys
}

func capDefaults(spec *capSpec) map[string]string {
	out := map[string]string{}
	for _, f := range spec.Fields {
		out[f.Key] = f.Default
	}
	return out
}

// capRawValues 对齐 integrations.raw_values（store.read_values
// 一次取回，含密钥明文，仅内部用）。
func (s *Server) capRawValues(ctx context.Context, slug string) map[string]string {
	spec := capSpecOf(slug)
	return s.cfg.ReadValues(ctx, s.pool, capFieldKeys(spec), capDefaults(spec))
}

// capMaskValues 对齐 mask_values（字段序输出）。
func capMaskValues(spec *capSpec, values map[string]string) *PyObj {
	out := newPyObj()
	for _, f := range spec.Fields {
		v := values[f.Key]
		if f.Type == "secret" {
			if v != "" {
				out.Set(f.Key, "******")
			} else {
				out.Set(f.Key, "")
			}
		} else {
			out.Set(f.Key, v)
		}
	}
	return out
}

func capTruthyWord(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "on", "yes":
		return true
	}
	return false
}

// capIsEnabled 对齐 integrations.is_enabled（模块自定义优先）。
func capIsEnabled(slug string, values map[string]string) bool {
	switch slug {
	case "proxy":
		return strings.ToLower(values["proxy_enabled"]) == "true" &&
			strings.TrimSpace(values["proxy_host"]) != ""
	case "mail":
		return strings.ToLower(values["email_enabled"]) == "true" &&
			capIsConfigured(slug, values)
	case "telegram":
		return capIsConfigured(slug, values)
	case "geoip":
		return capIsConfigured(slug, values)
	}
	spec := capSpecOf(slug)
	for _, f := range spec.Fields {
		if strings.HasSuffix(f.Key, "_enabled") {
			return strings.ToLower(values[f.Key]) == "true"
		}
	}
	return true
}

// capIsConfigured 对齐 integrations.is_configured。
func capIsConfigured(slug string, values map[string]string) bool {
	switch slug {
	case "proxy":
		return strings.TrimSpace(values["proxy_host"]) != ""
	case "mail":
		cfg := values
		if mailProvider(cfg) == "seekli" {
			return strings.TrimSpace(cfg["seekli_api_key"]) != "" &&
				seekliMailboxID(cfg) > 0
		}
		return values["email_smtp_host"] != "" && values["email_smtp_user"] != ""
	case "telegram":
		return strings.TrimSpace(values["telegram_bot_token"]) != ""
	case "geoip":
		switch strings.ToLower(values["geoip_provider"]) {
		case "tencent":
			return values["geoip_tencent_key"] != ""
		case "mmdb":
			return values["geoip_mmdb_path"] != ""
		}
		return false
	case "branding":
		return strings.TrimSpace(values["site_name"]) != ""
	case "community":
		if communitySafeURL(values["landing_docs_url"]) != "" {
			return true
		}
		for slot := 1; slot <= 4; slot++ {
			if communitySafeURL(values[fmt.Sprintf("community_ch%d_url", slot)]) != "" {
				return true
			}
		}
		return false
	}
	spec := capSpecOf(slug)
	for _, f := range spec.Fields {
		if f.Required && strings.TrimSpace(values[f.Key]) == "" {
			return false
		}
	}
	return true
}

var capTestable = map[string]bool{
	"proxy": true, "mail": true, "telegram": true, "geoip": true,
}

// capCard 对齐 integrations._card。
func capCard(slug string, values map[string]string) *PyObj {
	spec := capSpecOf(slug)
	o := newPyObj()
	o.Set("slug", slug)
	o.Set("title", spec.Title)
	o.Set("desc", spec.Desc)
	o.Set("group", spec.Group)
	o.Set("docs_hint", spec.DocsHint)
	o.Set("enabled", capIsEnabled(slug, values))
	o.Set("configured", capIsConfigured(slug, values))
	o.Set("fields", capMaskValues(spec, values))
	o.Set("test_label", spec.TestLabel)
	o.Set("testable", capTestable[slug])
	return o
}

func (s *Server) capGet(ctx context.Context, slug string) *PyObj {
	spec := capSpecOf(slug)
	values := s.capRawValues(ctx, slug)
	out := newPyObj()
	out.Set("spec", spec.Raw)
	out.Set("item", capCard(slug, values))
	out.Set("values", capMaskValues(spec, values))
	return out
}

// capCoerce 对齐 integrations._coerce。
func capCoerce(f capField, raw any) string {
	switch f.Type {
	case "bool":
		if b, isBool := raw.(bool); isBool {
			if b {
				return "true"
			}
			return "false"
		}
		if capTruthyWord(pyStrOfAny(raw)) {
			return "true"
		}
		return "false"
	case "int":
		text := strings.TrimSpace(pyStrOfAny(raw))
		if text == "" {
			return "0"
		}
		if n, ok := parsePyIntBiz(text); ok {
			return strconv.FormatInt(n, 10)
		}
		def := f.Default
		if def == "" {
			def = "0"
		}
		if n, ok := parsePyIntBiz(def); ok {
			return strconv.FormatInt(n, 10)
		}
		return "0"
	case "select":
		text := pyStrOfAny(raw)
		text = strings.TrimSpace(text)
		for _, o := range f.Options {
			if text == o {
				return text
			}
		}
		return f.Default
	default:
		if raw == nil {
			return ""
		}
		return strings.TrimSpace(pyStrOfAny(raw))
	}
}

// pyStrOfAny 对齐 Python str() 对 JSON 标量的渲染。
func pyStrOfAny(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case PyNum:
		return t.Raw
	}
	return fmt.Sprintf("%v", v)
}

// parsePyIntBiz 见 adminusers2.go（同包共用）。

// ---- 能力端点 ----

func capSlugKnown(slug string) bool {
	for _, s := range capabilityOrder {
		if s == slug {
			return true
		}
	}
	return false
}

func (s *Server) hAdminCapabilitiesList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	// 一次 IN 查询取全部键（raw_values_many 口径）。
	allKeys := []string{}
	allDefaults := map[string]string{}
	for _, slug := range capabilityOrder {
		spec := capSpecOf(slug)
		allKeys = append(allKeys, capFieldKeys(spec)...)
		for k, v := range capDefaults(spec) {
			allDefaults[k] = v
		}
	}
	all := s.cfg.ReadValues(ctx, s.pool, allKeys, allDefaults)
	cards := []any{}
	for _, slug := range capabilityOrder {
		spec := capSpecOf(slug)
		values := map[string]string{}
		for _, k := range capFieldKeys(spec) {
			values[k] = all[k]
		}
		cards = append(cards, capCard(slug, values))
	}
	out := newPyObj()
	out.Set("capabilities", cards)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminCapabilityGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	slug := params["slug"]
	if !capSlugKnown(slug) {
		writeDetail(w, http.StatusNotFound, "未知能力："+slug)
		return
	}
	writeJSON(w, http.StatusOK, s.capGet(r.Context(), slug))
}

func (s *Server) hAdminCapabilitySave(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	slug := params["slug"]
	if !capSlugKnown(slug) {
		writeDetail(w, http.StatusNotFound, "未知能力："+slug)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		dictField("values", true),
	})
	if !ok2 {
		return
	}
	var valuesObj *PyObj
	if v := fields["values"]; v != nil {
		valuesObj, _ = v.(*PyObj)
	}
	ctx := r.Context()
	spec := capSpecOf(slug)
	fieldByKey := map[string]capField{}
	for _, f := range spec.Fields {
		fieldByKey[f.Key] = f
	}
	pending := map[string]string{}
	descriptions := map[string]string{}
	submittedKeys := []string{}
	if valuesObj != nil {
		submittedKeys = append(submittedKeys, valuesObj.Keys...)
		for _, key := range valuesObj.Keys {
			f, known := fieldByKey[key]
			if !known {
				continue
			}
			raw, _ := valuesObj.Get(key)
			if f.Type == "secret" && (raw == nil || pyStrOfAny(raw) == "******") {
				continue
			}
			pending[key] = capCoerce(f, raw)
			descriptions[key] = spec.Title + " · " + f.Label
		}
	}
	if len(pending) > 0 {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_capability_save_tx_begin_failed", "保存失败")
			return
		}
		defer tx.Rollback(ctx)
		if _, err := s.cfg.WriteValuesDesc(ctx, tx, pending, descriptions); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_capability_save_config_write_failed", "保存失败")
			return
		}
		if err := tx.Commit(ctx); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_capability_save_tx_commit_failed", "保存失败")
			return
		}
	}
	s.capApply(ctx, slug)
	// 审计在保存之后（Python 端点序：save → _audit → commit）。
	sortedKeys := append([]string{}, submittedKeys...)
	sort.Strings(sortedKeys)
	keyItems := make([]any, len(sortedKeys))
	for i, k := range sortedKeys {
		keyItems[i] = k
	}
	s.auditSync(ctx, admin.ID, "capability_update", "capability", nil,
		map[string]any{"slug": slug, "fields": keyItems}, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	getObj := s.capGet(ctx, slug)
	for _, k := range getObj.Keys {
		v, _ := getObj.Get(k)
		out.Set(k, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// capApply 对齐 integrations.apply_capability（失败只记日志）。
func (s *Server) capApply(ctx context.Context, slug string) {
	defer func() {
		if rec := recover(); rec != nil {
			s.log.Warn("capability apply panic", "slug", slug, "panic", rec)
		}
	}()
	switch slug {
	case "proxy":
		s.applyProxyEnv(ctx)
	case "mail", "telegram":
		s.notify.ReloadChannels(ctx)
	case "geoip":
		s.cfg.Invalidate()
		geoip.ResetCache()
	}
}

// buildProxyURL 对齐 proxy.build_proxy_url（热读现值）。
func (s *Server) buildProxyURL(ctx context.Context) string {
	read := func(key, def string) string {
		return strings.TrimSpace(s.cfg.GetString(ctx, key, def))
	}
	if strings.ToLower(read("proxy_enabled", "false")) != "true" {
		return ""
	}
	host := read("proxy_host", "")
	if host == "" {
		return ""
	}
	scheme := read("proxy_scheme", "http")
	if scheme == "" {
		scheme = "http"
	}
	portRaw := read("proxy_port", "0")
	if portRaw == "" {
		portRaw = "0"
	}
	defaultPorts := map[string]int64{"http": 8080, "https": 443, "socks5": 1080, "socks5h": 1080}
	portNum := defaultPorts[scheme]
	if n, ok := parsePyIntBiz(portRaw); ok {
		if n != 0 {
			portNum = n
		}
	}
	user := read("proxy_username", "")
	passwd := read("proxy_password", "")
	auth := ""
	if user != "" {
		if passwd != "" {
			auth = url.QueryEscape(user) + ":" + url.QueryEscape(passwd) + "@"
		} else {
			auth = url.QueryEscape(user) + "@"
		}
	}
	return fmt.Sprintf("%s://%s%s:%d", scheme, auth, host, portNum)
}

func (s *Server) applyProxyEnv(ctx context.Context) {
	u := s.buildProxyURL(ctx)
	noProxy := strings.TrimSpace(s.cfg.GetString(ctx, "proxy_no_proxy", "localhost,127.0.0.1"))
	if u != "" {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
			os.Setenv(k, u)
		}
		os.Setenv("NO_PROXY", noProxy)
		os.Setenv("no_proxy", noProxy)
	} else {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "NO_PROXY", "no_proxy"} {
			os.Unsetenv(k)
		}
	}
}

// parsePyIntBiz 对齐 Python int(str)：全串严格解析（首尾空白
// 可、单下划线只许夹在数字之间、可带正负号）。
var pyIntRe = regexp.MustCompile(`^[+-]?[0-9](_?[0-9])*$`)

func parsePyIntBiz(s string) (int64, bool) {
	t := strings.TrimSpace(s)
	if !pyIntRe.MatchString(t) {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(t, "_", ""), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// ---- 能力测试 ----

func (s *Server) hAdminCapabilityTest(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	slug := params["slug"]
	if !capSlugKnown(slug) {
		writeDetail(w, http.StatusNotFound, "未知能力："+slug)
		return
	}
	// payload: dict = Body(default={})：空 body 合法。
	payload := newPyObj()
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if len(raw) > 0 {
		v, jerr := ParsePyJSON(raw)
		if jerr != nil {
			validationError(w, "json_invalid", []any{"body", jerr.Pos},
				"JSON decode error", newPyObj(), jerr.Msg)
			return
		}
		obj, isObj := v.(*PyObj)
		if !isObj {
			validationError(w, "dict_type", []any{"body"},
				"Input should be a valid dictionary", v, "")
			return
		}
		payload = obj
	}
	ctx := r.Context()
	result := s.capTest(ctx, slug, payload)
	okVal, _ := result.Get("ok")
	okBool, _ := okVal.(bool)
	s.auditSync(ctx, admin.ID, "capability_test", "capability", nil,
		map[string]any{"slug": slug, "ok": okBool}, clientIP(r))
	writeJSON(w, http.StatusOK, result)
}

// capTest 对齐 integrations.test_capability 的分发与兜底。
func (s *Server) capTest(ctx context.Context, slug string, payload *PyObj) (out *PyObj) {
	out = newPyObj()
	defer func() {
		if rec := recover(); rec != nil {
			o := newPyObj()
			o.Set("ok", false)
			o.Set("message", fmt.Sprintf("panic: %v", rec))
			out = o
		}
	}()
	if !capTestable[slug] {
		out.Set("ok", false)
		out.Set("message", "该能力不支持测试")
		return out
	}
	switch slug {
	case "proxy":
		return s.capTestProxy(ctx, payload)
	case "mail":
		return s.capTestMail(ctx, payload)
	case "telegram":
		return s.capTestTelegram(ctx, payload)
	case "geoip":
		return s.capTestGeoip(ctx, payload)
	}
	out.Set("ok", false)
	out.Set("message", "该能力不支持测试")
	return out
}

func capTestResult(ok bool, message string, detail *PyObj) *PyObj {
	o := newPyObj()
	o.Set("ok", ok)
	o.Set("message", message)
	if detail != nil {
		o.Set("detail", detail)
	}
	return o
}

// payloadStr 见 admincover.go（同包共用）。

func proxyMaskedURL(u string) string {
	i := strings.Index(u, "@")
	if i < 0 {
		return u
	}
	j := strings.Index(u, "://")
	if j < 0 || i < j {
		return u
	}
	return u[:j+3] + "******@" + u[i+1:]
}

func (s *Server) capTestProxy(ctx context.Context, payload *PyObj) *PyObj {
	u := s.buildProxyURL(ctx)
	target := strings.TrimSpace(payloadStr(payload, "target"))
	if target == "" {
		target = "https://www.gstatic.com/generate_204"
	}
	detail := newPyObj()
	detail.Set("target", target)
	if u == "" {
		return capTestResult(false, "未启用代理或未填代理地址（保存后再测）", detail)
	}
	proxyURL, err := url.Parse(u)
	if err != nil {
		d2 := newPyObj()
		d2.Set("proxy", proxyMaskedURL(u))
		d2.Set("target", target)
		return capTestResult(false, fmt.Sprintf("走代理失败：ValueError: %v", err), d2)
	}
	client := &http.Client{
		Timeout:   8 * time.Second,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		d2 := newPyObj()
		d2.Set("proxy", proxyMaskedURL(u))
		d2.Set("target", target)
		return capTestResult(false, fmt.Sprintf("走代理失败：ValueError: %v", err), d2)
	}
	resp, err := client.Do(req)
	if err != nil {
		d2 := newPyObj()
		d2.Set("proxy", proxyMaskedURL(u))
		d2.Set("target", target)
		// Python 侧是 httpx 异常类型名，跨运行时不可逐字对齐（DV）。
		return capTestResult(false, fmt.Sprintf("走代理失败：%T: %v", err, err), d2)
	}
	defer resp.Body.Close()
	ok := resp.StatusCode < 400
	msg := fmt.Sprintf("代理连上了，但目标返回 HTTP %d", resp.StatusCode)
	if ok {
		msg = fmt.Sprintf("代理可用：HTTP %d（%s）", resp.StatusCode, target)
	}
	d2 := newPyObj()
	d2.Set("proxy", proxyMaskedURL(u))
	d2.Set("target", target)
	d2.Set("status", int64(resp.StatusCode))
	return capTestResult(ok, msg, d2)
}

func (s *Server) capTestMail(ctx context.Context, payload *PyObj) *PyObj {
	cfg := s.loadMailConfig(ctx)
	ch := s.buildMailChannel(ctx)
	if ch == nil {
		if mailProvider(cfg) == "seekli" {
			return capTestResult(false, "邮件渠道未启用或 seek.li 配置不全（先保存再测）", nil)
		}
		return capTestResult(false, "邮件渠道未启用或缺少 SMTP 服务器 / 账号（先保存再测）", nil)
	}
	if _, isSeekli := ch.(*seekliChannel); isSeekli {
		return s.capTestMailSeekli(ctx, cfg, ch, payload)
	}
	to := strings.TrimSpace(payloadStr(payload, "to"))
	if to == "" {
		to = strings.TrimSpace(cfg["email_from_email"])
	}
	if to == "" {
		to = strings.TrimSpace(cfg["email_smtp_user"])
	}
	if to == "" {
		return capTestResult(false, "请填写收件地址", nil)
	}
	ok, errText := ch.deliver(ctx, to, "测试邮件 · 邮件与模板",
		"这是一封来自后台「系统设置 → 邮件与模板」的测试邮件。\n收到它说明 SMTP 配置可用，站内通知会同时投递到这个邮箱。")
	detail := newPyObj()
	detail.Set("to", to)
	if ok {
		return capTestResult(true, "已投递到 "+to, detail)
	}
	return capTestResult(false, "投递失败："+errText, detail)
}

func (s *Server) capTestMailSeekli(ctx context.Context, cfg map[string]string, ch mailChannel, payload *PyObj) *PyObj {
	to := strings.TrimSpace(payloadStr(payload, "to"))
	if to != "" {
		ok, errText := ch.deliver(ctx, to, "测试邮件 · 邮件与模板",
			"这是一封来自后台「系统设置 → 邮件与模板」的测试邮件。\n收到它说明 seek.li 发信配置可用，站内通知会同时投递到这个邮箱。")
		detail := newPyObj()
		detail.Set("to", to)
		if ok {
			return capTestResult(true, "已投递到 "+to, detail)
		}
		return capTestResult(false, "投递失败："+errText, detail)
	}
	mailboxID := seekliMailboxID(cfg)
	sch := &notify.SeekLiMailChannel{
		APIKey:    strings.TrimSpace(cfg["seekli_api_key"]),
		MailboxID: mailboxID,
		Base:      s.notify.SeekLiBase,
	}
	okList, result := sch.ListMailboxes(ctx)
	if !okList {
		errStr, _ := result.(string)
		return capTestResult(false, "API Key 验证未通过："+errStr+
			"（若 key 只有 mail:send 权限，请填收件地址直接发一封测试邮件验证）", nil)
	}
	boxes, _ := result.([]any)
	for _, item := range boxes {
		m, _ := item.(map[string]any)
		if m == nil {
			continue
		}
		idVal, _ := m["id"].(float64)
		if int64(idVal) != mailboxID {
			continue
		}
		address, _ := m["address"].(string)
		detail := newPyObj()
		detail.Set("mailbox_id", mailboxID)
		if disabled, _ := m["sendDisabled"].(bool); disabled {
			return capTestResult(false, fmt.Sprintf("发件邮箱 %s 已被禁止发信", address), detail)
		}
		detail.Set("address", address)
		return capTestResult(true,
			fmt.Sprintf("API Key 有效，发件邮箱 %s（ID %d）可发信", address, mailboxID), detail)
	}
	detail := newPyObj()
	detail.Set("mailbox_id", mailboxID)
	return capTestResult(false,
		fmt.Sprintf("配置的发件邮箱 ID %d 不在账号邮箱列表里", mailboxID), detail)
}

func (s *Server) capTestTelegram(ctx context.Context, payload *PyObj) *PyObj {
	tok := strings.TrimSpace(s.cfg.GetString(ctx, "telegram_bot_token", ""))

	if tok == "" {
		return capTestResult(false, "未填 Bot Token（保存后再测）", nil)
	}
	apiBase := "https://api.telegram.org"
	// 对拍/测试可覆盖（与 tgbot.APIBase 同源的环境口径）。
	if v := os.Getenv("TG_API_BASE"); v != "" {
		apiBase = strings.TrimRight(v, "/")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
		apiBase+"/bot"+tok+"/getMe", nil)
	if err != nil {
		return capTestResult(false, httpx.RedactBotToken(fmt.Sprintf("Telegram 不可达：ValueError: %v", err)), nil)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// Python 侧是 httpx 异常类型名，跨运行时不可逐字对齐（DV）。
		// 文案先脱敏（L-069）：网络错误原样含 token URL，该 message
		// 经管理端 API 返回给管理员。
		return capTestResult(false, httpx.RedactBotToken(fmt.Sprintf("Telegram 不可达：%T: %v", err, err)), nil)
	}
	defer resp.Body.Close()
	body := newPyObj()
	if resp.StatusCode == 200 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if v, jerr := ParsePyJSON(raw); jerr == nil {
			if o, isObj := v.(*PyObj); isObj {
				body = o
			}
		}
	}
	okVal, _ := body.Get("ok")
	if ok, _ := okVal.(bool); !ok {
		desc := ""
		if dv, has := body.Get("description"); has {
			desc, _ = dv.(string)
		}
		if desc == "" {
			desc = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return capTestResult(false, "Token 无效："+desc, nil)
	}
	resultVal, _ := body.Get("result")
	resultObj, _ := resultVal.(*PyObj)
	username, firstName := "", ""
	var idVal any
	if resultObj != nil {
		username, _ = objStrOf(resultObj, "username")
		firstName, _ = objStrOf(resultObj, "first_name")
		idVal, _ = resultObj.Get("id")
	}
	if firstName == "" {
		firstName = "Bot"
	}
	detail := newPyObj()
	if resultObj != nil {
		if uv, has := resultObj.Get("username"); has {
			detail.Set("username", uv)
		} else {
			detail.Set("username", nil)
		}
	} else {
		detail.Set("username", nil)
	}
	detail.Set("id", idVal)
	msg := fmt.Sprintf("Token 有效：@%s（%s）",
		strings.TrimLeft(username, "@"), firstName)
	return capTestResult(true, msg, detail)
}

// geoipLookupFresh 对齐 lookup(use_cache=False)：不读不写缓存。
func (s *Server) geoipLookupFresh(ctx context.Context, ip string) geoipResult {
	return geoip.LookupFresh(ctx, s.cfg, ip)
}

func (s *Server) capTestGeoip(ctx context.Context, payload *PyObj) *PyObj {
	ip := strings.TrimSpace(payloadStr(payload, "ip"))
	if ip == "" {
		ip = "8.8.8.8"
	}
	res := s.geoipLookupFresh(ctx, ip)
	if !res.OK {
		msg := res.Message
		if msg == "" {
			msg = "查询失败"
		}
		detail := newPyObj()
		detail.Set("ip", ip)
		return capTestResult(false, msg, detail)
	}
	msg := fmt.Sprintf("%s → %s", ip, res.Region)
	if res.ISP != "" {
		msg += fmt.Sprintf("（%s）", res.ISP)
	}
	detail := newPyObj()
	detail.Set("ip", ip)
	detail.Set("source", res.Source)
	if res.Detail != nil {
		detail.Set("raw", res.Detail)
	} else {
		detail.Set("raw", nil)
	}
	return capTestResult(true, msg, detail)
}

// ---- branding / community 公开信息（G3 共用） ----

var themeColorRe = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)

func (s *Server) brandingPublicInfo(ctx context.Context) *PyObj {
	values := s.capRawValues(ctx, "branding")
	name := strings.TrimSpace(values["site_name"])
	if name == "" {
		name = "Aetrix"
	}
	logo := strings.TrimSpace(values["site_logo_url"])
	if logo != "" && !strings.HasPrefix(logo, "/") &&
		!strings.HasPrefix(logo, "http://") && !strings.HasPrefix(logo, "https://") {
		logo = ""
	}
	color := strings.TrimSpace(values["site_theme_color"])
	if !themeColorRe.MatchString(color) {
		color = "#22d3ee"
	}
	seoTitle := strings.TrimSpace(values["site_seo_title"])
	if seoTitle == "" {
		seoTitle = name + " - 影音媒体服务平台"
	}
	out := newPyObj()
	out.Set("site_name", name)
	out.Set("logo_url", logo)
	out.Set("theme_color", color)
	out.Set("seo_title", seoTitle)
	out.Set("seo_description", strings.TrimSpace(values["site_seo_description"]))
	out.Set("seo_keywords", strings.TrimSpace(values["site_seo_keywords"]))
	return out
}

func communitySafeURL(raw string) string {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") {
		return text
	}
	return ""
}

var communityIcons = map[string]bool{
	"bell": true, "users": true, "bot": true,
	"message": true, "send": true, "globe": true,
}

func (s *Server) communityPublicInfo(ctx context.Context) *PyObj {
	values := s.capRawValues(ctx, "community")
	channels := []any{}
	for slot := 1; slot <= 4; slot++ {
		prefix := fmt.Sprintf("community_ch%d", slot)
		if !capTruthyWord(values[prefix+"_enabled"]) {
			continue
		}
		u := communitySafeURL(values[prefix+"_url"])
		if u == "" {
			continue
		}
		icon := strings.TrimSpace(values[prefix+"_icon"])
		if !communityIcons[icon] {
			icon = "message"
		}
		ch := newPyObj()
		ch.Set("title", strings.TrimSpace(values[prefix+"_title"]))
		ch.Set("subtitle", strings.TrimSpace(values[prefix+"_subtitle"]))
		ch.Set("url", u)
		ch.Set("icon", icon)
		channels = append(channels, ch)
	}
	out := newPyObj()
	out.Set("docs_url", communitySafeURL(values["landing_docs_url"]))
	out.Set("channels", channels)
	return out
}

// ---- bizcfg.Obj → PyObj 转换 ----

func bizcfgObjToPy(o *bizcfg.Obj) *PyObj {
	if o == nil {
		return newPyObj()
	}
	v, err := ParsePyJSON([]byte(o.Dump()))
	if err != nil {
		return newPyObj()
	}
	if obj, ok := v.(*PyObj); ok {
		return obj
	}
	return newPyObj()
}

func bizcfgAnyToPy(v any) any {
	switch t := v.(type) {
	case *bizcfg.Obj:
		return bizcfgObjToPy(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = bizcfgAnyToPy(e)
		}
		return out
	}
	return v
}

// ---- 落地页文案（admin_landing） ----

func (s *Server) landingRaw(ctx context.Context) string {
	vals := s.cfg.ReadValues(ctx, s.pool,
		[]string{"landing_content"}, map[string]string{"landing_content": ""})
	return vals["landing_content"]
}

func (s *Server) landingReadConfig(ctx context.Context) *PyObj {
	raw := s.landingRaw(ctx)
	if strings.TrimSpace(raw) != "" {
		if v, err := bizcfg.ParseOrderedJSON(raw); err == nil {
			if coerced, cerr := bizcfg.CoerceLanding(v, false); cerr == nil && coerced != nil {
				return bizcfgObjToPy(coerced)
			}
		}
		s.log.Warn("landing_content 存量值不可用，已回落默认文案")
	}
	return bizcfgObjToPy(bizcfg.LandingDefault())
}

func (s *Server) landingResponse(ctx context.Context) *PyObj {
	out := newPyObj()
	out.Set("config", s.landingReadConfig(ctx))
	out.Set("has_custom", strings.TrimSpace(s.landingRaw(ctx)) != "")
	return out
}

func (s *Server) hAdminLandingGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, s.landingResponse(r.Context()))
}

// landingModelDump 对齐 LandingContentRequest.model_dump()
// （缺省补齐、额外键忽略）。
func landingModelDump(body *PyObj) (*PyObj, bool) {
	section := func(key string) (*PyObj, bool) {
		v, has := body.Get(key)
		if !has || v == nil {
			return newPyObj(), true
		}
		o, ok := v.(*PyObj)
		return o, ok
	}
	strOf := func(o *PyObj, key string) (string, bool) {
		v, has := o.Get(key)
		if !has || v == nil {
			return "", true
		}
		s, ok := v.(string)
		return s, ok
	}
	strList := func(o *PyObj, key string) ([]any, bool) {
		v, has := o.Get(key)
		if !has || v == nil {
			return []any{}, true
		}
		arr, ok := v.([]any)
		if !ok {
			return nil, false
		}
		out := []any{}
		for _, e := range arr {
			s, isStr := e.(string)
			if !isStr {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	out := newPyObj()
	// hero
	hero, ok := section("hero")
	if !ok {
		return nil, false
	}
	heroOut := newPyObj()
	if v, ok2 := strList(hero, "title_lines"); ok2 {
		heroOut.Set("title_lines", v)
	} else {
		return nil, false
	}
	if v, ok2 := strList(hero, "subs"); ok2 {
		heroOut.Set("subs", v)
	} else {
		return nil, false
	}
	if v, ok2 := strOf(hero, "scroll_hint"); ok2 {
		heroOut.Set("scroll_hint", v)
	} else {
		return nil, false
	}
	specs := []any{}
	if sv, has := hero.Get("specs"); has && sv != nil {
		arr, isArr := sv.([]any)
		if !isArr {
			return nil, false
		}
		for _, e := range arr {
			eo, isObj := e.(*PyObj)
			if !isObj {
				return nil, false
			}
			so := newPyObj()
			val, okv := strOf(eo, "value")
			sub, oks := strOf(eo, "sub")
			if !okv || !oks {
				return nil, false
			}
			so.Set("value", val)
			so.Set("sub", sub)
			specs = append(specs, so)
		}
	}
	heroOut.Set("specs", specs)
	out.Set("hero", heroOut)
	// partners
	partners, ok := section("partners")
	if !ok {
		return nil, false
	}
	pOut := newPyObj()
	if v, ok2 := strOf(partners, "eyebrow"); ok2 {
		pOut.Set("eyebrow", v)
	} else {
		return nil, false
	}
	if v, ok2 := strList(partners, "names"); ok2 {
		pOut.Set("names", v)
	} else {
		return nil, false
	}
	out.Set("partners", pOut)
	// devices
	devices, ok := section("devices")
	if !ok {
		return nil, false
	}
	dOut := newPyObj()
	for _, k := range []string{"eyebrow", "sub"} {
		if v, ok2 := strOf(devices, k); ok2 {
			dOut.Set(k, v)
		} else {
			return nil, false
		}
	}
	for _, k := range []string{"title_lines", "marquee_clients", "marquee_specs"} {
		if v, ok2 := strList(devices, k); ok2 {
			dOut.Set(k, v)
		} else {
			return nil, false
		}
	}
	// devices 键序对齐模型定义：eyebrow, title_lines, sub,
	// marquee_clients, marquee_specs —— 上面 Set 顺序不同，重排。
	dOrdered := newPyObj()
	dOrdered.Set("eyebrow", mustGet(dOut, "eyebrow"))
	dOrdered.Set("title_lines", mustGet(dOut, "title_lines"))
	dOrdered.Set("sub", mustGet(dOut, "sub"))
	dOrdered.Set("marquee_clients", mustGet(dOut, "marquee_clients"))
	dOrdered.Set("marquee_specs", mustGet(dOut, "marquee_specs"))
	out.Set("devices", dOrdered)
	// showcase
	showcase, ok := section("showcase")
	if !ok {
		return nil, false
	}
	block := func(key string) (*PyObj, bool) {
		v, has := showcase.Get(key)
		if !has || v == nil {
			bo := newPyObj()
			bo.Set("eyebrow", "")
			bo.Set("title", "")
			bo.Set("sub", "")
			return bo, true
		}
		bo, isObj := v.(*PyObj)
		if !isObj {
			return nil, false
		}
		out2 := newPyObj()
		for _, k := range []string{"eyebrow", "title", "sub"} {
			sv, ok3 := strOf(bo, k)
			if !ok3 {
				return nil, false
			}
			out2.Set(k, sv)
		}
		return out2, true
	}
	scOut := newPyObj()
	if v, ok2 := block("cinema"); ok2 {
		scOut.Set("cinema", v)
	} else {
		return nil, false
	}
	if v, ok2 := block("audio"); ok2 {
		scOut.Set("audio", v)
	} else {
		return nil, false
	}
	out.Set("showcase", scOut)
	// essentials
	ess, ok := section("essentials")
	if !ok {
		return nil, false
	}
	eOut := newPyObj()
	for _, k := range []string{"eyebrow", "title", "sub"} {
		if v, ok2 := strOf(ess, k); ok2 {
			eOut.Set(k, v)
		} else {
			return nil, false
		}
	}
	cards := []any{}
	if cv, has := ess.Get("cards"); has && cv != nil {
		arr, isArr := cv.([]any)
		if !isArr {
			return nil, false
		}
		for _, e := range arr {
			co, isObj := e.(*PyObj)
			if !isObj {
				return nil, false
			}
			card := newPyObj()
			for _, k := range []string{"eyebrow", "desc"} {
				sv, ok3 := strOf(co, k)
				if !ok3 {
					return nil, false
				}
				card.Set(k, sv)
			}
			// 键序：eyebrow, title_lines, desc, chips, points。
			cardOrdered := newPyObj()
			cardOrdered.Set("eyebrow", mustGet(card, "eyebrow"))
			if v, ok3 := strList(co, "title_lines"); ok3 {
				cardOrdered.Set("title_lines", v)
			} else {
				return nil, false
			}
			cardOrdered.Set("desc", mustGet(card, "desc"))
			if v, ok3 := strList(co, "chips"); ok3 {
				cardOrdered.Set("chips", v)
			} else {
				return nil, false
			}
			points := []any{}
			if pv, has2 := co.Get("points"); has2 && pv != nil {
				parr, isArr2 := pv.([]any)
				if !isArr2 {
					return nil, false
				}
				for _, pe := range parr {
					po, isObj2 := pe.(*PyObj)
					if !isObj2 {
						return nil, false
					}
					point := newPyObj()
					for _, k := range []string{"title", "text"} {
						sv, ok4 := strOf(po, k)
						if !ok4 {
							return nil, false
						}
						point.Set(k, sv)
					}
					points = append(points, point)
				}
			}
			cardOrdered.Set("points", points)
			cards = append(cards, cardOrdered)
		}
	}
	eOut.Set("cards", cards)
	out.Set("essentials", eOut)
	return out, true
}

func mustGet(o *PyObj, key string) any {
	v, _ := o.Get(key)
	return v
}

func (s *Server) hAdminLandingPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	dump, okDump := landingModelDump(body)
	if !okDump {
		validationError(w, "dict_type", []any{"body"},
			"Input should be a valid dictionary", body, "")
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_landing_put_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	_, err = s.cfg.SaveConfig(ctx, tx, "landing",
		[]bizcfg.KeyValue{{Key: "landing_content", Value: dumpPyJSON(dump)}}, nil)
	if err != nil {
		var ve *bizcfg.ValueError
		if errors.As(err, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_landing_put_save_config_failed", "保存失败")
		return
	}
	subs := pyListLen(dump, "hero", "subs")
	partners := pyListLen(dump, "partners", "names")
	cards := pyListLen(dump, "essentials", "cards")
	details := newPyObj()
	details.Set("subs", int64(subs))
	details.Set("partners", int64(partners))
	details.Set("cards", int64(cards))
	tt := "system_config"
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "landing_content_update",
		&tt, nil, details, &ip); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_landing_put_audit_write_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_landing_put_tx_commit_failed", "保存失败")
		return
	}
	writeJSON(w, http.StatusOK, s.landingResponse(ctx))
}

func pyListLen(root *PyObj, path ...string) int {
	cur := any(root)
	for _, p := range path {
		o, isObj := cur.(*PyObj)
		if !isObj {
			return 0
		}
		v, has := o.Get(p)
		if !has {
			return 0
		}
		cur = v
	}
	if arr, isArr := cur.([]any); isArr {
		return len(arr)
	}
	return 0
}

func (s *Server) hAdminLandingDelete(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_landing_delete_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	_, err = s.cfg.SaveConfig(ctx, tx, "landing",
		[]bizcfg.KeyValue{{Key: "landing_content", Value: ""}}, nil)
	if err != nil {
		var ve *bizcfg.ValueError
		if errors.As(err, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_landing_delete_save_config_failed", "保存失败")
		return
	}
	tt := "system_config"
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "landing_content_reset",
		&tt, nil, newPyObj(), &ip); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_landing_delete_audit_write_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_landing_delete_tx_commit_failed", "保存失败")
		return
	}
	writeJSON(w, http.StatusOK, s.landingResponse(ctx))
}

// ---- 官网菜单抽屉（admin_site_drawer） ----

func (s *Server) drawerRaw(ctx context.Context) string {
	vals := s.cfg.ReadValues(ctx, s.pool,
		[]string{"site_drawer_config"}, map[string]string{"site_drawer_config": ""})
	return vals["site_drawer_config"]
}

// drawerDefaultConfig 对齐 site_drawer.default_config（回落
// community 现值）。
func (s *Server) drawerDefaultConfig(ctx context.Context) *bizcfg.Obj {
	nav := []any{}
	nav = append(nav, drawerItemObj("home", "首页", "/", false, true))
	nav = append(nav, drawerItemObj("tag", "定价", "/pricing", false, true))
	channels := []any{}
	legacy := s.communityPublicInfo(ctx)
	if docsURL, _ := legacy.Get("docs_url"); docsURL != nil {
		if ds, isStr := docsURL.(string); isStr && ds != "" {
			nav = append(nav, drawerItemObj("book", "文档", ds, true, true))
		}
	}
	if chVal, has := legacy.Get("channels"); has {
		if arr, isArr := chVal.([]any); isArr {
			for _, e := range arr {
				eo, isObj := e.(*PyObj)
				if !isObj {
					continue
				}
				icon, _ := objStrOf(eo, "icon")
				if icon == "" {
					icon = "message"
				}
				title, _ := objStrOf(eo, "title")
				subtitle, _ := objStrOf(eo, "subtitle")
				u, _ := objStrOf(eo, "url")
				ch := bizcfg.NewObj()
				ch.Set("icon", icon)
				ch.Set("title", title)
				ch.Set("subtitle", subtitle)
				ch.Set("url", u)
				ch.Set("enabled", true)
				channels = append(channels, ch)
			}
		}
	}
	out := bizcfg.NewObj()
	out.Set("nav_items", nav)
	out.Set("channels_title", "社区渠道")
	out.Set("channels", channels)
	cta := bizcfg.NewObj()
	cta.Set("label", "进入后台")
	cta.Set("url", "")
	cta.Set("enabled", true)
	out.Set("cta", cta)
	return out
}

func drawerItemObj(icon, label, u string, external, enabled bool) *bizcfg.Obj {
	o := bizcfg.NewObj()
	o.Set("icon", icon)
	o.Set("label", label)
	o.Set("url", u)
	o.Set("external", external)
	o.Set("enabled", enabled)
	return o
}

func (s *Server) drawerReadConfig(ctx context.Context) *bizcfg.Obj {
	raw := s.drawerRaw(ctx)
	if strings.TrimSpace(raw) != "" {
		if v, err := bizcfg.ParseOrderedJSON(raw); err == nil {
			if coerced, cerr := bizcfg.CoerceSiteDrawer(v, false); cerr == nil && coerced != nil {
				return coerced
			}
		}
		s.log.Warn("site_drawer_config 存量值不可用，已回落默认")
	}
	return s.drawerDefaultConfig(ctx)
}

func (s *Server) drawerResponse(ctx context.Context) *PyObj {
	out := newPyObj()
	out.Set("config", bizcfgObjToPy(s.drawerReadConfig(ctx)))
	icons := []any{}
	for _, ic := range bizcfg.SiteDrawerIcons {
		icons = append(icons, ic)
	}
	out.Set("icon_options", icons)
	return out
}

func (s *Server) hAdminDrawerGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, s.drawerResponse(r.Context()))
}

// drawerModelDump 对齐 SiteDrawerConfigRequest.model_dump()。
func drawerModelDump(body *PyObj) (*PyObj, bool) {
	out := newPyObj()
	navItems := []any{}
	if nv, has := body.Get("nav_items"); has && nv != nil {
		arr, isArr := nv.([]any)
		if !isArr {
			return nil, false
		}
		for _, e := range arr {
			eo, isObj := e.(*PyObj)
			if !isObj {
				return nil, false
			}
			item := newPyObj()
			icon := "home"
			if v, has2 := eo.Get("icon"); has2 && v != nil {
				sv, isStr := v.(string)
				if !isStr {
					return nil, false
				}
				icon = sv
			}
			item.Set("icon", icon)
			for _, k := range []string{"label", "url"} {
				sv := ""
				if v, has2 := eo.Get(k); has2 && v != nil {
					s2, isStr := v.(string)
					if !isStr {
						return nil, false
					}
					sv = s2
				}
				item.Set(k, sv)
			}
			for _, k := range []string{"external", "enabled"} {
				bv := k == "enabled"
				if v, has2 := eo.Get(k); has2 && v != nil {
					b2, isBool := v.(bool)
					if !isBool {
						return nil, false
					}
					bv = b2
				}
				item.Set(k, bv)
			}
			navItems = append(navItems, item)
		}
	}
	out.Set("nav_items", navItems)
	title := "社区渠道"
	if v, has := body.Get("channels_title"); has && v != nil {
		sv, isStr := v.(string)
		if !isStr {
			return nil, false
		}
		title = sv
	}
	out.Set("channels_title", title)
	channels := []any{}
	if cv, has := body.Get("channels"); has && cv != nil {
		arr, isArr := cv.([]any)
		if !isArr {
			return nil, false
		}
		for _, e := range arr {
			eo, isObj := e.(*PyObj)
			if !isObj {
				return nil, false
			}
			ch := newPyObj()
			icon := "message"
			if v, has2 := eo.Get("icon"); has2 && v != nil {
				sv, isStr := v.(string)
				if !isStr {
					return nil, false
				}
				icon = sv
			}
			ch.Set("icon", icon)
			for _, k := range []string{"title", "subtitle", "url"} {
				sv := ""
				if v, has2 := eo.Get(k); has2 && v != nil {
					s2, isStr := v.(string)
					if !isStr {
						return nil, false
					}
					sv = s2
				}
				ch.Set(k, sv)
			}
			enabled := true
			if v, has2 := eo.Get("enabled"); has2 && v != nil {
				b2, isBool := v.(bool)
				if !isBool {
					return nil, false
				}
				enabled = b2
			}
			ch.Set("enabled", enabled)
			channels = append(channels, ch)
		}
	}
	out.Set("channels", channels)
	cta := newPyObj()
	cta.Set("label", "进入后台")
	cta.Set("url", "")
	cta.Set("enabled", true)
	if cv, has := body.Get("cta"); has && cv != nil {
		co, isObj := cv.(*PyObj)
		if !isObj {
			return nil, false
		}
		if v, has2 := co.Get("label"); has2 && v != nil {
			sv, isStr := v.(string)
			if !isStr {
				return nil, false
			}
			cta.Set("label", sv)
		}
		if v, has2 := co.Get("url"); has2 && v != nil {
			sv, isStr := v.(string)
			if !isStr {
				return nil, false
			}
			cta.Set("url", sv)
		}
		if v, has2 := co.Get("enabled"); has2 && v != nil {
			b2, isBool := v.(bool)
			if !isBool {
				return nil, false
			}
			cta.Set("enabled", b2)
		}
	}
	out.Set("cta", cta)
	return out, true
}

func (s *Server) hAdminDrawerPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	dump, okDump := drawerModelDump(body)
	if !okDump {
		validationError(w, "dict_type", []any{"body"},
			"Input should be a valid dictionary", body, "")
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_drawer_put_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	_, err = s.cfg.SaveConfig(ctx, tx, "site_drawer",
		[]bizcfg.KeyValue{{Key: "site_drawer_config", Value: dumpPyJSON(dump)}}, nil)
	if err != nil {
		var ve *bizcfg.ValueError
		if errors.As(err, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_drawer_put_save_config_failed", "保存失败")
		return
	}
	details := newPyObj()
	details.Set("nav_items", int64(pyListLen(dump, "nav_items")))
	details.Set("channels", int64(pyListLen(dump, "channels")))
	ctaEnabled := false
	if cv, has := dump.Get("cta"); has {
		if co, isObj := cv.(*PyObj); isObj {
			if ev, has2 := co.Get("enabled"); has2 {
				ctaEnabled, _ = ev.(bool)
			}
		}
	}
	details.Set("cta_enabled", ctaEnabled)
	tt := "system_config"
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "site_drawer_config_update",
		&tt, nil, details, &ip); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_drawer_put_audit_write_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_drawer_put_tx_commit_failed", "保存失败")
		return
	}
	writeJSON(w, http.StatusOK, s.drawerResponse(ctx))
}

// drawerPublicInfo 对齐 site_drawer.public_info（G3 用）。
func (s *Server) drawerPublicInfo(ctx context.Context) *PyObj {
	cfg := s.drawerReadConfig(ctx)
	out := newPyObj()
	navItems := []any{}
	if nv := cfg.Get("nav_items"); nv != nil {
		if arr, isArr := nv.([]any); isArr {
			for _, e := range arr {
				eo, isObj := e.(*bizcfg.Obj)
				if !isObj {
					continue
				}
				u, _ := eo.Get("url").(string)
				enabled, _ := eo.Get("enabled").(bool)
				if !enabled || u == "" {
					continue
				}
				if !bizcfg.SiteDrawerURLOK(u, true) {
					continue
				}
				external, _ := eo.Get("external").(bool)
				if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
					external = true
				}
				item := newPyObj()
				icon, _ := eo.Get("icon").(string)
				label, _ := eo.Get("label").(string)
				item.Set("icon", icon)
				item.Set("label", label)
				item.Set("url", u)
				item.Set("external", external)
				navItems = append(navItems, item)
			}
		}
	}
	out.Set("nav_items", navItems)
	title, _ := cfg.Get("channels_title").(string)
	out.Set("channels_title", title)
	channels := []any{}
	if cv := cfg.Get("channels"); cv != nil {
		if arr, isArr := cv.([]any); isArr {
			for _, e := range arr {
				eo, isObj := e.(*bizcfg.Obj)
				if !isObj {
					continue
				}
				u, _ := eo.Get("url").(string)
				enabled, _ := eo.Get("enabled").(bool)
				if !enabled || u == "" {
					continue
				}
				if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
					continue
				}
				ch := newPyObj()
				icon, _ := eo.Get("icon").(string)
				ct, _ := eo.Get("title").(string)
				sub, _ := eo.Get("subtitle").(string)
				ch.Set("icon", icon)
				ch.Set("title", ct)
				ch.Set("subtitle", sub)
				ch.Set("url", u)
				channels = append(channels, ch)
			}
		}
	}
	out.Set("channels", channels)
	var ctaVal any
	if cv := cfg.Get("cta"); cv != nil {
		if co, isObj := cv.(*bizcfg.Obj); isObj {
			enabled, _ := co.Get("enabled").(bool)
			label, _ := co.Get("label").(string)
			if enabled && label != "" {
				u, _ := co.Get("url").(string)
				if u != "" && !bizcfg.SiteDrawerURLOK(u, true) {
					u = ""
				}
				cta := newPyObj()
				cta.Set("label", label)
				cta.Set("url", u)
				ctaVal = cta
			}
		}
	}
	out.Set("cta", ctaVal)
	return out
}

// ---- 隐私政策（admin_privacy） ----

func (s *Server) privacyReadCustom(ctx context.Context) string {
	vals := s.cfg.ReadValues(ctx, s.pool,
		[]string{"privacy_policy_md"}, map[string]string{"privacy_policy_md": ""})
	return vals["privacy_policy_md"]
}

func (s *Server) privacyResponse(ctx context.Context) *PyObj {
	content := s.privacyReadCustom(ctx)
	out := newPyObj()
	out.Set("content", content)
	out.Set("has_custom", strings.TrimSpace(content) != "")
	out.Set("default_markdown", privacyDefaultMarkdown)
	return out
}

func (s *Server) hAdminPrivacyGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, http.StatusOK, s.privacyResponse(r.Context()))
}

func (s *Server) hAdminPrivacyPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		defStrField("content", "", 0, -1),
	})
	if !ok2 {
		return
	}
	content, _ := fields["content"].(string)
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_privacy_put_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	_, err = s.cfg.SaveConfig(ctx, tx, "privacy_policy",
		[]bizcfg.KeyValue{{Key: "privacy_policy_md", Value: content}}, nil)
	if err != nil {
		var ve *bizcfg.ValueError
		if errors.As(err, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_privacy_put_save_config_failed", "保存失败")
		return
	}
	details := newPyObj()
	details.Set("length", int64(len([]rune(content))))
	details.Set("has_custom", strings.TrimSpace(content) != "")
	tt := "system_config"
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "privacy_policy_update",
		&tt, nil, details, &ip); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_privacy_put_audit_write_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_privacy_put_tx_commit_failed", "保存失败")
		return
	}
	writeJSON(w, http.StatusOK, s.privacyResponse(ctx))
}

// privacyPublicInfo 对齐 privacy_policy.public_info（G3 用）。
func (s *Server) privacyPublicInfo(ctx context.Context) *PyObj {
	md := s.privacyReadCustom(ctx)
	out := newPyObj()
	out.Set("markdown", md)
	out.Set("has_custom", strings.TrimSpace(md) != "")
	return out
}

// ---- 首页板块排序（homepage_sections） ----

func (s *Server) homepageOrder(ctx context.Context) []any {
	raw := ""
	var v *string
	err := s.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = 'homepage_section_order'`).Scan(&v)
	if err == nil && v != nil {
		raw = *v
	}
	out := []any{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	parsed, perr := ParsePyJSON([]byte(raw))
	if perr != nil {
		return out
	}
	arr, isArr := parsed.([]any)
	if !isArr {
		return out
	}
	for _, e := range arr {
		if n, isNum := e.(PyNum); isNum {
			if iv, ierr := strconv.ParseInt(n.Raw, 10, 64); ierr == nil {
				out = append(out, iv)
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

func (s *Server) hHomepageOrderGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	out := newPyObj()
	out.Set("order", s.homepageOrder(r.Context()))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hHomepageOrderPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	ov, has := body.Get("order")
	if !has || ov == nil {
		validationError(w, "missing", []any{"body", "order"}, "Field required", nil, "")
		return
	}
	arr, isArr := ov.([]any)
	if !isArr {
		validationError(w, "list_type", []any{"body", "order"},
			"Input should be a valid list", ov, "")
		return
	}
	ids := []int64{}
	for _, e := range arr {
		n, isNum := e.(PyNum)
		if !isNum {
			validationError(w, "int_type", []any{"body", "order"},
				"Input should be a valid integer", e, "")
			return
		}
		iv, ierr := strconv.ParseInt(n.Raw, 10, 64)
		if ierr != nil {
			validationError(w, "int_parsing", []any{"body", "order"},
				"Input should be a valid integer, unable to parse string as an integer", e, "")
			return
		}
		ids = append(ids, iv)
	}
	ctx := r.Context()
	if len(ids) > 0 {
		rows, err := s.pool.Query(ctx,
			`SELECT id FROM emby_libraries WHERE id = ANY($1)`, ids)
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "homepage_order_put_query_emby_libraries_failed", "查询失败")
			return
		}
		exists := map[int64]bool{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				exists[id] = true
			}
		}
		rows.Close()
		invalid := []any{}
		for _, id := range ids {
			if !exists[id] {
				invalid = append(invalid, id)
			}
		}
		if len(invalid) > 0 {
			parts := make([]string, len(invalid))
			for i, x := range invalid {
				parts[i] = strconv.FormatInt(x.(int64), 10)
			}
			writeDetail(w, http.StatusBadRequest,
				"无效的 library id: ["+strings.Join(parts, ", ")+"]")
			return
		}
	}
	// 落库：json.dumps(order)（带空格分隔）+ 新行 description。
	textParts := make([]string, len(ids))
	respOrder := make([]any, len(ids))
	for i, id := range ids {
		textParts[i] = strconv.FormatInt(id, 10)
		respOrder[i] = id
	}
	text := "[" + strings.Join(textParts, ", ") + "]"
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "homepage_order_put_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.cfg.WriteValuesDesc(ctx, tx,
		map[string]string{"homepage_section_order": text},
		map[string]string{"homepage_section_order": "首页媒体库板块排序（library id 数组）"}); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "homepage_order_put_config_write_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "homepage_order_put_tx_commit_failed", "保存失败")
		return
	}
	out := newPyObj()
	out.Set("order", respOrder)
	writeJSON(w, http.StatusOK, out)
}

// ---- 网页软解开关（admin_softdecode） ----

func (s *Server) softdecodeEnabled(ctx context.Context) bool {
	v := s.cfg.ReadValueWithEnv(ctx, s.pool, "web_softdecode_enabled", "false")
	return v == "true"
}

func (s *Server) hAdminSoftdecodeGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	out := newPyObj()
	out.Set("enabled", s.softdecodeEnabled(r.Context()))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminSoftdecodePut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		boolField("enabled", false),
	})
	if !ok2 {
		return
	}
	enabled, _ := fields["enabled"].(bool)
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_softdecode_put_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	saved, err := s.cfg.SaveConfig(ctx, tx, "web_softdecode",
		[]bizcfg.KeyValue{{Key: "web_softdecode_enabled", Value: enabled}},
		map[string]string{"web_softdecode_enabled": "网页软解开关（浏览器硬解失败时用站内 wasm 兜底）"})
	if err != nil {
		var ve *bizcfg.ValueError
		if errors.As(err, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_softdecode_put_save_config_failed", "保存失败")
		return
	}
	// 审计 details 的 enabled 是回读值（提交后同事务读）。
	back := s.cfg.ReadValues(ctx, tx,
		[]string{"web_softdecode_enabled"},
		map[string]string{"web_softdecode_enabled": "false"})["web_softdecode_enabled"] == "true"
	details := newPyObj()
	savedArr := []any{}
	for _, k := range saved {
		savedArr = append(savedArr, k)
	}
	details.Set("keys", savedArr)
	details.Set("enabled", back)
	tt := "system"
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "softdecode_update_config",
		&tt, nil, details, &ip); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_softdecode_put_audit_write_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_softdecode_put_tx_commit_failed", "保存失败")
		return
	}
	out := newPyObj()
	out.Set("enabled", s.softdecodeEnabled(ctx))
	writeJSON(w, http.StatusOK, out)
}

// ---- 网页 remux 播放器开关（Phase 0 灰度；admin_remux） ----

// webRemuxEnabled 是 Phase 0 灰度开关读取口径：默认 false（无行/空值/
// 非法值都按关），只有精确 "true" 才算开；env WEB_REMUX_ENABLED 经
// PanelRemovedSwitches 叠加优先。结构与 softdecodeEnabled 一致。
func (s *Server) webRemuxEnabled(ctx context.Context) bool {
	v := s.cfg.ReadValueWithEnv(ctx, s.pool, "web_remux_enabled", "false")
	return v == "true"
}

func (s *Server) hAdminRemuxGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	out := newPyObj()
	out.Set("enabled", s.webRemuxEnabled(r.Context()))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRemuxPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		boolField("enabled", false),
	})
	if !ok2 {
		return
	}
	enabled, _ := fields["enabled"].(bool)
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_remux_put_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	saved, err := s.cfg.SaveConfig(ctx, tx, "web_remux",
		[]bizcfg.KeyValue{{Key: "web_remux_enabled", Value: enabled}},
		map[string]string{"web_remux_enabled": "网页 remux 播放器灰度开关（Phase 1 无损 remux，默认关）"})
	if err != nil {
		var ve *bizcfg.ValueError
		if errors.As(err, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_remux_put_save_config_failed", "保存失败")
		return
	}
	// 审计 details 的 enabled 是回读值（提交后同事务读）。
	back := s.cfg.ReadValues(ctx, tx,
		[]string{"web_remux_enabled"},
		map[string]string{"web_remux_enabled": "false"})["web_remux_enabled"] == "true"
	details := newPyObj()
	savedArr := []any{}
	for _, k := range saved {
		savedArr = append(savedArr, k)
	}
	details.Set("keys", savedArr)
	details.Set("enabled", back)
	tt := "system"
	ip := clientIP(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "remux_update_config",
		&tt, nil, details, &ip); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_remux_put_audit_write_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_remux_put_tx_commit_failed", "保存失败")
		return
	}
	out := newPyObj()
	out.Set("enabled", s.webRemuxEnabled(ctx))
	writeJSON(w, http.StatusOK, out)
}
