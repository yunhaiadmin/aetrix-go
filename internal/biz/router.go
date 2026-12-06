package biz

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"
)

// 本包是第 6 步起的 biz HTTP 框架（business-spec §2 / parent 裁定）：
// 标准库 net/http + 明确路由表，不引重型框架。方法语义对齐 Python
// (FastAPI/Starlette) 实测口径，与第 5 步 DV-37 的裁定一致：
//
//   - 只登记了 GET 的路由收到 HEAD → 405 {"detail":"Method Not Allowed"}
//     （不是 Go ServeMux 的默认 200）；OPTIONS 同理回 405。
//   - 路径命中但方法不许 → 405，Allow 头给出该路径全部已登记方法。
//   - 路径未命中 → 404 {"detail":"Not Found"}。
//   - 路由按登记顺序取第一个「路径+方法」全命中（Starlette 口径）；
//     尾斜杠在入口统一 strip 后直接命中（仓内 Go 既定口径，Python 是
//     307 跳转，保持 Go 口径不改）。
//
// 路由模式按段书写：{name} 捕获一段，{name:path} 为末段通配（捕获其后
// 全部段，含空——但分隔斜杠必须存在，对齐 Starlette path 转换器）。

type handlerFunc func(w http.ResponseWriter, r *http.Request, params map[string]string)

type segKind int

const (
	segLiteral segKind = iota
	segParam
	segCatchAll
)

type segment struct {
	kind segKind
	lit  string
	name string
}

type route struct {
	methodsList []string
	methodsSet  map[string]bool
	segs        []segment
	handler     handlerFunc
}

// Router 是显式路由表。
type Router struct {
	routes []*route
}

func parsePattern(pattern string) []segment {
	parts := strings.Split(strings.Trim(pattern, "/"), "/")
	segs := make([]segment, 0, len(parts))
	for _, p := range parts {
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
			inner := p[1 : len(p)-1]
			if strings.HasSuffix(inner, ":path") {
				segs = append(segs, segment{kind: segCatchAll, name: strings.TrimSuffix(inner, ":path")})
			} else {
				segs = append(segs, segment{kind: segParam, name: inner})
			}
		} else {
			segs = append(segs, segment{kind: segLiteral, lit: p})
		}
	}
	return segs
}

// Handle 登记一条路由（methods 为方法名列表，如 []string{"GET"}）。
func (rt *Router) Handle(methods []string, pattern string, h handlerFunc) {
	set := make(map[string]bool, len(methods))
	for _, m := range methods {
		set[m] = true
	}
	rt.routes = append(rt.routes, &route{
		methodsList: methods, methodsSet: set,
		segs: parsePattern(pattern), handler: h,
	})
}

func (ro *route) match(pathSegs []string) (map[string]string, bool) {
	params := map[string]string{}
	i := 0
	for _, s := range ro.segs {
		if s.kind == segCatchAll {
			// 通配段前的分隔斜杠必须存在：路径段数至少到通配位+1
			// （末段可为空串，即尾斜杠形态）。
			if len(pathSegs) < i+1 {
				return nil, false
			}
			params[s.name] = strings.Join(pathSegs[i:], "/")
			return params, true
		}
		if i >= len(pathSegs) {
			return nil, false
		}
		switch s.kind {
		case segLiteral:
			if pathSegs[i] != s.lit {
				return nil, false
			}
		case segParam:
			params[s.name] = pathSegs[i]
		}
		i++
	}
	if i != len(pathSegs) {
		return nil, false
	}
	return params, true
}

// ServeHTTP 实现 http.Handler。先按原路径匹配；无任何路径命中时
// 再按 strip 尾斜杠后的路径重试（仓内既定口径）。原样优先是为
// 分发路由的 {path:path} 通配：尾斜杠在场与否是 Python 侧可观察
// 差异（在场→子路径为空串进 dispatch；不在场→框架 404）。
func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rt.servePath(w, r, r.URL.Path) {
		return
	}
	path := r.URL.Path
	if len(path) > 1 && strings.HasSuffix(path, "/") {
		if rt.servePath(w, r, strings.TrimSuffix(path, "/")) {
			return
		}
	}
	writeDetail(w, http.StatusNotFound, "Not Found")
}

// servePath 在给定路径上尝试命中：命中并处理（包括方法不许的
// 405）返回 true；路径完全未命中返回 false。
func (rt *Router) servePath(w http.ResponseWriter, r *http.Request, path string) bool {
	pathSegs := strings.Split(strings.TrimPrefix(path, "/"), "/")
	allowed := map[string]bool{}
	matched := false
	for _, ro := range rt.routes {
		params, ok := ro.match(pathSegs)
		if !ok {
			continue
		}
		matched = true
		if ro.methodsSet[r.Method] {
			// 分发入口打点：logReqError 的 duration_ms 归因用（L-055）。
			r = r.WithContext(context.WithValue(r.Context(), reqStartCtxKey{}, time.Now()))
			ro.handler(w, r, params)
			return true
		}
		for _, m := range ro.methodsList {
			allowed[m] = true
		}
	}
	if matched {
		list := make([]string, 0, len(allowed))
		for m := range allowed {
			list = append(list, m)
		}
		sort.Strings(list)
		w.Header().Set("Allow", strings.Join(list, ", "))
		writeDetail(w, http.StatusMethodNotAllowed, "Method Not Allowed")
		return true
	}
	return false
}
