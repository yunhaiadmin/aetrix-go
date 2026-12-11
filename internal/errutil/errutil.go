// Package errutil 放共享的错误小接口（批 13a：biz/proto 两处
// 内联 syscallErr 接口合一；两处 errnoOf 的判定顺序与展开
// 方式不同，函数本体各自保留）。
package errutil

// Errnoer 是带 errno 的错误（如 syscall.Errno 的包装）。
type Errnoer interface{ Errno() uintptr }
