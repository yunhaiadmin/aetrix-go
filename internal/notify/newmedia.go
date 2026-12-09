package notify

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/pathalias"
)

// 本文件是 emby_server/new_media_notify.py 的 Go 形态（E3 入库
// 播报·私聊版）：扫描完成后给全部启用中管理员推 TG 富媒体消息。
// 已退役口径逐字承接：new_media_notify_enabled 默认 "0"，显式
// 写 "1" 才发；触发只起 goroutine 立即返回，失败只记日志、
// 绝不影响扫描本身。

const (
	ConfigNewMediaEnabled  = "new_media_notify_enabled"
	ConfigNewMediaChannels = "new_media_notify_channels"

	newMediaMaxItems   = 10
	newMediaMaxTextLen = 4000
)

// MaybeNotifyNewMedia 对齐 maybe_notify_new_media：本轮无新增
// 直接返回；否则起 goroutine 做真正的活。
func (s *Service) MaybeNotifyNewMedia(libraryID int64, libraryName string, startedAt *time.Time, addedCount int) {
	if addedCount <= 0 {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log().Warn("新片入库通知失败", "library_id", libraryID, "panic", r)
			}
		}()
		s.doNotifyNewMedia(context.Background(), libraryID, libraryName, startedAt)
	}()
}

// NotifyNewMediaSync 是 doNotify 的同步形态（对拍/测试用）。
func (s *Service) NotifyNewMediaSync(ctx context.Context, libraryID int64, libraryName string, startedAt *time.Time) {
	defer func() {
		if r := recover(); r != nil {
			s.log().Warn("新片入库通知失败", "library_id", libraryID, "panic", r)
		}
	}()
	s.doNotifyNewMedia(ctx, libraryID, libraryName, startedAt)
}

func (s *Service) newMediaConfig(ctx context.Context) (bool, []string) {
	vals := s.Cfg.ReadValues(ctx, s.Pool,
		[]string{ConfigNewMediaEnabled, ConfigNewMediaChannels},
		map[string]string{ConfigNewMediaEnabled: "0", ConfigNewMediaChannels: "telegram"})
	enabled := strings.TrimSpace(vals[ConfigNewMediaEnabled]) == "1"
	var channels []string
	for _, c := range strings.Split(vals[ConfigNewMediaChannels], ",") {
		c = strings.ToLower(strings.TrimSpace(c))
		if c != "" {
			channels = append(channels, c)
		}
	}
	if len(channels) == 0 {
		channels = []string{"telegram"}
	}
	return enabled, channels
}

type newMediaItem struct {
	ID           int64
	Name         string
	ItemType     string
	Year         *int64
	Rating       *float64
	Poster       string
	EpisodeCount int64
}

type newMediaGroup struct {
	SeriesID int64
	Name     string
	Season   *int64
	Count    int64
	Poster   string
}

type newMediaSummary struct {
	Items         []newMediaItem
	Total         int64
	EpisodeGroups []newMediaGroup
}

func (s *Service) doNotifyNewMedia(ctx context.Context, libraryID int64, libraryName string, startedAt *time.Time) {
	enabled, channels := s.newMediaConfig(ctx)
	if !enabled {
		return
	}
	if startedAt == nil {
		return
	}
	collectionType := s.libraryCollectionType(ctx, libraryID)
	summary := s.summarizeNewItems(ctx, libraryID, *startedAt)
	if summary == nil {
		return
	}
	emoji := libraryEmoji(libraryName, collectionType)
	text := buildNewMediaMessage(emoji, libraryName, summary)
	text = pathalias.AliasTextWithDB(ctx, s.Pool, text)
	photos := collectNewMediaPhotos(summary)
	staffIDs := s.staffIDs(ctx)
	if len(staffIDs) == 0 {
		s.log().Warn("新片入库通知：没有启用中的管理员，跳过发送")
		return
	}
	s.sendNewMediaToStaff(ctx, staffIDs, text, photos, channels)
}

func (s *Service) libraryCollectionType(ctx context.Context, libraryID int64) string {
	var ct *string
	err := s.Pool.QueryRow(ctx,
		`SELECT collection_type FROM emby_libraries WHERE id = $1`, libraryID).Scan(&ct)
	if err != nil || ct == nil {
		if err != nil {
			s.log().Warn("查库类型失败", "library_id", libraryID, "error", err)
		}
		return ""
	}
	return *ct
}

// libraryEmoji 对齐 _library_emoji（名字关键词优先序逐字承接）。
func libraryEmoji(libraryName, collectionType string) string {
	name := libraryName
	for _, k := range []string{"动漫", "动画", "番剧"} {
		if strings.Contains(name, k) {
			return "📚"
		}
	}
	if collectionType == "movies" || strings.Contains(name, "电影") || strings.Contains(name, "movie") {
		return "🎬"
	}
	if collectionType == "tvshows" || strings.Contains(name, "剧") ||
		strings.Contains(name, "综艺") || strings.Contains(name, "演唱会") {
		return "📺"
	}
	return "📚"
}

func (s *Service) summarizeNewItems(ctx context.Context, libraryID int64, startedAt time.Time) *newMediaSummary {
	// 新剧/新电影：总数 + 前 10 条（date_added 升序）。
	var total int64
	err := s.Pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_items
		 WHERE library_id = $1 AND date_added >= $2 AND item_type IN ('series', 'movie')`,
		libraryID, startedAt).Scan(&total)
	if err != nil {
		s.log().Warn("新片入库汇总失败", "error", err)
		return nil
	}
	rows, err := s.Pool.Query(ctx,
		`SELECT id, name, item_type, production_year, community_rating, primary_image_url
		 FROM emby_items
		 WHERE library_id = $1 AND date_added >= $2 AND item_type IN ('series', 'movie')
		 ORDER BY date_added LIMIT $3`,
		libraryID, startedAt, newMediaMaxItems)
	if err != nil {
		return nil
	}
	var items []newMediaItem
	var seriesIDs []int64
	for rows.Next() {
		var it newMediaItem
		var name, poster *string
		if err := rows.Scan(&it.ID, &name, &it.ItemType, &it.Year, &it.Rating, &poster); err != nil {
			continue
		}
		it.Name = strings.TrimSpace(strOr(name, ""))
		if it.Name == "" {
			it.Name = fmt.Sprintf("条目#%d", it.ID)
		}
		it.Poster = safeURL(strOr(poster, ""))
		items = append(items, it)
		if it.ItemType == "series" {
			seriesIDs = append(seriesIDs, it.ID)
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return nil
	}
	// 本轮各新剧的新增集数。
	epCountBySeries := map[int64]int64{}
	if len(seriesIDs) > 0 {
		crows, err := s.Pool.Query(ctx,
			`SELECT series_id, count(id) FROM emby_items
			 WHERE library_id = $1 AND date_added >= $2 AND item_type = 'episode'
			   AND series_id = ANY($3)
			 GROUP BY series_id`,
			libraryID, startedAt, seriesIDs)
		if err == nil {
			for crows.Next() {
				var sid, cnt int64
				if err := crows.Scan(&sid, &cnt); err == nil {
					epCountBySeries[sid] = cnt
				}
			}
			crows.Close()
		}
	}
	for i := range items {
		if items[i].ItemType == "series" {
			items[i].EpisodeCount = epCountBySeries[items[i].ID]
		}
	}
	// 老剧出新集：按 (series_id, season_number) 分组计数。
	grows, err := s.Pool.Query(ctx,
		`SELECT series_id, season_number, count(id) FROM emby_items
		 WHERE library_id = $1 AND date_added >= $2 AND item_type = 'episode'
		 GROUP BY series_id, season_number`,
		libraryID, startedAt)
	if err != nil {
		return nil
	}
	type epRow struct {
		sid    *int64
		season *int64
		cnt    int64
	}
	var epRows []epRow
	newSeries := map[int64]bool{}
	for _, it := range items {
		if it.ItemType == "series" {
			newSeries[it.ID] = true
		}
	}
	for grows.Next() {
		var r epRow
		if err := grows.Scan(&r.sid, &r.season, &r.cnt); err != nil {
			continue
		}
		if r.sid != nil && newSeries[*r.sid] {
			continue
		}
		epRows = append(epRows, r)
	}
	grows.Close()
	if grows.Err() != nil {
		return nil
	}
	// 剧元信息（名/海报）。
	meta := map[int64]struct {
		name   string
		poster string
	}{}
	var sids []int64
	seenSid := map[int64]bool{}
	for _, r := range epRows {
		if r.sid != nil && !seenSid[*r.sid] {
			seenSid[*r.sid] = true
			sids = append(sids, *r.sid)
		}
	}
	sort.Slice(sids, func(i, j int) bool { return sids[i] < sids[j] })
	if len(sids) > 0 {
		mrows, err := s.Pool.Query(ctx,
			`SELECT id, name, primary_image_url FROM emby_items WHERE id = ANY($1)`, sids)
		if err == nil {
			for mrows.Next() {
				var id int64
				var name, poster *string
				if err := mrows.Scan(&id, &name, &poster); err != nil {
					continue
				}
				n := strings.TrimSpace(strOr(name, ""))
				if n == "" {
					n = fmt.Sprintf("剧集#%d", id)
				}
				meta[id] = struct {
					name   string
					poster string
				}{n, safeURL(strOr(poster, ""))}
			}
			mrows.Close()
		}
	}
	sort.SliceStable(epRows, func(i, j int) bool {
		ni, nj := "", ""
		if epRows[i].sid != nil {
			ni = meta[*epRows[i].sid].name
		}
		if epRows[j].sid != nil {
			nj = meta[*epRows[j].sid].name
		}
		if ni != nj {
			return ni < nj
		}
		var si, sj int64
		if epRows[i].season != nil {
			si = *epRows[i].season
		}
		if epRows[j].season != nil {
			sj = *epRows[j].season
		}
		return si < sj
	})
	var groups []newMediaGroup
	for _, r := range epRows {
		g := newMediaGroup{Count: r.cnt, Season: r.season, Name: "未知剧集"}
		if r.sid != nil {
			g.SeriesID = *r.sid
			if m, ok := meta[*r.sid]; ok {
				g.Name = m.name
				g.Poster = m.poster
			}
		}
		groups = append(groups, g)
	}
	if total == 0 && len(groups) == 0 {
		return nil
	}
	return &newMediaSummary{Items: items, Total: total, EpisodeGroups: groups}
}

func strOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}

// safeURL 对齐 _safe_url：只接受 http(s)。
func safeURL(u string) string {
	u = strings.TrimSpace(u)
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		return u
	}
	return ""
}

func fmtRating(r *float64) string {
	if r == nil || *r <= 0 {
		return ""
	}
	return fmt.Sprintf("%.1f", *r)
}

// buildNewMediaMessage 对齐 _build_message。
func buildNewMediaMessage(emoji, libraryName string, summary *newMediaSummary) string {
	lines := []string{
		fmt.Sprintf("%s <b>新片入库 · %s</b>", emoji, pyHTMLEscape(libraryName)),
		"",
	}
	for _, it := range summary.Items {
		name := pyHTMLEscape(it.Name)
		var kind string
		if it.ItemType == "movie" {
			kind = "🎬 电影"
		} else if it.EpisodeCount > 0 {
			kind = fmt.Sprintf("📺 %d 集", it.EpisodeCount)
		} else {
			kind = "📺 剧集"
		}
		var metaParts []string
		if it.Year != nil {
			metaParts = append(metaParts, fmt.Sprintf("📅 %d", *it.Year))
		}
		metaParts = append(metaParts, kind)
		if r := fmtRating(it.Rating); r != "" {
			metaParts = append(metaParts, "⭐ "+r)
		}
		lines = append(lines, fmt.Sprintf("<b>《%s》</b>", name))
		lines = append(lines, strings.Join(metaParts, " · "))
		lines = append(lines, "")
	}
	groups := summary.EpisodeGroups
	if len(groups) > 0 {
		shown := groups
		if len(shown) > newMediaMaxItems {
			shown = shown[:newMediaMaxItems]
		}
		for _, g := range shown {
			name := pyHTMLEscape(g.Name)
			seasonTxt := ""
			if g.Season != nil {
				seasonTxt = fmt.Sprintf("第 %d 季", *g.Season)
			}
			lines = append(lines,
				fmt.Sprintf("🎬 <b>《%s》</b>%s新增 %d 集", name, seasonTxt, g.Count))
		}
		if len(groups) > newMediaMaxItems {
			lines = append(lines, fmt.Sprintf("<i>…等 %d 部剧有更新</i>", len(groups)))
		}
	}
	if summary.Total > int64(len(summary.Items)) {
		lines = append(lines, "")
		lines = append(lines, fmt.Sprintf("<i>…等共 %d 部新片</i>", summary.Total))
	}
	text := strings.TrimRight(strings.Join(lines, "\n"), " \t\r\n")
	for len([]rune(text)) > newMediaMaxTextLen && len(lines) > 3 {
		lines = lines[:len(lines)-1]
		text = strings.TrimRight(strings.Join(lines, "\n"), " \t\r\n")
	}
	return text
}

// collectNewMediaPhotos 对齐 _collect_photos（去重、最多 10）。
func collectNewMediaPhotos(summary *newMediaSummary) []string {
	var photos []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			photos = append(photos, p)
		}
	}
	for _, it := range summary.Items {
		add(it.Poster)
	}
	for _, g := range summary.EpisodeGroups {
		add(g.Poster)
	}
	if len(photos) > 10 {
		photos = photos[:10]
	}
	return photos
}

func (s *Service) staffIDs(ctx context.Context) []int64 {
	rows, err := s.Pool.Query(ctx,
		`SELECT id FROM web_users WHERE is_staff = true AND is_active = true ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

var plainTextTagRe = regexp.MustCompile(`</?(b|i|u|code)[^>]*>`)

// toPlainText 对齐 _to_plain_text。
func toPlainText(htmlText string) string {
	return html.UnescapeString(plainTextTagRe.ReplaceAllString(htmlText, ""))
}

// sendNewMediaToStaff 对齐 _send_to_staff：TG 走 send_rich、
// 其余渠道走文本投递；逐人失败只记日志（扇出走有界池，结果
// 与顺序无关——每人独立投递）。
func (s *Service) sendNewMediaToStaff(ctx context.Context, staffIDs []int64, text string, photos []string, channels []string) {
	loaded := s.ChannelNames(ctx)
	var valid []string
	for _, c := range channels {
		if loaded[c] {
			valid = append(valid, c)
		}
	}
	if len(valid) == 0 {
		s.log().Warn("新片入库通知：配置的渠道都不可用，跳过", "channels", channels)
		return
	}
	var tgChannel *TelegramChannel
	var otherChannels []string
	for _, c := range valid {
		if c == "telegram" {
			tgChannel = s.TelegramChannel(ctx)
		} else {
			otherChannels = append(otherChannels, c)
		}
	}
	chatMap := map[int64]int64{}
	if tgChannel != nil {
		rows, err := s.Pool.Query(ctx,
			`SELECT id, telegram_id FROM web_users
			 WHERE id = ANY($1) AND telegram_id IS NOT NULL`, staffIDs)
		if err == nil {
			for rows.Next() {
				var id, tg int64
				if err := rows.Scan(&id, &tg); err == nil {
					chatMap[id] = tg
				}
			}
			rows.Close()
		}
	}
	// 与 Python _send_to_staff 同形：按 staff 顺序逐个投递
	// （单个失败只记日志）；顺序即出站调用序，对拍可比。
	for _, staffID := range staffIDs {
		id := staffID
		func() {
			defer func() {
				if r := recover(); r != nil {
					s.log().Warn("新片入库通知投递异常", "staff_id", id, "panic", r)
				}
			}()
			if tgChannel != nil {
				chatID, ok := chatMap[id]
				if !ok {
					s.log().Warn("新片入库通知：管理员未绑定 TG，跳过", "staff_id", id)
				} else {
					ok2, errText := tgChannel.SendRich(ctx, chatID, text, photos, "新片入库通知")
					if !ok2 {
						s.log().Warn("新片入库通知 TG 投递失败",
							"staff_id", id, "error", errText)
					}
				}
			}
			for _, ch := range otherChannels {
				results := s.Send(ctx, id, "新片入库通知", toPlainText(text), SendOptions{
					Channels:    []string{ch},
					MessageType: "system",
				})
				anyOK := false
				for _, v := range results {
					if v {
						anyOK = true
					}
				}
				if !anyOK {
					s.log().Warn("新片入库通知投递失败",
						"staff_id", id, "channel", ch, "results", results)
				}
			}
		}()
	}
}
