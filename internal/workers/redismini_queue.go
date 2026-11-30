package workers

// redismini_queue.go —— RedisMini 的列表/集合队列命令扩展
// （第 4 步 S4 scanqueue 消费端用：BLMOVE/LREM/LRANGE/SREM/LLEN/
// RPOPLPUSH）。与 redismini.go 同口径：每次现连现用、错误只回传。

import (
	"context"
	"fmt"
	"strconv"
	"time"
)

// BLMove 阻塞式列表搬运（BLMOVE src dst LEFT RIGHT timeout）。
// 超时无元素返回 ("", false, nil)；连接读超时（本地 deadline 先到）
// 同样按无元素处理，由调用方循环重试。
func (r *RedisMini) BLMove(ctx context.Context, src, dst string, timeoutSec int) (string, bool, error) {
	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec+3)*time.Second)
	defer cancel()
	c, err := r.dial(cctx)
	if err != nil {
		return "", false, err
	}
	defer c.conn.Close()
	v, err := c.cmd("BLMOVE", src, dst, "LEFT", "RIGHT", strconv.Itoa(timeoutSec))
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		// 服务端超时与连接 deadline 的竞态：统一按无元素回。
		return "", false, nil
	}
	if v == nil {
		return "", false, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", false, fmt.Errorf("unexpected BLMOVE reply type %T", v)
	}
	return s, true, nil
}

// LRem 从列表删 count 个等于 value 的元素，返回删除数。
func (r *RedisMini) LRem(ctx context.Context, key string, count int, value string) (int64, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer c.conn.Close()
	v, err := c.cmd("LREM", key, strconv.Itoa(count), value)
	if err != nil {
		return 0, err
	}
	n, ok := v.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected LREM reply type %T", v)
	}
	return n, nil
}

// LRange 读列表区间（0, -1 = 全部）。
func (r *RedisMini) LRange(ctx context.Context, key string, start, stop int) ([]string, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer c.conn.Close()
	v, err := c.cmd("LRANGE", key, strconv.Itoa(start), strconv.Itoa(stop))
	if err != nil {
		return nil, err
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("unexpected LRANGE reply type %T", v)
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// SRem 从集合删一个成员，返回删除数。
func (r *RedisMini) SRem(ctx context.Context, key, member string) (int64, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer c.conn.Close()
	v, err := c.cmd("SREM", key, member)
	if err != nil {
		return 0, err
	}
	n, ok := v.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected SREM reply type %T", v)
	}
	return n, nil
}

// SIsMember 集合成员判定（cancel 口径用）。
func (r *RedisMini) SIsMember(ctx context.Context, key, member string) (bool, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return false, err
	}
	defer c.conn.Close()
	v, err := c.cmd("SISMEMBER", key, member)
	if err != nil {
		return false, err
	}
	n, ok := v.(int64)
	if !ok {
		return false, fmt.Errorf("unexpected SISMEMBER reply type %T", v)
	}
	return n == 1, nil
}

// RPopLPush 非阻塞地把 src 尾部元素搬到 dst 头部（recover 用）；
// src 为空返回 ("", false, nil)。
func (r *RedisMini) RPopLPush(ctx context.Context, src, dst string) (string, bool, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return "", false, err
	}
	defer c.conn.Close()
	v, err := c.cmd("RPOPLPUSH", src, dst)
	if err != nil {
		return "", false, err
	}
	if v == nil {
		return "", false, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", false, fmt.Errorf("unexpected RPOPLPUSH reply type %T", v)
	}
	return s, true, nil
}
