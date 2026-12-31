// Package danmusrc 是外部弹幕源（LogVar 弹幕 API 协议，兼容弹弹play
// 匹配/取弹幕接口）的唯一实现：按剧名+季集（电影按片名）匹配、
// 取弹幕、进程内缓存、静默降级。biz（网页播放器 + 弹幕 API 公开
// 下发）用这一套；proto 第三方兼容口已停服（2026-12-18）。
//
// 源地址是配置能力（danmu_api_external_url，管理端可改），缺省值
// 是服主 2026-11-18 亲给的源；代码不写死业务，换源只改配置。
package danmusrc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL 是外部弹幕源缺省地址（服主亲给的 LogVar 实例，
// 路径段即该实例的 token）。管理端改 danmu_api_external_url
// 即可换源；显式存空串 = 停用外部源。
const DefaultBaseURL = "https://dm.wodenas.xin/xiatianembydmwc"

// EmptyXML 是合法空弹幕文档（无弹幕/降级时下发）。
const EmptyXML = `<?xml version="1.0" encoding="utf-8"?><i></i>`

// Item 是匹配所需的条目最小信息。
type Item struct {
	ID            int64
	Type          string // movie / episode
	Name          string
	Year          *int64
	FilePath      *string
	Size          *int64
	DurationTicks *int64
	SeriesName    string // episode 的剧名（空则用 Name）
	Season        *int64
	Episode       *int64
}

// Comment 是一条弹幕（站内与外部同形，合并下发）。
type Comment struct {
	Position float64
	Text     string
	Mode     int64
	Color    int64
}

// Source 是一个外部弹幕源客户端。BaseURL 含 token 路径段，
// 接口在其下 /api/v2/*。Timeout 有界，不拖播放主链路。
type Source struct {
	BaseURL string
	Timeout time.Duration
	Client  *http.Client // nil 时按 Timeout 建
}

// CandidateFilenames 生成匹配候选名：真实文件名优先，其次
// 「剧名 SxxExx.mp4」/「片名 年份.mp4」（LogVar match 从文件名
// 提取标题/季/集）。
func CandidateFilenames(item Item) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if item.FilePath != nil && *item.FilePath != "" {
		p := strings.ReplaceAll(*item.FilePath, "\\", "/")
		parts := strings.Split(p, "/")
		add(parts[len(parts)-1])
	}
	switch item.Type {
	case "episode":
		title := item.SeriesName
		if title == "" {
			title = item.Name
		}
		if item.Season != nil && item.Episode != nil {
			add(fmt.Sprintf("%s S%02dE%02d.mp4", title, *item.Season, *item.Episode))
		} else if title != "" {
			add(title + ".mp4")
		}
	case "movie":
		if item.Name != "" && item.Year != nil {
			add(fmt.Sprintf("%s %d.mp4", item.Name, *item.Year))
		} else if item.Name != "" {
			add(item.Name + ".mp4")
		}
	}
	return out
}

type cacheEntry struct {
	at       time.Time
	ttl      time.Duration
	comments []Comment
}

var (
	cacheMu  sync.Mutex
	cache    = map[string]cacheEntry{}
	inflight = map[string]chan struct{}{}
)

func cacheKey(base string, itemID int64) string {
	return base + "|" + strconv.FormatInt(itemID, 10)
}

// FetchBounded 是起播路径的取弹幕口径：缓存命中立即回；未命中
// 只等 wait 这么久，超时先回空（站内弹幕照常下发），外部源的
// 匹配+取弹幕转后台单飞继续跑、结果进缓存。外部源慢（实测
// 匹配+取弹幕合计 4 秒级）绝不许拖住起播。wait<=0 时不等待、
// 只触发后台填充。
func (s *Source) FetchBounded(ctx context.Context, item Item, wait time.Duration) []Comment {
	comments, _ := s.FetchBoundedState(ctx, item, wait)
	return comments
}

// FetchBoundedState 同 FetchBounded，另回 pending：true 表示外部
// 源还在后台填充、本次回的不是最终结果，调用方（网页播放器）
// 必须短间隔重试同一时间窗——2026-12-30 实测首窗因 1.2 秒
// 有界等待超时回空、前端又不重试首窗，用户前两分钟看不到
// 任何弹幕。缓存命中（含已确认的空结果）pending=false，
// 不许让前端对真无弹幕的条目无限重试。
func (s *Source) FetchBoundedState(ctx context.Context, item Item, wait time.Duration) ([]Comment, bool) {
	base := strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	if base == "" || (item.Type != "movie" && item.Type != "episode") {
		return nil, false
	}
	key := cacheKey(base, item.ID)
	if comments, hit := cacheGet(key); hit {
		return comments, false
	}
	done := s.startFetch(base, key, item)
	if wait <= 0 {
		return nil, true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		comments, hit := cacheGet(key)
		return comments, !hit
	case <-timer.C:
		return nil, true
	case <-ctx.Done():
		return nil, true
	}
}

// startFetch 单飞启动后台填充：同键已有在途直接复用其完成信号。
// 后台 ctx 与请求解耦、总时长以 Source.Timeout 为界（匹配+取
// 弹幕合计，不再是每请求各一份）。
func (s *Source) startFetch(base, key string, item Item) chan struct{} {
	cacheMu.Lock()
	if done, flying := inflight[key]; flying {
		cacheMu.Unlock()
		return done
	}
	done := make(chan struct{})
	inflight[key] = done
	cacheMu.Unlock()
	go func() {
		defer func() {
			cacheMu.Lock()
			delete(inflight, key)
			cacheMu.Unlock()
			close(done)
			_ = recover()
		}()
		timeout := s.Timeout
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		s.fetchAndCache(ctx, base, key, item)
	}()
	return done
}

func cacheGet(key string) ([]Comment, bool) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if entry, hit := cache[key]; hit && time.Since(entry.at) < entry.ttl {
		return entry.comments, true
	}
	return nil, false
}

// Fetch 取条目的外部弹幕（全集，一次拉完后缓存）。匹配不到、
// 源挂了、超时一律静默降级为空，不报错打扰播放。缓存 TTL：
// 成功 10 分钟、无匹配 5 分钟、源故障 1 分钟（同集不重复打源）。
// 起播路径请用 FetchBounded；Fetch 只留给不怕等的调用方。
func (s *Source) Fetch(ctx context.Context, item Item) []Comment {
	base := strings.TrimRight(strings.TrimSpace(s.BaseURL), "/")
	if base == "" || (item.Type != "movie" && item.Type != "episode") {
		return nil
	}
	key := cacheKey(base, item.ID)
	if comments, hit := cacheGet(key); hit {
		return comments
	}
	return s.fetchAndCache(ctx, base, key, item)
}

func (s *Source) fetchAndCache(ctx context.Context, base, key string, item Item) []Comment {
	put := func(comments []Comment, ttl time.Duration) {
		cacheMu.Lock()
		if len(cache) >= 512 {
			cache = map[string]cacheEntry{}
		}
		cache[key] = cacheEntry{at: time.Now(), ttl: ttl, comments: comments}
		cacheMu.Unlock()
	}
	// 候选名逐个尝试：真实文件名优先，没匹配上（isMatched=false）
	// 继续试下一个候选（如「剧名 SxxExx.mp4」）——原先每个分支都在
	// 首轮 return，第二候选永远轮不到，真实文件名带压制组后缀时
	// 外部弹幕必然为空。源故障（failed）才提前收手，1 分钟后再试。
	for _, fileName := range CandidateFilenames(item) {
		epID, shift, failed := s.match(ctx, base, item, fileName)
		if failed {
			put(nil, time.Minute)
			return nil
		}
		if epID == nil {
			continue
		}
		comments := s.comments(ctx, base, *epID, shift)
		if comments == nil {
			put(nil, time.Minute)
			return nil
		}
		put(comments, 10*time.Minute)
		return comments
	}
	put(nil, 5*time.Minute)
	return nil
}

func (s *Source) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &http.Client{Timeout: timeout}
}

func (s *Source) upstreamJSON(ctx context.Context, method, target string, body any) (map[string]any, bool) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, false
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, false
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, false
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, false
	}
	return out, true
}

// match 调 /api/v2/match。failed=true 表示源故障（网络/非 200/
// 解析失败），false 表示源正常但没匹配上。
func (s *Source) match(ctx context.Context, base string, item Item, fileName string) (epID *int64, shift float64, failed bool) {
	var size int64
	if item.Size != nil {
		size = *item.Size
	}
	var durationSec int64
	if item.DurationTicks != nil {
		durationSec = *item.DurationTicks / 10_000_000
	}
	data, ok := s.upstreamJSON(ctx, http.MethodPost, base+"/api/v2/match", map[string]any{
		"fileName":      fileName,
		"fileHash":      "",
		"fileSize":      size,
		"videoDuration": durationSec,
		"matchMode":     "fileNameOnly",
	})
	if !ok {
		return nil, 0, true
	}
	success, _ := data["success"].(bool)
	isMatched, _ := data["isMatched"].(bool)
	matches, _ := data["matches"].([]any)
	if !success || !isMatched || len(matches) == 0 {
		return nil, 0, false
	}
	first, _ := matches[0].(map[string]any)
	if first == nil {
		return nil, 0, false
	}
	epFloat, has := first["episodeId"].(float64)
	if !has {
		return nil, 0, false
	}
	id := int64(epFloat)
	if sv, has := first["shift"].(float64); has {
		shift = sv
	}
	return &id, shift, false
}

func (s *Source) comments(ctx context.Context, base string, episodeID int64, shift float64) []Comment {
	data, ok := s.upstreamJSON(ctx, http.MethodGet,
		fmt.Sprintf("%s/api/v2/comment/%d", base, episodeID), nil)
	if !ok {
		return nil
	}
	arr, isArr := data["comments"].([]any)
	if !isArr {
		return nil
	}
	out := []Comment{}
	for _, entry := range arr {
		obj, isObj := entry.(map[string]any)
		if !isObj {
			continue
		}
		text, _ := obj["m"].(string)
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		var position float64
		posOK := false
		mode := int64(1)
		color := int64(16777215)
		if ps, isStr := obj["p"].(string); isStr {
			parts := strings.Split(ps, ",")
			if f, ferr := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64); ferr == nil {
				position, posOK = f, true
			}
			if len(parts) >= 3 {
				if n, perr := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64); perr == nil {
					mode = n
				}
				if n, perr := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64); perr == nil {
					color = n
				}
			}
		}
		if !posOK {
			if tv, has := obj["t"].(float64); has {
				position, posOK = tv, true
			}
		}
		if !posOK {
			continue
		}
		if color < 0 || color > 16777215 {
			color = 16777215
		}
		pos := position + shift
		if pos < 0 {
			pos = 0
		}
		out = append(out, Comment{Position: pos, Text: text, Mode: mode, Color: color})
		// 解析期安全上限（防异常源把内存吃满；正常源整集在数万
		// 量级）。真正的下发上限在排序后均匀抽样，见下。
		if len(out) >= 200000 {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Position < out[j].Position })
	// 整集上限 30000：超了均匀抽样保留全片覆盖，不许头截断——
	// 2026-12-31 实测热门综艺单集 31250 条，头截断把 2713 秒
	// 之后的弹幕全丢了（片尾 200 秒静默）。
	return SampleEvenly(out, 30000)
}

// SampleEvenly 把已按时间排序的弹幕均匀抽样到至多 max 条：
// 首尾必留、中间等距取。超限时头截断会让时间窗后段整段静默
// （2026-12-31 实测：180 秒窗内 1600–2400 条、limit 500 头
// 截断后只有每窗前 32–69 秒有弹幕），均匀抽样保全窗覆盖，
// 密度由前端同屏上限再收。max<=0 回空；未超限原样回。
func SampleEvenly(all []Comment, max int) []Comment {
	if max <= 0 {
		return []Comment{}
	}
	if len(all) <= max {
		return all
	}
	if max == 1 {
		return []Comment{all[0]}
	}
	out := make([]Comment, 0, max)
	last := len(all) - 1
	for i := 0; i < max; i++ {
		out = append(out, all[i*last/(max-1)])
	}
	return out
}

// Window 取时间窗 [start, end] 内的弹幕（网页播放器分片拉取）。
func Window(all []Comment, start, end float64) []Comment {
	out := []Comment{}
	for _, c := range all {
		if c.Position >= start && c.Position <= end {
			out = append(out, c)
		}
	}
	return out
}

// RenderXML 把站内 + 外部弹幕合并成 B 站形态 XML（第三方播放器
// 兼容口与弹幕 API 公开下发共用）。
func RenderXML(local, external []Comment) string {
	entries := make([]Comment, 0, len(local)+len(external))
	entries = append(entries, local...)
	entries = append(entries, external...)
	if len(entries) == 0 {
		return EmptyXML
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Position < entries[j].Position })
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="utf-8"?><i>`)
	for i, e := range entries {
		fmt.Fprintf(&sb, `<d p="%s,%d,25,%d,0,0,danmu,%d">%s</d>`,
			formatPosition(e.Position), e.Mode, e.Color, i, xmlEscape(e.Text))
	}
	sb.WriteString("</i>")
	return sb.String()
}

func formatPosition(pos float64) string {
	text := strconv.FormatFloat(pos, 'f', 3, 64)
	text = strings.TrimRight(text, "0")
	text = strings.TrimRight(text, ".")
	if text == "" || text == "-0" {
		return "0"
	}
	return text
}

func xmlEscape(text string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(text)
}
