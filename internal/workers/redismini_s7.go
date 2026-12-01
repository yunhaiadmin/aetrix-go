package workers

// S7 流面新增的 RedisMini 命令面：EVAL（stream_limits 租约 Lua、
// shared_quota_pace Lua）、HINCRBY（item_anchor 回落计数）、
// SET NX EX（drive exists 重试/强制复验记号）。与既有命令同口径：
// 每次调用现拨连接、无池化（调用量级与 Python 客户端池在播放路径
// 的实际并发同阶）。

import (
	"context"
	"fmt"
)

// Eval 执行 Lua 脚本，返回 Redis 原生回复（int64/string/nil/[]any）。
func (r *RedisMini) Eval(ctx context.Context, script string, keys []string, args ...string) (any, error) {
	if r == nil {
		return nil, fmt.Errorf("redis unavailable")
	}
	c, err := r.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer c.conn.Close()
	cmdArgs := make([]string, 0, 3+len(keys)+len(args))
	cmdArgs = append(cmdArgs, "EVAL", script, fmt.Sprintf("%d", len(keys)))
	cmdArgs = append(cmdArgs, keys...)
	cmdArgs = append(cmdArgs, args...)
	return c.cmd(cmdArgs...)
}

// HIncrBy 对哈希字段做整数增量。
func (r *RedisMini) HIncrBy(ctx context.Context, key, field string, delta int64) error {
	if r == nil {
		return fmt.Errorf("redis unavailable")
	}
	c, err := r.dial(ctx)
	if err != nil {
		return err
	}
	defer c.conn.Close()
	_, err = c.cmd("HINCRBY", key, field, fmt.Sprintf("%d", delta))
	return err
}

// SetNXEx 以 NX + 过期秒写键；返回是否写入成功（键已存在回 false）。
func (r *RedisMini) SetNXEx(ctx context.Context, key, value string, exSeconds int) (bool, error) {
	if r == nil {
		return false, fmt.Errorf("redis unavailable")
	}
	c, err := r.dial(ctx)
	if err != nil {
		return false, err
	}
	defer c.conn.Close()
	v, err := c.cmd("SET", key, value, "NX", "EX", fmt.Sprintf("%d", exSeconds))
	if err != nil {
		return false, err
	}
	s, _ := v.(string)
	return s == "OK", nil
}

// Expire 设置键过期秒。
func (r *RedisMini) ExpireKey(ctx context.Context, key string, seconds int) error {
	if r == nil {
		return fmt.Errorf("redis unavailable")
	}
	c, err := r.dial(ctx)
	if err != nil {
		return err
	}
	defer c.conn.Close()
	_, err = c.cmd("EXPIRE", key, fmt.Sprintf("%d", seconds))
	return err
}

// Exists 键是否存在。
func (r *RedisMini) Exists(ctx context.Context, key string) (bool, error) {
	if r == nil {
		return false, fmt.Errorf("redis unavailable")
	}
	c, err := r.dial(ctx)
	if err != nil {
		return false, err
	}
	defer c.conn.Close()
	v, err := c.cmd("EXISTS", key)
	if err != nil {
		return false, err
	}
	n, _ := v.(int64)
	return n > 0, nil
}
