package seeksvc

// 极简 RESP 客户端：只覆盖扫描队列桥接用到的命令（LRANGE / SADD /
// RPUSH / EXPIRE / LLEN）。workers.RedisMini 本批未提供 LRange/
// LLen，故本包自带一份（连接参数解析与 RedisFromURL 同口径）。

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type respClient struct {
	addr string
	user string
	pass string
	db   int
}

// respClient 按 REDIS_URL 构造（未配/非法回 nil，对齐
// scan_queue_redis 的「Redis 不可用」判定）。
func (s *Service) respClient() *respClient {
	raw := strings.TrimSpace(s.envGet("REDIS_URL", ""))
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "redis" && u.Scheme != "rediss") {
		return nil
	}
	c := &respClient{addr: u.Host}
	if c.addr == "" {
		c.addr = "127.0.0.1:6379"
	}
	if !strings.Contains(c.addr, ":") {
		c.addr += ":6379"
	}
	if u.User != nil {
		c.user = u.User.Username()
		c.pass, _ = u.User.Password()
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			c.db = n
		}
	}
	return c
}

func (c *respClient) do(ctx context.Context, args ...string) (any, error) {
	d := net.Dialer{}
	conn, err := d.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}
	rd := bufio.NewReader(conn)
	writeCmd := func(cmdArgs ...string) error {
		var b strings.Builder
		fmt.Fprintf(&b, "*%d\r\n", len(cmdArgs))
		for _, a := range cmdArgs {
			fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
		}
		_, err := conn.Write([]byte(b.String()))
		return err
	}
	var readResp func() (any, error)
	readResp = func() (any, error) {
		line, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return nil, fmt.Errorf("empty resp")
		}
		switch line[0] {
		case '+':
			return line[1:], nil
		case '-':
			return nil, fmt.Errorf("redis error: %s", line[1:])
		case ':':
			n, _ := strconv.ParseInt(line[1:], 10, 64)
			return n, nil
		case '$':
			n, _ := strconv.Atoi(line[1:])
			if n < 0 {
				return nil, nil
			}
			buf := make([]byte, n+2)
			total := 0
			for total < len(buf) {
				m, err := rd.Read(buf[total:])
				if err != nil {
					return nil, err
				}
				total += m
			}
			return string(buf[:n]), nil
		case '*':
			n, _ := strconv.Atoi(line[1:])
			if n < 0 {
				return nil, nil
			}
			out := make([]any, 0, n)
			for i := 0; i < n; i++ {
				v, err := readResp()
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			return out, nil
		}
		return nil, fmt.Errorf("bad resp prefix %q", line[:1])
	}
	if c.pass != "" {
		if c.user != "" {
			if err := writeCmd("AUTH", c.user, c.pass); err != nil {
				return nil, err
			}
		} else {
			if err := writeCmd("AUTH", c.pass); err != nil {
				return nil, err
			}
		}
		if _, err := readResp(); err != nil {
			return nil, err
		}
	}
	if c.db != 0 {
		if err := writeCmd("SELECT", strconv.Itoa(c.db)); err != nil {
			return nil, err
		}
		if _, err := readResp(); err != nil {
			return nil, err
		}
	}
	if err := writeCmd(args...); err != nil {
		return nil, err
	}
	return readResp()
}

// LRange 对齐 LRANGE key 0 -1。
func (c *respClient) LRange(ctx context.Context, key string, start, stop int64) ([]string, error) {
	v, err := c.do(ctx, "LRANGE", key, strconv.FormatInt(start, 10), strconv.FormatInt(stop, 10))
	if err != nil {
		return nil, err
	}
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// PushScanRequest 对齐 scan_queue_redis.push_scan_request。
func (c *respClient) PushScanRequest(ctx context.Context, libraryID int64, trigger string, forceFull bool) (bool, *Obj, error) {
	addedRaw, err := c.do(ctx, "SADD", "aetrix:scan:dedup", strconv.FormatInt(libraryID, 10))
	if err != nil {
		return false, nil, err
	}
	added, _ := addedRaw.(int64)
	task := NewObj().
		Set("library_id", libraryID).
		Set("trigger", trigger).
		Set("state", "queued")
	if added == 0 {
		position := c.positionOf(ctx, libraryID)
		var posVal any
		if position > 0 {
			posVal = position
		}
		task.Set("position", posVal).Set("via", "redis")
		return false, task, nil
	}
	payload := fmt.Sprintf(`{"library_id": %d, "trigger": %s, "force_full": %s, "enqueued_at": %s}`,
		libraryID, strconv.Quote(trigger), strconv.FormatBool(forceFull),
		strconv.FormatFloat(float64(time.Now().UnixNano())/1e9, 'f', -1, 64))
	if _, err := c.do(ctx, "RPUSH", "aetrix:scan:queue", payload); err != nil {
		return false, nil, err
	}
	_, _ = c.do(ctx, "EXPIRE", "aetrix:scan:dedup", "3600")
	lengthRaw, err := c.do(ctx, "LLEN", "aetrix:scan:queue")
	if err != nil {
		return false, nil, err
	}
	length, _ := lengthRaw.(int64)
	task.Set("position", length).Set("via", "redis")
	return true, task, nil
}

// positionOf 对齐 scan_queue_redis._position_of（1-based，不在回 0）。
func (c *respClient) positionOf(ctx context.Context, libraryID int64) int64 {
	items, err := c.LRange(ctx, "aetrix:scan:queue", 0, -1)
	if err != nil {
		return 0
	}
	for i, raw := range items {
		var payload map[string]any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&payload); err != nil {
			continue
		}
		if id, ok := intOf(payload["library_id"]); ok && id == libraryID {
			return int64(i + 1)
		}
	}
	return 0
}
