package workers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/reqstats"
)

// RedisMini 是框架的最小 Redis 客户端：实现工人框架当下需要的
// GET/SETEX（含连接期 AUTH/SELECT），供前台活跃闸这类「读一个键」
// 与 probe 工人发布状态这类「写一个带 TTL 的键」的场景。
// 不做连接池、不做重试轰炸：每次 Get 现连现用（调用频率是轮次级）。
// 重度 Redis 场景（扫描队列等）留第 4 步评估是否引入 go-redis
// （规格 §8）。
type RedisMini struct {
	addr string
	user string
	pass string
	db   int
}

// RedisFromURL 解析 redis://[user[:pass]@]host[:port][/db]。
// 空串返回 (nil, nil) 表示未配置。
func RedisFromURL(raw string) (*RedisMini, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse REDIS_URL: %w", err)
	}
	if u.Scheme != "redis" && u.Scheme != "rediss" {
		return nil, fmt.Errorf("unsupported REDIS_URL scheme %q", u.Scheme)
	}
	r := &RedisMini{addr: u.Host}
	if r.addr == "" {
		r.addr = "127.0.0.1:6379"
	}
	if !strings.Contains(r.addr, ":") {
		r.addr += ":6379"
	}
	if u.User != nil {
		r.user = u.User.Username()
		r.pass, _ = u.User.Password()
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			r.db = n
		}
	}
	return r, nil
}

type respConn struct {
	conn net.Conn
	rd   *bufio.Reader
}

// dial 在 nil receiver 上返回错误而非 panic：RedisFromURL("")
// 返回 typed nil *RedisMini，塞进接口后 == nil 恒为假，调用方
// 的 nil 检查拦不住；未配 Redis 时 dial 必须走降级错误路径。
func (r *RedisMini) dial(ctx context.Context) (*respConn, error) {
	if r == nil {
		return nil, errors.New("redis not configured")
	}
	// 请求级 redis_ops 计数（FYMS 借鉴②）：RedisMini 每命令
	// 一次 dial，dial 即一次往返尝试（连接期 AUTH/SELECT 不
	// 另计）；ctx 无 reqstats 计数器（后台/异步计数面）空转。
	reqstats.AddRedisOp(ctx)
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", r.addr)
	if err != nil {
		return nil, err
	}
	c := &respConn{conn: conn, rd: bufio.NewReader(conn)}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	}
	fail := func(err error) (*respConn, error) {
		conn.Close()
		return nil, err
	}
	if r.pass != "" {
		args := []string{"AUTH"}
		if r.user != "" {
			args = append(args, r.user)
		}
		args = append(args, r.pass)
		if _, err := c.cmd(args...); err != nil {
			return fail(fmt.Errorf("redis AUTH: %w", err))
		}
	}
	if r.db != 0 {
		if _, err := c.cmd("SELECT", strconv.Itoa(r.db)); err != nil {
			return fail(fmt.Errorf("redis SELECT: %w", err))
		}
	}
	return c, nil
}

// cmd 发一条命令并读一个回复（只支持简单字符串/整数/批量字符串）。
func (c *respConn) cmd(args ...string) (any, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := c.conn.Write([]byte(b.String())); err != nil {
		return nil, err
	}
	return c.readReply()
}

func (c *respConn) readReply() (any, error) {
	line, err := c.rd.ReadString(10) // 10 = LF
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, errors.New("empty redis reply")
	}
	switch line[0] {
	case 43: // +
		return line[1:], nil
	case 58: // :
		return strconv.ParseInt(line[1:], 10, 64)
	case 45: // -
		return nil, errors.New("redis error: " + line[1:])
	case 36: // $
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		total := 0
		for total < len(buf) {
			m, err := c.rd.Read(buf[total:])
			if err != nil {
				return nil, err
			}
			total += m
		}
		return string(buf[:n]), nil
	case 42: // *
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		arr := make([]any, 0, n)
		for i := 0; i < n; i++ {
			e, err := c.readReply()
			if err != nil {
				return nil, err
			}
			arr = append(arr, e)
		}
		return arr, nil
	}
	return nil, fmt.Errorf("unexpected redis reply %q", line[:1])
}

// Get 读一个键；键不存在返回 ("", false, nil)；任何连接/协议错误
// 返回 error，调用方按各自降级口径处理（绝不 panic）。
func (r *RedisMini) Get(ctx context.Context, key string) (string, bool, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return "", false, err
	}
	defer c.conn.Close()
	v, err := c.cmd("GET", key)
	if err != nil {
		return "", false, err
	}
	if v == nil {
		return "", false, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", false, fmt.Errorf("unexpected GET reply type %T", v)
	}
	return s, true, nil
}

// SetEX 写一个带 TTL（秒）的键（SET key value EX ttl）。probe 工人
// 发布 runtime_status 用（键口径 rb:aetrix:probe:status 与 Python
// CacheManager 一致）。错误只回传，调用方按降级口径处理。
func (r *RedisMini) SetEX(ctx context.Context, key, value string, ttlSeconds int) error {
	c, err := r.dial(ctx)
	if err != nil {
		return err
	}
	defer c.conn.Close()
	_, err = c.cmd("SET", key, value, "EX", strconv.Itoa(ttlSeconds))
	return err
}

// Incr 对键做 INCR；计数为 1（新键）时顺手设 EXPIRE ttlSeconds
// （对齐 database.rate_limit_incr 的 Redis 口径：INCR + 首次 EXPIRE）。
// 全局限流中间件（httpx.RateLimit）用；错误原样回传，调用方降级。
func (r *RedisMini) Incr(ctx context.Context, key string, ttlSeconds int) (int64, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer c.conn.Close()
	v, err := c.cmd("INCR", key)
	if err != nil {
		return 0, err
	}
	n, ok := v.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected INCR reply type %T", v)
	}
	if n == 1 {
		if _, err := c.cmd("EXPIRE", key, strconv.Itoa(ttlSeconds)); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// SAdd 往集合加一个成员，返回新加入个数（0 = 已在集合内）。
// 第 4 步 S1（drive_changes 的 Redis 扫描桥）起用：桥的去重口径就是
// SADD aetrix:scan:dedup <library_id> 的返回值（见 drivechanges 包）。
func (r *RedisMini) SAdd(ctx context.Context, key, member string) (int64, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer c.conn.Close()
	v, err := c.cmd("SADD", key, member)
	if err != nil {
		return 0, err
	}
	n, ok := v.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected SADD reply type %T", v)
	}
	return n, nil
}

// RPush 往列表尾部推一个值，返回推后长度。
func (r *RedisMini) RPush(ctx context.Context, key, value string) (int64, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer c.conn.Close()
	v, err := c.cmd("RPUSH", key, value)
	if err != nil {
		return 0, err
	}
	n, ok := v.(int64)
	if !ok {
		return 0, fmt.Errorf("unexpected RPUSH reply type %T", v)
	}
	return n, nil
}

// Expire 给键设过期秒数；键不存在返回 false。
func (r *RedisMini) Expire(ctx context.Context, key string, seconds int) (bool, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return false, err
	}
	defer c.conn.Close()
	v, err := c.cmd("EXPIRE", key, strconv.Itoa(seconds))
	if err != nil {
		return false, err
	}
	n, ok := v.(int64)
	if !ok {
		return false, fmt.Errorf("unexpected EXPIRE reply type %T", v)
	}
	return n == 1, nil
}

// Del 删除一个或多个键，返回删除个数（第 5 步 S5 的 CacheManager 口径）。
func (r *RedisMini) Del(ctx context.Context, keys ...string) (int64, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer c.conn.Close()
	args := make([]string, 0, len(keys)+1)
	args = append(args, "DEL")
	args = append(args, keys...)
	v, err := c.cmd(args...)
	if err != nil {
		return 0, err
	}
	n, _ := v.(int64)
	return n, nil
}

// Publish 发布一条消息（第 5 步 S5 的转存唤醒口径），返回订阅者数。
func (r *RedisMini) Publish(ctx context.Context, channel, message string) (int64, error) {
	c, err := r.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer c.conn.Close()
	v, err := c.cmd("PUBLISH", channel, message)
	if err != nil {
		return 0, err
	}
	n, _ := v.(int64)
	return n, nil
}
