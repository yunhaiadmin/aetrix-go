package scan

// presets.go —— 库级扫描预设（library_scan_presets.py 移植）。
//
// 总开关 LIBRARY_SCAN_PRESETS_ENABLED 默认关；关/无行/preset 非法/
// 读失败一律原样返回快照（零行为变化、绝不阻断扫描）。preset 取值 =
// collection_type 取值（movies/tvshows/mixed），只覆盖解析口径；
// extensions 与 VIDEO_EXTS 取交集（只收窄）；path_filters 子串过滤。

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
)

// PresetsEnabled 总开关（模块加载读一次的 Python 口径在 Go 里按调用读）。
func PresetsEnabled() bool {
	return envx.Int(os.Getenv("LIBRARY_SCAN_PRESETS_ENABLED"), 0, 0, 1) > 0
}

var presetValues = map[string]bool{"movies": true, "tvshows": true, "mixed": true}

// ParseExtensions parse_extensions。
func ParseExtensions(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		ext := strings.ToLower(strings.TrimSpace(part))
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		if !seen[ext] {
			seen[ext] = true
			out = append(out, ext)
		}
	}
	return out
}

// ParsePathFilters parse_path_filters：优先 JSON 数组，失败按逗号切。
func ParsePathFilters(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var arr []any
	if err := json.Unmarshal([]byte(raw), &arr); err == nil {
		var out []string
		for _, x := range arr {
			if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// AttachPolicyToSnapshot attach_policy_to_snapshot（fail-safe）。
func AttachPolicyToSnapshot(ctx context.Context, st *Store, q pgxQuerier, snap *Snapshot) *Snapshot {
	if !PresetsEnabled() || snap == nil {
		return snap
	}
	defer func() { _ = recover() }()
	var preset, extensions, pathFilters *string
	err := q.QueryRow(ctx, `SELECT preset, extensions, path_filters
		FROM emby_library_scan_presets WHERE library_id=$1`, snap.LibraryID).Scan(&preset, &extensions, &pathFilters)
	if err != nil || preset == nil {
		return snap
	}
	if !presetValues[*preset] {
		slog.Warn("scan: 库的扫描预设非法，走现行口径", "library_id", snap.LibraryID, "preset", *preset)
		return snap
	}
	exts := ParseExtensions(strOr(extensions))
	// 与 VIDEO_EXTS 取交集。
	var inter []string
	for _, e := range exts {
		if VideoExts[e] {
			inter = append(inter, e)
		}
	}
	out := *snap
	out.PolicyParseType = *preset
	if len(inter) > 0 {
		m := map[string]bool{}
		for _, e := range inter {
			m[e] = true
		}
		out.PolicyExtensions = m
	} else {
		out.PolicyExtensions = nil
	}
	out.PolicyPathFilters = ParsePathFilters(strOr(pathFilters))
	return &out
}

// SnapshotPolicyAllows snapshot_policy_allows。
func SnapshotPolicyAllows(snap *Snapshot, storedPath string) bool {
	if snap == nil {
		return true
	}
	if len(snap.PolicyExtensions) > 0 {
		ext := strings.ToLower(path.Ext(storedPath))
		if !snap.PolicyExtensions[ext] {
			return false
		}
	}
	if len(snap.PolicyPathFilters) > 0 {
		hit := false
		for _, f := range snap.PolicyPathFilters {
			if strings.Contains(storedPath, f) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// EffectiveParseType effective_parse_type。
func EffectiveParseType(snap *Snapshot, collectionType string) string {
	if snap != nil && snap.PolicyParseType != "" {
		return snap.PolicyParseType
	}
	return collectionType
}
