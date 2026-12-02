package biz

// S5a：TMDB 密钥池与镜像/语言/冷却配置面（api/admin_scrape.py 的
// TMDB 段，require_staff）。密钥池状态走 seeksvc 的 workers/tmdb
// 客户端（与 Python tmdb_client 同一实现口径，不另建第二套）。

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	wtmdb "github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

const (
	cfgKeyTmdbKeys        = "tmdb_api_keys"
	cfgKeyTmdbAPIBase     = "tmdb_api_base"
	cfgKeyTmdbImageBase   = "tmdb_image_base"
	cfgKeyTmdbCooldown    = "tmdb_key_cooldown_sec"
	cfgKeyTmdbInvalidCD   = "tmdb_key_invalid_cooldown_sec"
	cfgKeyTmdbLanguage    = "tmdb_preferred_language"
	cfgKeyTmdbPosterLang  = "tmdb_poster_language"
	tmdbAPIDefault        = "https://api.themoviedb.org/3"
	tmdbImageDefault      = "https://image.tmdb.org/t/p"
	tmdbLanguageDefault   = "zh-CN"
	tmdbPosterLangDefault = "system"
)

var tmdbLanguageOptions = []string{"zh-CN", "zh-TW", "en-US", "ja-JP"}
var tmdbPosterLanguageOptions = []string{"system", "original", "zh-CN"}

func (s *Server) tmdb() *wtmdb.Client { return s.seekHandlers().S.TMDB() }

func tmdbPoolOut(rows []wtmdb.PoolRow) []any {
	out := []any{}
	for _, r := range rows {
		o := newPyObj()
		o.Set("index", PyNum{Raw: itoa(r.Index)})
		o.Set("masked", r.Masked)
		o.Set("current", r.Current)
		o.Set("cooling", r.Cooling)
		o.Set("cooldown_remaining", PyNum{Raw: itoa(r.CooldownRemaining)})
		o.Set("reason", r.Reason)
		o.Set("hits", PyNum{Raw: itoa(r.Hits)})
		out = append(out, o)
	}
	return out
}

func round3(f float64) float64 { return math.RoundToEven(f*1000) / 1000 }

func (s *Server) hTmdbKeysGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	cli := s.tmdb()
	rate, ceiling, throttled := cli.LimiterStats(ctx)
	pool := cli.KeyPool(ctx)
	cooling := 0
	for _, row := range pool {
		if row.Cooling {
			cooling++
		}
	}
	cfg := cli.Settings(ctx)
	keys := cli.Keys(ctx)
	masked := []any{}
	for _, m := range cli.MaskedKeys(ctx) {
		masked = append(masked, m)
	}
	envPresent := len(splitKeys(os.Getenv("TMDB_API_KEYS"))) > 0 ||
		len(splitKeys(os.Getenv("TMDB_API_KEY"))) > 0
	out := newPyObj()
	out.Set("configured", len(keys) > 0)
	out.Set("source", cli.KeySource(ctx))
	out.Set("count", PyNum{Raw: itoa(len(keys))})
	out.Set("masked", masked)
	out.Set("env_present", envPresent)
	out.Set("rate", pyNumOfFloat(round3(rate)))
	out.Set("rate_ceiling", pyNumOfFloat(round3(ceiling)))
	out.Set("throttled", PyNum{Raw: itoa(throttled)})
	out.Set("pool", tmdbPoolOut(pool))
	out.Set("keys_cooling", PyNum{Raw: itoa(cooling)})
	out.Set("api_base", cfg.APIBase)
	out.Set("image_base", cfg.ImageBase)
	out.Set("api_base_default", tmdbAPIDefault)
	out.Set("image_base_default", tmdbImageDefault)
	out.Set("api_base_from_env", cfg.APIBaseFromEnv)
	out.Set("image_base_from_env", cfg.ImageBaseFromEnv)
	writeJSON(w, 200, out)
}

// refreshInfo 对齐 refresh_keys 返回 {source, count}。
func (s *Server) refreshInfo(ctx context.Context) (string, int) {
	cli := s.tmdb()
	cli.RefreshKeys(ctx)
	return cli.KeySource(ctx), len(cli.Keys(ctx))
}

func (s *Server) hTmdbKeysSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		defStrField("keys", "", -1, -1),
	})
	if !ok {
		return
	}
	keysRaw, _ := fields["keys"].(string)
	keys := splitKeys(keysRaw)
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx,
		map[string]string{cfgKeyTmdbKeys: strings.Join(keys, ",")},
		map[string]string{cfgKeyTmdbKeys: "TMDB API Keys（元数据与刮削，多 key 逗号分隔）"}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	source, count := s.refreshInfo(ctx)
	out := newPyObj()
	out.Set("success", true)
	out.Set("saved", PyNum{Raw: itoa(len(keys))})
	out.Set("source", source)
	out.Set("count", PyNum{Raw: itoa(count)})
	writeJSON(w, 200, out)
}

// testOneKey 对齐 _test_one_key：直连当前 api_base 的
// /configuration（不走客户端限速），10 秒超时。
func (s *Server) testOneKey(ctx context.Context, apiBase, key string) (bool, string) {
	u := apiBase + "/configuration?api_key=" + url.QueryEscape(key)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return false, "网络异常：HTTPClientError"
	}
	hc := &http.Client{Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		return false, fmt.Sprintf("网络异常：%s", httpErrClass(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode == 200 {
		return true, "有效"
	}
	if resp.StatusCode == 401 {
		return false, "无效（401 未授权）"
	}
	return false, fmt.Sprintf("HTTP %d", resp.StatusCode)
}

// httpErrClass 把 Go 网络错误映射成 Python 异常类名风格
// （httpx 异常类名；对拍归一化处理，此处尽力而为）。
func httpErrClass(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return "ConnectTimeout"
	case strings.Contains(msg, "connection refused"):
		return "ConnectError"
	case strings.Contains(msg, "no such host"):
		return "ConnectError"
	default:
		return "ConnectError"
	}
}

func (s *Server) hTmdbKeysTest(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		defStrField("keys", "", -1, -1),
	})
	if !ok {
		return
	}
	keysRaw, _ := fields["keys"].(string)
	ctx := r.Context()
	cli := s.tmdb()
	candidates := splitKeys(keysRaw)
	testingPool := keysRaw == ""
	poolKeys := cli.Keys(ctx)
	if len(candidates) == 0 {
		candidates = poolKeys
	}
	apiBase := cli.Settings(ctx).APIBase
	results := []any{}
	for i, key := range candidates {
		okKey, message := s.testOneKey(ctx, apiBase, key)
		if testingPool && !okKey {
			inPool := false
			for _, pk := range poolKeys {
				if pk == key {
					inPool = true
					break
				}
			}
			if inPool {
				if strings.Contains(message, "401") {
					cli.NoteKeyInvalid(ctx, key)
				} else {
					cli.NoteKeyThrottled(ctx, key)
				}
			}
		}
		o := newPyObj()
		o.Set("index", PyNum{Raw: itoa(i + 1)})
		o.Set("masked", maskKey(key))
		o.Set("ok", okKey)
		o.Set("message", message)
		results = append(results, o)
	}
	out := newPyObj()
	out.Set("results", results)
	out.Set("pool", tmdbPoolOut(cli.KeyPool(ctx)))
	writeJSON(w, 200, out)
}

func (s *Server) hTmdbKeyAdd(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("key", 8, 200),
	})
	if !ok {
		return
	}
	keyRaw, _ := fields["key"].(string)
	key := strings.TrimSpace(keyRaw)
	if key == "" {
		writeDetail(w, 400, "密钥不能为空")
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	// 行锁（行不存在时锁不到，与 Python 已知残留窗口同口径）。
	_, _ = tx.Exec(ctx,
		`SELECT key FROM system_configs WHERE key = $1 FOR UPDATE`, cfgKeyTmdbKeys)
	existing := splitKeys(s.cfgFreshTx(ctx, tx, cfgKeyTmdbKeys, ""))
	for _, e := range existing {
		if e == key {
			writeDetail(w, 409, "这把密钥已经在池子里了")
			return
		}
	}
	if _, err := s.storeWriteDesc(ctx, tx,
		map[string]string{cfgKeyTmdbKeys: strings.Join(append(existing, key), ",")},
		map[string]string{cfgKeyTmdbKeys: "TMDB API Keys（元数据来源，多 key 逗号分隔）"}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	cli := s.tmdb()
	source, count := s.refreshInfo(ctx)
	masked := []any{}
	for _, m := range cli.MaskedKeys(ctx) {
		masked = append(masked, m)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("count", PyNum{Raw: itoa(count)})
	out.Set("masked", masked)
	out.Set("effective", source == "db")
	if source == "db" {
		out.Set("note", "")
	} else {
		out.Set("note", "环境变量 TMDB_API_KEYS 优先，后台添加的这把暂不生效")
	}
	out.Set("source", source)
	out.Set("count", PyNum{Raw: itoa(count)})
	writeJSON(w, 200, out)
}

func (s *Server) hTmdbKeyDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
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
	_, _ = tx.Exec(ctx,
		`SELECT key FROM system_configs WHERE key = $1 FOR UPDATE`, cfgKeyTmdbKeys)
	keys := splitKeys(s.cfgFreshTx(ctx, tx, cfgKeyTmdbKeys, ""))
	if index < 1 || index > int64(len(keys)) {
		writeDetail(w, 400, fmt.Sprintf("序号超出范围：密钥池里只有 %d 把（删的是后台填写的那部分）", len(keys)))
		return
	}
	removed := keys[index-1]
	keys = append(keys[:index-1], keys[index:]...)
	if _, err := s.storeWriteDesc(ctx, tx,
		map[string]string{cfgKeyTmdbKeys: strings.Join(keys, ",")},
		map[string]string{cfgKeyTmdbKeys: "TMDB API Keys（元数据来源，多 key 逗号分隔）"}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	cli := s.tmdb()
	_, count := s.refreshInfo(ctx)
	masked := []any{}
	for _, m := range cli.MaskedKeys(ctx) {
		masked = append(masked, m)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("removed", maskKey(removed))
	out.Set("count", PyNum{Raw: itoa(count)})
	out.Set("masked", masked)
	writeJSON(w, 200, out)
}

func (s *Server) hTmdbCooldownReset(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	cli := s.tmdb()
	cleared := cli.ClearCooldowns()
	out := newPyObj()
	out.Set("success", true)
	out.Set("cleared", PyNum{Raw: itoa(cleared)})
	out.Set("pool", tmdbPoolOut(cli.KeyPool(ctx)))
	writeJSON(w, 200, out)
}

// ---- 镜像 ----

// validateBase 对齐 tmdb.validate_base。
func validateBase(raw, field string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	if strings.IndexFunc(value, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f'
	}) >= 0 {
		return "", fmt.Errorf("%s不能包含空格", field)
	}
	if !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
		return "", fmt.Errorf("%s必须以 http:// 或 https:// 开头", field)
	}
	body := value[strings.Index(value, "://")+3:]
	if body == "" || strings.HasPrefix(body, "/") ||
		!strings.Contains(strings.SplitN(body, "/", 2)[0], ".") {
		return "", fmt.Errorf("%s看起来不像完整地址（例如 https://tmdb.example.com）", field)
	}
	return strings.TrimRight(value, "/"), nil
}

func (s *Server) hTmdbMirrorGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	cfg := s.tmdb().Settings(r.Context())
	out := newPyObj()
	out.Set("api_base", cfg.APIBase)
	out.Set("image_base", cfg.ImageBase)
	out.Set("api_base_from_env", cfg.APIBaseFromEnv)
	out.Set("image_base_from_env", cfg.ImageBaseFromEnv)
	defaults := newPyObj()
	defaults.Set("api_base", tmdbAPIDefault)
	defaults.Set("image_base", tmdbImageDefault)
	out.Set("defaults", defaults)
	out.Set("cooldown_sec", pyNumOfFloat(cfg.CooldownSec))
	out.Set("invalid_cooldown_sec", pyNumOfFloat(cfg.InvalidCooldownSec))
	out.Set("cooldown_config_keys", []any{cfgKeyTmdbCooldown, cfgKeyTmdbInvalidCD})
	writeJSON(w, 200, out)
}

func (s *Server) hTmdbMirrorSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		defStrField("api_base", "", -1, -1),
		defStrField("image_base", "", -1, -1),
	})
	if !ok {
		return
	}
	apiRaw, _ := fields["api_base"].(string)
	imageRaw, _ := fields["image_base"].(string)
	api, err := validateBase(apiRaw, "API 镜像地址")
	if err != nil {
		writeDetail(w, 400, err.Error())
		return
	}
	image, err := validateBase(imageRaw, "图片 CDN 镜像地址")
	if err != nil {
		writeDetail(w, 400, err.Error())
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx,
		map[string]string{cfgKeyTmdbAPIBase: api, cfgKeyTmdbImageBase: image},
		map[string]string{
			cfgKeyTmdbAPIBase:   "TMDB API 镜像/反代地址（留空 = 官方地址）",
			cfgKeyTmdbImageBase: "TMDB 图片 CDN 镜像地址（留空 = 官方地址）",
		}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	s.tmdb().RefreshKeys(ctx)
	cfg := s.tmdb().Settings(ctx)
	out := newPyObj()
	out.Set("success", true)
	out.Set("api_base", cfg.APIBase)
	out.Set("image_base", cfg.ImageBase)
	defaults := newPyObj()
	defaults.Set("api_base", tmdbAPIDefault)
	defaults.Set("image_base", tmdbImageDefault)
	out.Set("defaults", defaults)
	writeJSON(w, 200, out)
}

// ---- 语言 ----

func (s *Server) tmdbLanguageEffective(ctx context.Context) string {
	envLang := strings.TrimSpace(os.Getenv("TMDB_LANGUAGE"))
	cfgLang := strings.TrimSpace(s.cfgFresh(ctx, cfgKeyTmdbLanguage, ""))
	value := envLang
	if value == "" {
		value = cfgLang
	}
	if value == "" {
		value = tmdbLanguageDefault
	}
	for _, opt := range tmdbLanguageOptions {
		if value == opt {
			return value
		}
	}
	return tmdbLanguageDefault
}

func (s *Server) hTmdbLanguageGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	opts := []any{}
	for _, o := range tmdbLanguageOptions {
		opts = append(opts, o)
	}
	out := newPyObj()
	out.Set("language", s.tmdbLanguageEffective(r.Context()))
	out.Set("options", opts)
	out.Set("default", tmdbLanguageDefault)
	out.Set("from_env", strings.TrimSpace(os.Getenv("TMDB_LANGUAGE")) != "")
	writeJSON(w, 200, out)
}

func (s *Server) hTmdbLanguageSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		defStrField("language", tmdbLanguageDefault, -1, -1),
	})
	if !ok {
		return
	}
	langRaw, _ := fields["language"].(string)
	lang := strings.TrimSpace(langRaw)
	valid := false
	for _, opt := range tmdbLanguageOptions {
		if lang == opt {
			valid = true
		}
	}
	if !valid {
		writeDetail(w, 400, fmt.Sprintf("不支持的语言：%s（可选：%s）",
			lang, strings.Join(tmdbLanguageOptions, "、")))
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx,
		map[string]string{cfgKeyTmdbLanguage: lang},
		map[string]string{cfgKeyTmdbLanguage: "TMDB 首选语言（简介/标题/别名返回语言）"}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	s.tmdb().RefreshKeys(ctx)
	envLang := strings.TrimSpace(os.Getenv("TMDB_LANGUAGE"))
	effective := lang
	envValid := false
	for _, opt := range tmdbLanguageOptions {
		if envLang == opt {
			envValid = true
		}
	}
	if envValid {
		effective = envLang
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("language", effective)
	writeJSON(w, 200, out)
}

func (s *Server) tmdbPosterLanguage(ctx context.Context) string {
	value := strings.TrimSpace(s.cfgFresh(ctx, cfgKeyTmdbPosterLang, ""))
	for _, opt := range tmdbPosterLanguageOptions {
		if value == opt {
			return value
		}
	}
	return tmdbPosterLangDefault
}

func (s *Server) hTmdbPosterLanguageGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	opts := []any{}
	for _, o := range tmdbPosterLanguageOptions {
		opts = append(opts, o)
	}
	out := newPyObj()
	out.Set("language", s.tmdbPosterLanguage(r.Context()))
	out.Set("options", opts)
	out.Set("default", tmdbPosterLangDefault)
	writeJSON(w, 200, out)
}

func (s *Server) hTmdbPosterLanguageSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		defStrField("language", tmdbPosterLangDefault, -1, -1),
	})
	if !ok {
		return
	}
	langRaw, _ := fields["language"].(string)
	lang := strings.TrimSpace(langRaw)
	valid := false
	for _, opt := range tmdbPosterLanguageOptions {
		if lang == opt {
			valid = true
		}
	}
	if !valid {
		writeDetail(w, 400, fmt.Sprintf("不支持的语言：%s（可选：%s）",
			lang, strings.Join(tmdbPosterLanguageOptions, "、")))
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx,
		map[string]string{cfgKeyTmdbPosterLang: lang},
		map[string]string{cfgKeyTmdbPosterLang: "TMDB 海报语言偏好（system 跟随系统 / original 原语言 / zh-CN）"}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("language", lang)
	writeJSON(w, 200, out)
}

// ---- 冷却时长 ----

func (s *Server) hTmdbCooldownsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	cfg := s.tmdb().Settings(r.Context())
	out := newPyObj()
	out.Set("cooldown_sec", pyNumOfFloat(cfg.CooldownSec))
	out.Set("invalid_cooldown_sec", pyNumOfFloat(cfg.InvalidCooldownSec))
	fromEnv := newPyObj()
	fromEnv.Set("cooldown_sec", strings.TrimSpace(os.Getenv("TMDB_KEY_COOLDOWN_SEC")) != "")
	fromEnv.Set("invalid_cooldown_sec", strings.TrimSpace(os.Getenv("TMDB_KEY_INVALID_COOLDOWN_SEC")) != "")
	out.Set("from_env", fromEnv)
	defaults := newPyObj()
	defaults.Set("cooldown_sec", pyNumOfFloat(900))
	defaults.Set("invalid_cooldown_sec", pyNumOfFloat(21600))
	out.Set("defaults", defaults)
	writeJSON(w, 200, out)
}

func (s *Server) hTmdbCooldownsSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	cd, ok := pyFloatField(w, body, "cooldown_sec", 900)
	if !ok {
		return
	}
	icd, ok := pyFloatField(w, body, "invalid_cooldown_sec", 21600)
	if !ok {
		return
	}
	if cd < 1 || icd < 1 {
		writeDetail(w, 400, "冷却时长需 ≥ 1 秒")
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx,
		map[string]string{
			cfgKeyTmdbCooldown:  pyFloatRepr(cd),
			cfgKeyTmdbInvalidCD: pyFloatRepr(icd),
		},
		map[string]string{
			cfgKeyTmdbCooldown:  "TMDB 密钥限流（429）冷却秒数，默认 900",
			cfgKeyTmdbInvalidCD: "TMDB 密钥 401 失效冷却秒数，默认 21600",
		}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	s.tmdb().RefreshKeys(ctx)
	out := newPyObj()
	out.Set("success", true)
	out.Set("cooldown_sec", pyNumOfFloat(cd))
	out.Set("invalid_cooldown_sec", pyNumOfFloat(icd))
	writeJSON(w, 200, out)
}
