// Package singleflight 是标准库手写的同键调用合并（工程攻坚
// 批 14 剥离 golang.org/x/sync/singleflight）。语义对齐原用法
// 的子集：同键并发 Do 只执行一次 fn，其余调用方等同一结果；
// fn panic 时全部调用方（含执行者）以同一 panic 值 panic，
// 组在 panic 后仍可复用。
package singleflight

import "sync"

type call struct {
	done   chan struct{}
	val    any
	err    error
	panicV any
	dups   int
}

// Group 合并同键并发调用。零值可用，不可复制。
type Group struct {
	mu sync.Mutex
	m  map[string]*call
}

// Do 执行 fn 并合并同键并发调用。shared 表示本次结果被多个
// 调用方共享（执行者本人若有等待者亦为 true，与原库一致）。
func (g *Group) Do(key string, fn func() (any, error)) (v any, err error, shared bool) {
	g.mu.Lock()
	if g.m == nil {
		g.m = map[string]*call{}
	}
	if c, ok := g.m[key]; ok {
		c.dups++
		g.mu.Unlock()
		<-c.done
		if c.panicV != nil {
			panic(c.panicV)
		}
		return c.val, c.err, true
	}
	c := &call{done: make(chan struct{})}
	g.m[key] = c
	g.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			c.panicV = r
		}
		g.mu.Lock()
		delete(g.m, key)
		shared = c.dups > 0
		g.mu.Unlock()
		close(c.done)
		if c.panicV != nil {
			panic(c.panicV)
		}
	}()
	c.val, c.err = fn()
	return c.val, c.err, false
}

// Forget 让指定键的下一次 Do 重新执行（在途调用不受影响，
// 其结果仍交付给已有等待者）。
func (g *Group) Forget(key string) {
	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()
}
