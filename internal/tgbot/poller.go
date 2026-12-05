// poller.go 对齐 tg_bot/poller.py（长轮询）与 tg_bot/scheduler.py
// （进程内只启一次）。强化口径：更新队列有界 channel＋固定 worker
// 池背压、context 贯通可取消（Python 版为无限循环，Go 侧以 ctx
// 收口，生产传 Background 时行为一致）。
package tgbot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

const (
	offsetKey             = "tg_bot_update_offset"
	heartbeatKey          = "tg_bot_poller_heartbeat"
	lastErrorKey          = "tg_bot_poller_last_error"
	heartbeatStaleSeconds = 360
	pollerQueueSize       = 1000
	pollerWorkers         = 4
)

// BotCommands 对齐 poller.BOT_COMMANDS（19 条，保序）。
var BotCommands = []BotCommand{
	{"start", "[群/私聊] 欢迎与快捷入口"},
	{"help", "[群/私聊] 帮助"},
	{"bind", "[群/私聊] 绑定 Telegram"},
	{"me", "[群/私聊] 账号中心"},
	{"request", "[私聊] 求片"},
	{"myrequests", "[私聊] 我的求片"},
	{"govlog", "[私聊] 治理审计日志"},
	{"report", "[私聊] 举报求片"},
	{"requestboard", "[群/私聊] 求片榜"},
	{"rules", "[群/私聊] 群规"},
	{"login", "[私聊] 快捷登录"},
	{"bindings", "[私聊] 查网盘绑定"},
	{"transfers", "[私聊] 查转存进度"},
	{"whyplay", "[私聊] 为什么播不了"},
	{"wants", "[私聊] 查想看"},
	{"reconcile", "[私聊] 群号一致性对账（管理员）"},
	{"rankpush", "[私聊] 推送观影榜（管理员）"},
	{"playrank", "[私聊] 每日播放排行榜推送（管理员）"},
	{"kk", "[群/私聊] 账号反查（管理员）"},
}

// beat 对齐 poller._beat。
func (b *Bot) beat(ctx context.Context) {
	b.WriteCfg(ctx, map[string]string{
		heartbeatKey: isoFormatPython(wallNow()),
	})
}

// recordPollError 对齐 poller._record_poll_error。错误字符串先脱敏
// （L-069）：getUpdates 的 URL 含 token，截断截不断，必须先清 token
// 再写配置（该值经 BotStatus 进管理端 API 与 /server 卡片）。
func (b *Bot) recordPollError(ctx context.Context, err error) {
	summary := truncRunes(isoFormatPython(wallNow())+" "+httpx.RedactBotToken(err.Error()), 300)
	b.WriteCfg(ctx, map[string]string{lastErrorKey: summary})
}

// clearPollError 对齐 poller._clear_poll_error。
func (b *Bot) clearPollError(ctx context.Context) {
	b.WriteCfg(ctx, map[string]string{lastErrorKey: ""})
}

// PollerIsActive 对齐 poller.is_active。
func (b *Bot) PollerIsActive(ctx context.Context) bool {
	raw := b.ReadCfg(ctx, heartbeatKey, "")
	if raw == "" {
		return false
	}
	last, err := parseISODateTime(raw)
	if err != nil {
		return false
	}
	return wallNow().Sub(last).Seconds() < heartbeatStaleSeconds
}

// BotStatus 对齐 api/tg_bot_admin.bot_status。
func (b *Bot) BotStatus(ctx context.Context) map[string]any {
	raw := b.ReadCfg(ctx, heartbeatKey, "")
	var lastHeartbeat any
	var ageSeconds any
	active := false
	if raw != "" {
		lastHeartbeat = raw
		if last, err := parseISODateTime(raw); err == nil {
			age := wallNow().Sub(last).Seconds()
			ageSeconds = age
			active = age < heartbeatStaleSeconds
		}
	}
	lastError := b.ReadCfg(ctx, lastErrorKey, "")
	var boundUsers int64
	_ = b.Pool.QueryRow(ctx,
		`SELECT count(*) FROM web_users WHERE telegram_id IS NOT NULL`,
	).Scan(&boundUsers)
	return map[string]any{
		"poller_active":         active,
		"last_heartbeat":        lastHeartbeat,
		"heartbeat_age_seconds": ageSeconds,
		"last_error":            lastError,
		"bound_users":           boundUsers,
	}
}

// getOffset 对齐 poller._get_offset（直读，不走缓存）。
func (b *Bot) getOffset(ctx context.Context) int64 {
	raw := b.ReadCfg(ctx, offsetKey, "0")
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// saveOffset 对齐 poller._save_offset。
func (b *Bot) saveOffset(ctx context.Context, offset int64) {
	b.WriteCfg(ctx, map[string]string{
		offsetKey: strconv.FormatInt(offset, 10),
	})
}

// PollOnce 对齐 poller._poll_once（单次 getUpdates）。返回的 error
// 一律先脱敏（L-069）：请求 URL 含 token，Go http 错误原样带完整 URL；
// 调用方（PollForever 日志、recordPollError、ParityPollLoop）均原样
// 透传该 error，脱敏落在本函数即覆盖全部去向。
func (b *Bot) PollOnce(ctx context.Context, token string, offset int64, timeout int) ([]map[string]any, error) {
	// allowed_updates 与 httpx 的 list 参数同形：重复参数逐个带
	// （Python poller 传 list，httpx 编码为重复 query 参数）。
	q := url.Values{}
	q.Set("offset", strconv.FormatInt(offset, 10))
	q.Set("timeout", strconv.Itoa(timeout))
	for _, au := range []string{
		"message", "callback_query", "inline_query", "chat_member",
		"my_chat_member", "widget_query", "shared_widget_query",
	} {
		q.Add("allowed_updates", au)
	}
	endpoint := strings.TrimRight(APIBase, "/") + "/bot" + token + "/getUpdates?" + q.Encode()
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout+10)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, httpx.RedactBotTokenErr(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, httpx.RedactBotTokenErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, httpx.RedactBotTokenErr(fmt.Errorf("getUpdates HTTP %d", resp.StatusCode))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, httpx.RedactBotTokenErr(err)
	}
	var parsed struct {
		OK          bool             `json:"ok"`
		Description string           `json:"description"`
		Result      []map[string]any `json:"result"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return nil, httpx.RedactBotTokenErr(err)
	}
	if !parsed.OK {
		return nil, httpx.RedactBotTokenErr(fmt.Errorf("getUpdates API error: %s", parsed.Description))
	}
	if parsed.Result == nil {
		return nil, nil
	}
	return parsed.Result, nil
}

// pollerState 是 PollForever 的进程内状态。
type pollerState struct {
	mu          sync.Mutex
	started     bool
	queue       chan pollerJob
	workersOnce sync.Once
}

type pollerJob struct {
	update map[string]any
	done   *sync.WaitGroup
}

func (b *Bot) poller() *pollerState {
	b.pollerOnce.Do(func() {
		b.pollerInst = &pollerState{}
	})
	return b.pollerInst
}

// processUpdates 对齐 poller._process_updates：入队等全批处理完
// 才推进 offset（at-least-once）。
func (b *Bot) processUpdates(ctx context.Context, updates []map[string]any, offset int64) int64 {
	st := b.poller()
	maxID := offset
	skipped := 0
	var wg sync.WaitGroup
	for _, u := range updates {
		uid, hasUID := jInt(u, "update_id")
		if hasUID {
			if uid < offset {
				skipped++
				continue
			}
			if uid >= maxID {
				maxID = uid + 1
			}
		}
		wg.Add(1)
		st.queue <- pollerJob{update: u, done: &wg}
	}
	if skipped > 0 {
		b.log().Warn("tg poller: skipped already-committed updates",
			"skipped", skipped, "offset", offset)
	}
	wg.Wait()
	b.saveOffset(ctx, maxID)
	return maxID
}

func (b *Bot) workerLoop(ctx context.Context) {
	st := b.poller()
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-st.queue:
			func() {
				defer job.done.Done()
				defer func() {
					if r := recover(); r != nil {
						b.log().Error("tg worker dispatch failed", "panic", r)
					}
				}()
				b.Dispatch(ctx, job.update)
			}()
		}
	}
}

// ensureWorkers 懒启有界队列与 worker 池（PollForever 与对拍
// 循环共用；进程内只启一次）。
func (b *Bot) ensureWorkers(ctx context.Context) {
	st := b.poller()
	st.workersOnce.Do(func() {
		st.queue = make(chan pollerJob, pollerQueueSize)
		for i := 0; i < pollerWorkers; i++ {
			go b.workerLoop(ctx)
		}
	})
}

// ParityPollLoop 是 poll_forever 循环体的有界形态（对拍专用）：
// 与 poll_forever 同序（心跳 → 清旧错 → getUpdates → 整批处理
// 后推进 offset），getUpdates 出错记 last_error 后停轮。Python
// 侧 harness 以同一胶水驱动 poller 的真实原语函数。
func (b *Bot) ParityPollLoop(ctx context.Context) (int64, string) {
	b.ensureWorkers(ctx)
	token := b.Sender.token(ctx)
	if token == "" {
		return b.getOffset(ctx), "no_token"
	}
	offset := b.getOffset(ctx)
	errorRecorded := false
	for round := 0; round < 20; round++ {
		b.beat(ctx)
		if errorRecorded {
			b.clearPollError(ctx)
			errorRecorded = false
		}
		updates, err := b.PollOnce(ctx, token, offset, 30)
		if err != nil {
			b.recordPollError(ctx, err)
			return offset, err.Error()
		}
		if len(updates) == 0 {
			return offset, ""
		}
		offset = b.processUpdates(ctx, updates, offset)
	}
	return offset, ""
}

// PollForever 对齐 poller.poll_forever（ctx 取消时退出）。
func (b *Bot) PollForever(ctx context.Context) {
	b.ensureWorkers(ctx)
	func() {
		defer func() { _ = recover() }()
		b.RegisterCommandScopes(ctx, BotCommands)
	}()
	backoff := 5
	errorRecorded := false
	for {
		if ctx.Err() != nil {
			return
		}
		token := b.Sender.token(ctx)
		if token == "" {
			b.log().Warn("tg_bot_poller: token 未配置，线程退出")
			return
		}
		offset := b.getOffset(ctx)
		b.beat(ctx)
		if errorRecorded {
			b.clearPollError(ctx)
			errorRecorded = false
		}
		updates, err := b.PollOnce(ctx, token, offset, 30)
		if err != nil {
			b.log().Error("tg poll failed, retry later", "error", err, "backoff", backoff)
			b.recordPollError(ctx, err)
			errorRecorded = true
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(backoff) * time.Second):
			}
			backoff *= 2
			if backoff > 300 {
				backoff = 300
			}
			continue
		}
		backoff = 5
		if len(updates) > 0 {
			b.processUpdates(ctx, updates, offset)
		}
	}
}

// StartPoller 对齐 scheduler.start_tg_bot_poller：进程内只启一次；
// token 未配置回 false 且不置位（下次可再试）。
func (b *Bot) StartPoller(ctx context.Context) bool {
	st := b.poller()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.started {
		return true
	}
	if b.Sender.token(ctx) == "" {
		return false
	}
	st.started = true
	go b.PollForever(ctx)
	return true
}
