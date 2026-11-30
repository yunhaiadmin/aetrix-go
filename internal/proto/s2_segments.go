package proto

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// 本文件对齐 gate-shell-repo/backend/emby_server 的
// media_segments.py（media_segments_payload / all_segments /
// segment_row_dto）与 api.py 的 get_intro_markers 读口：两
// 端点都是纯读，写口（POST/DELETE/suppress）属 S3 写面，
// 本批不注册。

// segmentTypes 对齐 media_segments.SEGMENT_TYPES（输出顺序）。
var segmentTypes = []string{"intro", "recap", "outro", "preview", "commercial"}

// segmentSourceRank 对齐 SOURCE_RANK（未知来源 99）。
var segmentSourceRank = map[string]int{
	"manual": 0, "fixed": 1, "chapter": 2, "theintrodb": 3, "introdb": 4, "fingerprint": 5,
}

func sourceRankOf(source string) int {
	if r, ok := segmentSourceRank[source]; ok {
		return r
	}
	return 99
}

// segmentTypeOut 对齐 _TYPE_OUT（Jellyfin 枚举名）。
var segmentTypeOut = map[string]string{
	"intro": "Intro", "recap": "Recap", "outro": "Outro",
	"preview": "Preview", "commercial": "Commercial",
}

// normalizeIncludeTypes 对齐 normalize_include_types：逗号
// 切分、strip、lower 后只认 _TYPE_IN（Jellyfin 名小写＝内部
// 名）与 SEGMENT_TYPES——两者是同一切片，未知 token 丢弃
// （如 introstart/credits 这类枚举名并不在接受集内）；去重
// 保序；结果为空集表示「全部类型」。
func normalizeIncludeTypes(raw string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		tok := strings.ToLower(strings.TrimSpace(part))
		if _, ok := segmentTypeOut[tok]; !ok {
			continue
		}
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	return out
}

// segmentRow 是一行 emby_media_segments（读口用列）。
type segmentRow struct {
	id           int64
	segmentType  string
	startTicks   *int64
	endTicks     *int64
	source       string
	sourceDetail string
	suppressed   bool
}

func (s *Server) segmentRows(r *http.Request, itemDBID int64) ([]segmentRow, error) {
	rows, err := s.pool.Query(r.Context(),
		`SELECT id, segment_type, start_ticks, end_ticks, source,
		        COALESCE(source_detail, ''), COALESCE(is_suppressed, false)
		 FROM emby_media_segments WHERE item_id = $1 ORDER BY id`, itemDBID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []segmentRow
	for rows.Next() {
		var sr segmentRow
		if err := rows.Scan(&sr.id, &sr.segmentType, &sr.startTicks, &sr.endTicks,
			&sr.source, &sr.sourceDetail, &sr.suppressed); err != nil {
			return nil, err
		}
		out = append(out, sr)
	}
	return out, rows.Err()
}

// mediaSegmentEntry 对齐 get_media_segments 的下发条目（Id 为
// str(seg.id)、Type 为 Jellyfin 枚举名）。
type mediaSegmentEntry struct {
	ID         string `json:"Id"`
	ItemID     string `json:"ItemId"`
	Type       string `json:"Type"`
	StartTicks int64  `json:"StartTicks"`
	EndTicks   int64  `json:"EndTicks"`
}

type mediaSegmentsResult struct {
	Items            []mediaSegmentEntry `json:"Items"`
	TotalRecordCount int                 `json:"TotalRecordCount"`
	StartIndex       int                 `json:"StartIndex"`
}

// segmentsEnabled 对齐 media_segments_enabled：SystemConfig
// media_segments_enabled，默认开，值（小写）在
// {0,false,no,off} 时关。
func (s *Server) segmentsEnabled(r *http.Request) bool {
	v := s.shared.ConfigString(r.Context(), "media_segments_enabled", "")
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// handleMediaSegments 对齐 media_segments.get_media_segments：
// 先校验条目可见；开关关 → 空信封；每类型取未 suppressed 且
// 来源 rank 最小一行（同 rank 先到者胜，行按 id 序）；按
// SEGMENT_TYPES 序输出；end 为空时 outro 用条目时长补，仍
// 为空/0 的不下发。winning 行 start_ticks 为 NULL 时 Python
// int(None) 抛错回 500——Go 侧取 0 并登记规格 DV-13（数据
// 损坏边缘，不刻意复刻崩溃）。
func (s *Server) handleMediaSegments(w http.ResponseWriter, r *http.Request, params map[string]string) {
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	empty := mediaSegmentsResult{Items: []mediaSegmentEntry{}, TotalRecordCount: 0, StartIndex: 0}
	include := normalizeIncludeTypes(r.URL.Query().Get("includeSegmentTypes"))
	if !s.segmentsEnabled(r) {
		writeJSON(w, http.StatusOK, empty)
		return
	}
	rows, err := s.segmentRows(r, item.ID)
	if err != nil {
		fail500(w)
		return
	}
	winning := map[string]segmentRow{}
	for _, sr := range rows {
		if sr.suppressed {
			continue
		}
		cur, ok := winning[sr.segmentType]
		if !ok || sourceRankOf(sr.source) < sourceRankOf(cur.source) {
			winning[sr.segmentType] = sr
		}
	}
	wanted := map[string]bool{}
	for _, t := range include {
		wanted[t] = true
	}
	entries := []mediaSegmentEntry{}
	for _, t := range segmentTypes {
		if len(wanted) > 0 && !wanted[t] {
			continue
		}
		seg, ok := winning[t]
		if !ok {
			continue
		}
		var end int64
		if seg.endTicks != nil {
			end = *seg.endTicks
		} else if t == "outro" {
			end = intVal(item.DurationTicks)
		}
		if end == 0 {
			continue
		}
		var start int64
		if seg.startTicks != nil {
			start = *seg.startTicks
		}
		entries = append(entries, mediaSegmentEntry{
			ID:         strconv.FormatInt(seg.id, 10),
			ItemID:     item.GUID,
			Type:       segmentTypeOut[t],
			StartTicks: start,
			EndTicks:   end,
		})
	}
	writeJSON(w, http.StatusOK, mediaSegmentsResult{
		Items: entries, TotalRecordCount: len(entries), StartIndex: 0,
	})
}

// introMarkerEntry 对齐 intro_markers._marker_dto（Id 为数字
// id、Type 走 _TYPE_OUT 映射或原样、EndTicks 可为 null）。
type introMarkerEntry struct {
	ID           int64  `json:"Id"`
	ItemID       string `json:"ItemId"`
	SegmentType  string `json:"SegmentType"`
	Type         string `json:"Type"`
	StartTicks   int64  `json:"StartTicks"`
	EndTicks     *int64 `json:"EndTicks"`
	Source       string `json:"Source"`
	SourceDetail string `json:"SourceDetail"`
	IsSuppressed bool   `json:"IsSuppressed"`
}

type introMarkersResult struct {
	Items            []introMarkerEntry `json:"Items"`
	TotalRecordCount int                `json:"TotalRecordCount"`
	StartIndex       int                `json:"StartIndex"`
}

// handleIntroMarkers 对齐 intro_markers.list_intro_markers：
// 全部行（含 suppressed）按下发顺序排序——(SEGMENT_TYPES 序，
// 未知 99；来源 rank，未知 99)，同键保持 id 序（Python 的
// 稳定排序基序是 DB 默认序，这里以 id 序为确定性基序）。
func (s *Server) handleIntroMarkersRead(w http.ResponseWriter, r *http.Request, params map[string]string) {
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	rows, err := s.segmentRows(r, item.ID)
	if err != nil {
		fail500(w)
		return
	}
	typeOrder := func(t string) int {
		for i, x := range segmentTypes {
			if x == t {
				return i
			}
		}
		return 99
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ti, tj := typeOrder(rows[i].segmentType), typeOrder(rows[j].segmentType)
		if ti != tj {
			return ti < tj
		}
		return sourceRankOf(rows[i].source) < sourceRankOf(rows[j].source)
	})
	entries := make([]introMarkerEntry, 0, len(rows))
	for _, sr := range rows {
		typ, ok := segmentTypeOut[sr.segmentType]
		if !ok {
			typ = sr.segmentType
		}
		var start int64
		if sr.startTicks != nil {
			start = *sr.startTicks
		}
		entries = append(entries, introMarkerEntry{
			ID:           sr.id,
			ItemID:       item.GUID,
			SegmentType:  sr.segmentType,
			Type:         typ,
			StartTicks:   start,
			EndTicks:     sr.endTicks,
			Source:       sr.source,
			SourceDetail: sr.sourceDetail,
			IsSuppressed: sr.suppressed,
		})
	}
	writeJSON(w, http.StatusOK, introMarkersResult{
		Items: entries, TotalRecordCount: len(entries), StartIndex: 0,
	})
}
