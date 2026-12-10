// digest.go 对齐 tg_bot/updatedigest.py：TG「更新入库」攒批
// 播报（水位主轨＋全量副轨、4096 分片、永久错死信、保留期清理）。
package tgbot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/pathalias"
)

const (
	digestEnabledKey       = "bot_update_digest_enabled"
	digestIntervalKey      = "bot_update_digest_interval_minutes"
	digestTargetKey        = "bot_update_digest_chat_id"
	digestLastRunKey       = "bot_update_digest_last_run"
	digestSeededKey        = "bot_update_digest_seeded"
	digestPruneLastRunKey  = "bot_update_digest_prune_last_run"
	digestWatermarkKey     = "bot_update_digest_watermark"
	digestBackfillLastKey  = "bot_update_digest_backfill_last_run"
	digestDefaultInterval  = 30
	digestWindowDays       = 14
	digestRetentionDays    = 90
	digestPruneBatchSize   = 10000
	digestPruneMaxBatches  = 10
	digestPruneIntervalHrs = 24
	digestMessageLimit     = 4096
	digestUnitMargin       = 16
	digestEpisodeFetchCap  = 20000
	digestWatermarkOverlap = 5 // 分钟
	digestBackfillInterval = 1 // 小时
)

// DigestTargetChatID 对齐 updatedigest.target_chat_id：回
// (目标, 是否有目标)；目标可能是频道字符串或群 id。
func (b *Bot) DigestTargetChatID(ctx context.Context) (any, bool) {
	raw := b.ReadCfg(ctx, digestTargetKey, "")
	if raw != "" {
		return raw, true
	}
	gid := b.TargetGroupID(ctx)
	if gid == nil {
		return nil, false
	}
	return *gid, true
}

// DigestEnabled 对齐 updatedigest.digest_enabled。
func (b *Bot) DigestEnabled(ctx context.Context) bool {
	raw := strings.ToLower(b.ReadCfg(ctx, digestEnabledKey, "true"))
	switch raw {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// DigestIntervalMinutes 对齐 updatedigest.interval_minutes。
func (b *Bot) DigestIntervalMinutes(ctx context.Context) int {
	v, err := strconv.Atoi(b.ReadCfg(ctx, digestIntervalKey, strconv.Itoa(digestDefaultInterval)))
	if err != nil {
		v = digestDefaultInterval
	}
	if v < 1 {
		v = 1
	}
	if v > 1440 {
		v = 1440
	}
	return v
}

const digestIdentityClause = `((item_type IN ('movie','series','season','episode') AND has_identity IS TRUE)
	OR item_type NOT IN ('movie','series','season','episode'))`

// digestBaseWhere 是 _base_conditions 的 SQL 形态（$1=window_start；
// extra 非空时追加 $2/$3 的水位主轨下界）。
func digestBaseWhere(extra bool) string {
	w := `deleted_at IS NULL AND is_hidden = false AND merged_into_id IS NULL
		AND is_announced IS NOT TRUE
		AND date_added IS NOT NULL AND date_added >= $1
		AND NOT EXISTS (SELECT 1 FROM tg_update_digest_sent s WHERE s.item_id = emby_items.id)
		AND ` + digestIdentityClause
	if extra {
		w += ` AND (date_added >= $2 OR id > $3)`
	}
	return w
}

// seedBaseline 对齐 updatedigest._seed_baseline。
func (b *Bot) seedBaseline(ctx context.Context, now time.Time) int {
	windowStart := now.AddDate(0, 0, -digestWindowDays)
	total := 0
	for _, itemType := range []string{"movie", "episode"} {
		tag, err := b.Pool.Exec(ctx,
			`INSERT INTO tg_update_digest_sent (item_id, kind, sent_at)
			 SELECT id, 'baseline', $2 FROM emby_items
			  WHERE item_type = $3 AND `+digestBaseWhere(false),
			windowStart, now, itemType)
		if err != nil {
			b.log().Error("updatedigest 基线种子失败", "type", itemType, "error", err)
			continue
		}
		total += int(tag.RowsAffected())
	}
	b.WriteCfg(ctx, map[string]string{digestSeededKey: "1"})
	b.log().Info("updatedigest 基线种子完成", "rows", total)
	return total
}

func (b *Bot) collectDigestMovies(ctx context.Context, windowStart time.Time, extra *digestExtra) []*Item {
	q := `SELECT ` + itemCols + ` FROM emby_items WHERE item_type = 'movie' AND ` +
		digestBaseWhere(extra != nil) + ` ORDER BY date_added ASC, id ASC`
	var rows pgx.Rows
	var err error
	if extra != nil {
		rows, err = b.Pool.Query(ctx, q, windowStart, extra.Since, extra.WatermarkID)
	} else {
		rows, err = b.Pool.Query(ctx, q, windowStart)
	}
	if err != nil {
		return nil
	}
	items, _ := scanItems(rows)
	return items
}

type digestExtra struct {
	Since       time.Time
	WatermarkID int64
}

// EpisodeGroup 是 digest 的剧集组。
type EpisodeGroup struct {
	Series     *Item
	Season     int
	Episodes   []*Item
	FirstAdded *time.Time
}

func (b *Bot) resolveSeriesMap(ctx context.Context, episodes []*Item) map[int64]*Item {
	wanted := map[int64]bool{}
	parentIDs := map[int64]bool{}
	for _, ep := range episodes {
		if ep.SeriesID != nil && *ep.SeriesID != 0 {
			wanted[*ep.SeriesID] = true
		} else if ep.ParentID != nil {
			parentIDs[*ep.ParentID] = true
		}
	}
	parents := map[int64]*Item{}
	if len(parentIDs) > 0 {
		ids := make([]int64, 0, len(parentIDs))
		for id := range parentIDs {
			ids = append(ids, id)
		}
		parents = b.ItemsByIDs(ctx, ids)
	}
	for _, ep := range episodes {
		if (ep.SeriesID == nil || *ep.SeriesID == 0) && ep.ParentID != nil {
			if parent := parents[*ep.ParentID]; parent != nil &&
				parent.SeriesID != nil && *parent.SeriesID != 0 {
				wanted[*parent.SeriesID] = true
			}
		}
	}
	if len(wanted) == 0 {
		return map[int64]*Item{}
	}
	ids := make([]int64, 0, len(wanted))
	for id := range wanted {
		ids = append(ids, id)
	}
	return b.ItemsByIDs(ctx, ids)
}

func (b *Bot) collectEpisodeGroups(ctx context.Context, windowStart time.Time, extra *digestExtra) []*EpisodeGroup {
	q := `SELECT ` + itemCols + ` FROM emby_items WHERE item_type = 'episode' AND ` +
		digestBaseWhere(extra != nil) +
		` ORDER BY date_added ASC, id ASC LIMIT ` + strconv.Itoa(digestEpisodeFetchCap)
	var rows pgx.Rows
	var err error
	if extra != nil {
		rows, err = b.Pool.Query(ctx, q, windowStart, extra.Since, extra.WatermarkID)
	} else {
		rows, err = b.Pool.Query(ctx, q, windowStart)
	}
	if err != nil {
		return nil
	}
	eps, _ := scanItems(rows)
	if len(eps) >= digestEpisodeFetchCap {
		b.log().Warn("updatedigest 新集取数命中安全帽，本批之后的集顺延下批",
			"cap", digestEpisodeFetchCap)
	}
	if len(eps) == 0 {
		return nil
	}
	seriesMap := b.resolveSeriesMap(ctx, eps)
	parentsCache := map[int64]*Item{}
	parentOf := func(id int64) *Item {
		if p, ok := parentsCache[id]; ok {
			return p
		}
		p := b.ItemByID(ctx, id)
		if p != nil {
			parentsCache[id] = p
		}
		return p
	}
	type groupKey struct {
		seriesID int64
		season   int
	}
	groups := map[groupKey]*EpisodeGroup{}
	// 无集号单集正常成组（不编造集号，渲染按集数）；仍被丢弃的行
	// （缺 series 链接、series 行缺失、缺 season）只记数、不静默。
	var dropNoSeries, dropNoSeriesRow, dropNoSeason int
	for _, ep := range eps {
		var seriesID *int64
		if ep.SeriesID != nil && *ep.SeriesID != 0 {
			seriesID = ep.SeriesID
		} else if ep.ParentID != nil {
			if parent := parentOf(*ep.ParentID); parent != nil {
				seriesID = parent.SeriesID
			}
		}
		if seriesID == nil {
			dropNoSeries++
			continue
		}
		series := seriesMap[*seriesID]
		if series == nil {
			dropNoSeriesRow++
			continue
		}
		var season *int
		if ep.SeasonNumber != nil {
			season = ep.SeasonNumber
		} else if ep.ParentID != nil {
			if parent := parentOf(*ep.ParentID); parent != nil {
				season = parent.SeasonNumber
			}
		}
		if season == nil {
			dropNoSeason++
			continue
		}
		key := groupKey{seriesID: series.ID, season: *season}
		g := groups[key]
		if g == nil {
			g = &EpisodeGroup{Series: series, Season: *season, FirstAdded: ep.DateAdded}
			groups[key] = g
		}
		g.Episodes = append(g.Episodes, ep)
		if ep.DateAdded != nil && (g.FirstAdded == nil || ep.DateAdded.Before(*g.FirstAdded)) {
			g.FirstAdded = ep.DateAdded
		}
	}
	if dropped := dropNoSeries + dropNoSeriesRow + dropNoSeason; dropped > 0 {
		b.log().Warn("updatedigest 成组丢弃行", "total", dropped,
			"no_series", dropNoSeries, "no_series_row", dropNoSeriesRow, "no_season", dropNoSeason)
	}
	ordered := make([]*EpisodeGroup, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	sort.Slice(ordered, func(i, j int) bool {
		fi, fj := ordered[i].FirstAdded, ordered[j].FirstAdded
		if fi == nil || fj == nil {
			if (fi == nil) != (fj == nil) {
				return fi == nil
			}
		} else if !fi.Equal(*fj) {
			return fi.Before(*fj)
		}
		return ordered[i].Series.ID < ordered[j].Series.ID
	})
	return ordered
}

func titleWithYear(item *Item) string {
	name := strings.TrimSpace(item.Name)
	if item.ProductionYear != nil && *item.ProductionYear != 0 {
		return fmt.Sprintf("%s (%d)", name, *item.ProductionYear)
	}
	return name
}

// FormatMovieLine 对齐 updatedigest.format_movie_line。
func FormatMovieLine(item *Item) string { return "🎬" + titleWithYear(item) }

// episodeSegmentParts 对齐 updatedigest._episode_segment_parts。
func episodeSegmentParts(numbers []int) []string {
	nums := sortedUniqueInts(numbers)
	if len(nums) == 0 {
		return nil
	}
	type seg struct{ a, b int }
	var segs []seg
	start, prev := nums[0], nums[0]
	for _, n := range nums[1:] {
		if n == prev+1 {
			prev = n
			continue
		}
		segs = append(segs, seg{start, prev})
		start, prev = n, n
	}
	segs = append(segs, seg{start, prev})
	var out []string
	for _, s := range segs {
		if s.a == s.b {
			out = append(out, fmt.Sprintf("E%02d", s.a))
		} else {
			out = append(out, fmt.Sprintf("E%02d-E%02d", s.a, s.b))
		}
	}
	return out
}

func sortedUniqueInts(in []int) []int {
	seen := map[int]bool{}
	var out []int
	for _, n := range in {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

// FormatEpisodeLine 对齐 updatedigest.format_episode_line。
// 有集号的段保持原样；无集号单集不编造集号，只追加“新增 N 集”
// （全组无集号时行尾为“S01 新增 N 集”）。
func FormatEpisodeLine(g *EpisodeGroup) string {
	var numbers []int
	unnumbered := 0
	for _, ep := range g.Episodes {
		if ep.EpisodeNumber != nil {
			numbers = append(numbers, *ep.EpisodeNumber)
		} else {
			unnumbered++
		}
	}
	segs := episodeSegmentParts(numbers)
	if unnumbered > 0 {
		segs = append(segs, fmt.Sprintf("新增 %d 集", unnumbered))
	}
	suffix := strings.Join(segs, "、")
	if len(numbers) == 0 && unnumbered > 0 {
		suffix = " " + suffix
	}
	return fmt.Sprintf("📺%s S%02d%s", titleWithYear(g.Series), g.Season, suffix)
}

type digestUnit struct {
	Text          string
	Section       string
	StartsSection bool
	Movies        []*Item
	TVGroups      []*EpisodeGroup
}

// episodeGroupUnits 对齐 updatedigest._episode_group_units。
// 有集号的段与分片逻辑保持原样；无集号单集不编造集号，按集数
// 渲染（“新增 N 集”），并挂进带该文案的 unit 随同记 sent。
func episodeGroupUnits(group *EpisodeGroup, firstGroup bool) []digestUnit {
	series := group.Series
	header := fmt.Sprintf("📺%s S%02d", titleWithYear(series), group.Season)
	var rawNumbers []int
	var unnumbered []*Item
	for _, ep := range group.Episodes {
		if ep.EpisodeNumber != nil {
			rawNumbers = append(rawNumbers, *ep.EpisodeNumber)
		} else {
			unnumbered = append(unnumbered, ep)
		}
	}
	numbers := sortedUniqueInts(rawNumbers)
	type run struct{ a, b int }
	var runs []run
	if len(numbers) > 0 {
		start, prev := numbers[0], numbers[0]
		for _, n := range numbers[1:] {
			if n == prev+1 {
				prev = n
				continue
			}
			runs = append(runs, run{start, prev})
			start, prev = n, n
		}
		runs = append(runs, run{start, prev})
	}
	parts := episodeSegmentParts(numbers)
	countPart := ""
	if len(unnumbered) > 0 {
		countPart = fmt.Sprintf("新增 %d 集", len(unnumbered))
	}
	if len(parts) == 0 && countPart == "" {
		return nil
	}
	episodes := make([]*Item, len(group.Episodes))
	copy(episodes, group.Episodes)
	// 组内按 (date_added, id) 排序，不解引用 EpisodeNumber。
	sort.SliceStable(episodes, func(i, j int) bool {
		ai, aj := episodes[i].DateAdded, episodes[j].DateAdded
		if ai != nil && aj != nil && !ai.Equal(*aj) {
			return ai.Before(*aj)
		}
		if (ai == nil) != (aj == nil) {
			return ai == nil
		}
		return episodes[i].ID < episodes[j].ID
	})
	var units []digestUnit
	type batchEntry struct {
		r       run
		hasRun  bool
		part    string
		isCount bool
	}
	var batch []batchEntry
	batchLen := 0
	flush := func(first bool) {
		if len(batch) == 0 {
			return
		}
		head := header
		if !first {
			head = header + "（续）"
		}
		prefix := ""
		if firstGroup && first {
			prefix = "电视剧更新\n"
		}
		var partStrs []string
		hasNumbered, hasCount := false, false
		for _, be := range batch {
			partStrs = append(partStrs, be.part)
			if be.hasRun {
				hasNumbered = true
			}
			if be.isCount {
				hasCount = true
			}
		}
		body := strings.Join(partStrs, "、")
		if hasCount && !hasNumbered {
			body = " " + body
		}
		text := prefix + head + body
		var subset []*Item
		for _, ep := range episodes {
			if ep.EpisodeNumber == nil {
				if hasCount {
					subset = append(subset, ep)
				}
				continue
			}
			n := *ep.EpisodeNumber
			for _, be := range batch {
				if be.hasRun && n >= be.r.a && n <= be.r.b {
					subset = append(subset, ep)
					break
				}
			}
		}
		units = append(units, digestUnit{
			Text:          text,
			Section:       "tv",
			StartsSection: firstGroup && first,
			TVGroups:      []*EpisodeGroup{{Series: group.Series, Season: group.Season, Episodes: subset, FirstAdded: group.FirstAdded}},
		})
		batch, batchLen = nil, 0
	}
	var entries []batchEntry
	for i, rn := range runs {
		entries = append(entries, batchEntry{r: rn, hasRun: true, part: parts[i]})
	}
	if countPart != "" {
		entries = append(entries, batchEntry{part: countPart, isCount: true})
	}
	for _, ent := range entries {
		part := ent.part
		cont := len(units) > 0
		headLen := runeLen(header)
		if cont {
			headLen += 3
		}
		budget := digestMessageLimit - headLen - digestUnitMargin
		add := runeLen(part)
		if len(batch) > 0 {
			add++
		}
		if len(batch) > 0 && batchLen+add > budget {
			flush(len(units) == 0)
		}
		batch = append(batch, ent)
		batchLen += add
	}
	flush(len(units) == 0)
	return units
}

// BuildDigestMessage 对齐 updatedigest.build_message。
func BuildDigestMessage(tvGroups []*EpisodeGroup, movieRows []*Item) string {
	var sections []string
	if len(tvGroups) > 0 {
		lines := []string{"电视剧更新"}
		for _, g := range tvGroups {
			lines = append(lines, FormatEpisodeLine(g))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	if len(movieRows) > 0 {
		lines := []string{"电影更新"}
		for _, m := range movieRows {
			lines = append(lines, FormatMovieLine(m))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	return strings.Join(sections, "\n\n")
}

func buildDigestUnits(tvGroups []*EpisodeGroup, movieRows []*Item) []digestUnit {
	var units []digestUnit
	for i, g := range tvGroups {
		units = append(units, episodeGroupUnits(g, i == 0)...)
	}
	for i, item := range movieRows {
		prefix := ""
		if i == 0 {
			prefix = "电影更新\n"
		}
		units = append(units, digestUnit{
			Text:          prefix + FormatMovieLine(item),
			Section:       "movie",
			StartsSection: i == 0,
			Movies:        []*Item{item},
		})
	}
	return units
}

func splitOverlongUnit(unit digestUnit, limit int) []digestUnit {
	text := unit.Text
	if runeLen(text) <= limit {
		return []digestUnit{unit}
	}
	runes := []rune(text)
	var out []digestUnit
	for i := 0; i < len(runes); i += limit {
		end := i + limit
		if end > len(runes) {
			end = len(runes)
		}
		last := end == len(runes)
		nu := unit
		nu.Text = string(runes[i:end])
		if i != 0 {
			nu.StartsSection = false
		}
		if !last {
			nu.Movies = nil
			nu.TVGroups = nil
		}
		out = append(out, nu)
	}
	return out
}

type digestChunk struct {
	Text     string
	Movies   []*Item
	TVGroups []*EpisodeGroup
}

// BuildDigestChunks 对齐 updatedigest.build_message_chunks。
func BuildDigestChunks(tvGroups []*EpisodeGroup, movieRows []*Item) []digestChunk {
	var chunks []digestChunk
	var texts []string
	var movies []*Item
	var groups []*EpisodeGroup
	sections := map[string]bool{}
	length := 0
	flush := func() {
		if len(texts) > 0 {
			chunks = append(chunks, digestChunk{
				Text: strings.Join(texts, ""), Movies: movies, TVGroups: groups,
			})
		}
		texts, movies, groups = nil, nil, nil
		sections = map[string]bool{}
		length = 0
	}
	var units []digestUnit
	for _, u := range buildDigestUnits(tvGroups, movieRows) {
		units = append(units, splitOverlongUnit(u, digestMessageLimit)...)
	}
	for _, unit := range units {
		sep := ""
		if len(texts) > 0 {
			if unit.StartsSection && !sections[unit.Section] {
				sep = "\n\n"
			} else {
				sep = "\n"
			}
		}
		if len(texts) > 0 && length+runeLen(sep)+runeLen(unit.Text) > digestMessageLimit {
			flush()
			sep = ""
		}
		if sep != "" {
			texts = append(texts, sep)
			length += runeLen(sep)
		}
		texts = append(texts, unit.Text)
		length += runeLen(unit.Text)
		movies = append(movies, unit.Movies...)
		groups = append(groups, unit.TVGroups...)
		sections[unit.Section] = true
	}
	flush()
	return chunks
}

func runeLen(s string) int { return len([]rune(s)) }

// isoFormatPython 对齐 Python datetime.isoformat()：微秒为 0 时
// 无小数段，非 0 时固定 6 位。
func isoFormatPython(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	if t.Nanosecond() == 0 {
		return base
	}
	return base + fmt.Sprintf(".%06d", t.Nanosecond()/1000)
}

// backdropFile 对齐 updatedigest._backdrop_file。
func (b *Bot) backdropFile(ctx context.Context, item *Item) string {
	local := ""
	if item.BackdropPath != nil {
		local = *item.BackdropPath
	}
	if local != "" && !strings.HasPrefix(local, "http://") && !strings.HasPrefix(local, "https://") {
		if fi, err := os.Stat(local); err == nil && !fi.IsDir() {
			return local
		}
	}
	var url string
	if item.BackdropImageURL != nil && *item.BackdropImageURL != "" {
		url = *item.BackdropImageURL
	} else if local != "" && (strings.HasPrefix(local, "http://") || strings.HasPrefix(local, "https://")) {
		url = local
	}
	if url != "" {
		path := ""
		if b.LocalizeImage != nil {
			path = b.LocalizeImage(ctx, url)
		}
		if path != "" {
			if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
				return path
			}
		}
	}
	return ""
}

// PickDigestPhotoPath 对齐 updatedigest.pick_photo_path。
func (b *Bot) PickDigestPhotoPath(ctx context.Context, movieRows []*Item, tvGroups []*EpisodeGroup) string {
	candidates := make([]*Item, 0, len(movieRows)+len(tvGroups))
	candidates = append(candidates, movieRows...)
	for _, g := range tvGroups {
		candidates = append(candidates, g.Series)
	}
	for _, item := range candidates {
		if path := b.backdropFile(ctx, item); path != "" {
			return path
		}
	}
	return ""
}

// markDigestSent 对齐 updatedigest._mark_sent：电影记 kind=movie、
// 集记 kind=episode。
func (b *Bot) markDigestSent(ctx context.Context, movies []*Item, groups []*EpisodeGroup) {
	now := wallNow()
	for _, item := range movies {
		if _, err := b.Pool.Exec(ctx,
			`INSERT INTO tg_update_digest_sent (item_id, kind, sent_at) VALUES ($1, 'movie', $2)`,
			item.ID, now); err != nil {
			b.log().Error("updatedigest 记已播失败", "item", item.ID, "error", err)
		}
	}
	for _, g := range groups {
		for _, ep := range g.Episodes {
			if _, err := b.Pool.Exec(ctx,
				`INSERT INTO tg_update_digest_sent (item_id, kind, sent_at) VALUES ($1, 'episode', $2)`,
				ep.ID, now); err != nil {
				b.log().Error("updatedigest 记已播失败", "item", ep.ID, "error", err)
			}
		}
	}
}

var digestHTTPErrRe = regexp.MustCompile(`HTTP 状态码错误: (\d+)`)

// IsPermanentSendError 对齐 updatedigest._is_permanent_send_error。
func IsPermanentSendError(errStr string) bool {
	if errStr == "" {
		return false
	}
	if strings.HasPrefix(errStr, "Telegram API 错误:") {
		return true
	}
	if m := digestHTTPErrRe.FindStringSubmatch(errStr); m != nil {
		code, _ := strconv.Atoi(m[1])
		return code >= 400 && code < 500 && code != 429
	}
	return false
}

func (b *Bot) readDtCfg(ctx context.Context, key string) *time.Time {
	raw := b.ReadCfg(ctx, key, "")
	if raw == "" {
		return nil
	}
	t, err := parseISODateTime(raw)
	if err != nil {
		return nil
	}
	return &t
}

// parseISODateTime 对齐 Python datetime.fromisoformat（常用形态）。
func parseISODateTime(raw string) (time.Time, error) {
	layouts := []string{
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, l := range layouts {
		if t, err := time.ParseInLocation(l, raw, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid iso datetime: %s", raw)
}

type digestWatermark struct {
	T  time.Time
	ID int64
}

func (b *Bot) readWatermark(ctx context.Context) *digestWatermark {
	raw := b.ReadCfg(ctx, digestWatermarkKey, "")
	if raw == "" {
		return nil
	}
	var data struct {
		T  string `json:"t"`
		ID int64  `json:"id"`
	}
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil
	}
	t, err := parseISODateTime(data.T)
	if err != nil {
		return nil
	}
	return &digestWatermark{T: t, ID: data.ID}
}

// collectDigestWindow 对齐 updatedigest._collect_window。
func (b *Bot) collectDigestWindow(ctx context.Context, now time.Time) ([]*Item, []*EpisodeGroup, bool) {
	windowStart := now.AddDate(0, 0, -digestWindowDays)
	watermark := b.readWatermark(ctx)
	backfillLast := b.readDtCfg(ctx, digestBackfillLastKey)
	full := watermark == nil || backfillLast == nil ||
		now.Sub(*backfillLast) >= time.Duration(digestBackfillInterval)*time.Hour
	var extra *digestExtra
	if !full {
		since := watermark.T.Add(-time.Duration(digestWatermarkOverlap) * time.Minute)
		if windowStart.After(since) {
			since = windowStart
		}
		extra = &digestExtra{Since: since, WatermarkID: watermark.ID}
	}
	movies := b.collectDigestMovies(ctx, windowStart, extra)
	groups := b.collectEpisodeGroups(ctx, windowStart, extra)
	return movies, groups, full
}

// advanceWatermark 对齐 updatedigest._advance_watermark。
func (b *Bot) advanceWatermark(ctx context.Context, now time.Time, full bool) {
	var maxID int64
	_ = b.Pool.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM emby_items`).Scan(&maxID)
	wmJSON, _ := json.Marshal(map[string]any{
		"t":  isoFormatPython(now),
		"id": maxID,
	})
	values := map[string]string{digestWatermarkKey: string(wmJSON)}
	if full {
		values[digestBackfillLastKey] = isoFormatPython(now)
	}
	b.WriteCfg(ctx, values)
}

// DigestResult 对齐 updatedigest.push_digest 的返回 dict。
type DigestResult struct {
	Pushed     bool
	Reason     string
	Movies     int
	TVGroups   int
	Text       string
	Chunks     int
	ChunksSent int
	Skipped    int
	Seeded     int
}

// PushDigest 对齐 updatedigest.push_digest。
// PreviewDigestText 是对拍/诊断口：按当前水位与窗口收集并
// 拼整条简报文本（不发送、不推进水位），与 push_digest 内部
// build_message 同源。
func (b *Bot) PreviewDigestText(ctx context.Context, now time.Time) string {
	movies, groups, _ := b.collectDigestWindow(ctx, now)
	return BuildDigestMessage(groups, movies)
}

func (b *Bot) PushDigest(ctx context.Context, now time.Time) DigestResult {
	empty := DigestResult{Pushed: false}
	if !b.DigestEnabled(ctx) {
		empty.Reason = "disabled"
		return empty
	}
	if b.ReadCfg(ctx, digestSeededKey, "") != "1" {
		seeded := b.seedBaseline(ctx, now)
		empty.Reason = "seeded"
		empty.Seeded = seeded
		return empty
	}
	target, hasTarget := b.DigestTargetChatID(ctx)
	if !hasTarget {
		b.log().Warn("updatedigest 未配置发送目标（频道未填且 bot_group_ids 为空），跳过播报")
		empty.Reason = "no_group"
		return empty
	}
	movieRows, tvGroups, fullCollect := b.collectDigestWindow(ctx, now)
	if len(movieRows) == 0 && len(tvGroups) == 0 {
		b.advanceWatermark(ctx, now, fullCollect)
		empty.Reason = "empty"
		return empty
	}
	text := BuildDigestMessage(tvGroups, movieRows)
	chunks := BuildDigestChunks(tvGroups, movieRows)
	rules, _ := pathalias.BuildRules(ctx, b.Pool)
	text = pathalias.AliasText(text, rules)
	for i := range chunks {
		chunks[i].Text = pathalias.AliasText(chunks[i].Text, rules)
	}
	photoPath := b.PickDigestPhotoPath(ctx, movieRows, tvGroups)
	sentMovies, sentGroups, chunksSent, skippedItems := 0, 0, 0, 0
	failed, failedTransient := false, false
	var pendingFailed []digestChunk
	for idx, chunk := range chunks {
		ok := false
		errStr := ""
		if idx == 0 && photoPath != "" && CaptionFits(chunk.Text) {
			sent, e, _ := b.Sender.SendPhotoEx(ctx, target, chunk.Text, nil, &photoPath, PMNone)
			ok, errStr = sent, e
			if !ok {
				b.log().Warn("updatedigest 发图失败，降级纯文本", "error", errStr)
			}
		}
		if !ok {
			sent, e := b.Sender.SendMessageFull(ctx, target, chunk.Text, nil, PMNone, nil)
			ok, errStr = sent, e
		}
		if !ok {
			if IsPermanentSendError(errStr) {
				pendingFailed = append(pendingFailed, chunk)
				b.log().Warn("updatedigest 单条永久失败，暂记待本轮结束判定",
					"idx", idx+1, "total", len(chunks), "error", errStr)
				continue
			}
			b.log().Warn("updatedigest 单条发送失败，停发待下轮续发",
				"idx", idx+1, "total", len(chunks), "error", errStr)
			failed, failedTransient = true, true
			break
		}
		b.markDigestSent(ctx, chunk.Movies, chunk.TVGroups)
		sentMovies += len(chunk.Movies)
		sentGroups += len(chunk.TVGroups)
		chunksSent++
	}
	if len(pendingFailed) > 0 && chunksSent > 0 {
		for _, chunk := range pendingFailed {
			b.markDigestSkipped(ctx, chunk.Movies, chunk.TVGroups)
			skippedItems += len(chunk.Movies)
			for _, g := range chunk.TVGroups {
				skippedItems += len(g.Episodes)
			}
		}
		failed = true
		b.log().Warn("updatedigest 永久失败已记死信跳过",
			"failed_chunks", len(pendingFailed), "total", len(chunks),
			"skipped_items", skippedItems)
	}
	if chunksSent == 0 {
		if len(pendingFailed) > 0 {
			b.log().Error("updatedigest 整批全部永久失败、一条未发，不记死信、下轮原样重试",
				"chunks", len(chunks))
		}
		empty.Reason = "send_failed"
		empty.Text = text
		empty.Chunks = len(chunks)
		return empty
	}
	b.log().Info("updatedigest 已播报", "movies", sentMovies, "tv_groups", sentGroups,
		"chunks", fmt.Sprintf("%d/%d", chunksSent, len(chunks)),
		"photo", photoPath != "", "partial", failed, "skipped", skippedItems)
	if !failedTransient {
		b.advanceWatermark(ctx, now, fullCollect)
	}
	reason := "ok"
	if failed {
		reason = "partial"
	}
	return DigestResult{
		Pushed: true, Reason: reason, Movies: sentMovies,
		TVGroups: sentGroups, Text: text, Chunks: len(chunks),
		ChunksSent: chunksSent, Skipped: skippedItems,
	}
}

func (b *Bot) markDigestSkipped(ctx context.Context, movies []*Item, groups []*EpisodeGroup) {
	now := wallNow()
	for _, item := range movies {
		if _, err := b.Pool.Exec(ctx,
			`INSERT INTO tg_update_digest_sent (item_id, kind, sent_at) VALUES ($1, 'skipped', $2)`,
			item.ID, now); err != nil {
			b.log().Error("updatedigest 记死信失败", "item", item.ID, "error", err)
		}
	}
	for _, g := range groups {
		for _, ep := range g.Episodes {
			if _, err := b.Pool.Exec(ctx,
				`INSERT INTO tg_update_digest_sent (item_id, kind, sent_at) VALUES ($1, 'skipped', $2)`,
				ep.ID, now); err != nil {
				b.log().Error("updatedigest 记死信失败", "item", ep.ID, "error", err)
			}
		}
	}
}

// PruneDigestSentHistory 对齐 updatedigest.prune_sent_history。
func (b *Bot) PruneDigestSentHistory(ctx context.Context, now time.Time) int {
	cutoff := now.AddDate(0, 0, -digestRetentionDays)
	total := 0
	for i := 0; i < digestPruneMaxBatches; i++ {
		rows, err := b.Pool.Query(ctx,
			`SELECT id FROM tg_update_digest_sent
			  WHERE sent_at < $1 ORDER BY id LIMIT $2`,
			cutoff, digestPruneBatchSize)
		if err != nil {
			break
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		if len(ids) == 0 {
			break
		}
		tag, err := b.Pool.Exec(ctx,
			`DELETE FROM tg_update_digest_sent WHERE id = ANY($1)`, ids)
		if err != nil {
			break
		}
		total += int(tag.RowsAffected())
		if len(ids) < digestPruneBatchSize {
			break
		}
	}
	if total > 0 {
		b.log().Info("updatedigest 已播记录保留期清理", "deleted", total,
			"retention_days", digestRetentionDays)
	}
	return total
}

// maybePruneDigest 对齐 updatedigest._maybe_prune_sent_history。
func (b *Bot) maybePruneDigest(ctx context.Context, now time.Time) (actions []string) {
	defer func() {
		if r := recover(); r != nil {
			b.log().Error("updatedigest 已播记录保留期清理失败（忽略，下个 tick 再试）", "panic", r)
			actions = nil
		}
	}()
	if last := b.readDtCfg(ctx, digestPruneLastRunKey); last != nil {
		if now.Sub(*last) < time.Duration(digestPruneIntervalHrs)*time.Hour {
			return nil
		}
	}
	deleted := b.PruneDigestSentHistory(ctx, now)
	b.WriteCfg(ctx, map[string]string{
		digestPruneLastRunKey: isoFormatPython(now),
	})
	if deleted > 0 {
		return []string{fmt.Sprintf("digest:pruned:%d", deleted)}
	}
	return nil
}

// DigestTick 对齐 updatedigest.run_scheduled_tick。
func (b *Bot) DigestTick(ctx context.Context, now time.Time) []string {
	actions := b.maybePruneDigest(ctx, now)
	if !b.DigestEnabled(ctx) {
		return actions
	}
	if last := b.readDtCfg(ctx, digestLastRunKey); last != nil {
		if now.Sub(*last) < time.Duration(b.DigestIntervalMinutes(ctx))*time.Minute {
			return actions
		}
	}
	res := b.PushDigest(ctx, now)
	switch res.Reason {
	case "ok", "partial", "empty", "seeded":
		b.WriteCfg(ctx, map[string]string{
			digestLastRunKey: isoFormatPython(now),
		})
		return append(actions, "digest:"+res.Reason)
	}
	return actions
}
