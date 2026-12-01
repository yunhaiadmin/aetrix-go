package relay

import (
	"context"
	"sync/atomic"
	"time"
)

// 本文件是起播加速新增的在途分段登记（relay-startup-boost；Python
// 侧无对应物，纯 Go 侧强化）：取数方（写穿流/起播大窗/预读块）在
// 取回分段之前先登记覆盖区间，请求路径据此区分「正在取回途中、
// 马上能落盘」的段与「无人取」的段——前者有界等待合并，后者照旧
// 透传。登记只影响等待决策，绝不改变线形行为；登记者异常退出
// 未注销时，等待方以缺口宽限＋总超时兜底（fail-open）。

// segClaim 是一次取数对 [first,last] 分段的登记。progressive=true
// 的登记（写穿流、起播大窗）逐段渐进落盘，next 是已投递前沿
// （< next 的段已投递）；progressive=false 的登记（预读块）整块
// 到手才落盘，不参与「即将覆盖」判定。
type segClaim struct {
	hot         *HotCache
	ident       string
	first, last int64
	progressive bool
	next        atomic.Int64
}

// ClaimSegments 登记一次取数的覆盖区间（Release 前有效）。
func (h *HotCache) ClaimSegments(identity string, first, last int64, progressive bool) *segClaim {
	c := &segClaim{hot: h, ident: identity, first: first, last: last, progressive: progressive}
	c.next.Store(first)
	if identity == "" || last < first {
		return c
	}
	h.segMu.Lock()
	h.segClaims[identity] = append(h.segClaims[identity], c)
	h.segMu.Unlock()
	return c
}

// Advance 推进渐进前沿：idx 段已投递（投递成功才调）。
func (c *segClaim) Advance(idx int64) {
	for {
		cur := c.next.Load()
		if idx+1 <= cur {
			return
		}
		if c.next.CompareAndSwap(cur, idx+1) {
			return
		}
	}
}

// Release 注销登记（幂等；nil 安全）。
func (c *segClaim) Release() {
	if c == nil || c.hot == nil {
		return
	}
	h := c.hot
	h.segMu.Lock()
	list := h.segClaims[c.ident]
	for i, o := range list {
		if o == c {
			h.segClaims[c.ident] = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(h.segClaims[c.ident]) == 0 {
		delete(h.segClaims, c.ident)
	}
	h.segMu.Unlock()
}

// segmentCovered 报告 idx 是否被任一在途登记覆盖。
func (h *HotCache) segmentCovered(identity string, idx int64) bool {
	h.segMu.Lock()
	defer h.segMu.Unlock()
	for _, c := range h.segClaims[identity] {
		if idx >= c.first && idx <= c.last {
			return true
		}
	}
	return false
}

// segmentSoon 报告 idx 是否有渐进在途取数即将覆盖：某渐进登记
// 覆盖 idx，且 idx 不超过该登记的前沿 + horizon 段（超出前沿太
// 远的段——如整文件写穿流尾部的段——等也等不到，不算即将）。
func (h *HotCache) segmentSoon(identity string, idx, horizon int64) bool {
	h.segMu.Lock()
	defer h.segMu.Unlock()
	for _, c := range h.segClaims[identity] {
		if !c.progressive || idx < c.first || idx > c.last {
			continue
		}
		if idx <= c.next.Load()+horizon {
			return true
		}
	}
	return false
}

// AwaitSegments 有界等待 [first,last] 分段落盘（起播合并等待）。
//
// 准入（不满足立即回 false、零等待）：每段不是已落盘就是有渐进
// 在途取数即将覆盖，且至少一段尚在途中——存在「既不在盘又无人
// 接续」的段时等了也凑不齐，不空等。等待中每 25ms 复查：全落盘
// 回 true；某段变得无人接续（在途结束但未落盘）时给 400ms 宽限
// （写队列落盘有一拍延迟），宽限内未落盘、ctx 取消或总超时 →
// 回 false，调用方照旧走命中/透传判定，绝不比不等待更差。
func (h *HotCache) AwaitSegments(ctx context.Context, identity string, meta *Meta, first, last int64, timeout time.Duration) bool {
	if timeout <= 0 || meta == nil || last < first {
		return false
	}
	horizon := h.cfg.StartupBytes / SegmentSize
	// state：1=已落盘 2=渐进在途即将覆盖 0=缺且无人接续。
	state := func(idx int64) int {
		if h.SegmentPresent(identity, meta, idx) {
			return 1
		}
		if h.segmentSoon(identity, idx, horizon) {
			return 2
		}
		return 0
	}
	anySoon := false
	for idx := first; idx <= last; idx++ {
		switch state(idx) {
		case 0:
			return false
		case 2:
			anySoon = true
		}
	}
	if !anySoon {
		return false
	}
	deadline := time.Now().Add(timeout)
	var gapSince time.Time
	for {
		allPresent, soon, gap := true, false, false
		for idx := first; idx <= last; idx++ {
			switch state(idx) {
			case 1:
			case 2:
				allPresent, soon = false, true
			default:
				allPresent, gap = false, true
			}
		}
		if allPresent {
			return true
		}
		if gap {
			if gapSince.IsZero() {
				gapSince = time.Now()
			} else if time.Since(gapSince) > 400*time.Millisecond {
				return false
			}
		} else {
			gapSince = time.Time{}
		}
		if !soon && !gap {
			return false
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(25 * time.Millisecond):
		}
	}
}
