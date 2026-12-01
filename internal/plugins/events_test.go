package plugins

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
)

func TestEventBusSubscribeUnknownType(t *testing.T) {
	bus := NewEventBus(slog.Default())
	err := bus.Subscribe("a.b", "no.such.event", func(ctx context.Context, p map[string]any, ev *EventContext) error {
		return nil
	})
	if err == nil {
		t.Fatal("expected error for unregistered event type")
	}
}

func TestEventBusPublishFanout(t *testing.T) {
	bus := NewEventBus(slog.Default())
	var mu sync.Mutex
	got := map[string]int{}
	mk := func(id string) EventHandler {
		return func(ctx context.Context, p map[string]any, ev *EventContext) error {
			mu.Lock()
			got[id]++
			mu.Unlock()
			return nil
		}
	}
	_ = bus.Subscribe("a.b", "ticket.created", mk("a.b"))
	_ = bus.Subscribe("c.d", "ticket.created", mk("c.d"))
	_ = bus.Subscribe("c.d", "ticket.replied", mk("c.d"))
	if n := bus.Publish(context.Background(), "ticket.created", map[string]any{"x": 1}, nil); n != 2 {
		t.Fatalf("delivered = %d, want 2", n)
	}
	if got["a.b"] != 1 || got["c.d"] != 1 {
		t.Fatalf("got = %v", got)
	}
	// 未登记事件回 0、非订阅类型回 0。
	if n := bus.Publish(context.Background(), "bogus.event", map[string]any{}, nil); n != 0 {
		t.Fatalf("bogus delivered = %d", n)
	}
	if n := bus.Publish(context.Background(), "scan.completed", map[string]any{}, nil); n != 0 {
		t.Fatalf("no-sub delivered = %d", n)
	}
}

func TestEventBusDisabledAndErrorHook(t *testing.T) {
	bus := NewEventBus(slog.Default())
	bus.SetEnabledChecker(func(pluginID string) bool { return pluginID != "off.p" })
	var hookCalls []string
	bus.SetErrorHook(func(pluginID, component string, err error) {
		hookCalls = append(hookCalls, pluginID+":"+component)
	})
	_ = bus.Subscribe("off.p", "user.registered", func(ctx context.Context, p map[string]any, ev *EventContext) error {
		return nil
	})
	_ = bus.Subscribe("bad.p", "user.registered", func(ctx context.Context, p map[string]any, ev *EventContext) error {
		return errors.New("boom")
	})
	_ = bus.Subscribe("ok.p", "user.registered", func(ctx context.Context, p map[string]any, ev *EventContext) error {
		return nil
	})
	n := bus.Publish(context.Background(), "user.registered", map[string]any{}, nil)
	if n != 1 {
		t.Fatalf("delivered = %d, want 1 (only ok.p)", n)
	}
	if len(hookCalls) != 1 || hookCalls[0] != "bad.p:user.registered" {
		t.Fatalf("hook = %v", hookCalls)
	}
}

func TestEventBusUnsubscribe(t *testing.T) {
	// 注：Python 的 subscribe 按 handler 对象身份去重；Go 函数无
	// 身份可比，宿主以「重登记前先 UnsubscribePlugin 全清」保证
	// 同一不变量（host.clearPlugin），此处只钉退订行为。
	bus := NewEventBus(slog.Default())
	h := func(ctx context.Context, p map[string]any, ev *EventContext) error { return nil }
	_ = bus.Subscribe("a.b", "seek.created", h)
	_ = bus.Subscribe("c.d", "seek.created", h)
	if subs := bus.Subscriptions()["seek.created"]; len(subs) != 2 {
		t.Fatalf("subs = %v", subs)
	}
	bus.UnsubscribePlugin("a.b")
	subs := bus.Subscriptions()["seek.created"]
	if len(subs) != 1 || subs[0] != "c.d" {
		t.Fatalf("after unsubscribe subs = %v", subs)
	}
	bus.UnsubscribePlugin("c.d")
	if bus.HasSubscribers("seek.created") {
		t.Fatal("still has subscribers after unsubscribe")
	}
}
