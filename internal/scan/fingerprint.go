package scan

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

// 本文件复刻 scanner.py 的指纹/增量/策略判定（逐字对齐 faf17d78）：
//   - FileFingerprint（_file_fingerprint）
//   - DirFingerprintLocal / DirFingerprintMount（_dir_fingerprint v2）
//   - DirDecision（_dir_decision 的判定核，缓存与统计在 ctx 层）
//   - NeedsProbe（needs_probe）/ ShouldScrape（should_scrape）
//   - MakeSortName（pinyin_sort.make_sort_name）

// FileFingerprint 对应 _file_fingerprint：
//   - 有 mtime_ns：md5("path|size|mtime_ns")
//   - 否则 remote_mod_ts > 0：md5("path|size|<整数秒>")
//   - 否则：md5("path|size")
func FileFingerprint(sf *ScanFile) string {
	if sf.MtimeNS != nil {
		return md5Hex(sf.Path + "|" + strconv.FormatInt(sf.Size, 10) + "|" + strconv.FormatInt(*sf.MtimeNS, 10))
	}
	if sf.RemoteModTS > 0 {
		return md5Hex(sf.Path + "|" + strconv.FormatInt(sf.Size, 10) + "|" + strconv.FormatInt(int64(sf.RemoteModTS), 10))
	}
	return md5Hex(sf.Path + "|" + strconv.FormatInt(sf.Size, 10))
}

// DirFingerprintLocal 对应 _dir_fingerprint 的本机分支：
// payload = "<dir mtime_ns>\n" + 排序后的全部条目名以 "\n" 连接。
func DirFingerprintLocal(dirPath string, names []string) (string, bool) {
	st, err := os.Stat(dirPath)
	if err != nil {
		return "", false
	}
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	payload := strconv.FormatInt(st.ModTime().UnixNano(), 10) + "\n" + strings.Join(sorted, "\n")
	return "v2:" + md5Hex(payload), true
}

// DirFingerprintMount 对应 _dir_fingerprint 的挂载分支：逐条
// "name:size:mod_ts整数" 按名排序后以 "\n" 连接。
func DirFingerprintMount(entries []MountEntry) string {
	sorted := append([]MountEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	parts := make([]string, 0, len(sorted))
	for _, e := range sorted {
		parts = append(parts, fmt.Sprintf("%s:%d:%d", e.Name, e.Size, int64(e.ModTS)))
	}
	return "v2:" + md5Hex(strings.Join(parts, "\n"))
}

// DirKeyOf 对应 _dir_key_of：本机用 local_dir，挂载用 mount://<id>/<dir_rel>。
func DirKeyOf(sf *ScanFile) string {
	if sf.LocalDir != "" {
		return sf.LocalDir
	}
	if strings.HasPrefix(sf.Path, "byos://") {
		d := dirOfSlash(sf.Path)
		if d == "" {
			return sf.Path
		}
		return d
	}
	if sf.MountID != nil {
		return MountPath(*sf.MountID, sf.DirRel)
	}
	return sf.Path
}

// MountPath 对应 mounts.mount_path。
func MountPath(mountID int64, rel string) string {
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return fmt.Sprintf("mount://%d/", mountID)
	}
	return fmt.Sprintf("mount://%d/%s", mountID, rel)
}

// DirStored 是 _dir_decision 的 stored 三元组（指纹、next_due_at、项数）。
type DirStored struct {
	Fingerprint string
	NextDueAt   *time.Time
	EntryCount  *int // 仅按源快照层有值
	HasEntry    bool
}

// DirDecision 对应 _dir_decision 的判定核（调用方负责开关门控与缓存）：
// stored=nil → first；指纹不同 → changed；项数对不上 → changed；
// next_due 为空或已到期 → due；否则 not_due。
func DirDecision(stored *DirStored, fingerprint string, entryCount *int, now time.Time) string {
	if stored == nil {
		return "first"
	}
	if stored.Fingerprint != fingerprint {
		return "changed"
	}
	if entryCount != nil && stored.HasEntry && stored.EntryCount != nil && *stored.EntryCount != *entryCount {
		return "changed"
	}
	if stored.NextDueAt == nil || !stored.NextDueAt.After(now) {
		return "due"
	}
	return "not_due"
}

// NeedsProbe 对应 needs_probe(item, path, size)：
//   - probe_status ∈ {degraded, probed_no_duration} 且已探过：仅大小变化才重探
//   - 无时长或从未探过：True
//   - size 未知：本机取 os.path.getsize，取不到 → False（远程不重探）
//   - size 为 0 → False；否则 item.size 非 0 且与 size 不同才重探
func NeedsProbe(item *Item, path string, size *int64) bool {
	if item == nil {
		return true
	}
	ps := strp(item.ProbeStatus)
	if (ps == "degraded" || ps == "probed_no_duration") && item.LastProbedAt != nil {
		if size == nil {
			return false
		}
		return item.Size != nil && *item.Size != 0 && *size != *item.Size
	}
	if item.DurationTicks == nil || *item.DurationTicks == 0 || item.LastProbedAt == nil {
		return true
	}
	if size == nil {
		st, err := os.Stat(path)
		if err != nil {
			return false
		}
		sz := st.Size()
		size = &sz
	}
	if *size == 0 {
		return false
	}
	return item.Size != nil && *item.Size != 0 && *size != *item.Size
}

// ScrapePolicies 对应 SCAN_POLICIES（天数窗口；nil=只补缺，0=每次全量）。
var ScrapePolicies = map[string]*int{
	"missing_only": nil,
	"3m":           intPtr(90),
	"6m":           intPtr(180),
	"1y":           intPtr(365),
	"all":          intPtr(0),
}

// NormalizeScrapePolicy 对应 normalize_scrape_policy。
func NormalizeScrapePolicy(v string) string {
	if _, ok := ScrapePolicies[v]; ok {
		return v
	}
	return "missing_only"
}

// ShouldScrape 对应 should_scrape(item, policy, now)。
func ShouldScrape(item *Item, policy string, now time.Time) bool {
	policy = NormalizeScrapePolicy(policy)
	if item == nil || strp(item.TmdbID) == "" {
		return true
	}
	if policy == "missing_only" {
		return false
	}
	if policy == "all" {
		return true
	}
	window := ScrapePolicies[policy]
	if window == nil || *window == 0 {
		return false
	}
	var last *time.Time
	if item.LastScrapedAt != nil {
		last = item.LastScrapedAt
	} else {
		last = item.DateAdded
	}
	if last == nil {
		return true
	}
	return !now.Before(last.AddDate(0, 0, *window))
}

// MakeSortName 对应 pinyin_sort.make_sort_name。
func MakeSortName(cfg Config, name string) string {
	if !cfg.PinyinSort {
		return strings.ToLower(name)
	}
	return pinyin.Initials(name)
}

// FullWalkDue 对应 _full_walk_due 的判定核（时钟读写在 scanner.go）。
func FullWalkDue(snap *Snapshot, lastWalk *time.Time, now time.Time) bool {
	if !FullWalkLowFreqEnabled() {
		return true
	}
	if snap != nil && snap.Targeted {
		return true
	}
	if snap != nil && snap.ForceFull {
		return true
	}
	if lastWalk == nil {
		return true
	}
	return !now.Before(lastWalk.Add(FullWalkReconcileAfter()))
}
