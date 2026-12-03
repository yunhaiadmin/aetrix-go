package scan

// stats.go —— 扫描统计（scanner.py 的 stats dict + encode_scan_stats）。
//
// 计数走并发安全的 map；Encode 只输出 SCAN_STATS_KEYS 白名单，
// failed_roots 截 20 条×300 字、removal_guard 截 500、sources 上限
// 50 条（label 200 / kind / error 300、计数钳非负），JSON 键排序、
// 不转义 HTML（ensure_ascii=False 的等价面由前端按 UTF-8 读）。

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
)

// scanStatsKeys SCAN_STATS_KEYS 白名单（计数类）。
var scanStatsCounterKeys = []string{
	"added", "updated", "removed", "probed", "probe_queued", "scraped",
	"repaired", "unchanged", "resurrected", "dirs_new", "dirs_changed",
	"dirs_due", "dirs_not_due", "duplicate_files", "walk_list_calls",
	"policy_skipped", "conflict_skipped", "conflict_taken_over",
	"rename_collision_rerouted", "rename_collision_skipped",
	"renamed_updated", "guid_collision_reused", "nfo",
}

// SourceEntry 是 sources 统计条目。
type SourceEntry struct {
	Label     string `json:"label"`
	Kind      string `json:"kind"`
	Files     int64  `json:"files"`
	Added     int64  `json:"added"`
	Updated   int64  `json:"updated"`
	Probed    int64  `json:"probed"`
	Scraped   int64  `json:"scraped"`
	Repaired  int64  `json:"repaired"`
	Unchanged int64  `json:"unchanged"`
	Error     string `json:"error,omitempty"`
	WalkMs    int64  `json:"walk_ms"`
}

// ScanStats 是一轮扫描的统计累加器（并发安全）。
type ScanStats struct {
	mu             sync.Mutex
	counts         map[string]int64
	FailedRoots    []string
	Sources        []SourceEntry
	WalkMs         int64
	DurationMs     int64
	RemovalSkipped bool
	RemovalGuard   string
	Targeted       bool
	WalkDeferred   bool
	ResumeScope    map[string]any

	Enumerated int64
	Current    string

	// CleanupError 清理段失败摘要（L-049）：RemoveMissingItems
	// 返回非 ctx 错误时由 scanBody 记录，非空 → 终态 partial。
	// 不进 Encode 白名单（Python stats 键面无此键），只影响终态
	// 推导与 error 列——旧实现把清理错误只打一条 Warn 日志、
	// 终态照样 success，缺陷被状态藏住。
	CleanupError string

	// FinalStatus / FinalError 是 finishScan 落定的整轮终态与
	// 原因摘要（L-049），供 scanqueue 的任务 history 同口径
	// 展示。失败/中断路径不经 finishScan，两字段留空，调用方
	// 按 err 判定。
	FinalStatus string
	FinalError  string
}

// PhaseLabels PHASE_LABELS（scan_progress.py）。
var PhaseLabels = map[string]string{
	"enumerating": "枚举文件",
	"processing":  "处理条目",
	"cleanup":     "清理条目",
}

// NoteEnumerated 记录枚举进度（enumerated 计数 + 当前路径，截 200）。
func (s *ScanStats) NoteEnumerated(n int64, current string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Enumerated = n
	if len(current) > 200 {
		current = current[:200]
	}
	s.Current = current
}

// ProcessedCount 已处理数（added+updated+unchanged 近似 processed）。
func (s *ScanStats) ProcessedCount() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts["added"] + s.counts["updated"] + s.counts["unchanged"]
}

// ProgressSnapshot 进度快照（flusher 用）。
func (s *ScanStats) ProgressSnapshot() (enumerated, processed int64, current string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Enumerated, s.counts["added"] + s.counts["updated"] + s.counts["unchanged"], s.Current
}

// ActivityCount 真实产出总量（无进展看门狗的唯一锚点）：枚举
// 消费数 + 条目处理数（added/updated/unchanged）+ 清理查行数
// （cleanup_walked）+ 清理删除数。阶段切换、当前路径变化都不
// 算产出——看门狗只认这个数在动（旧口径阶段切换也算进展、
// 且 cleanup 阶段整体豁免，清理僵死无人管，见 run 1604）。
func (s *ScanStats) ActivityCount() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Enumerated +
		s.counts["added"] + s.counts["updated"] + s.counts["unchanged"] +
		s.counts["cleanup_walked"] + s.counts["removed"]
}

// NewScanStats 构造。
func NewScanStats() *ScanStats {
	return &ScanStats{counts: map[string]int64{}}
}

// Inc 计数加 n。
func (s *ScanStats) Inc(key string, n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counts[key] += n
}

// Get 读计数。
func (s *ScanStats) Get(key string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[key]
}

// Removed 便捷读 removed 计数。
func (s *ScanStats) RemovedCount() int64 { return s.Get("removed") }

// AddRemoved removed 直接累加（清理段写回）。
func (s *ScanStats) AddRemoved(n int64) { s.Inc("removed", n) }

// SnapshotCounters 计数快照（来源增量计算用）。
func (s *ScanStats) SnapshotCounters() map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int64, len(s.counts))
	for k, v := range s.counts {
		out[k] = v
	}
	return out
}

// AddFailedRoot 追加失败根（去重保序由调用方负责，这里只追加）。
func (s *ScanStats) AddFailedRoot(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.FailedRoots = append(s.FailedRoots, msg)
}

// NoteCleanupError 记录清理段失败（首个为准）。
func (s *ScanStats) NoteCleanupError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.CleanupError == "" {
		s.CleanupError = err.Error()
	}
}

// SetFinalOutcome 回填整轮终态（finishScan 落库时调用）。
func (s *ScanStats) SetFinalOutcome(status, summary string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.FinalStatus = status
	s.FinalError = summary
}

// AddSourceEntry 追加来源统计条目。
func (s *ScanStats) AddSourceEntry(e SourceEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Sources = append(s.Sources, e)
}

func truncStr(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func nonNeg(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

// Encode encode_scan_stats 的移植：白名单 + 截断 + 排序键 JSON。
func (s *ScanStats) Encode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc := map[string]any{}
	for _, k := range scanStatsCounterKeys {
		doc[k] = nonNeg(s.counts[k])
	}
	roots := s.FailedRoots
	if len(roots) > 20 {
		roots = roots[:20]
	}
	fr := make([]string, 0, len(roots))
	for _, r := range roots {
		fr = append(fr, truncStr(r, 300))
	}
	doc["failed_roots"] = fr
	doc["duration_ms"] = nonNeg(s.DurationMs)
	doc["walk_ms"] = nonNeg(s.WalkMs)
	doc["removal_skipped"] = s.RemovalSkipped
	doc["removal_guard"] = truncStr(s.RemovalGuard, 500)
	doc["targeted_scan"] = s.Targeted
	doc["walk_deferred"] = s.WalkDeferred
	srcs := s.Sources
	if len(srcs) > 50 {
		srcs = srcs[:50]
	}
	srcDocs := make([]map[string]any, 0, len(srcs))
	for _, e := range srcs {
		m := map[string]any{
			"label":     truncStr(e.Label, 200),
			"kind":      truncStr(e.Kind, 300),
			"files":     nonNeg(e.Files),
			"added":     nonNeg(e.Added),
			"updated":   nonNeg(e.Updated),
			"probed":    nonNeg(e.Probed),
			"scraped":   nonNeg(e.Scraped),
			"repaired":  nonNeg(e.Repaired),
			"unchanged": nonNeg(e.Unchanged),
			"walk_ms":   nonNeg(e.WalkMs),
		}
		if e.Error != "" {
			m["error"] = truncStr(e.Error, 300)
		}
		srcDocs = append(srcDocs, m)
	}
	doc["sources"] = srcDocs
	if s.ResumeScope != nil {
		scope := map[string]any{"targeted": true}
		if prefixes, ok := s.ResumeScope["limit_prefixes"].([]string); ok {
			if len(prefixes) > 200 {
				prefixes = prefixes[:200]
			}
			cp := make([]string, 0, len(prefixes))
			for _, p := range prefixes {
				cp = append(cp, truncStr(p, 1000))
			}
			scope["limit_prefixes"] = cp
		}
		doc["resume_scope"] = scope
	}
	out, err := marshalSortedJSON(doc)
	if err != nil {
		return "{}"
	}
	return out
}

// marshalSortedJSON 键排序、不转义 HTML 的 JSON 编码
// （Go 的 map 编码本身按字典序排键）。
func marshalSortedJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}
