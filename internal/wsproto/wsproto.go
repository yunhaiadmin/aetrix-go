// Package wsproto 是手写 RFC 6455 WebSocket 服务端（批 16 依赖剥离：
// 替代 coder/websocket）。只实现本仓实际用到的面：Accept（不校验
// Origin，与原 InsecureSkipVerify:true 同口径——鉴权在 Accept 前由
// 调用方完成）、Read/Write 文本与二进制消息、Close/CloseNow。
//
// 与原库对齐的口径：默认读上限 32768 字节（超限以 1009 关闭）、
// 客户端帧必须掩码（未掩码 1002）、分片消息重组、ping 自动回 pong、
// 收到 close 回同码 close、文本消息须为合法 UTF-8（否则 1007）。
package wsproto

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type MessageType int

const (
	MessageText   MessageType = 1
	MessageBinary MessageType = 2
)

type StatusCode int

const (
	StatusNormalClosure           StatusCode = 1000
	StatusGoingAway               StatusCode = 1001
	StatusProtocolError           StatusCode = 1002
	StatusUnsupportedData         StatusCode = 1003
	StatusNoStatusReceived        StatusCode = 1005
	StatusAbnormalClosure         StatusCode = 1006
	StatusInvalidFramePayloadData StatusCode = 1007
	StatusPolicyViolation         StatusCode = 1008
	StatusMessageTooBig           StatusCode = 1009
	StatusInternalError           StatusCode = 1011
)

// DefaultReadLimit 与 coder/websocket 默认值一致。
const DefaultReadLimit = 32768

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// CloseError 是对端（或协议错误）关闭连接时 Read 返回的错误。
type CloseError struct {
	Code   StatusCode
	Reason string
}

func (e *CloseError) Error() string {
	return fmt.Sprintf("websocket closed: %d %s", int(e.Code), e.Reason)
}

type Conn struct {
	conn net.Conn
	br   *bufio.Reader

	wmu       sync.Mutex
	closeOnce sync.Once
	closed    atomic.Bool
	readLimit int64
}

// Accept 完成服务端握手。校验失败时写 HTTP 错误响应并返回 error。
// 不校验 Origin（与原 AcceptOptions{InsecureSkipVerify:true} 同口径）。
func Accept(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	if r.Method != http.MethodGet ||
		!headerHasToken(r.Header, "Upgrade", "websocket") ||
		!headerHasToken(r.Header, "Connection", "upgrade") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" ||
		r.Header.Get("Sec-WebSocket-Key") == "" {
		http.Error(w, "websocket upgrade required", http.StatusBadRequest)
		return nil, errors.New("wsproto: not a websocket upgrade request")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack not supported", http.StatusInternalServerError)
		return nil, errors.New("wsproto: ResponseWriter does not support hijack")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	_, err = fmt.Fprintf(brw,
		"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
		accept)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if err := brw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return &Conn{conn: conn, br: brw.Reader, readLimit: DefaultReadLimit}, nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, v := range h.Values(name) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// SetReadLimit 设置单条消息上限（字节）；负数表示不限。
func (c *Conn) SetReadLimit(n int64) { c.readLimit = n }

func readFull(r io.Reader, buf []byte) (int, error) { return io.ReadFull(r, buf) }

// Read 读一条完整消息（分片自动重组，ping 自动回 pong）。
// ctx 取消会关闭连接并返回 ctx.Err()（与原库口径一致）。
func (c *Conn) Read(ctx context.Context) (MessageType, []byte, error) {
	stop := context.AfterFunc(ctx, func() { c.CloseNow() })
	defer stop()

	var (
		msgType MessageType
		msg     []byte
		started bool
	)
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			return 0, nil, err
		}
		switch op {
		case 0x9: // ping
			_ = c.writeFrame(0xA, payload)
		case 0xA: // pong
		case 0x8: // close
			code := StatusNoStatusReceived
			reason := ""
			if len(payload) >= 2 {
				code = StatusCode(binary.BigEndian.Uint16(payload))
				reason = string(payload[2:])
			}
			// 回同码 close（无码时回 1000），随后关 TCP。
			echo := code
			if echo == StatusNoStatusReceived {
				echo = StatusNormalClosure
			}
			_ = c.writeClose(echo, "")
			c.CloseNow()
			return 0, nil, &CloseError{Code: code, Reason: reason}
		case 0x1, 0x2:
			if started {
				return 0, nil, c.fail(StatusProtocolError, "new message before fragment end")
			}
			started = true
			msgType = MessageType(op)
			msg = append(msg[:0], payload...)
		case 0x0:
			if !started {
				return 0, nil, c.fail(StatusProtocolError, "continuation without start")
			}
			msg = append(msg, payload...)
		default:
			return 0, nil, c.fail(StatusProtocolError, "unknown opcode")
		}
		if c.readLimit >= 0 && int64(len(msg)) > c.readLimit {
			return 0, nil, c.fail(StatusMessageTooBig, "message too big")
		}
		if started && fin && (op == 0x0 || op == 0x1 || op == 0x2) {
			if msgType == MessageText && !utf8.Valid(msg) {
				return 0, nil, c.fail(StatusInvalidFramePayloadData, "invalid utf-8")
			}
			return msgType, msg, nil
		}
	}
}

// fail 以指定码关闭并返回 CloseError。
func (c *Conn) fail(code StatusCode, reason string) error {
	_ = c.writeClose(code, reason)
	c.CloseNow()
	return &CloseError{Code: code, Reason: reason}
}

func (c *Conn) readFrame() (bool, byte, []byte, error) {
	h := make([]byte, 2)
	if _, err := io.ReadFull(c.br, h); err != nil {
		return false, 0, nil, err
	}
	fin := h[0]&0x80 != 0
	if h[0]&0x70 != 0 { // RSV1-3 未协商扩展
		return false, 0, nil, c.fail(StatusProtocolError, "rsv bits set")
	}
	op := h[0] & 0x0f
	masked := h[1]&0x80 != 0
	n := int64(h[1] & 0x7f)
	switch n {
	case 126:
		b := make([]byte, 2)
		if _, err := io.ReadFull(c.br, b); err != nil {
			return false, 0, nil, err
		}
		n = int64(binary.BigEndian.Uint16(b))
	case 127:
		b := make([]byte, 8)
		if _, err := io.ReadFull(c.br, b); err != nil {
			return false, 0, nil, err
		}
		n = int64(binary.BigEndian.Uint64(b))
		if n < 0 {
			return false, 0, nil, c.fail(StatusProtocolError, "invalid length")
		}
	}
	if !masked {
		// 先把载荷读掉再关，避免对端写阻塞时 RST 抢在 close 帧前。
		// 上限内才排空；超大直接关。
		if n <= DefaultReadLimit {
			_, _ = io.CopyN(io.Discard, c.br, n)
		}
		return false, 0, nil, c.fail(StatusProtocolError, "unmasked client frame")
	}
	if op >= 0x8 && (!fin || n > 125) {
		return false, 0, nil, c.fail(StatusProtocolError, "invalid control frame")
	}
	// 数据帧在读载荷前先按上限拦截，避免为超限消息分配大内存。
	if op <= 0x2 && c.readLimit >= 0 && n > c.readLimit {
		return false, 0, nil, c.fail(StatusMessageTooBig, "message too big")
	}
	mask := make([]byte, 4)
	if _, err := io.ReadFull(c.br, mask); err != nil {
		return false, 0, nil, err
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return fin, op, payload, nil
}

// Write 发一条消息（不分片）。
func (c *Conn) Write(ctx context.Context, typ MessageType, data []byte) error {
	if deadline, ok := ctx.Deadline(); ok {
		c.conn.SetWriteDeadline(deadline)
		defer c.conn.SetWriteDeadline(time.Time{})
	}
	stop := context.AfterFunc(ctx, func() { c.CloseNow() })
	defer stop()
	err := c.writeFrame(byte(typ), data)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (c *Conn) writeFrame(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	var hdr [10]byte
	hdr[0] = 0x80 | op
	n := len(payload)
	var hdrLen int
	switch {
	case n < 126:
		hdr[1] = byte(n)
		hdrLen = 2
	case n <= 0xffff:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
		hdrLen = 10
	}
	if _, err := c.conn.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.conn.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func (c *Conn) writeClose(code StatusCode, reason string) error {
	payload := make([]byte, 2, 2+len(reason))
	binary.BigEndian.PutUint16(payload, uint16(code))
	payload = append(payload, reason...)
	if len(payload) > 125 {
		payload = payload[:125]
	}
	return c.writeFrame(0x8, payload)
}

// Close 发 close 帧后关闭 TCP（对端收到码后即视为正常关闭）。
func (c *Conn) Close(code StatusCode, reason string) error {
	err := c.writeClose(code, reason)
	c.CloseNow()
	return err
}

// CloseNow 立即关闭 TCP，不发 close 帧。
func (c *Conn) CloseNow() error {
	var err error
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		err = c.conn.Close()
	})
	return err
}
