package proto

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// 信号预存（预见层第三层）的 proto 内部口：worker 只算候选，取流
// 解析必须走播放同一套（resolvePlayTarget + relay 挂载腿），所以
// 预取经本口落到 proto 进程内的 relay 实例执行。
//
// POST /internal/prefetch 由 cmd/proto 注册在外层 mux（不进 Emby
// 协议面，公网 nginx 不路由 /internal/）。env PROTO_PREFETCH_TOKEN
// 为空时恒 404（内部口关闭）；非空时请求头 X-Prefetch-Token 必须
// 与之相等。业务性跳过（条目已删/非挂载/解析失败等）一律 200 +
// reason 回给 worker 记账，只有协议/鉴权错误用 4xx/5xx。

const (
	prefetchHeadSegmentsKey   = "relay_hot_cache_prefetch_head_segments"
	defaultPrefetchHeadSegs   = 16
	prefetchWindowMaxSpanSegs = 1024
	prefetchInternalTokenEnv  = "PROTO_PREFETCH_TOKEN"
	prefetchInternalTokenHead = "X-Prefetch-Token"
)

type prefetchInternalRequest struct {
	ItemID   int64  `json:"item_id"`
	Kind     string `json:"kind"` // head | window
	FirstSeg int64  `json:"first_seg"`
	LastSeg  int64  `json:"last_seg"`
}

type prefetchInternalResponse struct {
	FetchedSegs  int64  `json:"fetched_segs"`
	FetchedBytes int64  `json:"fetched_bytes"`
	Reason       string `json:"reason"`
}

// prefetchHeadSegments 读头部段数配置（SystemConfig 热读口与热缓存
// 上限同源 s7MaxBytesStore）：非法/缺失回默认 16，钳 [1, 1024]。
func (s *Server) prefetchHeadSegments() int64 {
	store := s7MaxBytesStore{s: s}
	if raw, found := store.GetValue(prefetchHeadSegmentsKey); found {
		if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
			if n < 1 {
				return 1
			}
			if n > prefetchWindowMaxSpanSegs {
				return prefetchWindowMaxSpanSegs
			}
			return n
		}
	}
	return defaultPrefetchHeadSegs
}

// PrefetchInternalHandler 是 POST /internal/prefetch 的处理器。
func (s *Server) PrefetchInternalHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON := func(status int, resp prefetchInternalResponse) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(resp)
		}
		token := strings.TrimSpace(s.cfg.Get(prefetchInternalTokenEnv, ""))
		if token == "" {
			// 未配令牌 = 内部口关闭，对外与不存在同形。
			writeJSON(http.StatusNotFound, prefetchInternalResponse{Reason: "disabled"})
			return
		}
		got := r.Header.Get(prefetchInternalTokenHead)
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			writeJSON(http.StatusUnauthorized, prefetchInternalResponse{Reason: "unauthorized"})
			return
		}
		var req prefetchInternalRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if err := dec.Decode(&req); err != nil || req.ItemID <= 0 {
			writeJSON(http.StatusBadRequest, prefetchInternalResponse{Reason: "bad_request"})
			return
		}
		ctx := r.Context()
		it, err := s.shared.ItemByID(ctx, req.ItemID)
		if err != nil || it == nil {
			writeJSON(http.StatusOK, prefetchInternalResponse{Reason: "item_not_found"})
			return
		}
		if it.DeletedAt != nil || it.MergedIntoID != nil {
			writeJSON(http.StatusOK, prefetchInternalResponse{Reason: "item_gone"})
			return
		}
		filePath := derefStr(it.FilePath)
		if _, _, isMount := parseMountPath(filePath); !isMount {
			writeJSON(http.StatusOK, prefetchInternalResponse{Reason: "not_mount"})
			return
		}
		fid := strings.TrimSpace(derefStr(it.DriveFileID))
		if fid == "" {
			writeJSON(http.StatusOK, prefetchInternalResponse{Reason: "no_file_id"})
			return
		}
		var firstSeg, lastSeg int64
		switch req.Kind {
		case "head":
			firstSeg, lastSeg = 0, s.prefetchHeadSegments()-1
		case "window":
			firstSeg, lastSeg = req.FirstSeg, req.LastSeg
			if firstSeg < 0 || lastSeg < firstSeg || lastSeg-firstSeg+1 > prefetchWindowMaxSpanSegs {
				writeJSON(http.StatusBadRequest, prefetchInternalResponse{Reason: "bad_window"})
				return
			}
		default:
			writeJSON(http.StatusBadRequest, prefetchInternalResponse{Reason: "bad_kind"})
			return
		}
		anchor := s.itemAnchorOf(ctx, it.ID)
		anchorMount, _ := s.resolveAnchorMount(ctx, it, anchor)
		target, rerr := s.resolvePlayTarget(ctx, filePath, anchorMount)
		if rerr != nil {
			s.log.Warn("prefetch resolve failed", "item_id", req.ItemID, "error", rerr)
			writeJSON(http.StatusOK, prefetchInternalResponse{Reason: "resolve_failed"})
			return
		}
		if target.Kind != "url" {
			writeJSON(http.StatusOK, prefetchInternalResponse{Reason: "not_url_target"})
			return
		}
		if s.s7 == nil || s.s7.relayInst == nil {
			writeJSON(http.StatusServiceUnavailable, prefetchInternalResponse{Reason: "relay_unavailable"})
			return
		}
		headers := http.Header{}
		for k, v := range target.Headers {
			headers.Set(k, v)
		}
		res := s.s7.relayInst.PrefetchMountWindow(
			"mount:"+fid, target.Value, headers, firstSeg, lastSeg)
		s.log.Info("prefetch internal done",
			"item_id", req.ItemID, "kind", req.Kind,
			"first_seg", firstSeg, "last_seg", lastSeg,
			"fetched_segs", res.FetchedSegs, "fetched_bytes", res.FetchedBytes,
			"reason", res.Reason)
		writeJSON(http.StatusOK, prefetchInternalResponse{
			FetchedSegs: res.FetchedSegs, FetchedBytes: res.FetchedBytes,
			Reason: res.Reason})
	}
}
