// ephemeral.go 对齐 tg_bot/ephemeral.py：消息自毁调度（普通消息
// 二元组登记＋临时消息三元组登记两套互不混用）、面板登记与滑动
// 续命。进程内定时器，重启丢失未到期定时（可接受降级，同 Python）。
// 删除函数在调度时快照（Go 侧为 Sender 方法值），到期只调快照。
package tgbot

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 自毁延时配置键与缺省（ephemeral.BOT_MSG/CMD_CONFIG_KEY、
// DEFAULT_BOT_MSG/CMD_SECONDS）。
const (
	BotMsgAutodeleteKey = "bot_msg_autodelete_seconds"
	BotCmdAutodeleteKey = "bot_cmd_autodelete_seconds"
	DefaultBotMsgSecs   = 30
	DefaultBotCmdSecs   = 3
)

type ephemeralState struct {
	mu        sync.Mutex
	timers    map[[2]int64]*time.Timer
	ephTimers map[[3]int64]*time.Timer
	ephLatest map[[2]int64]int64
}

func (b *Bot) ephState() *ephemeralState {
	b.ephOnce.Do(func() {
		b.eph = &ephemeralState{
			timers:    map[[2]int64]*time.Timer{},
			ephTimers: map[[3]int64]*time.Timer{},
			ephLatest: map[[2]int64]int64{},
		}
	})
	return b.eph
}

// delaySeconds 对齐 ephemeral._delay_seconds：读失败/非法/负数回缺省。
func (b *Bot) delaySeconds(ctx context.Context, key string, def int) int {
	raw := b.GetCfg(ctx, key, strconv.Itoa(def))
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < 0 {
		return def
	}
	return v
}

// BotMsgDelaySeconds 对齐 ephemeral.bot_msg_delay_seconds。
func (b *Bot) BotMsgDelaySeconds(ctx context.Context) int {
	return b.delaySeconds(ctx, BotMsgAutodeleteKey, DefaultBotMsgSecs)
}

// BotCmdDelaySeconds 对齐 ephemeral.bot_cmd_delay_seconds。
func (b *Bot) BotCmdDelaySeconds(ctx context.Context) int {
	return b.delaySeconds(ctx, BotCmdAutodeleteKey, DefaultBotCmdSecs)
}

// ScheduleDelete 对齐 ephemeral.schedule_delete：同键顶替。
func (b *Bot) ScheduleDelete(chatID, messageID int64, delaySeconds int) bool {
	if chatID == 0 || messageID == 0 || delaySeconds <= 0 {
		return false
	}
	del := b.Sender.DeleteMessage // 调度时快照
	st := b.ephState()
	key := [2]int64{chatID, messageID}
	timer := time.AfterFunc(time.Duration(delaySeconds)*time.Second, func() {
		st.mu.Lock()
		delete(st.timers, key)
		st.mu.Unlock()
		ok, errText := del(context.Background(), chatID, messageID)
		if !ok {
			b.log().Warn("tg ephemeral delete failed",
				"chat", chatID, "message", messageID, "err", errText)
		}
	})
	st.mu.Lock()
	old := st.timers[key]
	st.timers[key] = timer
	st.mu.Unlock()
	if old != nil {
		old.Stop()
	}
	return true
}

// CancelDelete 对齐 ephemeral.cancel_delete。
func (b *Bot) CancelDelete(chatID, messageID int64) bool {
	if chatID == 0 || messageID == 0 {
		return false
	}
	st := b.ephState()
	key := [2]int64{chatID, messageID}
	st.mu.Lock()
	timer := st.timers[key]
	delete(st.timers, key)
	st.mu.Unlock()
	if timer == nil {
		return false
	}
	timer.Stop()
	return true
}

// RearmDelete 对齐 ephemeral.rearm_delete。
func (b *Bot) RearmDelete(ctx context.Context, chatID, messageID int64) bool {
	if chatID == 0 || messageID == 0 {
		return false
	}
	b.CancelDelete(chatID, messageID)
	delay := b.BotMsgDelaySeconds(ctx)
	if delay <= 0 {
		return false
	}
	return b.ScheduleDelete(chatID, messageID, delay)
}

// NoteEphemeralMessage 对齐 ephemeral.note_ephemeral_message。
func (b *Bot) NoteEphemeralMessage(chatID, receiverUserID, ephemeralMessageID int64) {
	if chatID == 0 || receiverUserID == 0 || ephemeralMessageID == 0 {
		return
	}
	st := b.ephState()
	st.mu.Lock()
	st.ephLatest[[2]int64{chatID, receiverUserID}] = ephemeralMessageID
	st.mu.Unlock()
}

// EphemeralMessageFor 对齐 ephemeral.ephemeral_message_for。
func (b *Bot) EphemeralMessageFor(chatID, receiverUserID int64) (int64, bool) {
	if chatID == 0 || receiverUserID == 0 {
		return 0, false
	}
	st := b.ephState()
	st.mu.Lock()
	defer st.mu.Unlock()
	v, ok := st.ephLatest[[2]int64{chatID, receiverUserID}]
	return v, ok
}

// ScheduleEphemeralDelete 对齐 ephemeral.schedule_ephemeral_delete。
func (b *Bot) ScheduleEphemeralDelete(chatID, receiverUserID, ephemeralMessageID int64, delaySeconds int) bool {
	if chatID == 0 || receiverUserID == 0 || ephemeralMessageID == 0 || delaySeconds <= 0 {
		return false
	}
	del := b.Sender.DeleteEphemeralMessage // 调度时快照
	st := b.ephState()
	key := [3]int64{chatID, receiverUserID, ephemeralMessageID}
	timer := time.AfterFunc(time.Duration(delaySeconds)*time.Second, func() {
		st.mu.Lock()
		delete(st.ephTimers, key)
		st.mu.Unlock()
		ok, errText := del(context.Background(), chatID, receiverUserID, ephemeralMessageID)
		if !ok {
			b.log().Warn("tg ephemeral message delete failed",
				"chat", chatID, "receiver", receiverUserID,
				"eph", ephemeralMessageID, "err", errText)
		}
	})
	st.mu.Lock()
	old := st.ephTimers[key]
	st.ephTimers[key] = timer
	st.mu.Unlock()
	if old != nil {
		old.Stop()
	}
	return true
}

// CancelEphemeralDelete 对齐 ephemeral.cancel_ephemeral_delete。
func (b *Bot) CancelEphemeralDelete(chatID, receiverUserID, ephemeralMessageID int64) bool {
	if chatID == 0 || receiverUserID == 0 || ephemeralMessageID == 0 {
		return false
	}
	st := b.ephState()
	key := [3]int64{chatID, receiverUserID, ephemeralMessageID}
	st.mu.Lock()
	timer := st.ephTimers[key]
	delete(st.ephTimers, key)
	st.mu.Unlock()
	if timer == nil {
		return false
	}
	timer.Stop()
	return true
}

// RearmEphemeralDelete 对齐 ephemeral.rearm_ephemeral_delete。
func (b *Bot) RearmEphemeralDelete(ctx context.Context, chatID, receiverUserID, ephemeralMessageID int64) bool {
	if chatID == 0 || receiverUserID == 0 || ephemeralMessageID == 0 {
		return false
	}
	b.CancelEphemeralDelete(chatID, receiverUserID, ephemeralMessageID)
	delay := b.BotMsgDelaySeconds(ctx)
	if delay <= 0 {
		return false
	}
	return b.ScheduleEphemeralDelete(chatID, receiverUserID, ephemeralMessageID, delay)
}
