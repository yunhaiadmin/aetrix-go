package readapi

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// 本文件对齐 api.py 的 _media_source / _stream_dto / _chapters_for_item /
// _signed_local_stream_url 与 media_segments.build_chapters_dto、
// public_url.client_base_url（签名 URL 与 base 在 fill.go）。

// stripNulls 委托 httpx.StripNulls（批 13a 合一）。
func stripNulls(v any) any { return httpx.StripNulls(v) }

// containerOf 对齐 _container_of。
func containerOf(it *Item) string {
	if it.Container != nil && *it.Container != "" {
		return *it.Container
	}
	path := strings.ToLower(strVal(it.FilePath))
	if idx := strings.Index(path, "?"); idx >= 0 {
		path = path[:idx]
	}
	for ext, c := range containerByExt {
		if strings.HasSuffix(path, ext) {
			return c
		}
	}
	return ""
}

var containerByExt = map[string]string{
	".mp4": "mp4", ".m4v": "mp4", ".mkv": "mkv", ".avi": "avi", ".mov": "mov",
	".ts": "ts", ".m2ts": "m2ts", ".mts": "m2ts", ".webm": "webm",
	".flv": "flv", ".wmv": "wmv", ".mpg": "mpeg", ".mpeg": "mpeg", ".iso": "iso",
}

var directStreamExts = map[string]bool{
	"mkv": true, "mp4": true, "avi": true, "mov": true, "ts": true,
	"m2ts": true, "webm": true, "flv": true, "wmv": true, "mpeg": true,
}

// directStreamSuffix 对齐 _direct_stream_suffix。
func directStreamSuffix(container string) string {
	if directStreamExts[container] {
		return "." + container
	}
	return ""
}

// effectiveBitrate 对齐 _effective_bitrate。
func effectiveBitrate(it *Item) *int64 {
	return effectiveBitrateOf(it.Bitrate, it.Size, it.DurationTicks)
}

// effectiveBitrateOf 是 effectiveBitrate 的三列版（窄行去重用）。
func effectiveBitrateOf(bitrate, sizePtr, ticksPtr *int64) *int64 {
	if bitrate != nil && *bitrate != 0 {
		return bitrate
	}
	size := intVal(sizePtr)
	ticks := intVal(ticksPtr)
	if size != 0 && ticks != 0 {
		v := size * 8 * 10000000 / ticks
		return &v
	}
	return nil
}

// embyNum 对齐 _emby_num：字符串数值转 JSON 数字（分数按除法、
// 保留 3 位小数、整数回 int、转不动不发）。
func embyNum(raw *string) any {
	if raw == nil || *raw == "" {
		return nil
	}
	text := strings.TrimSpace(*raw)
	if strings.Contains(text, "/") {
		num, den, _ := strings.Cut(text, "/")
		nf, err1 := strconv.ParseFloat(strings.TrimSpace(num), 64)
		df, err2 := strconv.ParseFloat(strings.TrimSpace(den), 64)
		if err1 != nil || err2 != nil || df == 0 {
			return nil
		}
		f := nf / df
		if f == 0 {
			return nil
		}
		return round3(f)
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil
	}
	if f == float64(int64(f)) {
		return int64(f)
	}
	return round3(f)
}

// isTextTrack 对齐 subtitles.is_text_track。
func isTextTrack(codec *string) bool {
	c := strings.ToLower(strVal(codec))
	switch c {
	case "hdmv_pgs_subtitle", "pgssub", "dvd_subtitle", "dvdsub", "dvb_subtitle", "xsub":
		return false
	}
	switch c {
	case "subrip", "srt", "ass", "ssa", "mov_text", "webvtt", "text", "vtt", "smi", "sami", "ttml", "":
		return true
	}
	return false
}

// scanStream 扫一行流（streamsOf 与批量预取共用列序）。
func scanStream(rows interface{ Scan(...any) error }) (*Stream, error) {
	var st Stream
	if err := rows.Scan(&st.ID, &st.ItemID, &st.StreamIndex, &st.StreamType,
		&st.Codec, &st.Language, &st.DisplayTitle, &st.Title, &st.IsDefault,
		&st.IsForced, &st.IsExternal, &st.ExternalPath, &st.Channels,
		&st.BitRate, &st.FrameRate, &st.VideoRange, &st.Profile, &st.Level,
		&st.PixelFormat, &st.AspectRatio, &st.BitDepth,
		&st.SampleRate, &st.ChannelLayout, &st.SampleFormat,
		&st.CodecTag, &st.ColorPrimaries, &st.ColorSpace, &st.ColorTransfer,
		&st.DvVersionMajor, &st.DvVersionMinor, &st.DvProfile, &st.DvLevel,
		&st.DvRpuPresent, &st.DvElPresent, &st.DvBlPresent, &st.DvBlCompatID,
		&st.Hdr10Plus); err != nil {
		return nil, err
	}
	return &st, nil
}

// streamsOf 取条目流（关系无 order_by：按 id 序，与库内实际返回序一致）。
func (dc *dtoCtx) streamsOf(it *Item) []*Stream {
	if dc.streams != nil {
		if out, ok := dc.streams[it.ID]; ok {
			return out
		}
	}
	rows, err := dc.s.store.pool.Query(dc.ctx,
		`SELECT `+streamCols+` FROM emby_media_streams WHERE item_id = $1 ORDER BY id`, it.ID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*Stream
	for rows.Next() {
		st, err := scanStream(rows)
		if err != nil {
			return nil
		}
		out = append(out, st)
	}
	return out
}

// streamDTO 对齐 _stream_dto。
func (dc *dtoCtx) streamDTO(st *Stream, base string, it *Item, apiKey, authQs string) M {
	dto := M{
		"Index":      st.StreamIndex,
		"Type":       st.StreamType,
		"Codec":      strOrNil(st.Codec),
		"Language":   strOrNil(st.Language),
		"Title":      strOrNil(st.Title),
		"IsDefault":  st.IsDefault,
		"IsForced":   st.IsForced,
		"IsExternal": st.IsExternal,
		"Channels":   intOrNil(st.Channels),
	}
	// DisplayTitle 对齐 _stream_dto 的 s.display_title or s.language：
	// display_title 空（NULL 或空串）时回退 language；结果只要不是
	// None 就发——两列皆空串时 Python 发 ""（_strip_nulls 只去
	// None），两列皆 NULL 时才不发。生产抽查实证（§19.5 差异 3
	// 附带项）：真实条目视频轨两列皆空串，旧实现吞掉该键被抓。
	{
		dt := st.DisplayTitle
		if dt == nil || *dt == "" {
			dt = st.Language
		}
		if dt != nil {
			dto["DisplayTitle"] = *dt
		}
	}
	isVideo := strings.EqualFold(st.StreamType, "video")
	// BitRate 对齐 _stream_dto：video 走 (s.bit_rate or item.bitrate or
	// None)（0 也回退）；其余类型原样发 s.bit_rate（0 也发、None 由
	// stripNulls 去掉）。
	if isVideo {
		if st.BitRate != nil && *st.BitRate != 0 {
			dto["BitRate"] = *st.BitRate
		} else if it.Bitrate != nil && *it.Bitrate != 0 {
			dto["BitRate"] = *it.Bitrate
		}
	} else if st.BitRate != nil {
		dto["BitRate"] = *st.BitRate
	}
	// 客户端「媒体信息」页逐行显示的字段（_stream_dto 的有值才发循环）：
	// FrameRate/Level 走 _emby_num 数字转换（转不动不发），字符串字段
	// 非空才发，BitDepth/SampleRate 整数列非 NULL 才发（0 也发）。
	if v := embyNum(st.FrameRate); v != nil {
		dto["FrameRate"] = v
	}
	if v := strVal(st.VideoRange); v != "" {
		dto["VideoRange"] = v
	}
	if isVideo {
		applyDolbyDTO(dto, st)
	}
	if v := strVal(st.Profile); v != "" {
		dto["Profile"] = v
	}
	if v := embyNum(st.Level); v != nil {
		dto["Level"] = v
	}
	if v := strVal(st.PixelFormat); v != "" {
		dto["PixelFormat"] = v
	}
	if v := strVal(st.AspectRatio); v != "" {
		dto["AspectRatio"] = v
	}
	if st.BitDepth != nil {
		dto["BitDepth"] = *st.BitDepth
	}
	if st.SampleRate != nil {
		dto["SampleRate"] = *st.SampleRate
	}
	if v := strVal(st.ChannelLayout); v != "" {
		dto["ChannelLayout"] = v
	}
	if v := strVal(st.SampleFormat); v != "" {
		dto["SampleFormat"] = v
	}
	if isVideo {
		// 流表无 width/height 列：画面尺寸取条目级（_stream_dto 原文）。
		if it.Width != nil && *it.Width != 0 {
			dto["Width"] = *it.Width
		}
		if it.Height != nil && *it.Height != 0 {
			dto["Height"] = *it.Height
		}
		// 流自身无画面比例时用分辨率约分算一个（setdefault 口径）。
		if _, ok := dto["AspectRatio"]; !ok &&
			it.Width != nil && it.Height != nil && *it.Width > 0 && *it.Height > 0 {
			g := gcdInt(*it.Width, *it.Height)
			if g > 0 {
				dto["AspectRatio"] = strconv.FormatInt(*it.Width/g, 10) + ":" + strconv.FormatInt(*it.Height/g, 10)
			}
		}
	}
	if strings.EqualFold(st.StreamType, "subtitle") {
		// _stream_dto 对一切字幕轨都发这三行（非文本轨为 false），
		// 只有文本轨才带 DeliveryUrl。
		text := isTextTrack(st.Codec)
		dto["IsTextSubtitleStream"] = text
		dto["SupportsExternalStream"] = text
		dto["DeliveryMethod"] = "External"
		if text {
			auth := authQs
			if auth == "" && apiKey != "" {
				auth = "api_key=" + apiKey
			}
			u := base + "/emby/Videos/" + it.GUID + "/" + it.GUID + "/Subtitles/" +
				strconv.FormatInt(st.StreamIndex, 10) + "/Stream.vtt"
			if auth != "" {
				u += "?" + auth
			}
			dto["DeliveryUrl"] = u
		}
	}
	return stripNulls(dto).(M)
}

// defaultSubtitleIndex 默认字幕轨优先序（2026-12-12）：
// IsExternal&&IsDefault → IsExternal → IsDefault → 第一条文本轨。
// 外挂轨 index 通常大于内嵌，旧逻辑取第一条文本轨会选到内嵌轨，
// 挂了外挂字幕也白挂；图形字幕（PGS 等）不参与。
func defaultSubtitleIndex(streams []*Stream) *int64 {
	var external, marked, first *Stream
	for _, st := range streams {
		if !strings.EqualFold(st.StreamType, "subtitle") || !isTextTrack(st.Codec) {
			continue
		}
		if first == nil {
			first = st
		}
		if st.IsExternal && st.IsDefault {
			return &st.StreamIndex
		}
		if st.IsExternal && external == nil {
			external = st
		}
		if st.IsDefault && marked == nil {
			marked = st
		}
	}
	for _, st := range []*Stream{external, marked, first} {
		if st != nil {
			return &st.StreamIndex
		}
	}
	return nil
}

// defaultAudioIndex 对齐 _default_audio_stream_index（作用于 DTO 列表）。
func defaultAudioIndex(dtos []any) *int64 {
	var first *int64
	for _, d := range dtos {
		m, ok := d.(M)
		if !ok {
			continue
		}
		if t, _ := m["Type"].(string); !strings.EqualFold(t, "audio") {
			continue
		}
		idx, _ := m["Index"].(int64)
		if first == nil {
			cp := idx
			first = &cp
		}
		if def, _ := m["IsDefault"].(bool); def {
			return &idx
		}
	}
	return first
}

// normCodec 对齐 api._norm_codec。
func normCodec(codec string) string {
	c := strings.ToLower(strings.TrimSpace(codec))
	switch c {
	case "h.264", "h264", "x264", "avc":
		return "h264"
	case "h.265", "h265", "x265", "hevc":
		return "hevc"
	case "e-ac3", "eac3":
		return "eac3"
	case "ac3":
		return "ac3"
	case "aac":
		return "aac"
	case "flac":
		return "flac"
	case "mp3":
		return "mp3"
	case "dts", "dts-hd":
		return "dts"
	case "truehd":
		return "truehd"
	}
	return c
}

// syntheticStreams 对齐 _synthetic_streams。
func syntheticStreams(it *Item, existing []any) []any {
	meta := parseFilename(strVal(it.FilePath))
	vcodec := normCodec(firstNonEmpty(strVal(it.VideoCodec), meta.VideoCodec))
	acodec := normCodec(firstNonEmpty(strVal(it.AudioCodec), meta.AudioCodec))
	resolution := firstNonEmpty(strVal(it.VideoResolution), meta.Resolution)
	width, height := intVal(it.Width), intVal(it.Height)
	if width == 0 || height == 0 {
		if wh, ok := resolutionWH[resolution]; ok {
			width, height = wh[0], wh[1]
		} else {
			width, height = 0, 0
		}
	}
	source := firstNonEmpty(strVal(it.MediaSource), meta.Source)
	used := map[int64]bool{}
	for _, e := range existing {
		if m, ok := e.(M); ok {
			if idx, ok := m["Index"].(int64); ok {
				used[idx] = true
			}
		}
	}
	free := func(start int64) int64 {
		i := start
		for used[i] {
			i++
		}
		used[i] = true
		return i
	}
	var out []any
	if vcodec != "" || height != 0 {
		labelParts := []string{}
		if resolution != "" {
			labelParts = append(labelParts, resolution)
		} else if height != 0 {
			labelParts = append(labelParts, strconv.FormatInt(height, 10)+"p")
		}
		if vcodec != "" {
			labelParts = append(labelParts, strings.ToUpper(vcodec))
		}
		if source != "" {
			labelParts = append(labelParts, source)
		}
		v := M{
			"Index":        free(0),
			"Type":         "Video",
			"IsDefault":    true,
			"IsForced":     false,
			"IsExternal":   false,
			"IsInterlaced": false,
		}
		if vcodec != "" {
			v["Codec"] = vcodec
		}
		if len(labelParts) > 0 {
			v["DisplayTitle"] = strings.Join(labelParts, " ")
		}
		if width != 0 {
			v["Width"] = width
		}
		if height != 0 {
			v["Height"] = height
		}
		if it.Bitrate != nil && *it.Bitrate != 0 {
			v["BitRate"] = *it.Bitrate
		}
		if width != 0 && height != 0 {
			g := gcdInt(width, height)
			if g == 0 {
				g = 1
			}
			v["AspectRatio"] = strconv.FormatInt(width/g, 10) + ":" + strconv.FormatInt(height/g, 10)
		}
		out = append(out, stripNulls(v))
	}
	if acodec != "" {
		a := M{
			"Index":        free(1),
			"Type":         "Audio",
			"Codec":        acodec,
			"DisplayTitle": strings.ToUpper(acodec),
			"IsDefault":    true,
			"IsForced":     false,
			"IsExternal":   false,
		}
		out = append(out, stripNulls(a))
	}
	return out
}

// chaptersForItem 对齐 _chapters_for_item / build_chapters_dto。
func (dc *dtoCtx) chaptersForItem(it *Item) []any {
	out := []any{}
	if raw := strVal(it.ChaptersJSON); raw != "" {
		var parsed []map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed != nil {
			for i, ch := range parsed {
				name := strings.TrimSpace(jsonStr(ch["name"]))
				if name == "" {
					name = "Chapter " + strconv.Itoa(i+1)
				}
				out = append(out, M{
					"Name":               name,
					"StartPositionTicks": jsonInt(ch["start_ticks"]),
					"MarkerType":         "Chapter",
				})
			}
		}
	}
	if dc.segmentsEnabled() {
		for _, seg := range dc.winningSegments(it) {
			switch seg.SegmentType {
			case "intro":
				out = append(out, M{
					"Name":               "Intro",
					"StartPositionTicks": intVal(seg.StartTicks),
					"MarkerType":         "IntroStart",
				})
				if seg.EndTicks != nil && *seg.EndTicks != 0 {
					out = append(out, M{
						"Name":               "Intro",
						"StartPositionTicks": *seg.EndTicks,
						"MarkerType":         "IntroEnd",
					})
				}
			case "outro":
				out = append(out, M{
					"Name":               "Credits",
					"StartPositionTicks": intVal(seg.StartTicks),
					"MarkerType":         "CreditsStart",
				})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].(M)["StartPositionTicks"].(int64) < out[j].(M)["StartPositionTicks"].(int64)
	})
	return out
}

func jsonStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func jsonInt(v any) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case string:
		n, _ := strconv.ParseInt(t, 10, 64)
		return n
	}
	return 0
}

// mediaSegmentsEnabled 对齐 media_segments.media_segments_enabled
// （默认开、读失败回默认开）。
func (s *Server) mediaSegmentsEnabled(ctx context.Context) bool {
	raw, _ := s.store.GetValueCtx(ctx, "media_segments_enabled")
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return true
	}
	switch raw {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

var segmentSourceRank = map[string]int{
	"manual": 0, "fixed": 1, "chapter": 2, "theintrodb": 3, "introdb": 4, "fingerprint": 5,
}

var segmentTypesOrder = []string{"intro", "recap", "outro", "preview", "commercial"}

// scanSegment 扫一行片段（winningSegments 与批量预取共用）。
func scanSegment(rows interface{ Scan(...any) error }) (*Segment, error) {
	var seg Segment
	// is_suppressed 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
	var isSuppressed *bool
	if err := rows.Scan(&seg.ID, &seg.ItemID, &seg.SegmentType, &seg.StartTicks,
		&seg.EndTicks, &seg.Source, &isSuppressed); err != nil {
		return nil, err
	}
	if isSuppressed != nil {
		seg.IsSuppressed = *isSuppressed
	}
	return &seg, nil
}

// pickWinningSegments 逐类型选优胜片段（口径同 winningSegments）。
func pickWinningSegments(segs []*Segment) []*Segment {
	best := map[string]*Segment{}
	for _, seg := range segs {
		if seg.IsSuppressed {
			continue
		}
		rank := 99
		if r, ok := segmentSourceRank[strVal(seg.Source)]; ok {
			rank = r
		}
		cur := best[seg.SegmentType]
		if cur == nil {
			best[seg.SegmentType] = seg
			continue
		}
		curRank := 99
		if r, ok := segmentSourceRank[strVal(cur.Source)]; ok {
			curRank = r
		}
		if rank < curRank {
			best[seg.SegmentType] = seg
		}
	}
	var out []*Segment
	for _, t := range segmentTypesOrder {
		if seg, ok := best[t]; ok {
			out = append(out, seg)
		}
	}
	return out
}

// winningSegments 对齐 media_segments.winning_segments（读失败回空）。
func (dc *dtoCtx) winningSegments(it *Item) []*Segment {
	if dc.segments != nil {
		if out, ok := dc.segments[it.ID]; ok {
			return out
		}
	}
	rows, err := dc.s.store.pool.Query(dc.ctx,
		`SELECT id, item_id, segment_type, start_ticks, end_ticks, source, is_suppressed
		 FROM emby_media_segments WHERE item_id = $1 ORDER BY id`, it.ID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var segs []*Segment
	for rows.Next() {
		seg, err := scanSegment(rows)
		if err != nil {
			return nil
		}
		segs = append(segs, seg)
	}
	if rows.Err() != nil {
		return nil
	}
	return pickWinningSegments(segs)
}

// mediaSource 对齐 _media_source（synthesize 仅详情面传 true）。
func (dc *dtoCtx) mediaSource(it *Item, base, apiKey, authQs string, synthesize bool) M {
	streams := dc.streamsOf(it)
	streamDTOs := []any{}
	for _, st := range streams {
		streamDTOs = append(streamDTOs, dc.streamDTO(st, base, it, apiKey, authQs))
	}
	if synthesize {
		hasAV := false
		for _, d := range streamDTOs {
			if t, _ := d.(M)["Type"].(string); strings.EqualFold(t, "video") || strings.EqualFold(t, "audio") {
				hasAV = true
			}
		}
		if !hasAV {
			if synth := syntheticStreams(it, streamDTOs); len(synth) > 0 {
				streamDTOs = append(synth, streamDTOs...)
			}
		}
	}
	var pathVal any
	if !hideMediaPath(dc.s.cfg) && it.FilePath != nil {
		pathVal = *it.FilePath
	}
	dto := M{
		"Id":                                  it.GUID,
		"Name":                                strVal(it.Name),
		"Path":                                pathVal,
		"Protocol":                            "File",
		"Type":                                "Default",
		"Container":                           containerOrNil(it),
		"Size":                                it.Size,
		"RunTimeTicks":                        dc.runTimeTicks(it),
		"SupportsDirectPlay":                  true,
		"SupportsDirectStream":                true,
		"SupportsTranscoding":                 false,
		"IsRemote":                            false,
		"ReadAtNativeFramerate":               false,
		"IgnoreDts":                           false,
		"IgnoreIndex":                         false,
		"GenPtsInput":                         false,
		"IsInfiniteStream":                    false,
		"UseMostCompatibleTranscodingProfile": false,
		"RequiresOpening":                     false,
		"RequiresClosing":                     false,
		"SupportsProbing":                     true,
		"HasSegments":                         false,
		"Formats":                             []any{},
		"MediaAttachments":                    []any{},
		"RequiredHttpHeaders":                 M{},
		"MediaStreams":                        streamDTOs,
	}
	if br := effectiveBitrate(it); br != nil {
		dto["Bitrate"] = *br
	}
	if idx := defaultSubtitleIndex(streams); idx != nil {
		dto["DefaultSubtitleStreamIndex"] = *idx
	}
	if idx := defaultAudioIndex(streamDTOs); idx != nil {
		dto["DefaultAudioStreamIndex"] = *idx
	}
	dto["Chapters"] = dc.chaptersForItem(it)
	if it.VideoCodec != nil && *it.VideoCodec != "" {
		dto["VideoCodec"] = *it.VideoCodec
	}
	if it.AudioCodec != nil && *it.AudioCodec != "" {
		dto["AudioCodec"] = *it.AudioCodec
	}
	return stripNulls(dto).(M)
}

// containerOrNil 对齐 _container_of 的 None 口径（无容器 → nil 被 strip）。
func containerOrNil(it *Item) any {
	if c := containerOf(it); c != "" {
		return c
	}
	return nil
}

// strOrNil / intOrNil 把指针转成 any（nil 指针 → 真 nil，供
// stripNulls 与 JSON 空值口径使用）。
func strOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func intOrNil(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// hideMediaPath 对齐 hide_media_path（env EMBY_HIDE_MEDIA_PATH 默认开）。
func hideMediaPath(cfg *config.Config) bool {
	raw := strings.ToLower(strings.TrimSpace(cfg.Get("EMBY_HIDE_MEDIA_PATH", "1")))
	if raw == "" {
		raw = "1"
	}
	switch raw {
	case "0", "false", "no", "off":
		return false
	}
	return true
}
