package proto

// S5 变体清单（play_variants.py 对齐）：变体元数据、清单判定、源拼装、
// 描述子与转存状态覆盖。纯函数为主，策略开关经 Server 的热读口径。

import (
	"context"
	"strings"
)

type variantDef struct {
	Name       string
	Label      string
	Protocol   string
	IsRemote   bool
	NeedsRelay bool
}

var variantTable = map[string]variantDef{
	"drive_relay":       {"drive_relay", "Drive 中继", "Http", false, true},
	"drive_direct":      {"drive_direct", "Drive 直链", "Http", true, false},
	"mount_direct":      {"mount_direct", "挂载直链", "Http", true, false},
	"mount_relay":       {"mount_relay", "挂载中继", "Http", false, true},
	"local_file":        {"local_file", "本地文件", "File", false, false},
	"byos115_direct":    {"byos115_direct", "我的 115 直链", "Http", true, false},
	"byos_drive_relay":  {"byos_drive_relay", "我的 Drive 中继", "Http", false, true},
	"byos_drive_direct": {"byos_drive_direct", "我的 Drive 直链", "Http", true, false},
	"byos_quark_relay":  {"byos_quark_relay", "我的夸克中继", "Http", false, true},
	"usercopy_relay":    {"usercopy_relay", "我的副本中继", "Http", false, true},
}

type variantSignals struct {
	DriveMountLocatable        bool
	MountCanGeneratePlayTarget *bool // nil = 未提供信号
	MountDirectCandidate       bool  // 挂载类型可能产出客户端可直连的直链（非 local）
	User115DirectAvailable     bool
	UserDriveByosAvailable     bool
	ByosQuotaKnown             bool
	UserCopyAvailable          bool
}

// listVariants 对齐 play_variants.list_variants：第一条恒为现行主线变体。
func (s *Server) listVariants(ctx context.Context, it *s5Item, sig variantSignals) []variantDef {
	fid := strings.TrimSpace(it.DriveFileID)
	var names []string
	if fid != "" && s.driveDirectEnabled(ctx) {
		if sig.DriveMountLocatable && s.driveRelayEnabled(ctx) {
			names = append(names, "drive_direct", "drive_relay")
		} else {
			names = append(names, "drive_direct")
		}
	} else if isMountPath(it.FilePath) {
		names = append(names, mountVariantNames(
			s.mountDirectPlayEnabled(ctx), sig.MountDirectCandidate,
			sig.MountCanGeneratePlayTarget)...)
	} else {
		names = append(names, "local_file")
	}
	// BYOS Drive：主线之后追加；灰度直链开且 quota 未知时直链升为前二。
	if sig.UserDriveByosAvailable && fid != "" {
		if s.byosDirectGrayEnabled(ctx) && !sig.ByosQuotaKnown {
			names = append(names, "byos_drive_direct", "byos_drive_relay")
		} else {
			names = append(names, "byos_drive_relay")
		}
	}
	// 用户副本中继：与 byos 互斥。
	if sig.UserCopyAvailable && fid != "" && !sig.UserDriveByosAvailable {
		names = append(names, "usercopy_relay")
	}
	out := make([]variantDef, 0, len(names))
	for _, n := range names {
		out = append(out, variantTable[n])
	}
	return out
}

// mountVariantNames 给出挂载条目的变体名（主线在前）：
//   - 挂载直链（mount_direct）开关开且挂载类型可能产出客户端可直连
//     直链（非 local）→ mount_direct 主线 + mount_relay 中继兜底；
//   - 否则保持原口径，仅 mount_relay。
//   - canGenerate 显式为 false 时无可用变体。
func mountVariantNames(mountDirectEnabled, mountDirectCandidate bool, canGenerate *bool) []string {
	if canGenerate != nil && !*canGenerate {
		return nil
	}
	if mountDirectEnabled && mountDirectCandidate {
		return []string{"mount_direct", "mount_relay"}
	}
	return []string{"mount_relay"}
}

// variantizeURL 对齐 play_variants.variantize_url。
func variantizeURL(url, guid, variantName string) string {
	if url == "" {
		return url
	}
	out := strings.Replace(url, "MediaSourceId="+guid, "MediaSourceId="+guid+":"+variantName, 1)
	sep := "?"
	if strings.Contains(out, "?") {
		sep = "&"
	}
	return out + sep + "variant=" + variantName
}

// applyTransferStatus 对齐 play_variants.apply_transfer_status（原地改）。
func applyTransferStatus(sources []map[string]any, status string) {
	if status != "preparing" && status != "failed" {
		return
	}
	for _, src := range sources {
		src["TransferStatus"] = status
		src["Readiness"] = status
		src["SupportsDirectPlay"] = false
		src["SupportsDirectStream"] = false
		delete(src, "DirectPlayUrl")
		delete(src, "DirectStreamUrl")
	}
}

// computeReadiness 对齐 play_variants.compute_readiness。
func computeReadiness(hasStreamURL bool, transferVerdict string) string {
	switch transferVerdict {
	case "failed":
		return "failed"
	case "preparing":
		return "preparing"
	case "error":
		return "unavailable"
	}
	if hasStreamURL {
		return "ready"
	}
	return "unavailable"
}

// stableVariantID 对齐 play_variants.stable_variant_id（height 恒 None 的
// PlaybackInfo 描述子口径：标签 slug）。
func stableVariantID(kind, label string) string {
	k := strings.TrimSpace(kind)
	if k == "" {
		k = "variant"
	}
	var b strings.Builder
	for _, ch := range label {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch > 127 && isAlnumRune(ch) {
			b.WriteString(strings.ToLower(string(ch)))
		} else {
			b.WriteRune('-')
		}
	}
	parts := []string{}
	for _, p := range strings.Split(b.String(), "-") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	slug := strings.Join(parts, "-")
	if slug == "" {
		return k
	}
	return slug
}

func isAlnumRune(ch rune) bool {
	// Python str.isalnum 对 Unicode 字母/数字为真；此处覆盖常见情形。
	return ch > 127 && (ch >= '一' && ch <= '鿿' || ch >= '぀' && ch <= 'ヿ' || ch >= '가' && ch <= '힣')
}

// buildVariantDescriptors 对齐 play_variants.build_variant_descriptors。
func buildVariantDescriptors(variants []variantDef, transferVerdict string, requiresTransfer bool) []map[string]any {
	seen := map[string]int{}
	out := make([]map[string]any, 0, len(variants))
	for i, v := range variants {
		base := stableVariantID(v.Name, v.Label)
		n := seen[base] + 1
		seen[base] = n
		sid := base
		if n > 1 {
			sid = base + "-" + itoa(n)
		}
		out = append(out, map[string]any{
			"stable_id":         sid,
			"kind":              v.Name,
			"label":             v.Label,
			"is_default":        i == 0,
			"requires_transfer": requiresTransfer,
			"readiness":         computeReadiness(true, transferVerdict),
		})
	}
	return out
}

// buildMediaSources 对齐 play_variants.build_media_sources。
func buildMediaSources(baseSource map[string]any, variants []variantDef, guid, streamURL string, directStreamOK bool, transferStatus string) []map[string]any {
	baseName, _ := baseSource["Name"].(string)
	out := make([]map[string]any, 0, len(variants))
	for i, v := range variants {
		src := deepCopyMap(baseSource)
		if i == 0 {
			src["Id"] = guid
		} else {
			src["Id"] = guid + ":" + v.Name
		}
		if baseName != "" {
			src["Name"] = baseName + " · " + v.Label
		} else {
			src["Name"] = v.Label
		}
		src["Protocol"] = v.Protocol
		src["IsRemote"] = v.IsRemote
		surl := variantizeURL(streamURL, guid, v.Name)
		src["DirectPlayUrl"] = surl
		src["DirectStreamUrl"] = surl
		src["SupportsDirectPlay"] = true
		src["SupportsDirectStream"] = directStreamOK
		src["SupportsTranscoding"] = false
		src["Readiness"] = "ready"
		delete(src, "TranscodingUrl")
		out = append(out, src)
	}
	applyTransferStatus(out, transferStatus)
	return out
}

func deepCopyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return deepCopyMap(t)
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = deepCopyValue(e)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(t))
		for i, e := range t {
			out[i] = deepCopyMap(e)
		}
		return out
	default:
		return v
	}
}
