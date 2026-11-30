// Package douban 是豆瓣元数据客户端的 Go 移植
// （backend/emby_server/douban.py）：搜索 suggest、详情 JSON-LD、
// 演职员页解析、限速器、封禁退避、熔断同步。
//
// 口径锚点（见规格 §13.2）：
// - 搜索只取首条，要求清洗后标题完全一致或一方为另一方前缀、
// 年份一致、剧集类型 ∈ {tv,show,series}；
// - 限速：间隔 × uniform(1.0,1.6)，默认 2.5s；
// - 封禁：403/418/429 或 200+sec.douban.com/验证码页 →
// DoubanBannedError，冷却 900×2^(n-1) 封顶 7200s + 0~60s 抖动；
// - 演职员解析是纯函数（正则），与 Python 的 parse_celebrities
// 同款正则；头像须 http(s) 且不含 "default"。
// - BaseURL 默认 https://movie.douban.com；环境变量
// DOUBAN_BASE_URL 仅供对拍/单测把请求指到本地假服务器，
// 生产不设（Python 侧是写死的同款地址）。
package douban

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// ErrBanned 是豆瓣封禁/限流（瞬态）：调用方应留待重试，而不是当成没搜中。
type ErrBanned struct{ msg string }

func (e *ErrBanned) Error() string { return e.msg }

// IsBanned 判断 err 是否为豆瓣封禁。
func IsBanned(err error) bool {
	var b *ErrBanned
	return errors.As(err, &b)
}

var (
	defaultBaseURL     = "https://movie.douban.com"
	defaultMinInterval = time.Duration(2.5 * float64(time.Second))
	requestTimeout     = 15 * time.Second
	banBaseCooldown    = 900 * time.Second
	banMaxCooldown     = 7200 * time.Second
)

var ua = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 " +
	"(KHTML, like Gecko) Chrome/120.0 Safari/537.36"

var banHTTPCodes = map[int]bool{403: true, 418: true, 429: true}
var banMarkers = []string{"sec.douban.com", "检测到有异常请求", "<title>禁止访问</title>"}
var seriesTypes = map[string]bool{"tv": true, "show": true, "series": true}

// cjkRe 复刻 Python 的 _CJK_RE（中日韩统一表意文字＋假名＋韩文）。
var cjkRe = regexp.MustCompile("[\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff\u3040-\u309f\u30a0-\u30ff\U00020000-\U0002a6df\uac00-\ud7af]")

// HasCJK 检测文本是否包含中日韩字符。
func HasCJK(text string) bool {
	return text != "" && cjkRe.MatchString(text)
}

var cleanRe = regexp.MustCompile(`[\s:：·\-—_\.、,，!！?？~～'"“”‘’()（）\[\]]+`)

// clean 归一化标题用于比对：去空白与常见标点。
func clean(title string) string {
	return cleanRe.ReplaceAllString(strings.ToLower(title), "")
}

// Client 是豆瓣客户端。Ban 状态与限速器是进程内共享的
// （Python 用模块级全局量；本进程只建一个 Client，行为一致）。
type Client struct {
	interval time.Duration
	baseURL  string
	http     *http.Client

	// sys 为空时 Enabled/MinInterval 走默认值（开 / 2.5s），
	// 与 Python「读不到 fail-closed」的区别只在 sys 注入失败时，
	// 生产路径总会注入 SysConfig。
	sys *workers.SysConfig

	mu          sync.Mutex
	last        time.Time
	bannedUntil time.Time
	banStrikes  int
}

// WithSysConfig 注入系统配置读口（douban_enabled / douban_min_interval）。
func (c *Client) WithSysConfig(sys *workers.SysConfig) *Client {
	c.sys = sys
	return c
}

// Enabled 复刻 douban.enabled：douban_enabled 键缺省 "1"＝开；
// 读不到时 fail-closed（关）。
func (c *Client) Enabled(ctx context.Context) bool {
	if c.sys == nil {
		return true
	}
	v, err := c.sys.Get(ctx, "douban_enabled", "1")
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// MinInterval 复刻 douban.min_interval：douban_min_interval 键，默认 2.5s。
func (c *Client) MinInterval(ctx context.Context) time.Duration {
	if c.sys == nil {
		return defaultMinInterval
	}
	v, err := c.sys.Get(ctx, "douban_min_interval", "")
	if err != nil || strings.TrimSpace(v) == "" {
		return defaultMinInterval
	}
	if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f >= 0 {
		return time.Duration(f * float64(time.Second))
	}
	return defaultMinInterval
}

// SetInterval 改限速间隔（refresh_person 在豆瓣兜底前按库里
// douban_min_interval 现值同步一次，与 Python 的
// client._interval = min_interval(db) 同口径）。
func (c *Client) SetInterval(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.interval = d
}

// New 建客户端。interval<=0 表示不限速（测试用）。
// baseURL 为空时用默认地址；DOUBAN_BASE_URL 环境变量可覆盖（仅对拍用）。
func New(interval time.Duration, baseURL string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{
		interval: interval,
		baseURL:  strings.TrimRight(baseURL, "/"),
		http:     &http.Client{},
	}
}

// NewFromEnv 按配置建客户端：DOUBAN_MIN_INTERVAL（秒，默认 2.5）。
func NewFromEnv(get func(key, def string) string) *Client {
	interval := defaultMinInterval
	if raw := strings.TrimSpace(get("DOUBAN_MIN_INTERVAL", "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil && f >= 0 {
			interval = time.Duration(f * float64(time.Second))
		}
	}
	return New(interval, strings.TrimSpace(get("DOUBAN_BASE_URL", "")))
}

// BanRemaining 返回全局冷却剩余秒数（0 = 未封禁）。
func (c *Client) BanRemaining() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return max(0, time.Until(c.bannedUntil))
}

// ResetBan 清掉封禁状态（测试用）。
func (c *Client) ResetBan() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bannedUntil = time.Time{}
	c.banStrikes = 0
}

// BanStrikes 返回连续被封次数（测试/观测用）。
func (c *Client) BanStrikes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.banStrikes
}

func (c *Client) tripBan(reason string) {
	c.mu.Lock()
	fresh := time.Now().After(c.bannedUntil)
	c.banStrikes++
	shift := c.banStrikes - 1
	if shift > 10 {
		shift = 10
	}
	backoff := banBaseCooldown * time.Duration(1<<shift)
	if backoff > banMaxCooldown {
		backoff = banMaxCooldown
	}
	cooldown := backoff + time.Duration(rand.Float64()*60*float64(time.Second))
	c.bannedUntil = time.Now().Add(cooldown)
	strikes := c.banStrikes
	c.mu.Unlock()
	_ = fresh
	_ = strikes
	// 同步进统一熔断注册表（封禁码与验证码页都属「源明确拒绝」→ 按 403 记）。
	tmdb.SharedRecordFailure("douban", 403, reason)
}

func (c *Client) noteSuccess() {
	c.mu.Lock()
	c.banStrikes = 0
	c.mu.Unlock()
	tmdb.SharedRecordSuccess("douban")
}

// acquire 复刻 Python _RateLimiter.acquire：实际等待 =
// 间隔 × uniform(1.0,1.6)，每次取号时现算抖动。
func (c *Client) acquire(ctx context.Context) {
	if c.interval <= 0 {
		c.mu.Lock()
		c.last = time.Now()
		c.mu.Unlock()
		return
	}
	effective := c.interval.Seconds() * (1.0 + rand.Float64()*0.6)
	for {
		c.mu.Lock()
		var wait time.Duration
		if !c.last.IsZero() {
			wait = time.Until(c.last.Add(time.Duration(effective * float64(time.Second))))
		}
		if wait <= 0 {
			c.last = time.Now()
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()
		if wait > 5*time.Second {
			wait = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// get GET 一页。封禁/验证码页抛 *ErrBanned；其它失败返回 ""。
func (c *Client) get(ctx context.Context, rawURL string) (string, error) {
	if left := c.BanRemaining(); left > 0 {
		return "", &ErrBanned{msg: fmt.Sprintf("豆瓣冷却中，剩余 %ds", int(left.Seconds()))}
	}
	c.acquire(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil
	}
	req.Header.Set("User-Agent", ua)
	ctxTimeout, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req = req.WithContext(ctxTimeout)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", nil
	}
	defer resp.Body.Close()
	if banHTTPCodes[resp.StatusCode] {
		c.tripBan(fmt.Sprintf("HTTP %d", resp.StatusCode))
		return "", &ErrBanned{msg: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", nil
	}
	text := string(body)
	finalURL := resp.Request.URL.String()
	head := text
	if runes := []rune(head); len(runes) > 4096 {
		head = string(runes[:4096])
	}
	if strings.Contains(finalURL, "sec.douban.com") {
		c.tripBan("验证码/禁止访问页")
		return "", &ErrBanned{msg: "captcha page"}
	}
	for _, m := range banMarkers {
		if strings.Contains(head, m) {
			c.tripBan("验证码/禁止访问页")
			return "", &ErrBanned{msg: "captcha page"}
		}
	}
	c.noteSuccess()
	return text, nil
}

// SearchResult 是 search 的返回：{id, title, year, image, type, url}。
type SearchResult struct {
	ID    string
	Title string
	Year  any
	Image string
	Type  string
	URL   string
}

// Search 搜一条，无可信命中返回 nil。只取首条结果。
func (c *Client) Search(ctx context.Context, title string, year *int, kind string) (*SearchResult, error) {
	q := strings.TrimSpace(title)
	if q == "" {
		return nil, nil
	}
	rawURL := c.baseURL + "/j/subject_suggest?q=" + url.QueryEscape(q)
	raw, err := c.get(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}
	var data []map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil, nil
	}
	if len(data) == 0 {
		return nil, nil
	}
	hit := data[0]
	got := clean(strVal(hit["title"]))
	want := clean(q)
	if got == "" || want == "" {
		return nil, nil
	}
	if got != want && !strings.HasPrefix(got, want) && !strings.HasPrefix(want, got) {
		return nil, nil
	}
	if year != nil && hit["year"] != nil {
		if y, ok := toInt(hit["year"]); ok && y != *year {
			return nil, nil
		}
	}
	if kind == "series" || kind == "season" || kind == "episode" {
		if !seriesTypes[strVal(hit["type"])] {
			return nil, nil
		}
	}
	return &SearchResult{
		ID:    strVal(hit["id"]),
		Title: strVal(hit["title"]),
		Year:  hit["year"],
		Image: strVal(hit["img"]),
		Type:  strVal(hit["type"]),
		URL:   strVal(hit["url"]),
	}, nil
}

func strVal(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case json.Number:
		return t.String()
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	}
	return 0, false
}

var ldJSONRe = regexp.MustCompile(`(?is)<script[^>]*type=["']application/ld\+json["'][^>]*>(.*?)</script>`)
var isoDurRe = regexp.MustCompile(`(?i)^PT(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?$`)

// ParseISODuration 把 JSON-LD 的 ISO 8601 时长（PT1H58M）→ 100ns ticks；解析不了返回 0。
func ParseISODuration(value any) int64 {
	m := isoDurRe.FindStringSubmatch(strings.TrimSpace(strVal(value)))
	if m == nil || (m[1] == "" && m[2] == "" && m[3] == "") {
		return 0
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	se, _ := strconv.Atoi(m[3])
	secs := h*3600 + mi*60 + se
	if secs <= 0 || secs >= 86400 {
		return 0
	}
	return int64(secs) * 10_000_000
}

// Details 是 get_details 的返回。
type Details struct {
	Title        string
	Overview     string
	Rating       any
	Year         string
	Image        string
	Genres       []any
	RuntimeTicks int64
}

// GetDetails 按豆瓣 ID 取详情（解析 subject 页面的 JSON-LD）。
func (c *Client) GetDetails(ctx context.Context, doubanID string) (*Details, error) {
	if doubanID == "" {
		return nil, nil
	}
	rawURL := c.baseURL + "/subject/" + url.PathEscape(doubanID) + "/"
	html, err := c.get(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	if html == "" {
		return nil, nil
	}
	for _, m := range ldJSONRe.FindAllStringSubmatch(html, -1) {
		var data map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(m[1])), &data); err != nil {
			continue
		}
		if strVal(data["name"]) == "" {
			continue
		}
		rating, _ := data["aggregateRating"].(map[string]any)
		var ratingValue any
		if rating != nil {
			ratingValue = rating["ratingValue"]
		}
		year := strVal(data["datePublished"])
		if len(year) > 4 {
			year = year[:4]
		}
		var genres []any
		if g, ok := data["genre"].([]any); ok {
			genres = g
		}
		return &Details{
			Title:        strVal(data["name"]),
			Overview:     strVal(data["description"]),
			Rating:       ratingValue,
			Year:         year,
			Image:        strVal(data["image"]),
			Genres:       genres,
			RuntimeTicks: ParseISODuration(data["duration"]),
		}, nil
	}
	return nil, nil
}

// Celebrity 是演职员行：{name, image, role}（只取演员）。
type Celebrity struct {
	Name  string
	Image string
	Role  string
}

var (
	celebBlockRe  = regexp.MustCompile(`(?is)<li[^>]*class="celebrity"[^>]*>(.*?)</li>`)
	celebNameRe   = regexp.MustCompile(`(?i)class="name"[^>]*>\s*(?:<a[^>]*>)?([^<]+)<`)
	celebTitleRe  = regexp.MustCompile(`(?i)<a[^>]*title="([^"]+)"`)
	celebAvatarRe = regexp.MustCompile(`(?i)background-image:\s*url\(([^)]+)\)`)
	celebRoleRe   = regexp.MustCompile(`(?i)class="role"[^>]*>([^<]*)<`)
	playsRe       = regexp.MustCompile(`饰\s*([^)）/]+)`)
)

// ParseCelebrities 解析豆瓣演职员页（纯函数，与 Python parse_celebrities 同款正则）。
func ParseCelebrities(html string) []Celebrity {
	var out []Celebrity
	for _, m := range celebBlockRe.FindAllStringSubmatch(html, -1) {
		block := m[1]
		roleText := ""
		if rm := celebRoleRe.FindStringSubmatch(block); rm != nil {
			roleText = strings.TrimSpace(rm[1])
		}
		if roleText != "" && !strings.HasPrefix(roleText, "演员") &&
			!strings.Contains(roleText, "Actor") && !strings.Contains(roleText, "Actress") {
			continue // 导演/编剧等
		}
		var name string
		if nm := celebNameRe.FindStringSubmatch(block); nm != nil {
			name = strings.TrimSpace(nm[1])
		} else if tm := celebTitleRe.FindStringSubmatch(block); tm != nil {
			name = strings.TrimSpace(tm[1])
		}
		if name == "" {
			continue
		}
		image := ""
		if av := celebAvatarRe.FindStringSubmatch(block); av != nil {
			image = strings.Trim(strings.TrimSpace(av[1]), `'"`)
		}
		if !strings.HasPrefix(image, "http://") && !strings.HasPrefix(image, "https://") ||
			strings.Contains(image, "default") {
			image = ""
		}
		role := ""
		if pm := playsRe.FindStringSubmatch(roleText); pm != nil {
			role = strings.TrimSpace(pm[1])
		}
		out = append(out, Celebrity{Name: name, Image: image, Role: role})
	}
	return out
}

// GetCelebrities 按豆瓣 ID 取演职员表（只取演员）。
func (c *Client) GetCelebrities(ctx context.Context, doubanID string) ([]Celebrity, error) {
	if doubanID == "" {
		return nil, nil
	}
	rawURL := c.baseURL + "/subject/" + url.PathEscape(doubanID) + "/celebrities"
	html, err := c.get(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	if html == "" {
		return nil, nil
	}
	return ParseCelebrities(html), nil
}

// NameMatches 判断库里的演员名与豆瓣名是不是同一个人。
func NameMatches(local, doubanName string) bool {
	a := strings.TrimSpace(local)
	b := strings.TrimSpace(doubanName)
	if a == "" || b == "" {
		return false
	}
	if a == b || strings.HasPrefix(b, a+" ") {
		return true
	}
	return !HasCJK(a) && strings.HasSuffix(strings.ToLower(b), " "+strings.ToLower(a))
}

// DisplayName 把豆瓣演员名「嘉羿 Jia Yi」→ 库里显示用的「嘉羿」。
func DisplayName(doubanName string) string {
	name := strings.TrimSpace(doubanName)
	if !HasCJK(name) {
		return name
	}
	parts := strings.Fields(name)
	var keep []string
	for _, tok := range parts {
		if len(keep) > 0 && !HasCJK(tok) {
			break
		}
		keep = append(keep, tok)
	}
	if len(keep) == 0 {
		return name
	}
	return strings.Join(keep, " ")
}
