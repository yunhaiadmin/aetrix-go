// Package keylock 提供按 key 互斥的分条锁（横切能力只许一套）。
//
// 替代 sync.Map[key]*sync.Mutex 形态：后者每见一个新 key 就永久
// 多一条记录（缩略图目标路径无界增长），从不清理。分条锁固定
// 128 条，内存有界；同 key 恒落同一条保证互斥，不同 key 偶尔
// 同条只是多等一次临界区（生成缩略图本身已有信号量限并发）。
package keylock

import (
	"hash/fnv"
	"sync"
)

const stripes = 128

// Stripes 是分条锁集合，零值可用。
type Stripes struct {
	locks [stripes]sync.Mutex
}

func stripeIndex(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32() % stripes
}

// Lock 锁住 key 对应的分条，返回解锁函数。
func (s *Stripes) Lock(key string) func() {
	mu := &s.locks[stripeIndex(key)]
	mu.Lock()
	return mu.Unlock
}
