package proto

// S8 播放前体检：GET /PlayPreflight（play_preflight_api.py +
// play_preflight.py 的 Go 移植）。
//
// 只读诊断口：不下发播放链接、不签名、不写库。可用变体名单走
// S5 的 listVariants 唯一判定口（与 PlaybackInfo 同一实现），
// 四个调用方信号也复用 S5 的既有信号函数；本文件只移植
// play_preflight.py 的纯判定（变体已知/可用两道门 + 容器/编码/
// HDR/音轨四项三态检查 + 直链选择）与端点成形。
//
// 开关口径逐字对齐 Python：PLAY_PREFLIGHT_ENABLED env 现读、
// 默认关，关时 404（解析口径见 s8_search.go 的 envFlagEnabled）。

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// preflightKnownVariants 对齐 play_preflight.KNOWN_VARIANTS。
var preflightKnownVariants = map[string]bool{
	"drive_relay": true, "drive_direct": true, "mount_direct": true, "mount_relay": true,
	"local_file": true, "byos115_direct": true, "byos_drive_relay": true,
	"byos_drive_direct": true,
}

// preflightDirectVariants 对齐 play_preflight.DIRECT_VARIANTS（含挂载直链）。
var preflightDirectVariants = map[string]bool{
	"drive_direct": true, "mount_direct": true, "byos115_direct": true, "byos_drive_direct": true,
}

// preflightContainerAliases 对齐 play_preflight._CONTAINER_ALIASES。
var preflightContainerAliases = map[string]string{
	"m4v": "mp4", "mts": "m2ts", "mpg": "mpeg",
}

// preflightStream 是一条流的申报（_stream_entries 归一后形态：
// type 已小写、文本缺失为空串）。
type preflightStream struct {
	Type       string
	Codec      string
	VideoRange string
	IsDefault  bool
}

// preflightDeclared 是调用方算好的条目申报集（declared）。
type preflightDeclared struct {
	Container  string
	VideoCodec string
	AudioCodec string
	Streams    []preflightStream
}

// preflightCheck 对齐 PreflightCheck（verdict: pass/unknown/fail）。
type preflightCheck struct {
	Name    string
	Verdict string
	Detail  string
}

// preflightResult 对齐 PreflightResult（fallback_variant 恒空，
// 序列化时处理）。
type preflightResult struct {
	Variant     string
	Verdict     string // ready | degraded | blocked
	ErrorStatus *int   // 404（未知变体）/ 409（不可用）/ nil
	Checks      []preflightCheck
}

func intPtr(v int) *int { return &v }

// preflightVariant 对齐 play_preflight.preflight_variant（纯函数）。
// streamableContainers 恒传 api._DIRECT_STREAM_EXTS 同值集合
// （directStreamSuffixOK，S7 既有单口）。
func preflightVariant(variant string, available []string, d preflightDeclared) preflightResult {
	name := strings.TrimSpace(variant)
	var checks []preflightCheck

	if !preflightKnownVariants[name] {
		display := name
		if display == "" {
			display = "(空)"
		}
		checks = append(checks, preflightCheck{
			"variant_known", "fail",
			"unknown_variant: 变体 " + display + " 不在变体枚举里",
		})
		return preflightResult{Variant: name, Verdict: "blocked", ErrorStatus: intPtr(404), Checks: checks}
	}
	checks = append(checks, preflightCheck{
		"variant_known", "pass", "变体 " + name + " 在枚举里",
	})
	inAvailable := false
	for _, n := range available {
		if n == name {
			inAvailable = true
			break
		}
	}
	if !inAvailable {
		checks = append(checks, preflightCheck{
			"variant_available", "fail",
			"variant_unavailable: 变体 " + name + " 不在本条目可用清单里",
		})
		return preflightResult{Variant: name, Verdict: "blocked", ErrorStatus: intPtr(409), Checks: checks}
	}
	checks = append(checks, preflightCheck{
		"variant_available", "pass", "变体 " + name + " 在本条目可用清单里",
	})

	normalized := strings.TrimLeft(strings.ToLower(strings.TrimSpace(d.Container)), ".")
	if alias, ok := preflightContainerAliases[normalized]; ok {
		normalized = alias
	}
	if name != "local_file" {
		switch {
		case normalized == "":
			checks = append(checks, preflightCheck{
				"container_declared", "unknown",
				"container_undeclared: 容器未申报（PlaybackInfo 仍可扩展名回退）",
			})
		case directStreamSuffixOK[normalized]:
			checks = append(checks, preflightCheck{
				"container_streamable", "pass", "容器 " + normalized + " 可流式播放",
			})
		default:
			checks = append(checks, preflightCheck{
				"container_streamable", "fail",
				"container_not_streamable: 容器 " + normalized + " 不可流式播放，且服务端已无转码兜底",
			})
		}
	} else {
		checks = append(checks, preflightCheck{
			"container_streamable", "pass",
			"local_file 不走流式后缀规则，容器检查不适用",
		})
	}

	if vc := strings.TrimSpace(d.VideoCodec); vc != "" {
		checks = append(checks, preflightCheck{
			"video_codec_declared", "pass", "视频编码已申报：" + vc,
		})
	} else {
		checks = append(checks, preflightCheck{
			"video_codec_declared", "unknown",
			"video_codec_undeclared: 视频编码未申报（探测未完成，不挡播放）",
		})
	}

	var videoEntries, audioEntries []preflightStream
	rangeSet := map[string]bool{}
	for _, e := range d.Streams {
		switch e.Type {
		case "video":
			videoEntries = append(videoEntries, e)
			if e.VideoRange != "" {
				rangeSet[e.VideoRange] = true
			}
		case "audio":
			audioEntries = append(audioEntries, e)
		}
	}
	ranges := make([]string, 0, len(rangeSet))
	for r := range rangeSet {
		ranges = append(ranges, r)
	}
	sort.Strings(ranges)
	switch {
	case len(ranges) > 0:
		checks = append(checks, preflightCheck{
			"hdr_declared", "pass", "动态范围已申报：" + strings.Join(ranges, "/"),
		})
	case len(videoEntries) > 0:
		checks = append(checks, preflightCheck{
			"hdr_declared", "unknown",
			"hdr_undeclared: 视频轨存在但动态范围未申报（不假设 SDR，不切中继）",
		})
	default:
		checks = append(checks, preflightCheck{
			"hdr_declared", "unknown",
			"video_stream_undeclared: 无视频轨申报，动态范围未知（不挡播放）",
		})
	}

	switch {
	case len(audioEntries) > 0:
		detail := "音频轨已申报：" + strconv.Itoa(len(audioEntries)) + " 条"
		hasDefault := false
		for _, e := range audioEntries {
			if e.IsDefault {
				hasDefault = true
				break
			}
		}
		if hasDefault {
			detail += "（有默认轨）"
		} else {
			detail += "（无默认轨，回落首条音频轨）"
		}
		checks = append(checks, preflightCheck{"audio_declared", "pass", detail})
	case strings.TrimSpace(d.AudioCodec) != "":
		checks = append(checks, preflightCheck{
			"audio_declared", "unknown",
			"audio_tracks_undeclared: 仅有条目级音频编码，音轨清单未申报",
		})
	default:
		checks = append(checks, preflightCheck{
			"audio_declared", "unknown",
			"audio_undeclared: 音轨与音频编码均未申报（可能无声，不挡画面播放）",
		})
	}

	verdict := "ready"
	var errorStatus *int
	hasFail, hasUnknown := false, false
	for _, c := range checks {
		switch c.Verdict {
		case "fail":
			hasFail = true
		case "unknown":
			hasUnknown = true
		}
	}
	switch {
	case hasFail:
		verdict, errorStatus = "blocked", intPtr(409)
	case hasUnknown:
		verdict = "degraded"
	}
	return preflightResult{Variant: name, Verdict: verdict, ErrorStatus: errorStatus, Checks: checks}
}

// preflightAll 对齐 play_preflight.preflight_all（保持清单顺序）。
func preflightAll(available []string, d preflightDeclared) []preflightResult {
	out := make([]preflightResult, 0, len(available))
	for _, name := range available {
		out = append(out, preflightVariant(name, available, d))
	}
	return out
}

// selectBestDirect 对齐 play_preflight.select_best_direct：只在
// 清单顺序里挑第一个 ready/degraded 的直链变体；中继永不返回。
func selectBestDirect(results []preflightResult) *preflightResult {
	for i := range results {
		r := &results[i]
		if preflightDirectVariants[r.Variant] && (r.Verdict == "ready" || r.Verdict == "degraded") {
			return r
		}
	}
	return nil
}

// preflightResultDict 对齐 play_preflight.result_to_dict。
func preflightResultDict(r preflightResult) map[string]any {
	failures := make([]any, 0)
	warnings := make([]any, 0)
	checks := make([]any, 0, len(r.Checks))
	for _, c := range r.Checks {
		detail := c.Detail
		if detail == "" {
			detail = c.Name
		}
		switch c.Verdict {
		case "fail":
			failures = append(failures, detail)
		case "unknown":
			warnings = append(warnings, detail)
		}
		checks = append(checks, map[string]any{
			"name": c.Name, "verdict": c.Verdict, "detail": c.Detail,
		})
	}
	var errorStatus any
	if r.ErrorStatus != nil {
		errorStatus = *r.ErrorStatus
	}
	return map[string]any{
		"variant":          r.Variant,
		"verdict":          r.Verdict,
		"error_status":     errorStatus,
		"fallback_variant": nil,
		"failures":         failures,
		"warnings":         warnings,
		"checks":           checks,
	}
}

// preflightItemStreams 取条目的流申报（emby_media_streams；归一口径同
// play_preflight._stream_entries：type 小写、缺失为空串）。
func (s *Server) preflightItemStreams(ctx context.Context, itemID int64) ([]preflightStream, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT stream_type, codec, video_range, is_default
		   FROM emby_media_streams WHERE item_id = $1 ORDER BY stream_index, id`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []preflightStream
	for rows.Next() {
		var st, codec, vr *string
		var def *bool
		if err := rows.Scan(&st, &codec, &vr, &def); err != nil {
			return nil, err
		}
		out = append(out, preflightStream{
			Type:       strings.ToLower(strVal(st)),
			Codec:      strVal(codec),
			VideoRange: strVal(vr),
			IsDefault:  def != nil && *def,
		})
	}
	return out, rows.Err()
}

// handlePlayPreflight 对齐 play_preflight_api.play_preflight。
func (s *Server) handlePlayPreflight(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if !preflightEnabled() {
		writeDetail(w, http.StatusNotFound, "播放前体检未启用")
		return
	}
	q := r.URL.Query()
	rawID := q.Get("ItemId")
	if rawID == "" {
		rawID = q.Get("id")
	}
	itemID := strings.TrimSpace(rawID)
	if itemID == "" {
		writeDetail(w, http.StatusBadRequest, "ItemId 不能为空")
		return
	}
	requested := strings.TrimSpace(q.Get("variant"))

	ctx := r.Context()
	user := authUser(r)
	item, status, detail := s.shared.RequireVisibleItem(ctx, user, itemID)
	if item == nil {
		writeDetail(w, status, detail)
		return
	}
	s5it := s5ItemOf(item)

	driveMountOK := false
	if strings.TrimSpace(strVal(item.DriveFileID)) != "" {
		driveMountOK = s.driveMountIDForItem(ctx, s5it) != ""
	}
	variants := s.listVariants(ctx, s5it, variantSignals{
		DriveMountLocatable:        driveMountOK,
		MountCanGeneratePlayTarget: s.mountCanGeneratePlayTarget(ctx, s5it),
		MountDirectCandidate:       s.mountDirectCandidate(ctx, s5it),
		User115DirectAvailable:     s.user115DirectAvailable(ctx, s5it, user.ID),
		UserDriveByosAvailable:     s.userDriveByosAvailable(ctx, s5it, user.ID),
	})
	names := make([]string, 0, len(variants))
	for _, v := range variants {
		names = append(names, v.Name)
	}

	streams, err := s.preflightItemStreams(ctx, item.ID)
	if err != nil {
		fail500(w)
		return
	}
	declared := preflightDeclared{
		Container:  containerOf(item),
		VideoCodec: strVal(item.VideoCodec),
		AudioCodec: strVal(item.AudioCodec),
		Streams:    streams,
	}

	var results []preflightResult
	var selected *preflightResult
	if requested != "" {
		results = []preflightResult{preflightVariant(requested, names, declared)}
		if preflightDirectVariants[results[0].Variant] &&
			(results[0].Verdict == "ready" || results[0].Verdict == "degraded") {
			selected = &results[0]
		}
	} else {
		results = preflightAll(names, declared)
		selected = selectBestDirect(results)
	}

	resultDicts := make([]any, 0, len(results))
	for _, res := range results {
		resultDicts = append(resultDicts, preflightResultDict(res))
	}
	var requestedAny any
	if requested != "" {
		requestedAny = requested
	}
	var selectedAny any
	if selected != nil {
		selectedAny = preflightResultDict(*selected)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"item_id":            item.GUID,
		"requested_variant":  requestedAny,
		"available_variants": names,
		"variants_switch_on": s.s5.variantsEnabled,
		"results":            resultDicts,
		"selected_direct":    selectedAny,
		// 预检绝不提兜底：没有直链通过时调用方须明文报 blocked
		// 原因，不许静默回落共享 SA 中继或任何其他变体。
		"fallback_variant": nil,
	})
}
