// playrank.go 对齐 tg_bot/playrank.py：每日播放排行榜
// （图文合一播报＋置顶）。
package tgbot

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	playrankEnabledKey = "bot_playrank_enabled"
	playrankTimeKey    = "bot_playrank_time"
	playrankTopNKey    = "bot_playrank_top_n"
	playrankUsersKey   = "bot_playrank_users_enabled"
	playrankSeriesKey  = "bot_playrank_series_enabled"
	playrankMoviesKey  = "bot_playrank_movies_enabled"
	playrankPosterKey  = "bot_playrank_poster_enabled"
	playrankLastRunKey = "bot_playrank_last_run"

	playrankDefaultTopN = 5
	playrankMaxTopN     = 20
)

// TargetGroupID 对齐 rankpush.target_group_id：bot_group_ids
// 名单里数值最小的一个（确定性口径）。原定义在 rankpush.go，
// rankpush 删除后移至此（playrank / digest / announce 共用）。
func (b *Bot) TargetGroupID(ctx context.Context) *int64 {
	groups := ParseGroupIDs(b.ReadCfg(ctx, "bot_group_ids", ""))
	if len(groups) == 0 {
		return nil
	}
	var min int64
	first := true
	for gid := range groups {
		if first || gid < min {
			min = gid
			first = false
		}
	}
	return &min
}

// playrankSwitch 对齐 playrank._switch。
func (b *Bot) playrankSwitch(ctx context.Context, key string, def bool) bool {
	defStr := "false"
	if def {
		defStr = "true"
	}
	raw := strings.ToLower(b.ReadCfg(ctx, key, defStr))
	if def {
		switch raw {
		case "0", "false", "off", "no":
			return false
		}
		return true
	}
	switch raw {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// PlayrankEnabled 对齐 playrank.playrank_enabled（默认关）。
func (b *Bot) PlayrankEnabled(ctx context.Context) bool {
	return b.playrankSwitch(ctx, playrankEnabledKey, false)
}

// PlayrankSendClock 对齐 playrank.send_clock。
func (b *Bot) PlayrankSendClock(ctx context.Context) (int, int) {
	raw := b.ReadCfg(ctx, playrankTimeKey, "21:30")
	if i := strings.Index(raw, ":"); i >= 0 {
		h, errH := strconv.Atoi(strings.TrimSpace(raw[:i]))
		m, errM := strconv.Atoi(strings.TrimSpace(raw[i+1:]))
		if errH == nil && errM == nil && h >= 0 && h <= 23 && m >= 0 && m <= 59 {
			return h, m
		}
	}
	return 21, 30
}

// PlayrankTopN 对齐 playrank.top_n。
func (b *Bot) PlayrankTopN(ctx context.Context) int {
	v, err := strconv.Atoi(b.ReadCfg(ctx, playrankTopNKey, strconv.Itoa(playrankDefaultTopN)))
	if err != nil {
		v = playrankDefaultTopN
	}
	if v < 1 {
		v = 1
	}
	if v > playrankMaxTopN {
		v = playrankMaxTopN
	}
	return v
}

// FmtDuration 对齐 playrank.fmt_duration。
func FmtDuration(seconds int64) string {
	minutes := seconds / 60
	if seconds < 0 {
		minutes = 0
	}
	hours, mins := minutes/60, minutes%60
	if hours > 0 {
		return fmt.Sprintf("%d 小时 %d 分钟", hours, mins)
	}
	return fmt.Sprintf("%d 分钟", mins)
}

// PlayEntry 是条目榜一行。
type PlayEntry struct {
	ItemID  int64
	Name    string
	Plays   int
	Seconds int64
}

// resolveEntities 对齐 playrank._resolve_entities。
func (b *Bot) resolveEntities(ctx context.Context, keyIDs map[int64]bool) map[int64]*Item {
	resolved := map[int64]*Item{}
	current := map[int64]int64{}
	for k := range keyIDs {
		current[k] = k
	}
	for hop := 0; hop < 8; hop++ {
		wantSet := map[int64]bool{}
		for _, cur := range current {
			wantSet[cur] = true
		}
		if len(wantSet) == 0 {
			break
		}
		want := make([]int64, 0, len(wantSet))
		for id := range wantSet {
			want = append(want, id)
		}
		byID := b.ItemsByIDs(ctx, want)
		progressed := false
		keys := make([]int64, 0, len(current))
		for k := range current {
			keys = append(keys, k)
		}
		for _, key := range keys {
			if _, done := resolved[key]; done {
				continue
			}
			cur := current[key]
			row := byID[cur]
			if row == nil || row.DeletedAt != nil {
				delete(current, key)
				progressed = true
				continue
			}
			if row.MergedIntoID == nil {
				resolved[key] = row
				delete(current, key)
				progressed = true
			} else {
				nxt := *row.MergedIntoID
				if nxt == cur {
					delete(current, key)
				} else {
					current[key] = nxt
				}
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	return resolved
}

// ItemPlayRank 对齐 playrank.item_play_rank。
func (b *Bot) ItemPlayRank(ctx context.Context, startUTC time.Time, limit int) (series, movies []PlayEntry) {
	rows, err := b.Pool.Query(ctx,
		`SELECT ps.item_id, ps.position_ticks, mi.duration_ticks, mi.series_id
		   FROM emby_playback_sessions ps
		   JOIN emby_items mi ON mi.id = ps.item_id
		  WHERE ps.start_time >= $1 AND ps.item_id IS NOT NULL
		    AND mi.deleted_at IS NULL AND mi.merged_into_id IS NULL`, startUTC)
	if err != nil {
		return nil, nil
	}
	type bucket struct {
		plays   int
		seconds int64
	}
	totals := map[int64]*bucket{}
	for rows.Next() {
		var itemID int64
		var pos, dur, seriesID *int64
		if err := rows.Scan(&itemID, &pos, &dur, &seriesID); err != nil {
			continue
		}
		key := itemID
		if seriesID != nil && *seriesID != 0 {
			key = *seriesID
		}
		bk := totals[key]
		if bk == nil {
			bk = &bucket{}
			totals[key] = bk
		}
		bk.plays++
		bk.seconds += PlaybackSeconds(pos, dur)
	}
	rows.Close()
	for k, bk := range totals {
		if bk.seconds <= 0 {
			delete(totals, k)
		}
	}
	if len(totals) == 0 {
		return nil, nil
	}
	keySet := map[int64]bool{}
	for k := range totals {
		keySet[k] = true
	}
	entities := b.resolveEntities(ctx, keySet)
	for key, bk := range totals {
		entity := entities[key]
		if entity == nil {
			continue
		}
		kind := strings.ToLower(entity.ItemType)
		entry := PlayEntry{
			ItemID: entity.ID, Name: entity.Name,
			Plays: bk.plays, Seconds: bk.seconds,
		}
		switch kind {
		case "series":
			series = append(series, entry)
		case "movie":
			movies = append(movies, entry)
		}
	}
	order := func(es []PlayEntry) {
		sort.Slice(es, func(i, j int) bool {
			if es[i].Seconds != es[j].Seconds {
				return es[i].Seconds > es[j].Seconds
			}
			if es[i].Plays != es[j].Plays {
				return es[i].Plays > es[j].Plays
			}
			return es[i].ItemID < es[j].ItemID
		})
	}
	order(series)
	order(movies)
	if limit == 0 {
		limit = playrankDefaultTopN
	}
	if limit < 1 {
		limit = 1
	}
	if len(series) > limit {
		series = series[:limit]
	}
	if len(movies) > limit {
		movies = movies[:limit]
	}
	return series, movies
}

// PlayBoards 是 collect_boards 的产物。
type PlayBoards struct {
	DateSH time.Time
	Users  []RankRow
	Series []PlayEntry
	Movies []PlayEntry
}

// CollectBoards 对齐 playrank.collect_boards。
func (b *Bot) CollectBoards(ctx context.Context, now time.Time) PlayBoards {
	startSH, startUTC := LeaderboardWindow("day", now)
	n := b.PlayrankTopN(ctx)
	var users []RankRow
	if b.playrankSwitch(ctx, playrankUsersKey, true) {
		users = b.WatchDurationRank(ctx, "day", n, now)
	}
	series, movies := b.ItemPlayRank(ctx, startUTC, n)
	boards := PlayBoards{DateSH: startSH, Users: users}
	if b.playrankSwitch(ctx, playrankSeriesKey, true) {
		boards.Series = series
	}
	if b.playrankSwitch(ctx, playrankMoviesKey, true) {
		boards.Movies = movies
	}
	return boards
}

// RenderPlayMessage 对齐 playrank.render_message。
func RenderPlayMessage(users []RankRow, series, movies []PlayEntry) string {
	lines := []string{"📺 今日热播榜", "──────────"}
	for _, board := range []struct {
		title   string
		entries []PlayEntry
	}{
		{"🎬 电影", movies},
		{"📺 剧集", series},
	} {
		if len(board.entries) == 0 {
			continue
		}
		lines = append(lines, "", board.title)
		for i, row := range board.entries {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, row.Name))
			lines = append(lines, fmt.Sprintf("  播放 %d 次 · 时长 %s",
				row.Plays, FmtDuration(row.Seconds)))
		}
	}
	if len(users) > 0 {
		lines = append(lines, "", "👑 观看时长榜")
		for i, row := range users {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, row.Username))
			lines = append(lines, fmt.Sprintf("  观看 %s", FmtDuration(row.Seconds)))
		}
	}
	return strings.Join(lines, "\n")
}

// PlayRankResult 对齐 playrank.push_daily_rank 的返回 dict。
type PlayRankResult struct {
	Pushed bool
	Reason string
	Users  []RankRow
	Series []PlayEntry
	Movies []PlayEntry
}

// PushDailyRank 对齐 playrank.push_daily_rank。
func (b *Bot) PushDailyRank(ctx context.Context, now time.Time) PlayRankResult {
	if !b.PlayrankEnabled(ctx) {
		return PlayRankResult{Pushed: false, Reason: "disabled"}
	}
	boards := b.CollectBoards(ctx, now)
	res := PlayRankResult{
		Pushed: false, Users: boards.Users,
		Series: boards.Series, Movies: boards.Movies,
	}
	if len(boards.Users) == 0 && len(boards.Series) == 0 && len(boards.Movies) == 0 {
		b.log().Info("playrank 今日榜为空，跳过推送")
		res.Reason = "empty"
		return res
	}
	groupID := b.TargetGroupID(ctx)
	if groupID == nil {
		b.log().Warn("playrank 未配置交流群（bot_group_ids），跳过推送")
		res.Reason = "no_group"
		return res
	}
	text := RenderPlayMessage(boards.Users, boards.Series, boards.Movies)
	sent := false
	var messageID *int64
	if b.playrankSwitch(ctx, playrankPosterKey, true) &&
		(len(boards.Movies) > 0 || len(boards.Series) > 0) {
		sent, messageID = b.trySendWithPoster(ctx, *groupID, boards.DateSH, boards, text)
	}
	if !sent {
		ok, _, mid := func() (bool, string, *int64) {
			defer func() { _ = recover() }()
			return b.Sender.SendMessageEx(ctx, *groupID, text, nil, PMNone, nil)
		}()
		if !ok {
			b.log().Warn("playrank 推送失败")
			res.Reason = "send_failed"
			return res
		}
		messageID = mid
	}
	b.tryPin(ctx, *groupID, messageID)
	b.log().Info("playrank 已推送", "group", *groupID,
		"users", len(boards.Users), "series", len(boards.Series),
		"movies", len(boards.Movies))
	res.Pushed = true
	res.Reason = "ok"
	return res
}

// trySendWithPoster 对齐 playrank._try_send_with_poster。
func (b *Bot) trySendWithPoster(ctx context.Context, groupID int64, dateSH time.Time, boards PlayBoards, text string) (sent bool, messageID *int64) {
	defer func() {
		if r := recover(); r != nil {
			b.log().Error("playrank 海报推送异常（文字榜照常发送）", "panic", r)
			sent, messageID = false, nil
		}
	}()
	movies := boards.Movies
	series := boards.Series
	if (len(movies) > 0 && len(movies) < PlayrankPosterLimit) ||
		(len(series) > 0 && len(series) < PlayrankPosterLimit) {
		_, startUTC := LeaderboardWindow("day", dateSH)
		fullSeries, fullMovies := b.ItemPlayRank(ctx, startUTC, PlayrankPosterLimit)
		if len(movies) > 0 {
			movies = fullMovies
		}
		if len(series) > 0 {
			series = fullSeries
		}
	}
	if CaptionFits(text) {
		ok, mid := b.SendRankPhoto(ctx, groupID, dateSH, movies, series, &text)
		if ok {
			return true, mid
		}
		b.log().Warn("playrank 图文合一发送失败，降级纯文字")
		return false, nil
	}
	ok, _ := b.SendRankPhoto(ctx, groupID, dateSH, movies, series, nil)
	if !ok {
		return false, nil
	}
	sentOK, errStr, mid := b.Sender.SendMessageEx(ctx, groupID, text, nil, PMNone, nil)
	if !sentOK {
		b.log().Warn("playrank 海报已发但文字发送失败，走纯文字兜底", "error", errStr)
		return false, nil
	}
	return true, mid
}

// tryPin 对齐 playrank._try_pin。
func (b *Bot) tryPin(ctx context.Context, groupID int64, messageID *int64) {
	if messageID == nil || *messageID == 0 {
		return
	}
	defer func() { _ = recover() }()
	ok, errStr := b.Sender.PinMessage(ctx, groupID, *messageID)
	if !ok {
		b.log().Warn("playrank 置顶失败", "error", errStr)
	}
}

// hmAtLeast 判定 t 是否达到当天 hour:minute（原定义在
// rankpush.go，rankpush 删除后移至此，唯一剩余调用方是
// PlayrankTick）。
func hmAtLeast(t time.Time, hour, minute int) bool {
	if t.Hour() != hour {
		return t.Hour() > hour
	}
	return t.Minute() >= minute
}

// PlayrankTick 对齐 playrank.run_scheduled_tick。
func (b *Bot) PlayrankTick(ctx context.Context, nowSH time.Time) []string {
	// 边界归一化：调用方（插件 tick / S4）传的是 UTC 墙钟，在此
	// 统一转上海时间，后续发送时刻与日期键判定全按上海口径。
	nowSH = nowSH.In(shanghaiLoc())
	if !b.PlayrankEnabled(ctx) {
		return nil
	}
	hour, minute := b.PlayrankSendClock(ctx)
	if !hmAtLeast(nowSH, hour, minute) {
		return nil
	}
	todayKey := nowSH.Format("2006-01-02")
	if b.ReadCfg(ctx, playrankLastRunKey, "") == todayKey {
		return nil
	}
	res := b.PushDailyRank(ctx, nowSH)
	if res.Reason == "ok" || res.Reason == "empty" {
		b.WriteCfg(ctx, map[string]string{playrankLastRunKey: todayKey})
		if res.Pushed {
			return []string{"day:pushed"}
		}
		return []string{"day:empty"}
	}
	return []string{"day:" + res.Reason}
}
