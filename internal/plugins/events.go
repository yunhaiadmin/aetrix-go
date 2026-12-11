package plugins

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"
)

// 本文件移植 cedar backend/plugins/events.py：插件事件通道（契约
// 二）。事件目录只增不改；投递语义：进程内分发、至少一次、单个插件
// 失败只记自己的错误计数，publish 永不抛给调用方。
//
// 强化（business-spec §8 S1）：事件扇出用 errgroup 限并发（上限
// 8）——Python 是顺序分发，Go 侧在「发布方未透传 session」时并发
// 投递（处理方各自自开会话，互不干扰）；透传了 session（同一事务）
// 时回落顺序投递，保住事务安全。投递计数口径不变（成功数）。

// EventTypes 事件目录（只增不改）。
var EventTypes = map[string]bool{
	"item.added": true, "item.enriched": true, "item.removed": true,
	"playback.started": true, "playback.stopped": true,
	"seek.created": true, "seek.fulfilled": true,
	"ticket.created": true, "ticket.replied": true,
	"transfer.terminal": true,
	"user.registered":   true, "subscription.changed": true,
	"scan.completed": true,
}

// EventContext 一次投递的上下文（传输层，非 payload 本体）。
type EventContext struct {
	PluginID  string
	EventType string
	// Session 发布方业务会话（pgx.Tx 的 Querier 形态）；无则 nil，
	// 处理方自开会话。
	Session Querier
}

// EventHandler 事件处理方：handler(payload, ctx)；回 error 等价于
// Python 处理方抛异常（走 error_hook 记插件自己的错误计数）。
type EventHandler func(ctx context.Context, payload map[string]any, ev *EventContext) error

type eventSub struct {
	pluginID string
	handler  EventHandler
}

// EventBus 进程内事件总线。
type EventBus struct {
	mu             sync.Mutex
	subs           map[string][]eventSub
	enabledChecker func(pluginID string) bool
	errorHook      func(pluginID, component string, err error)
	log            *slog.Logger
}

// NewEventBus 构造总线。
func NewEventBus(log *slog.Logger) *EventBus {
	if log == nil {
		log = slog.Default()
	}
	return &EventBus{subs: map[string][]eventSub{}, log: log}
}

// SetEnabledChecker 宿主注入启停判定。
func (b *EventBus) SetEnabledChecker(fn func(pluginID string) bool) { b.enabledChecker = fn }

// SetErrorHook 宿主注入错误计数钩子。
func (b *EventBus) SetErrorHook(fn func(pluginID, component string, err error)) {
	b.errorHook = fn
}

// Subscribe 订阅事件；未登记类型回 error（对齐 ValueError）。
func (b *EventBus) Subscribe(pluginID, eventType string, handler EventHandler) error {
	if !EventTypes[eventType] {
		return fmt.Errorf("未登记的事件类型：%s", eventType)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subs[eventType] = append(b.subs[eventType], eventSub{pluginID, handler})
	return nil
}

// UnsubscribePlugin 退订一个插件的全部订阅。
func (b *EventBus) UnsubscribePlugin(pluginID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for et, entries := range b.subs {
		kept := entries[:0]
		for _, e := range entries {
			if e.pluginID != pluginID {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(b.subs, et)
		} else {
			b.subs[et] = kept
		}
	}
}

// HasSubscribers 该类型是否有订阅者。
func (b *EventBus) HasSubscribers(eventType string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs[eventType]) > 0
}

// Subscriptions 订阅表快照（event_type → plugin_id 列表）。
func (b *EventBus) Subscriptions() map[string][]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string][]string{}
	for et, entries := range b.subs {
		if len(entries) == 0 {
			continue
		}
		ids := make([]string, 0, len(entries))
		for _, e := range entries {
			ids = append(ids, e.pluginID)
		}
		out[et] = ids
	}
	return out
}

const eventFanoutLimit = 8

// Publish 分发一次事件，返回实际投递到的处理方数量。永不抛。
func (b *EventBus) Publish(ctx context.Context, eventType string, payload map[string]any, session Querier) int {
	if !EventTypes[eventType] {
		b.log.Warn("插件事件未登记，忽略发布", "event", eventType)
		return 0
	}
	if payload == nil {
		payload = map[string]any{}
	}
	b.mu.Lock()
	handlers := append([]eventSub(nil), b.subs[eventType]...)
	b.mu.Unlock()

	deliver := func(sub eventSub) bool {
		if b.enabledChecker != nil {
			// 判定失败按放行处理（checker 内部已吞异常回放行，
			// 这里再兜一层）。
			if !b.enabledChecker(sub.pluginID) {
				return false
			}
		}
		ev := &EventContext{PluginID: sub.pluginID, EventType: eventType, Session: session}
		if err := callHandler(ctx, sub.handler, payload, ev); err != nil {
			b.log.Warn("插件事件处理失败", "plugin", sub.pluginID, "event", eventType, "error", err)
			if b.errorHook != nil {
				func() {
					defer func() { _ = recover() }()
					b.errorHook(sub.pluginID, eventType, err)
				}()
			}
			return false
		}
		return true
	}

	// 透传 session 时顺序投递（同一事务不许并发用）；否则 errgroup
	// 限并发扇出（§8 强化）。
	if session != nil || len(handlers) <= 1 {
		delivered := 0
		for _, sub := range handlers {
			if deliver(sub) {
				delivered++
			}
		}
		return delivered
	}
	var mu sync.Mutex
	delivered := 0
	g, gctx := errgroup.WithContext(ctx)
	_ = gctx
	g.SetLimit(eventFanoutLimit)
	for _, sub := range handlers {
		sub := sub
		g.Go(func() error {
			if deliver(sub) {
				mu.Lock()
				delivered++
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()
	return delivered
}

// callHandler 把 handler 的 panic 转成 error（对齐 Python 的异常捕获）。
func callHandler(ctx context.Context, h EventHandler, payload map[string]any, ev *EventContext) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return h(ctx, payload, ev)
}
