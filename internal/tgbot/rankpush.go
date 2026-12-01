// rankpush.go 对齐 tg_bot/rankpush.py：观影榜海报日推/周推。
package tgbot

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	rankpushEnabledKey    = "bot_rankpush_enabled"
	rankpushLastDailyKey  = "bot_rankpush_last_daily"
	rankpushLastWeeklyKey = "bot_rankpush_last_weekly"

	rankpushDailyHour, rankpushDailyMinute   = 20, 30
	rankpushWeeklyHour, rankpushWeeklyMinute = 21, 0
	rankpushWeeklyWeekday                    = 6 // 周日（Python weekday 口径）
	rankpushTopN                             = 10
)

// RankpushEnabled 对齐 rankpush.rankpush_enabled。
func (b *Bot) RankpushEnabled(ctx context.Context) bool {
	raw := strings.ToLower(b.ReadCfg(ctx, rankpushEnabledKey, "true"))
	switch raw {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// TargetGroupID 对齐 rankpush.target_group_id：bot_group_ids
// 名单里数值最小的一个（确定性口径）。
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

// RankPeriodKey 对齐 rankpush.period_key（窗口起点上海日期）。
func (b *Bot) RankPeriodKey(period string, now time.Time) string {
	startSH, _ := LeaderboardWindow(period, now)
	return startSH.Format("2006-01-02")
}

func rankCaption(period string, rows []RankRow, now time.Time) string {
	startSH, _ := LeaderboardWindow(period, now)
	var title, when string
	if period == "week" {
		title = "本周观影榜"
		when = formatMonthDay(startSH) + "当周"
	} else {
		title = "今日观影榜"
		when = formatMonthDay(startSH)
	}
	return Card(Title("🏆 "+title, nil), []string{
		Row("📅", "统计", when),
		Row("👥", "上榜", fmt.Sprintf("%d 人", len(rows))),
	})
}

func formatMonthDay(t time.Time) string {
	return strconv.Itoa(int(t.Month())) + "月" + strconv.Itoa(t.Day()) + "日"
}

// RankBoardResult 对齐 rankpush.push_rank_board 的返回 dict。
type RankBoardResult struct {
	Pushed  bool
	Reason  string
	Rows    []RankRow
	Rewards []any
}

// PushRankBoard 对齐 rankpush.push_rank_board。
func (b *Bot) PushRankBoard(ctx context.Context, period string, now time.Time) RankBoardResult {
	if period != "week" {
		period = "day"
	}
	empty := RankBoardResult{Pushed: false, Rows: nil, Rewards: []any{}}
	if !b.RankpushEnabled(ctx) {
		empty.Reason = "disabled"
		return empty
	}
	rows := b.WatchDurationRank(ctx, period, rankpushTopN, now)
	if len(rows) == 0 {
		b.log().Info("rankpush 榜为空，跳过推送", "period", period)
		empty.Reason = "empty"
		return empty
	}
	groupID := b.TargetGroupID(ctx)
	if groupID == nil {
		b.log().Warn("rankpush 未配置交流群（bot_group_ids），跳过推送")
		return RankBoardResult{Pushed: false, Reason: "no_group", Rows: rows, Rewards: []any{}}
	}
	startSH, _ := LeaderboardWindow(period, now)
	var posterPath *string
	ok := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				b.log().Error("rankpush 海报生成/发送异常", "period", period, "panic", r)
				ok = false
			}
		}()
		path, err := RenderRankPoster(period, rows, startSH)
		if err != nil {
			b.log().Error("rankpush 海报生成异常", "period", period, "error", err)
			return
		}
		posterPath = &path
		sent, _, _ := b.Sender.SendPhotoEx(ctx, *groupID, rankCaption(period, rows, now), nil, posterPath, nil)
		ok = sent
	}()
	if posterPath != nil {
		_ = os.Remove(*posterPath)
	}
	if !ok {
		b.log().Warn("rankpush 推送失败", "period", period)
		return RankBoardResult{Pushed: false, Reason: "send_failed", Rows: rows, Rewards: []any{}}
	}
	b.log().Info("rankpush 已推送", "period", period, "group", *groupID, "rows", len(rows))
	return RankBoardResult{Pushed: true, Reason: "ok", Rows: rows, Rewards: []any{}}
}

// pyWeekday 对齐 Python datetime.weekday()（Mon=0..Sun=6）。
func pyWeekday(t time.Time) int {
	return (int(t.Weekday()) + 6) % 7
}

// RankpushTick 对齐 rankpush.run_scheduled_tick。
func (b *Bot) RankpushTick(ctx context.Context, nowSH time.Time) []string {
	var actions []string
	if !b.RankpushEnabled(ctx) {
		return actions
	}
	if hmAtLeast(nowSH, rankpushDailyHour, rankpushDailyMinute) {
		todayKey := nowSH.Format("2006-01-02")
		if b.ReadCfg(ctx, rankpushLastDailyKey, "") != todayKey {
			res := b.PushRankBoard(ctx, "day", nowSH)
			if res.Reason == "ok" || res.Reason == "empty" {
				b.WriteCfg(ctx, map[string]string{rankpushLastDailyKey: todayKey})
				if res.Pushed {
					actions = append(actions, "day:pushed")
				} else {
					actions = append(actions, "day:"+res.Reason)
				}
			}
		}
	}
	if pyWeekday(nowSH) == rankpushWeeklyWeekday &&
		hmAtLeast(nowSH, rankpushWeeklyHour, rankpushWeeklyMinute) {
		startSH, _ := LeaderboardWindow("week", nowSH)
		mondayKey := startSH.Format("2006-01-02")
		if b.ReadCfg(ctx, rankpushLastWeeklyKey, "") != mondayKey {
			res := b.PushRankBoard(ctx, "week", nowSH)
			if res.Reason == "ok" || res.Reason == "empty" {
				b.WriteCfg(ctx, map[string]string{rankpushLastWeeklyKey: mondayKey})
				if res.Pushed {
					actions = append(actions, "week:pushed")
				} else {
					actions = append(actions, "week:"+res.Reason)
				}
			}
		}
	}
	return actions
}

func hmAtLeast(t time.Time, hour, minute int) bool {
	if t.Hour() != hour {
		return t.Hour() > hour
	}
	return t.Minute() >= minute
}
