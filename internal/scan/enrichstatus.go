package scan

// enrichstatus.go —— enrich 状态机与身份落库（scanner.py 的
// _write_enrich_status / _compute_size_change / _apply_enrich_status /
// _reset_stale_sample_hash / _apply_scan_identity / _scan_has_metadata
// 移植）。
//
// 口径：分层＝生产主路径（新行/no_prior→pending、size 变→pending＋
// 重置 failed 尝试、仅 mtime 抖动保持）；非分层只有真拿到元数据才
// done、三无行 pending（假完成修复口径）。状态值 pending/done/failed。

import (
	"encoding/json"
	"sort"
	"strings"
	"time"
)

const (
	EnrichPending = "pending"
	EnrichDone    = "done"
	EnrichFailed  = "failed"
)

// enrichRetryDelay _ENRICH_RETRY_DELAY = 1h。
const enrichRetryDelay = time.Hour

// enrichSupportedTypes _ENRICH_SUPPORTED_TYPES（flat 分支只管这两类）。
var enrichSupportedTypes = map[string]bool{"movie": true, "episode": true}

// enrichAuthoritativeSources _ENRICH_AUTHORITATIVE_SOURCES。
var enrichAuthoritativeSources = map[string]bool{
	"nfo": true, "tmdb": true, "tmdb_img": true, "douban": true,
	"bangumi": true, "multisource": true, "inherit": true,
}

// Flip 是 done→pending 翻转明细（ctx.enrich_flips 一项）。
type Flip struct {
	ItemID   int64
	ItemType string
	Reason   string
	OldSize  int64
	NewSize  int64
}

// computeSizeChange _compute_size_change：回 (old, new, changed)，
// 并保持 item.Size 同步。strm 双口径：纸条（≤64KiB）与视频口径互不
// 判变化、item.Size 同步为视频口径；两边都是纸条时不判变化、保持 old。
func computeSizeChange(item *Item, sf *ScanFile) (int64, int64, bool) {
	var oldSize int64
	if item.Size != nil {
		oldSize = *item.Size
	}
	newSize := sf.Size
	if oldSize == 0 && newSize != 0 {
		item.Size = int64PtrV(newSize)
		return oldSize, newSize, false
	}
	isStrm := strings.HasSuffix(strings.ToLower(strOr(item.FilePath)), ".strm") ||
		strings.HasSuffix(strings.ToLower(sf.Path), ".strm")
	if isStrm {
		const stubMax = 64 * 1024
		oldStub := oldSize <= stubMax
		newStub := newSize <= stubMax
		if oldStub != newStub {
			if newSize > oldSize {
				item.Size = int64PtrV(newSize)
			}
			return oldSize, newSize, false
		}
		if oldStub && newStub {
			return oldSize, newSize, false
		}
	}
	changed := oldSize != 0 && newSize != 0 && oldSize != newSize
	if changed {
		item.Size = int64PtrV(newSize)
	}
	return oldSize, newSize, changed
}

// writeEnrichStatus _write_enrich_status：返回是否发生 done→pending 翻转。
func writeEnrichStatus(item *Item, status, reason string, oldStatus *string, resetFailedAttempts bool) bool {
	wasDone := strOr(oldStatus) == EnrichDone
	if strOr(oldStatus) == "" {
		wasDone = false
	}
	item.EnrichStatus = strPtr(status)
	if status == EnrichPending && resetFailedAttempts && strOr(oldStatus) == EnrichFailed {
		item.EnrichAttempts = intPtrV(0)
		next := time.Now().Add(enrichRetryDelay)
		item.EnrichNextRetryAt = &next
	}
	_ = reason // reason 只进日志（Python 口径），Go 侧调用方已带上下文
	return wasDone && status == EnrichPending
}

// resetStaleSampleHash _reset_stale_sample_hash：size 变了清采样哈希。
func resetStaleSampleHash(item *Item) bool {
	if !strings.HasPrefix(strOr(item.ContentHashAlgo), "sample-") {
		return false
	}
	if strOr(item.ContentHash) == "" {
		return false
	}
	item.ContentHash = nil
	item.ContentHashAlgo = nil
	if strOr(item.IdentityJSON) != "" {
		var evidence map[string]any
		if err := json.Unmarshal([]byte(*item.IdentityJSON), &evidence); err == nil {
			if _, ok1 := evidence["content_hash"]; ok1 {
				delete(evidence, "content_hash")
			}
			if _, ok2 := evidence["content_hash_algo"]; ok2 {
				delete(evidence, "content_hash_algo")
			}
			if len(evidence) == 0 {
				item.IdentityJSON = nil
			} else {
				b, _ := json.Marshal(evidence)
				item.IdentityJSON = strPtr(string(b))
			}
		}
	}
	return true
}

// ScanHasMetadata _scan_has_metadata（flat 分支的 done 判据）。
func ScanHasMetadata(item *Item, p *Pending) bool {
	if p.TmdbHit != nil {
		return true
	}
	if nw := p.nfoForWrite(); nw != nil && nw.Data != nil && (nw.Data.TmdbID != "" || strings.TrimSpace(nw.Data.Title) != "" || strings.TrimSpace(nw.Data.Plot) != "") {
		return true
	}
	if enrichAuthoritativeSources[strOr(item.MetadataSource)] {
		return true
	}
	return strings.TrimSpace(strOr(item.Overview)) != ""
}

// ApplyEnrichStatus _apply_enrich_status 的移植。
// flips 非 nil 时把 done→pending 翻转明细追加进去。
func ApplyEnrichStatus(item *Item, sf *ScanFile, isNew, layered bool, itemType string, flips *[]Flip, hasMetadata bool) {
	oldStatus := item.EnrichStatus
	_, _, sizeChanged := computeSizeChange(item, sf)
	if sizeChanged {
		resetStaleSampleHash(item)
	}
	record := func(reason string) {
		if flips != nil {
			*flips = append(*flips, Flip{
				ItemID: item.ID, ItemType: itemType, Reason: reason,
				OldSize: 0, NewSize: sf.Size,
			})
		}
	}
	_ = record
	if !layered {
		if enrichSupportedTypes[itemType] && strOr(oldStatus) == EnrichPending || (enrichSupportedTypes[itemType] && oldStatus == nil) {
			// Python: (old_status or PENDING) == PENDING
		}
		if enrichSupportedTypes[itemType] && enrichStatusOr(oldStatus) == EnrichPending {
			if hasMetadata {
				writeEnrichStatus(item, EnrichDone, "flat_scan_finalized", oldStatus, false)
			} else {
				writeEnrichStatus(item, EnrichPending, "flat_scan_no_metadata", oldStatus, false)
			}
		}
		return
	}
	if isNew || oldStatus == nil {
		reason := "no_prior_status"
		if isNew {
			reason = "new_item"
		}
		if writeEnrichStatus(item, EnrichPending, reason, oldStatus, false) {
			record(reason)
		}
		return
	}
	if sizeChanged {
		if writeEnrichStatus(item, EnrichPending, "size_changed", oldStatus, true) {
			record("size_changed")
		}
		return
	}
	// 仅 mtime 抖动：保持原状态。
}

func enrichStatusOr(s *string) string {
	if s == nil || *s == "" {
		return EnrichPending
	}
	return *s
}

// ApplyScanIdentity _apply_scan_identity：源给了哈希才写列（sha1 不被
// 非 sha1 降级覆盖）；identity_json 只组装本轮证据键（字母序）。
func ApplyScanIdentity(item *Item, sf *ScanFile) {
	hash := sf.ContentHash
	if hash != "" {
		scanAlgo := strings.ToLower(strings.TrimSpace(sf.HashAlgo))
		storedAlgo := strings.ToLower(strings.TrimSpace(strOr(item.ContentHashAlgo)))
		if !(storedAlgo == "sha1" && scanAlgo != "sha1") {
			item.ContentHash = strPtr(hash)
			item.ContentHashAlgo = strPtr(sf.HashAlgo)
		}
	}
	evidence := map[string]string{}
	if hash != "" {
		evidence["content_hash"] = hash
		if sf.HashAlgo != "" {
			evidence["content_hash_algo"] = sf.HashAlgo
		}
	}
	if sf.ETag != "" {
		evidence["etag"] = sf.ETag
	}
	if sf.Revision != "" {
		evidence["revision"] = sf.Revision
	}
	if len(evidence) > 0 {
		keys := make([]string, 0, len(evidence))
		for k := range evidence {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var sb strings.Builder
		sb.WriteString("{")
		for i, k := range keys {
			if i > 0 {
				sb.WriteString(", ")
			}
			kb, _ := json.Marshal(k)
			vb, _ := json.Marshal(evidence[k])
			sb.Write(kb)
			sb.WriteString(": ")
			sb.Write(vb)
		}
		sb.WriteString("}")
		item.IdentityJSON = strPtr(sb.String())
	}
}
