package proto

import (
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// L-088：分段取流客户端（4MiB Range、约 2 秒一请求）一场播放写
// 数千行起播事件。notePlayStartSafe 须按
// (user,item,method,variant,result,error_kind) 在窗口内去重，
// 不同用户/条目/结果互不影响，窗口过后可再记。
func TestNotePlayStartSafeThrottlesSegmentedStream(t *testing.T) {
	s := &Server{s7: &s7Fields{
		playEvents:   make(chan playStartEvent, 64),
		playEventsOn: true,
		playLast:     map[string]time.Time{},
	}}
	uid := int64(116)
	it := &readapi.Item{ID: 420075}
	ev := playStartEvent{UserID: &uid, Method: "resolve", Variant: "mount_relay", Result: "ok"}

	for i := 0; i < 20; i++ {
		s.notePlayStartSafe(it, ev)
	}
	if got := len(s.s7.playEvents); got != 1 {
		t.Fatalf("same user/item segmented requests queued %d events, want 1", got)
	}

	other := int64(117)
	s.notePlayStartSafe(it, playStartEvent{UserID: &other, Method: "resolve", Variant: "mount_relay", Result: "ok"})
	s.notePlayStartSafe(&readapi.Item{ID: 420076}, ev)
	s.notePlayStartSafe(it, playStartEvent{UserID: &uid, Method: "resolve", Variant: "mount_relay", Result: "error", ErrorKind: "upstream"})
	if got := len(s.s7.playEvents); got != 4 {
		t.Fatalf("distinct user/item/result queued total %d events, want 4", got)
	}

	// 窗口过后同键可再记一次。
	for k := range s.s7.playLast {
		s.s7.playLast[k] = time.Now().Add(-2 * playStartThrottleWindow)
	}
	s.notePlayStartSafe(it, ev)
	if got := len(s.s7.playEvents); got != 5 {
		t.Fatalf("after window queued total %d events, want 5", got)
	}
}
