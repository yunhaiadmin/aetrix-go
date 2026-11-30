package workers

import "context"

// LLen 返回 list 长度（键不存在 = 0）。第 4 步 S3 的 auto_scan 用它
// 跨进程判忙（queue + processing 两列），与 RedisMini 既有方法同
// 形态：每次拨号一条连接、一条命令。
func (r *RedisMini) LLen(ctx context.Context, key string) (int64, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer c.conn.Close()
	v, err := c.cmd("LLEN", key)
	if err != nil {
		return 0, err
	}
	if n, ok := v.(int64); ok {
		return n, nil
	}
	return 0, nil
}
