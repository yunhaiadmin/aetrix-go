package fswatcher

import (
	"io"
	"log/slog"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// 初始同步 panic 时 syncRunning 必须被清掉，不能永久误报同步中。
func TestRunInitialSyncPanicClearsSyncRunning(t *testing.T) {
	r := New(nil, nil, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.mu.Lock()
	r.syncRunning = true
	r.mu.Unlock()
	safego.Run(r.log, "test-fs-initial-sync", func() {
		r.runInitialSync(func() SyncStatus { panic("sync boom") })
	})
	r.mu.Lock()
	got := r.syncRunning
	r.mu.Unlock()
	if got {
		t.Fatal("syncRunning 在 panic 后仍为 true")
	}
}
