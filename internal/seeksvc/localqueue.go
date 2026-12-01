package seeksvc

// 进程内扫描队列的响应契约复刻（scan_queue.enqueue_local 的
// 可见面）：Go biz 进程不执行扫描（扫描归 Go worker），这里只记
// 任务形态供 server_ops 的 snapshot/scan_plan 出数对齐。任务入队
// 后按 _pump_locked 口径立即派发（state=running），不推进终态——
// 与 Python 单体模式「任务会跑完进 history」的差异登记在
// business-spec §14（S3 小节）。

import (
	"sync"
	"time"
)

// localScanTask 是 ScanTask 的可见面子集。
type localScanTask struct {
	LibraryID    int64
	Name         string
	Trigger      string
	MountIDs     []int64
	LocalSources int
	State        string // queued / running
	RequestedAt  time.Time
	StartedAt    *time.Time
	RequestCount int64
	Position     int // 1-based（waiting 中）
}

type localScanQueue struct {
	mu      sync.Mutex
	waiting []*localScanTask
	running map[int64]*localScanTask
	history []*localScanTask
}

func newLocalScanQueue() *localScanQueue {
	return &localScanQueue{running: map[int64]*localScanTask{}}
}

// maxParallel 对齐 SCAN_QUEUE_MAX_PARALLEL（env 口径在 Service 侧算）。
func (q *localScanQueue) taskOf(libraryID int64) *localScanTask {
	if t, ok := q.running[libraryID]; ok {
		return t
	}
	for _, t := range q.waiting {
		if t.LibraryID == libraryID {
			return t
		}
	}
	return nil
}

// enqueue 对齐 enqueue_local：已有任务 → 合并 request_count+1 回
// created=false；否则新建并 pump。
func (q *localScanQueue) enqueue(lib *libraryRow, trigger string, maxParallel int, mountOwner map[int64]int64) (bool, *localScanTask) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if existing := q.taskOf(lib.ID); existing != nil {
		existing.RequestCount++
		return false, existing
	}
	t := &localScanTask{
		LibraryID:    lib.ID,
		Name:         lib.Name,
		Trigger:      trigger,
		MountIDs:     lib.mountIDs(),
		LocalSources: lib.pathCount(),
		State:        "queued",
		RequestedAt:  wallNow(),
		RequestCount: 1,
	}
	q.waiting = append(q.waiting, t)
	q.pumpLocked(maxParallel, mountOwner)
	q.repositionLocked()
	return true, t
}

// pumpLocked 对齐 _pump_locked 的可见面：空位 + 挂载不冲突才派发。
func (q *localScanQueue) pumpLocked(maxParallel int, mountOwner map[int64]int64) {
	if maxParallel < 1 {
		maxParallel = 1
	}
	var rest []*localScanTask
	for _, t := range q.waiting {
		if len(q.running) >= maxParallel || q.conflictLocked(t, mountOwner) {
			rest = append(rest, t)
			continue
		}
		now := wallNow()
		t.State = "running"
		t.StartedAt = &now
		t.Position = 0
		q.running[t.LibraryID] = t
		for _, m := range t.MountIDs {
			mountOwner[m] = t.LibraryID
		}
	}
	q.waiting = rest
}

func (q *localScanQueue) conflictLocked(t *localScanTask, mountOwner map[int64]int64) bool {
	for _, m := range t.MountIDs {
		if owner, ok := mountOwner[m]; ok && owner != t.LibraryID {
			return true
		}
	}
	return false
}

func (q *localScanQueue) repositionLocked() {
	for i, t := range q.waiting {
		t.Position = i + 1
	}
}

// snapshotParts 返回 (running, waiting) 的任务字典（as_dict 形态）。
func (q *localScanQueue) snapshotParts() (running, waiting []*localScanTask) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, t := range q.running {
		running = append(running, t)
	}
	waiting = append(waiting, q.waiting...)
	return running, waiting
}

// asDict 对齐 ScanTask.as_dict（progress 恒缺：Go biz 进程无进度源）。
func (t *localScanTask) asDict(withPosition bool) *Obj {
	o := NewObj().
		Set("library_id", t.LibraryID).
		Set("name", t.Name).
		Set("trigger", t.Trigger).
		Set("state", t.State).
		Set("mount_ids", int64ListAny(t.MountIDs)).
		Set("local_sources", int64(t.LocalSources)).
		Set("requested_at", t.RequestedAt.Format("2006-01-02T15:04:05")).
		Set("started_at", pyISOSeconds(t.StartedAt)).
		Set("finished_at", nil).
		Set("queued_ms", int64(0)).
		Set("duration_ms", nil).
		Set("waiting_for", []any{}).
		Set("result", nil).
		Set("error", nil).
		Set("request_count", t.RequestCount).
		Set("remote_lists", int64(0)).
		Set("remote_reused", int64(0))
	if withPosition && t.Position > 0 {
		o.Set("position", int64(t.Position))
	}
	return o
}

func int64ListAny(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}
