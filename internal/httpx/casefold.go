package httpx

import "strings"

// CanonicalRoutePath 把请求路径的固定段大小写折叠成已注册路由
// pattern 的写法，路径参数段（{name} / {name...}）原样保留。
//
// 背景：真 Emby 服务端路由大小写不敏感，官方客户端（Emby for
// Android / Android TV）会发小写固定段（如 /emby/users/327）；
// 标准库 ServeMux 大小写敏感，小写变体直接 404（工单 #3）。
// 折叠以注册表为准逐段比对：字面段 EqualFold 命中才改写成
// pattern 的大小写，参数段永不改动（ID/名称的大小写有语义）。
//
// 口径：
//   - 已有 pattern 与路径字面段逐字相等（精确命中）→ 原样返回，
//     既有路由行为零变化（同 handler 的大小写别名 pattern 亦然）；
//   - 否则在大小写不敏感命中的 pattern 中取具体度最高者
//     （字面段优先于参数段，逐位比较，与 ServeMux 优先级同向）；
//   - 无一命中 → 原样返回，仍由 mux 回 404。
func CanonicalRoutePath(patterns []string, path string) string {
	if path == "" || path[0] != '/' {
		return path
	}
	segs := strings.Split(path[1:], "/")
	var best []string
	var bestScore []int
	for _, pattern := range patterns {
		rewritten, score, exact, ok := matchPatternFold(pattern, segs)
		if !ok {
			continue
		}
		if exact {
			return path
		}
		if best == nil || scoreGreater(score, bestScore) {
			best, bestScore = rewritten, score
		}
	}
	if best == nil {
		return path
	}
	return "/" + strings.Join(best, "/")
}

// matchPatternFold 逐段比对 pattern 与路径段：字面段大小写不敏感
// 命中时输出 pattern 的写法；{name} 匹配单个非空段并原样输出；
// {name...} 匹配其余全部段并原样输出。score 逐位记具体度
// （字面 2、参数 1、多段通配 0），exact 表示字面段全部逐字相等。
func matchPatternFold(pattern string, segs []string) (out []string, score []int, exact, ok bool) {
	if pattern == "" || pattern[0] != '/' {
		return nil, nil, false, false
	}
	psegs := strings.Split(pattern[1:], "/")
	exact = true
	for i, p := range psegs {
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "...}") {
			// 多段通配须是末段；其余路径段原样保留。
			if i != len(psegs)-1 || i > len(segs) {
				return nil, nil, false, false
			}
			out = append(out, segs[i:]...)
			for range segs[i:] {
				score = append(score, 0)
			}
			return out, score, exact, true
		}
		if i >= len(segs) {
			return nil, nil, false, false
		}
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
			if segs[i] == "" {
				return nil, nil, false, false
			}
			out = append(out, segs[i])
			score = append(score, 1)
			continue
		}
		if !strings.EqualFold(p, segs[i]) {
			return nil, nil, false, false
		}
		if p != segs[i] {
			exact = false
		}
		out = append(out, p)
		score = append(score, 2)
	}
	if len(segs) != len(psegs) {
		return nil, nil, false, false
	}
	return out, score, exact, true
}

// scoreGreater 逐位比较具体度向量（先比首个不同位；全同则短者
// 不胜出，保持先登记者，避免同 handler 别名间无谓翻转）。
func scoreGreater(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return len(a) > len(b)
}
